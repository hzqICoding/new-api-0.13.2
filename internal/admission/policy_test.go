package admission

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Exercise the actual read-only parsing path with private, synthetic policy files.
func TestPolicyFile(t *testing.T) {
	dir := t.TempDir()
	s := New()
	for _, tc := range []struct {
		name, text string
		mode       Mode
		threshold  int
		errors     uint64
	}{
		{"first", "enforce 8 3\n", Enforce, 8, 0},
		{"broken", "enforce 16 99\n", Enforce, 8, 1},
		{"second", "observe\n", Observe, 16, 1},
		{"disabled", "off\n", Off, 16, 1},
	} {
		path := filepath.Join(dir, tc.name)
		if err := os.WriteFile(path, []byte(tc.text), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, 0400); err != nil {
			t.Fatal(err)
		}
		s.poll(path)
		if err := os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}
		snap := s.Snapshot()
		if snap.Mode != tc.mode || snap.ThresholdMiB != tc.threshold || snap.ConfigErrors != tc.errors {
			t.Fatalf("invalid update: %+v", snap)
		}
	}
}

func TestQueueTightensWithoutExtending(t *testing.T) {
	s := enforce(t, 16)
	if err := s.Configure(Config{Mode: Enforce, ThresholdMiB: 16, Wait: 5 * time.Second}); err != nil {
		t.Fatal(err)
	}
	a := take(t, s, 1, 40*MiB)
	r := queued(t, s, context.Background(), 2, 40*MiB, 1)
	// A later, smaller request by the same user must not jump its own queue.
	if _, err := s.Acquire(context.Background(), 2, 20*MiB, time.Time{}); !errors.Is(err, ErrUser) {
		t.Fatal("duplicate user bypass")
	}
	for _, wait := range []time.Duration{3 * time.Second, 5 * time.Second} {
		if err := s.Configure(Config{Mode: Enforce, ThresholdMiB: 16, Wait: wait}); err != nil {
			t.Fatal(err)
		}
		s.mu.Lock()
		w := s.waiting[0]
		budget := w.deadline.Sub(w.start)
		s.mu.Unlock()
		if budget != 3*time.Second {
			t.Fatalf("incorrect updated wait %v", budget)
		}
	}
	a.Close()
	granted := receive(t, r)
	if granted.err != nil {
		t.Fatal(granted.err)
	}
	granted.t.Close()
	empty(t, s)
}

func TestCopyPromotionAndLateRelease(t *testing.T) {
	s := enforce(t, 16)
	a := take(t, s, 1, 10*MiB)
	release, err := a.ReserveCopy(35 * MiB)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Snapshot().Live; got.LargeBytes != 45*MiB || got.XLParsing != 1 || got.Parsing != 1 {
		t.Fatalf("outbound promotion %+v", got)
	}
	a.Close()
	if got := s.Snapshot().Live; got.TotalBytes != 35*MiB || got.LargeUsers != 0 || got.Parsing != 0 {
		t.Fatalf("asynchronous copy %+v", got)
	}
	if !errors.Is(a.Retry(), ErrCapacity) || !errors.Is(a.Resize(1), ErrCapacity) {
		t.Fatal("closed ticket reused")
	}
	if _, err := a.ReserveCopy(1); !errors.Is(err, ErrCapacity) {
		t.Fatal("closed allocation")
	}
	release()
	release()
	empty(t, s)
}

func TestShadowResizeDoesNotRejectActualTraffic(t *testing.T) {
	s := New()
	a := take(t, s, 1, 54*MiB)
	b := take(t, s, 2, -1)
	if b.Resize(12*MiB) != nil {
		t.Fatal("observe blocked promotion")
	}
	snap := s.Snapshot()
	if snap.Live.TotalBytes != 66*MiB || snap.Live.Queued != 0 || snap.Shadow8.Rejected != 1 || snap.Shadow8.Queued != 0 ||
		snap.Shadow16.TotalBytes != 66*MiB || snap.Shadow16.LargeBytes != 54*MiB {
		t.Fatalf("shadow upgrade %+v", snap)
	}
	b.Close()
	c := take(t, s, 3, 24*MiB)
	if s.Snapshot().Shadow8.Queued != 1 {
		t.Fatal("expected simulated wait")
	}
	c.Headers()
	if s.Snapshot().Shadow8.Cancelled != 1 {
		t.Fatal("simulated wait counted as a grant")
	}
	a.Close()
	c.Close()
	empty(t, s)
}

func TestOffAndEnforceWithoutIdentity(t *testing.T) {
	s := enforce(t, 16)
	if _, err := s.Acquire(context.Background(), 0, 40*MiB, time.Time{}); !errors.Is(err, ErrUser) {
		t.Fatal("anonymous admission")
	}
	if err := s.Configure(Config{Mode: Off}); err != nil {
		t.Fatal(err)
	}
	a := take(t, s, 1, 64*MiB)
	release, err := a.ReserveCopy(64 * MiB)
	if err != nil || a.Resize(65*MiB) != nil || a.Retry() != nil {
		t.Fatal("off-mode work changed")
	}
	a.Headers()
	a.Close()
	release()
	empty(t, s)
}
