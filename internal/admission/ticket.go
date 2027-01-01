package admission

import (
	"sync"
	"time"
)

type Ticket struct {
	s               *Scheduler
	user            int
	mode            Mode
	threshold       int64
	input, copies   int64
	closed, headers bool
	compact         bool
	live            charge
	shadow          [2]simulation
}

type update struct {
	input, copies, size int64
	closed, headers     bool
}

// A promotion covers the full body and every live copy. Once large, keep
// the user and class through stream end, even if a later buffer is smaller.
func (u update) next(old charge, threshold int64, candidate bool) charge {
	large := old.large || u.size > threshold
	return charge{bytes: u.input + u.copies, large: large, xl: old.xl || u.size > 32*MiB,
		user: large && !u.closed, parsing: large && !u.headers && !u.closed,
		compact: u.input+u.copies > 0 && (old.compact || candidate && u.input > RegularBodyLimit)}
}

func (t *Ticket) state() update {
	return update{input: t.input, copies: t.copies, closed: t.closed, headers: t.headers}
}

// Changes after reading starts never enter a waiting queue.
func (t *Ticket) change(u update) error {
	s := t.s
	now := time.Now()
	s.pressure.expire(now)
	next := u.next(t.live, t.threshold, t.compact)
	if t.mode == Enforce || next.compact {
		err := s.live.check(t.user, t.live, next, s.pressure.Slots)
		if u.size > t.BodyLimit() {
			err = ErrTooLarge
		}
		if err != nil {
			s.live.reject(err)
			return err
		}
	}
	s.live.apply(t.user, t.live, next)
	t.input, t.copies, t.closed, t.headers, t.live = u.input, u.copies, u.closed, u.headers, next
	if t.mode == Observe {
		for i := range t.shadow {
			b, p := &s.shadow[i], &t.shadow[i]
			if p.failed {
				continue
			}
			if p.pending {
				// The observed request progressed faster than a simulated grant.
				// Never manufacture a real queue wait or count it as a completed grant.
				if u.closed || u.headers {
					for j, q := range b.pending {
						if q == p {
							b.dequeue(j, now)
							break
						}
					}
					b.Cancelled++
					p.failed = true
				} else {
					p.desired = u.next(p.desired, threshold(i), t.compact)
				}
				continue
			}
			want := u.next(p.current, threshold(i), t.compact)
			err := b.check(t.user, p.current, want, s.pressure.Slots)
			if u.size > t.BodyLimit() {
				err = ErrTooLarge
			}
			if err != nil {
				b.reject(err)
				p.failed = true
				want = charge{}
			}
			b.apply(t.user, p.current, want)
			p.current = want
		}
	}
	return nil
}

func bodyLimit(compact bool) int64 {
	if compact {
		return CompactBodyLimit
	}
	return RegularBodyLimit
}

func (t *Ticket) BodyLimit() int64 {
	return bodyLimit(t != nil && t.compact)
}

func (t *Ticket) Resize(n int64) error {
	if t == nil || t.s == nil {
		return nil
	}
	if n < 0 {
		return ErrTooLarge
	}
	s := t.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if t.closed {
		return ErrCapacity
	}
	u := t.state()
	u.input, u.size = n, n
	err := t.change(u)
	s.dispatch(time.Now())
	return err
}

// ReserveCopy reserves a distinct live allocation, not another reference
// to the same bytes. Its release is independent of request completion.
func (t *Ticket) ReserveCopy(n int64) (func(), error) {
	if t == nil || t.s == nil || n == 0 {
		return func() {}, nil
	}
	if n < 0 {
		return nil, ErrTooLarge
	}
	s := t.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if t.closed {
		return nil, ErrCapacity
	}
	u := t.state()
	u.copies += n
	u.size = n
	if err := t.change(u); err != nil {
		return nil, err
	}
	s.dispatch(time.Now())
	return sync.OnceFunc(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		current := t.state()
		current.copies -= n
		_ = t.change(current)
		s.dispatch(time.Now())
	}), nil
}

// Headers is for final upstream response headers, never 1xx or local pings.
func (t *Ticket) Headers() {
	if t == nil || t.s == nil {
		return
	}
	s := t.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if t.closed || t.headers {
		return
	}
	u := t.state()
	u.headers = true
	_ = t.change(u)
	s.dispatch(time.Now())
}

func (t *Ticket) Retry() error {
	if t == nil || t.s == nil {
		return nil
	}
	s := t.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if t.closed {
		return ErrCapacity
	}
	if !t.headers {
		return nil
	}
	u := t.state()
	u.headers = false
	err := t.change(u)
	s.dispatch(time.Now())
	return err
}

func (t *Ticket) closeLocked() {
	if t.s == nil || t.closed {
		return
	}
	u := t.state()
	u.closed, u.input = true, 0
	_ = t.change(u)
}

func (t *Ticket) Close() {
	if t == nil || t.s == nil {
		return
	}
	s := t.s
	s.mu.Lock()
	defer s.mu.Unlock()
	t.closeLocked()
	s.dispatch(time.Now())
}
