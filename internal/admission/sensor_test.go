package admission

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

func TestPressureThresholdsAndHysteresis(t *testing.T) {
	p := sensor{Pressure: Pressure{Slots: 2}}
	now := time.Now()
	next := func(avail int64, some, full float64, want int) {
		t.Helper()
		now = now.Add(time.Second)
		p.sample(now, avail*MiB, some, full)
		if p.Slots != want {
			t.Fatalf("sample %+v want %d", p, want)
		}
	}
	next(1536, 0, 0, 2)
	next(1388, 0.36, 0.01, 1)
	next(1297, 0, 0, 1)
	next(1024, 0, 0, 1)
	next(1023, 0, 0, 0)
	for range 60 {
		next(1280, 0, 0, 0)
	}
	for range 30 {
		next(1281, 0, 0, 0)
	}
	next(1281, 0, 0, 1)
	for range 32 {
		next(1792, 0, 0, 1)
	}
	for range 30 {
		next(1793, 0, 0, 1)
	}
	next(1793, 0, 0, 2)
	next(2000, 5, 0, 2)
	next(2000, 5, 0, 2)
	next(2000, 5, 0, 1)
	next(2000, 0, 1, 1)
	next(2000, 0, 1, 1)
	next(2000, 0, 1, 0)
	for range 20 {
		next(2000, 0, 0, 0)
	}
	next(2000, 6, 0, 0)
	for range 30 {
		next(2000, 0, 0, 0)
	}
	next(2000, 0, 0, 1)
	for range 30 {
		next(2000, 0, 0, 1)
	}
	next(2000, 0, 0, 2)
	p.expire(now.Add(10 * time.Second))
	if p.Stale {
		t.Fatal("early stale")
	}
	p.expire(now.Add(11 * time.Second))
	if !p.Stale || p.Slots != 1 {
		t.Fatal("stale sample not conservative")
	}
}

func TestPausePreReadAndPromotion(t *testing.T) {
	s := enforce(t, 16)
	s.mu.Lock()
	s.pressure.sample(time.Now(), 900*MiB, 0, 0)
	s.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := queued(t, s, ctx, 1, 5383*MiB/100, 1)
	b := take(t, s, 2, -1)
	if b.Resize(16*MiB) != nil || !errors.Is(b.Resize(16*MiB+1), ErrCapacity) {
		t.Fatal("paused promotion")
	}
	if got := s.Snapshot().Live; got.TotalBytes != 16*MiB || got.Queued != 1 || got.Parsing != 0 {
		t.Fatalf("paused: %+v", got)
	}
	s.mu.Lock()
	now := time.Now()
	for i := range 31 {
		s.pressure.sample(now.Add(time.Duration(i)*time.Second), 1388*MiB, 0, 0)
	}
	s.dispatch(now.Add(30 * time.Second))
	s.mu.Unlock()
	// Time moved past the shared deadline; a stale waiter must not be granted.
	if got := receive(t, r); !errors.Is(got.err, context.DeadlineExceeded) {
		t.Fatalf("late grant: %+v", got)
	}
	b.Close()
	a := take(t, s, 1, 40*MiB)
	if _, err := s.Acquire(context.Background(), 2, 24*MiB, time.Now()); !errors.Is(err, ErrCapacity) {
		t.Fatal("one-slot pressure not applied")
	}
	a.Close()
	empty(t, s)
}

func TestReadPressure(t *testing.T) {
	files := map[string]string{
		"/proc/meminfo":                  "MemTotal: 8388608 kB\nMemAvailable: 3145728 kB\nSwapFree: 0 kB",
		"/proc/pressure/memory":          "some avg10=2.00 avg60=0\nfull avg10=0.05 avg60=0",
		"/sys/fs/cgroup/memory.max":      "2147483648",
		"/sys/fs/cgroup/memory.current":  "1073741824",
		"/sys/fs/cgroup/memory.pressure": "some avg10=5.06\nfull avg10=0.01",
	}
	read := func(k string) ([]byte, error) {
		if v, ok := files[k]; ok {
			return []byte(v), nil
		}
		return nil, os.ErrNotExist
	}
	n, some, full, err := loadPressure(read)
	if err != nil || n != 1024*MiB || some != 5.06 || full != 0.05 {
		t.Fatalf("effective pressure %d %f %f %v", n, some, full, err)
	}
	files["/sys/fs/cgroup/memory.max"] = "max"
	if n, _, _, err = loadPressure(read); err != nil || n != 3072*MiB {
		t.Fatal("unlimited cgroup")
	}
	delete(files, "/sys/fs/cgroup/memory.max")
	delete(files, "/sys/fs/cgroup/memory.pressure")
	files["/sys/fs/cgroup/memory/memory.limit_in_bytes"] = "2147483648"
	files["/sys/fs/cgroup/memory/memory.usage_in_bytes"] = "1610612736"
	if n, _, _, err = loadPressure(read); err != nil || n != 512*MiB {
		t.Fatal("v1 cgroup")
	}
	files["/proc/pressure/memory"] = "some avg10=NaN\nfull avg10=0"
	if n, some, full, err = loadPressure(read); err == nil {
		t.Fatal("invalid PSI admitted")
	}
	p := sensor{Pressure: Pressure{Slots: 2}}
	p.update(time.Now(), n, some, full, err)
	if !p.Stale || p.Slots != 0 || p.AvailableBytes != 512*MiB {
		t.Fatalf("low memory ignored with unavailable PSI: %+v", p)
	}
	if _, err = memoryAvailable("SwapFree: 100 kB"); err == nil {
		t.Fatal("missing available memory")
	}
}

func TestPolicySyntaxAndLifecycle(t *testing.T) {
	for _, bad := range []string{"", "unknown", "enforce", "enforce 9 4", "enforce 8 2", "enforce 8 6", "off 8 3"} {
		if _, err := parseConfig(bad); err == nil {
			t.Error("invalid policy accepted")
		}
	}
	for _, valid := range []string{"off", "observe\n", "enforce 8 3", "enforce 16 5"} {
		if _, err := parseConfig(valid); err != nil {
			t.Error(err)
		}
	}
	s := New()
	if s.Configure(Config{Mode: Enforce}) == nil || s.Configure(Config{Mode: "bad"}) == nil {
		t.Fatal("implicit enforcement")
	}
	t.Setenv("NEWAPI_ADMISSION_CONFIG_FILE", "not-absolute")
	ctx, cancel := context.WithCancel(context.Background())
	s.Start(ctx)
	s.Start(ctx)
	cancel()
	until := time.Now().Add(time.Second)
	for {
		s.mu.Lock()
		running := s.running
		s.mu.Unlock()
		if !running {
			break
		}
		if time.Now().After(until) {
			t.Fatal("sensor did not stop")
		}
		time.Sleep(time.Millisecond)
	}
	if got := s.Snapshot(); got.Mode != Observe || got.ConfigErrors != 1 {
		t.Fatalf("bad policy or duplicate sampler %+v", got)
	}
}
