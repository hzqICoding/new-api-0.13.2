package admission

import (
	"errors"
	"time"
)

type Stats struct {
	TotalBytes, LargeBytes                                        int64
	PeakBytes, PeakLargeBytes                                     int64
	Parsing, XLParsing, LargeUsers, Queued                        int
	Admitted, Waited, Rejected, UserRejected, TimedOut, Cancelled uint64
	WaitNanos                                                     int64
}

type ledger struct {
	Stats
	compactBytes int64
	users        map[int]int
	last         int
	pending      []*simulation
}

func newLedger() ledger     { return ledger{users: make(map[int]int)} }
func threshold(i int) int64 { return int64(8<<i) * MiB }

// Large bytes are a subset of bytes, not a second charge. The user permit
// and parser permit have different lifetimes from the underlying buffers.
type charge struct {
	bytes                    int64
	large, xl, user, parsing bool
	compact                  bool
}

func initial(n, threshold int64, compact bool) charge {
	return charge{bytes: n, large: n > threshold, xl: n > 32*MiB, user: n > threshold, parsing: n > threshold,
		compact: compact && n > RegularBodyLimit}
}

func (c charge) compactBytes() int64 {
	if c.compact {
		return c.bytes
	}
	return 0
}
func (c charge) largeBytes() int64 {
	if c.large {
		return c.bytes
	}
	return 0
}
func (c charge) xlParsing() bool { return c.xl && c.parsing }

func (b *ledger) check(user int, old, next charge, slots int) error {
	if next.user && !old.user && b.users[user] > 0 {
		return ErrUser
	}
	if next.parsing && !old.parsing && b.Parsing >= slots {
		return ErrCapacity
	}
	if next.xlParsing() && b.XLParsing-delta(false, old.xlParsing()) >= 1 && (!old.xlParsing() || next.compact && !old.compact) {
		return ErrCapacity
	}
	// Existing permits survive pressure changes. A shrinking buffer is never
	// refused, even when observe-mode traffic already exceeds the budget.
	if next.compact && next.bytes > old.bytes && (next.bytes > compactWorkingBudget || b.compactBytes > old.compactBytes()) {
		return ErrCapacity
	}
	if next.bytes > old.bytes && (next.compact || b.compactBytes > 0) &&
		next.bytes-old.bytes > compactTotalBudget-b.TotalBytes {
		return ErrCapacity
	}
	oldRegular := old.bytes - old.compactBytes()
	nextRegular := next.bytes - next.compactBytes()
	if nextRegular > oldRegular && nextRegular-oldRegular > totalBudget-(b.TotalBytes-b.compactBytes) {
		return ErrCapacity
	}
	oldLarge := old.largeBytes() - old.compactBytes()
	nextLarge := next.largeBytes() - next.compactBytes()
	if nextLarge > oldLarge && nextLarge-oldLarge > largeBudget-(b.LargeBytes-b.compactBytes) {
		return ErrCapacity
	}
	return nil
}

func delta(old, next bool) int {
	if old == next {
		return 0
	}
	if next {
		return 1
	}
	return -1
}

func (b *ledger) apply(user int, old, next charge) {
	b.TotalBytes += next.bytes - old.bytes
	b.compactBytes += next.compactBytes() - old.compactBytes()
	b.LargeBytes += next.largeBytes() - old.largeBytes()
	b.PeakBytes = max(b.PeakBytes, b.TotalBytes)
	b.PeakLargeBytes = max(b.PeakLargeBytes, b.LargeBytes)
	b.Parsing += delta(old.parsing, next.parsing)
	b.XLParsing += delta(old.xlParsing(), next.xlParsing())
	if change := delta(old.user, next.user); change != 0 {
		b.users[user] += change
		b.LargeUsers += change
		if b.users[user] == 0 {
			delete(b.users, user)
		}
		if change > 0 {
			b.last = user
		}
	}
}
func (b *ledger) admit(user int, next charge) {
	b.Admitted++
	b.apply(user, charge{}, next)
}
func (b *ledger) reject(err error) {
	b.Rejected++
	if errors.Is(err, ErrUser) {
		b.UserRejected++
	}
}

// Each simulated request has its own entry in each threshold's ledger.
// Pending estimates hold no resources and never start timers or goroutines.
type simulation struct {
	user             int
	current, desired charge
	pending, failed  bool
	start, deadline  time.Time
}

func (b *ledger) simulate(p *simulation, user int, need charge, now, deadline time.Time, slots int, limit int64) {
	p.user = user
	err := b.check(user, charge{}, need, slots)
	if need.bytes > limit {
		err = ErrTooLarge
	}
	if err == nil {
		b.admit(user, need)
		p.current = need
		return
	}
	if need.large && err != ErrTooLarge && len(b.pending) < maxQueue && now.Before(deadline) {
		for _, q := range b.pending {
			if q.user == user {
				p.failed = true
				b.reject(ErrUser)
				return
			}
		}
		p.start, p.deadline, p.desired, p.pending = now, deadline, need, true
		b.pending = append(b.pending, p)
		b.Queued++
		b.Waited++
		return
	}
	p.failed = true
	b.reject(err)
}

func (b *ledger) dequeue(i int, now time.Time) {
	p := b.pending[i]
	p.pending = false
	b.pending = remove(b.pending, i)
	b.Queued--
	if now.After(p.deadline) {
		now = p.deadline
	}
	b.WaitNanos += now.Sub(p.start).Nanoseconds()
}

func (b *ledger) advance(now time.Time, slots int) {
	for len(b.pending) > 0 {
		chosen := -1
		for i, p := range b.pending {
			if !now.Before(p.deadline) {
				chosen = i
				break
			}
			if b.check(p.user, charge{}, p.desired, slots) != nil {
				continue
			}
			chosen = i
			if p.user != b.last {
				break
			}
		}
		if chosen < 0 {
			return
		}
		p := b.pending[chosen]
		b.dequeue(chosen, now)
		if !now.Before(p.deadline) {
			p.failed = true
			b.TimedOut++
			b.reject(ErrCapacity)
		} else {
			b.admit(p.user, p.desired)
			p.current = p.desired
		}
	}
}
