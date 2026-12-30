// Package seatpace shapes admission before scarce resources are acquired.
// Statistics are local to the single active gateway. No prompt, key, or
// request identifier is retained.
package seatpace

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"
)

var Default = New(time.Now)
var ErrFull = errors.New("seat pacing queue full")

const ContextKey = "seat_pacing"

type bucket struct {
	requests int
	busy     time.Duration
}

type seat struct {
	start, lastDone, updated time.Time
	release, simulated       time.Time
	inFlight, waiters        int
	buckets                  [120]bucket
	index, hour, twoHours    int
	busy                     time.Duration
}

// Bucket boundaries advance on monotonic elapsed time. Accrue concurrent
// intervals before every change in occupancy, including streams still open.
// At most two hours of work can survive a long gap between observations.
func (s *seat) advance(now time.Time) {
	if !now.After(s.updated) {
		return
	}
	minute := int(now.Sub(s.start) / time.Minute)
	prev := int(s.updated.Sub(s.start) / time.Minute)
	if minute-prev >= len(s.buckets) {
		s.buckets = [120]bucket{}
		s.hour, s.twoHours, s.busy = 0, 0, 0
		prev = minute - 119
		s.index = prev % 120
		s.updated = s.start.Add(time.Duration(prev) * time.Minute)
	}
	for ; prev < minute; prev++ {
		s.accrue(s.start.Add(time.Duration(prev+1) * time.Minute))
		s.index = (s.index + 1) % 120
		s.hour -= s.buckets[(s.index+60)%120].requests
		b := &s.buckets[s.index]
		s.twoHours -= b.requests
		s.busy -= b.busy
		*b = bucket{}
	}
	s.accrue(now)
}

func (s *seat) accrue(t time.Time) {
	d := t.Sub(s.updated) * time.Duration(s.inFlight)
	s.busy += d
	s.buckets[s.index].busy += d
	s.updated = t
}

func (s *seat) idle(now time.Time, c *policy) bool {
	return s.inFlight == 0 && s.waiters == 0 && now.Sub(s.lastDone) > time.Duration(c.IdleSeconds)*time.Second
}

type Engine struct {
	mu     sync.Mutex
	seats  map[int]*seat
	now    func() time.Time
	policy atomic.Pointer[policy]
	totals Stats
}

type Stats struct {
	Mode      string    `json:"mode"`
	Hits      [3]uint64 `json:"hits"`
	Waiting   int       `json:"waiting"`
	InFlight  int       `json:"in_flight"`
	Cancelled uint64    `json:"cancelled"`
	Rejected  uint64    `json:"rejected"`
	Waited    uint64    `json:"waited"`
	Capped    uint64    `json:"capped"`
	WouldMS   int64     `json:"would_sleep_ms"`
	ActualMS  int64     `json:"actual_sleep_ms"`
}

func New(clock func() time.Time) *Engine {
	e := &Engine{seats: make(map[int]*seat), now: clock}
	e.totals.Mode = "off"
	return e
}

func (e *Engine) Snapshot() Stats { e.mu.Lock(); defer e.mu.Unlock(); return e.totals }
func (e *Engine) Enabled() bool   { return e.policy.Load() != nil }
func (e *Engine) Targets(id int, group string) bool {
	p := e.policy.Load()
	return p != nil && p.matches(id, group)
}

// Sweep only idle seats. When off, retire old state without orphaning
// active counters or changing reservations of other seats.
func (e *Engine) Sweep() {
	e.mu.Lock()
	defer e.mu.Unlock()
	p, now := e.policy.Load(), e.now()
	for id, s := range e.seats {
		if s.inFlight == 0 && s.waiters == 0 && (p == nil || s.idle(now, p)) {
			delete(e.seats, id)
		}
	}
}

type Decision struct {
	Tier, Hour, TwoHours, BusyMinutes, Streak int
	WouldMS, ActualMS                         int64
	Enforced, Capped                          bool
}

func (e *Engine) current(id int, now time.Time, p *policy) *seat {
	s := e.seats[id]
	if s == nil || s.idle(now, p) {
		s = &seat{start: now, updated: now, lastDone: now}
		e.seats[id] = s
	}
	s.advance(now)
	return s
}

// Wait only reserves release time. The route calls Begin separately after
// revalidation, reset, body/seat admission and RPM have all succeeded.
func (e *Engine) Wait(ctx context.Context, id int, group string) (Decision, error) {
	if err := ctx.Err(); err != nil {
		return Decision{}, err
	}
	e.mu.Lock()
	p := e.policy.Load()
	if p == nil || !p.matches(id, group) {
		e.mu.Unlock()
		return Decision{}, nil
	}
	now := e.now()
	s := e.current(id, now, p)
	d := Decision{Hour: s.hour, TwoHours: s.twoHours, BusyMinutes: int(s.busy / time.Minute), Streak: int(now.Sub(s.start) / time.Minute), Enforced: p.enforces(id)}
	d.Tier = p.classify(d)
	e.totals.Hits[d.Tier]++
	if d.Tier == 0 {
		e.mu.Unlock()
		return d, nil
	}
	if d.Enforced && s.waiters >= p.MaxWaiters {
		e.totals.Rejected++
		e.mu.Unlock()
		return d, ErrFull
	}
	rule := p.Tier1
	if d.Tier == 2 {
		rule = p.Tier2
	}
	watermark := &s.simulated
	if d.Enforced {
		watermark = &s.release
	}
	base := rule.Delay[0] + rand.IntN(rule.Delay[1]-rule.Delay[0]+1)
	target := now.Add(time.Duration(base) * time.Millisecond)
	next := watermark.Add(time.Duration(rule.Gap+rand.IntN(301)) * time.Millisecond)
	if next.After(target) {
		target = next
	}
	deadline := now.Add(time.Duration(p.MaxMS) * time.Millisecond)
	if target.After(deadline) {
		target = deadline
		d.Capped = true
		e.totals.Capped++
	}
	*watermark = target
	d.WouldMS = target.Sub(now).Milliseconds()
	e.totals.WouldMS += d.WouldMS
	if !d.Enforced {
		e.mu.Unlock()
		return d, nil
	}
	s.waiters++
	e.totals.Waiting++
	e.mu.Unlock()

	// An off switch / exemption may interrupt the sleep. An unrelated reload
	// never resets the deadline or takes a second queue position.
	for {
		left := target.Sub(e.now())
		if left <= 0 {
			break
		}
		timer := time.NewTimer(left)
		select {
		case <-ctx.Done():
		case <-timer.C:
		case <-p.changed:
			timer.Stop()
			p = e.policy.Load()
			if p != nil && p.matches(id, group) && p.enforces(id) && ctx.Err() == nil {
				if shorter := now.Add(time.Duration(p.MaxMS) * time.Millisecond); shorter.Before(target) {
					target = shorter
				}
				continue
			}
		}
		timer.Stop()
		break
	}
	elapsed := e.now().Sub(now)
	err := ctx.Err()
	e.mu.Lock()
	s.waiters--
	e.totals.Waiting--
	// A cancelled tail must not make the next burst wait behind a ghost.
	if s.waiters == 0 && s.release.After(now.Add(elapsed)) {
		s.release = time.Time{}
	}
	if err != nil {
		e.totals.Cancelled++
	} else {
		e.totals.Waited++
	}
	d.ActualMS = elapsed.Milliseconds()
	e.totals.ActualMS += d.ActualMS
	e.mu.Unlock()
	return d, err
}

// Begin marks an actual relay, not an authenticated retry or a waiter.
// The returned closure must be deferred exactly once.
func (e *Engine) Begin(id int, group string) func() {
	e.mu.Lock()
	defer e.mu.Unlock()
	p := e.policy.Load()
	if p == nil || !p.matches(id, group) {
		return func() {}
	}
	s := e.current(id, e.now(), p)
	s.inFlight++
	s.hour++
	s.twoHours++
	s.buckets[s.index].requests++
	e.totals.InFlight++
	return func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		now := e.now()
		s.advance(now)
		s.inFlight--
		e.totals.InFlight--
		s.lastDone = now
	}
}
