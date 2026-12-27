package admission

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func enforce(t *testing.T, n int) *Scheduler {
	t.Helper()
	s := New()
	if err := s.Configure(Config{Mode: Enforce, ThresholdMiB: n}); err != nil {
		t.Fatal(err)
	}
	return s
}

func take(t *testing.T, s *Scheduler, user int, size int64) *Ticket {
	t.Helper()
	ticket, err := s.Acquire(context.Background(), user, size, time.Time{})
	if err != nil || ticket == nil {
		t.Fatalf("user %d: %v", user, err)
	}
	t.Cleanup(ticket.Close)
	return ticket
}

func empty(t *testing.T, s *Scheduler) {
	t.Helper()
	snap := s.Snapshot()
	for _, b := range []Stats{snap.Live, snap.Shadow8, snap.Shadow16} {
		if b.TotalBytes != 0 || b.LargeBytes != 0 || b.Parsing != 0 || b.XLParsing != 0 || b.LargeUsers != 0 || b.Queued != 0 {
			t.Fatalf("resources still held: %+v", b)
		}
	}
}

func TestObserveTimeline(t *testing.T) {
	s := New()
	a := take(t, s, 1, 5383*MiB/100)
	b := take(t, s, 2, 118*MiB/10)
	c := take(t, s, 3, 56*MiB/10)
	d := take(t, s, 4, 7*MiB)
	snap := s.Snapshot()
	total := 5383*MiB/100 + 118*MiB/10 + 56*MiB/10 + 7*MiB
	if snap.Mode != Observe || snap.Live.TotalBytes != total || snap.Live.Waited != 0 || snap.Live.Rejected != 0 {
		t.Fatalf("observe changed traffic %+v", snap)
	}
	if snap.Shadow8.Queued != 1 || snap.Shadow8.Waited != 1 || snap.Shadow8.Admitted != 3 || snap.Shadow8.TotalBytes != total-118*MiB/10 {
		t.Fatalf("8 MiB: %+v", snap.Shadow8)
	}
	if snap.Shadow16.Queued != 0 || snap.Shadow16.TotalBytes != total || snap.Shadow16.LargeBytes != 5383*MiB/100 {
		t.Fatalf("16 MiB: %+v", snap.Shadow16)
	}
	time.Sleep(5 * time.Millisecond) // Distinct arrival and release timestamps on coarse clocks.
	a.Headers()
	if s.Snapshot().Shadow8.Queued != 1 {
		t.Fatal("headers prematurely freed bytes")
	}
	a.Close()
	if got := s.Snapshot().Shadow8; got.Queued != 0 || got.Admitted != 4 || got.Parsing != 1 || got.WaitNanos <= 0 {
		t.Fatalf("8 MiB release: %+v", got)
	}
	b.Close()
	c.Close()
	d.Close()
	empty(t, s)
	// Same order with non-overlapping streams must never simulate a wait.
	a = take(t, s, 1, 5383*MiB/100)
	a.Close()
	b = take(t, s, 2, 118*MiB/10)
	b.Close()
	if s.Snapshot().Shadow8.Waited != 1 {
		t.Fatal("non-overlapping requests were combined")
	}
}

func TestGrantAndCopyAreSeparate(t *testing.T) {
	for _, n := range []int{8, 16} {
		s := enforce(t, n)
		a := take(t, s, 1, 40*MiB)
		b := take(t, s, 2, 24*MiB)
		if got := s.Snapshot().Live; got.LargeBytes != 64*MiB || got.TotalBytes != 64*MiB || got.Parsing != 2 || got.XLParsing != 1 {
			t.Fatalf("40+24 %+v", got)
		}
		if _, err := a.ReserveCopy(1); !errors.Is(err, ErrCapacity) {
			t.Fatal(err)
		}
		if _, err := s.Acquire(context.Background(), 1, 18*MiB, time.Now()); !errors.Is(err, ErrUser) {
			t.Fatal(err)
		}
		b.Close()
		release, err := a.ReserveCopy(24 * MiB)
		if err != nil {
			t.Fatal(err)
		}
		a.Headers()
		a.Headers()
		if got := s.Snapshot().Live; got.Parsing != 0 || got.LargeUsers != 1 || got.TotalBytes != 64*MiB {
			t.Fatalf("headers %+v", got)
		}
		if a.Retry() != nil || a.Retry() != nil || s.Snapshot().Live.Parsing != 1 {
			t.Fatal("retry duplicated or lost a slot")
		}
		a.Close()
		a.Close()
		if got := s.Snapshot().Live; got.TotalBytes != 24*MiB || got.LargeBytes != 24*MiB || got.LargeUsers != 0 || got.Parsing != 0 {
			t.Fatalf("async copy %+v", got)
		}
		release()
		release()
		empty(t, s)
	}
}

func TestUnknownPromotionAndSingleSize(t *testing.T) {
	s := enforce(t, 8)
	a := take(t, s, 1, 5383*MiB/100)
	b := take(t, s, 2, -1)
	if err := b.Resize(8 * MiB); err != nil {
		t.Fatal(err)
	}
	if err := b.Resize(118 * MiB / 10); !errors.Is(err, ErrCapacity) {
		t.Fatal(err)
	}
	if got := s.Snapshot().Live; got.Queued != 0 || got.TotalBytes != 5383*MiB/100+8*MiB || got.LargeBytes != 5383*MiB/100 {
		t.Fatalf("partial reservation: %+v", got)
	}
	a.Close()
	if b.Resize(118*MiB/10) != nil || s.Snapshot().Live.LargeBytes != 118*MiB/10 {
		t.Fatal("full promotion missing")
	}
	if b.Resize(10*MiB) != nil || s.Snapshot().Live.TotalBytes != 10*MiB {
		t.Fatal("shrink not released")
	}
	if err := b.Resize(64*MiB + 1); !errors.Is(err, ErrTooLarge) {
		t.Fatal(err)
	}
	b.Close()
	if _, err := s.Acquire(context.Background(), 3, 64*MiB+1, time.Time{}); !errors.Is(err, ErrTooLarge) {
		t.Fatal(err)
	}
	empty(t, s)
}

func TestTotalAndRetryPressure(t *testing.T) {
	s := enforce(t, 16)
	a := take(t, s, 1, 64*MiB)
	b := take(t, s, 2, 16*MiB)
	c := take(t, s, 3, 16*MiB)
	if got := s.Snapshot().Live; got.Parsing != 1 || got.TotalBytes != 96*MiB || got.LargeBytes != 64*MiB {
		t.Fatalf("64+16+16 %+v", got)
	}
	if _, err := s.Acquire(context.Background(), 4, 1, time.Time{}); !errors.Is(err, ErrCapacity) {
		t.Fatal(err)
	}
	a.Close()
	b.Close()
	c.Close()
	a = take(t, s, 1, 52*MiB)
	if _, err := s.Acquire(context.Background(), 2, 38*MiB, time.Now()); !errors.Is(err, ErrCapacity) {
		t.Fatal(err)
	}
	a.Headers()
	s.mu.Lock()
	s.pressure.sample(time.Now(), 900*MiB, 0, 0)
	s.mu.Unlock()
	if !errors.Is(a.Retry(), ErrCapacity) || s.Snapshot().Live.Parsing != 0 {
		t.Fatal("retry bypassed pressure")
	}
	a.Close()
	empty(t, s)
}

type outcome struct {
	t   *Ticket
	err error
}

func queued(t *testing.T, s *Scheduler, ctx context.Context, user int, n int64, want int) <-chan outcome {
	t.Helper()
	done := make(chan outcome, 1)
	go func() { ticket, err := s.Acquire(ctx, user, n, time.Time{}); done <- outcome{ticket, err} }()
	until := time.Now().Add(time.Second)
	for s.Snapshot().Live.Queued != want {
		if time.Now().After(until) {
			t.Fatalf("queue cardinality %+v", s.Snapshot())
		}
		time.Sleep(time.Millisecond)
	}
	return done
}
func receive(t *testing.T, out <-chan outcome) outcome {
	t.Helper()
	select {
	case r := <-out:
		return r
	case <-time.After(time.Second):
		t.Fatal("missing queue result")
	}
	return outcome{}
}

func TestFairQueue(t *testing.T) {
	s := enforce(t, 16)
	a := take(t, s, 1, 64*MiB)
	queuedByUser := make([]<-chan outcome, 4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for i := range queuedByUser {
		queuedByUser[i] = queued(t, s, ctx, i+1, 64*MiB, i+1)
	}
	if got := s.Snapshot().Live; got.TotalBytes != 64*MiB || got.LargeUsers != 1 || got.Parsing != 1 {
		t.Fatalf("waiters own resources: %+v", got)
	}
	if _, err := s.Acquire(ctx, 2, 64*MiB, time.Time{}); !errors.Is(err, ErrUser) {
		t.Fatal(err)
	}
	if _, err := s.Acquire(ctx, 5, 64*MiB, time.Time{}); !errors.Is(err, ErrCapacity) {
		t.Fatal(err)
	}
	small := take(t, s, 9, 1)
	small.Close()
	a.Close()
	// User 1 just ran. Let user 2 run before user 1's second request.
	for _, i := range []int{1, 0, 2, 3} {
		r := receive(t, queuedByUser[i])
		if r.err != nil {
			t.Fatal(r.err)
		}
		r.t.Close()
	}
	empty(t, s)
}

func TestCancellationAndDeadline(t *testing.T) {
	s := enforce(t, 16)
	a := take(t, s, 1, 64*MiB)
	ctx, cancel := context.WithCancel(context.Background())
	result := queued(t, s, ctx, 2, 24*MiB, 1)
	cancel()
	if r := receive(t, result); r.t != nil || !errors.Is(r.err, context.Canceled) || !errors.Is(r.err, ErrCapacity) {
		t.Fatalf("cancel: %+v", r)
	}
	_, err := s.Acquire(context.Background(), 3, 24*MiB, time.Now().Add(10*time.Millisecond))
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrCapacity) {
		t.Fatal(err)
	}
	a.Close()
	ticket, err := s.Acquire(context.Background(), 4, 24*MiB, time.Now())
	if err != nil {
		t.Fatal("zero wait budget must permit an immediate grant")
	}
	ticket.Close()
	if got := s.Snapshot().Live; got.Waited != 2 || got.TimedOut != 1 || got.Cancelled != 1 || got.WaitNanos <= 0 {
		t.Fatalf("wait accounting %+v", got)
	}
	empty(t, s)
}

func TestSwitchAndContext(t *testing.T) {
	s := enforce(t, 8)
	a := take(t, s, 1, 60*MiB)
	b := queued(t, s, context.Background(), 2, 10*MiB, 1)
	if s.Configure(Config{Mode: Enforce, ThresholdMiB: 16}) != nil {
		t.Fatal("config failed")
	}
	r := receive(t, b)
	if r.err != nil || s.Snapshot().Live.LargeBytes != 60*MiB {
		t.Fatal("waiter not reclassified")
	}
	if FromContext(WithTicket(context.Background(), r.t)) != r.t {
		t.Fatal("ticket context")
	}
	r.t.Close()
	c := queued(t, s, context.Background(), 3, 24*MiB, 1)
	if s.Configure(Config{Mode: Observe}) != nil {
		t.Fatal("observe failed")
	}
	d := receive(t, c)
	if d.err != nil || s.Snapshot().Live.TotalBytes != 84*MiB {
		t.Fatal("observe did not wake")
	}
	if s.Configure(Config{Mode: Off}) != nil {
		t.Fatal("off failed")
	}
	e := take(t, s, 4, 64*MiB)
	if _, err := a.ReserveCopy(5 * MiB); !errors.Is(err, ErrCapacity) {
		t.Fatal("old policy was relaxed")
	}
	e.Close()
	d.t.Close()
	a.Close()
	empty(t, s)
}

func TestConcurrentCleanupAndReconfigure(t *testing.T) {
	s := New()
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range 100 {
				_ = s.Configure(Config{Mode: []Mode{Off, Observe, Enforce}[j%3], ThresholdMiB: 8})
				a, err := s.Acquire(context.Background(), i, 12*MiB, time.Now())
				if err != nil {
					continue
				}
				release, _ := a.ReserveCopy(MiB)
				var final sync.WaitGroup
				for range 2 {
					final.Add(1)
					go func() {
						defer final.Done()
						a.Headers()
						_ = a.Retry()
						_ = a.Resize(10 * MiB)
						a.Close()
						if release != nil {
							release()
						}
						_ = s.Snapshot()
					}()
				}
				final.Wait()
			}
		}()
	}
	wg.Wait()
	empty(t, s)
}
