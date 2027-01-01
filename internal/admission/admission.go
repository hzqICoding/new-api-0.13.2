// Package admission schedules decoded input and simultaneously live copies.
// A caller must release a tentative Ticket before waiting on a seat. Acquire
// must run before any body read, using the same deadline as seat admission.
package admission

import (
	"context"
	"errors"
	"sync"
	"time"
)

var (
	ErrTooLarge = errors.New("admission: request exceeds size limit")
	ErrCapacity = errors.New("admission: capacity temporarily unavailable")
	ErrUser     = errors.New("admission: user quota unavailable")
	Default     = New()
)

type Mode string

const (
	Off              Mode  = "off"
	Observe          Mode  = "observe"
	Enforce          Mode  = "enforce"
	MiB              int64 = 1 << 20
	RegularBodyLimit       = 64 * MiB
	CompactBodyLimit       = 96 * MiB
	largeBudget            = RegularBodyLimit
	totalBudget            = 96 * MiB
	// A compact request can retain its input, an encoded attempt and one
	// rewrite/consolidation buffer. The regular pool keeps its original caps.
	compactWorkingBudget = 3 * CompactBodyLimit
	compactTotalBudget   = compactWorkingBudget + (totalBudget - largeBudget)
	maxQueue             = 4
)

type Config struct {
	Mode         Mode
	ThresholdMiB int
	Wait         time.Duration
}

type contextKey struct{}

func WithTicket(ctx context.Context, t *Ticket) context.Context {
	return context.WithValue(ctx, contextKey{}, t)
}
func FromContext(ctx context.Context) *Ticket {
	t, _ := ctx.Value(contextKey{}).(*Ticket)
	return t
}

// Only aggregate counters are exported. Live wait time is actual queue
// residence. Shadow wait time is estimated from overlapping observed work.
type Snapshot struct {
	Mode                    Mode
	ThresholdMiB            int
	Wait                    time.Duration
	Live, Shadow8, Shadow16 Stats
	Pressure                Pressure
	ConfigErrors            uint64
}

type Scheduler struct {
	mu           sync.Mutex
	cfg          Config
	live         ledger
	shadow       [2]ledger
	waiting      []*waiter
	pressure     sensor
	running      bool
	configErrors uint64
}

func New() *Scheduler {
	return &Scheduler{
		cfg:  Config{Mode: Observe, ThresholdMiB: 16, Wait: 4 * time.Second},
		live: newLedger(), shadow: [2]ledger{newLedger(), newLedger()},
		pressure: sensor{Pressure: Pressure{Slots: 2}},
	}
}

func (s *Scheduler) Config() Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg
}

// Configure affects new grants and outstanding waiters only. Each granted
// ticket retains its original policy until all its buffers have been released.
func (s *Scheduler) Configure(c Config) error {
	if c.Mode != Off && c.Mode != Observe && c.Mode != Enforce {
		return errors.New("admission: invalid mode")
	}
	if c.ThresholdMiB == 0 && c.Mode != Enforce {
		c.ThresholdMiB = 16
	}
	if c.Wait == 0 {
		c.Wait = 4 * time.Second
	}
	if (c.ThresholdMiB != 8 && c.ThresholdMiB != 16) || c.Wait < 3*time.Second || c.Wait > 5*time.Second {
		return errors.New("admission: invalid threshold or wait")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg = c
	s.dispatch(time.Now())
	return nil
}

func (s *Scheduler) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dispatch(time.Now())
	return Snapshot{Mode: s.cfg.Mode, ThresholdMiB: s.cfg.ThresholdMiB, Wait: s.cfg.Wait,
		Live: s.live.Stats, Shadow8: s.shadow[0].Stats, Shadow16: s.shadow[1].Stats,
		Pressure: s.pressure.Pressure, ConfigErrors: s.configErrors}
}

type waiter struct {
	user            int
	size            int64
	compact         bool
	start, deadline time.Time
	done            chan struct{}
	changed         chan struct{}
	ticket          *Ticket
	err             error
}

func (s *Scheduler) Acquire(ctx context.Context, userID int, declared int64, deadline time.Time) (*Ticket, error) {
	return s.AcquireForBody(ctx, userID, declared, deadline, false)
}

func (s *Scheduler) AcquireForBody(ctx context.Context, userID int, declared int64, deadline time.Time, compact bool) (*Ticket, error) {
	if declared < -1 {
		return nil, ErrTooLarge
	}
	size := max(declared, 0)
	start := time.Now()
	if d, ok := ctx.Deadline(); ok && (deadline.IsZero() || d.Before(deadline)) {
		deadline = d
	}
	ctxErr := ctx.Err()
	s.mu.Lock()
	now := time.Now()
	s.dispatch(now)
	c := s.cfg
	if c.Mode == Off && !compact {
		s.mu.Unlock()
		return &Ticket{}, nil
	}
	if deadline.IsZero() || deadline.After(start.Add(c.Wait)) {
		deadline = start.Add(c.Wait)
	}
	need := initial(size, int64(c.ThresholdMiB)*MiB, compact)
	if c.Mode == Enforce || need.compact {
		err := s.live.check(userID, charge{}, need, s.pressure.Slots)
		switch {
		case size > bodyLimit(compact):
			err = ErrTooLarge
		case userID <= 0:
			err = ErrUser
		case ctxErr != nil:
			err = errors.Join(ErrCapacity, ctxErr)
			s.live.Cancelled++
		case err != nil && !now.Before(deadline):
			err = errors.Join(err, context.DeadlineExceeded)
			s.live.TimedOut++
		case need.large:
			for _, q := range s.waiting {
				if q.user == userID {
					s.live.reject(ErrUser)
					s.mu.Unlock()
					return nil, ErrUser
				}
			}
			if err != nil && len(s.waiting) < maxQueue {
				w := &waiter{user: userID, size: size, compact: compact, start: start, deadline: deadline, done: make(chan struct{}), changed: make(chan struct{}, 1)}
				s.waiting = append(s.waiting, w)
				s.live.Queued++
				s.live.Waited++
				s.mu.Unlock()
				return s.await(ctx, w, deadline)
			}
		}
		if err != nil {
			s.live.reject(err)
			s.mu.Unlock()
			return nil, err
		}
	}
	t := s.grant(userID, size, deadline, now, compact)
	s.mu.Unlock()
	return t, nil
}

func (s *Scheduler) grant(user int, size int64, deadline, now time.Time, compact bool) *Ticket {
	if s.cfg.Mode == Off && !compact {
		return &Ticket{}
	}
	t := &Ticket{s: s, user: user, mode: s.cfg.Mode, threshold: int64(s.cfg.ThresholdMiB) * MiB, input: size, compact: compact}
	t.live = initial(size, t.threshold, compact)
	s.live.admit(user, t.live)
	if t.mode == Observe {
		for i := range s.shadow {
			s.shadow[i].simulate(&t.shadow[i], user, initial(size, threshold(i), compact), now, deadline, s.pressure.Slots, bodyLimit(compact))
		}
	}
	return t
}

func (s *Scheduler) await(ctx context.Context, w *waiter, deadline time.Time) (*Ticket, error) {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
wait:
	for {
		select {
		case <-ctx.Done():
		case <-timer.C:
		case <-w.done:
		case <-w.changed:
			s.mu.Lock()
			deadline = w.deadline
			s.mu.Unlock()
			timer.Reset(time.Until(deadline))
			continue
		}
		break wait
	}
	ctxErr := ctx.Err()
	s.mu.Lock()
	now := time.Now()
	for i, q := range s.waiting {
		if q == w {
			err := ctxErr
			if err == nil {
				err = context.DeadlineExceeded
			}
			s.finish(i, now, errors.Join(s.waitReason(w), err))
			break
		}
	}
	t, err := w.ticket, w.err
	if t != nil && ctxErr != nil {
		// A cancellation can race a grant. The caller never receives this ticket.
		s.live.Cancelled++
		t.closeLocked()
		t, err = nil, errors.Join(ErrCapacity, ctxErr)
	}
	s.dispatch(now)
	s.mu.Unlock()
	return t, err
}

func (s *Scheduler) waitReason(w *waiter) error {
	if s.live.users[w.user] > 0 {
		return ErrUser
	}
	return ErrCapacity
}

func (s *Scheduler) finish(i int, now time.Time, err error) {
	w := s.waiting[i]
	s.waiting = remove(s.waiting, i)
	s.live.Queued--
	s.live.WaitNanos += now.Sub(w.start).Nanoseconds()
	if err == nil {
		w.ticket = s.grant(w.user, w.size, w.deadline, now, w.compact)
	} else {
		if errors.Is(err, context.DeadlineExceeded) {
			s.live.TimedOut++
		}
		if errors.Is(err, context.Canceled) {
			s.live.Cancelled++
		}
		s.live.reject(err)
		w.err = err
	}
	close(w.done)
}

// Each queued user has one position. Choose the oldest eligible user,
// rotating the most recently served user behind other eligible users.
func (s *Scheduler) dispatch(now time.Time) {
	s.pressure.expire(now)
	for i := range s.shadow {
		s.shadow[i].advance(now, s.pressure.Slots)
	}
	for len(s.waiting) > 0 {
		chosen := -1
		var fail error
		for i, w := range s.waiting {
			if d := w.start.Add(s.cfg.Wait); s.cfg.Mode == Enforce && d.Before(w.deadline) {
				// Tightening policy can shorten a wait. Never extend the
				// original joint seat deadline or restart a wait budget.
				w.deadline = d
				select {
				case w.changed <- struct{}{}:
				default:
				}
			}
			if !now.Before(w.deadline) {
				chosen, fail = i, errors.Join(s.waitReason(w), context.DeadlineExceeded)
				break
			}
			need := initial(w.size, int64(s.cfg.ThresholdMiB)*MiB, w.compact)
			if s.cfg.Mode != Enforce && !need.compact {
				chosen = i
				break
			}
			err := s.live.check(w.user, charge{}, need, s.pressure.Slots)
			if err != nil {
				if !need.large {
					chosen, fail = i, err
					break
				}
				continue
			}
			chosen = i
			if w.user != s.live.last {
				break
			}
		}
		if chosen < 0 {
			return
		}
		s.finish(chosen, now, fail)
	}
}

func remove[T any](q []*T, i int) []*T {
	copy(q[i:], q[i+1:])
	q[len(q)-1] = nil
	return q[:len(q)-1]
}
