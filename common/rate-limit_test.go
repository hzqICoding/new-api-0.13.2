package common

import (
	"math"
	"math/rand"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestInMemoryRateLimiterInit(t *testing.T) {
	for _, v := range []string{"", "bad", "0", "-1", "1048577", "17"} {
		t.Setenv("NEWAPI_RATE_LIMIT_MAX_KEYS", v)
		var l InMemoryRateLimiter
		if l.Len() != 0 || !l.Request("", 1, 30) || l.Request("", 1, 30) {
			t.Fatal("zero-value or empty-key budget")
		}
		l.Init(time.Minute)
		first := l.timer
		l.Init(0)
		if first == nil || l.timer != first || l.expirationDuration != time.Minute {
			t.Fatal("duplicate initialization")
		}
		want := DefaultRateLimitMaxKeys
		if v == "17" {
			want = 17
		}
		if l.Stats().MaxKeys != want {
			t.Fatal("unexpected capacity")
		}
		l.Close()
		l.Close()
		l.Init(time.Second)
		if l.Len() != 0 || l.timer != nil || l.Request("closed", 1, 60) {
			t.Fatal("closed limiter reopened")
		}
	}
	var l InMemoryRateLimiter
	l.Init(0)
	defer l.Close()
	if l.Request("key", 0, 1) || l.Request("key", -1, 1) || l.Request("key", 1, 0) || l.Request("key", 1, -1) || l.Request("key", 1, math.MaxInt64) || l.Len() != 0 {
		t.Error("invalid budget admitted")
	}
	if !l.Request("key", math.MaxInt, 60) || l.timer != nil || cap(l.store["key"].older) != 0 {
		t.Error("unexpected eager allocation or timer")
	}
}

func TestInMemoryRateLimiterTimer(t *testing.T) {
	t.Setenv("NEWAPI_RATE_LIMIT_MAX_KEYS", "8")
	var l InMemoryRateLimiter
	l.Init(time.Minute)
	defer l.Close()
	if l.timer != nil {
		t.Fatal("timer without keys")
	}
	l.Request("live", 20, 60)
	if l.timer == nil || !l.timer.Stop() {
		t.Fatal("no active timer")
	}
	// Drive the stopped timer's callback directly to avoid wall-clock sleeps.
	l.cleanup()
	if l.timer == nil || !l.timer.Stop() || l.Len() != 1 {
		t.Fatal("cleanup did not rearm with a live key")
	}
	l.store["live"].latest.second -= 120
	l.store["live"].until -= 120
	l.cleanup()
	if l.timer != nil || l.Len() != 0 {
		t.Fatal("empty cleanup rearmed")
	}
	l.Request("new", 1, 60)
	if l.timer == nil {
		t.Fatal("new admission did not reschedule")
	}
	l.Close()
	l.cleanup()
	if l.timer != nil {
		t.Fatal("late callback rearmed after close")
	}
}

func TestInMemoryRateLimiterRolling(t *testing.T) {
	t.Setenv("NEWAPI_RATE_LIMIT_MAX_KEYS", "8")
	var l InMemoryRateLimiter
	l.Init(0)
	defer l.Close()
	// Compare against the original exact per-accepted-request timestamps,
	// including same-second bursts and the inclusive reopening boundary.
	rng := rand.New(rand.NewSource(106))
	for _, route := range []struct {
		k      string
		limit  int
		window int64
	}{
		{"GA", 1800, 180}, {"CT", 20, 1200}, {"EV", 2, 30}, {"one", 1, 1},
	} {
		var timestamps []int64
		var now int64 = 100
		for i := range 40000 {
			if rng.Intn(40) == 0 {
				now += int64(rng.Intn(4))
			}
			want := len(timestamps) < route.limit || now-timestamps[0] >= route.window
			if want {
				if len(timestamps) == route.limit {
					timestamps = timestamps[1:]
				}
				timestamps = append(timestamps, now)
			}
			if l.request(route.k, route.limit, route.window, now) != want {
				t.Fatalf("%s divergence at %d", route.k, i)
			}
		}
	}
	if len(l.store["GA"].older) >= 180 {
		t.Error("timestamp buckets exceed window")
	}
	for range 3 {
		if !l.request("dynamic", 3, 60, 100) {
			t.Fatal("initial grant")
		}
	}
	if l.request("dynamic", 1, 60, 159) || !l.request("dynamic", 1, 60, 160) || l.request("dynamic", 1, 60, 160) {
		t.Error("threshold change reset history")
	}
}

func TestInMemoryRateLimiterCapacity(t *testing.T) {
	t.Setenv("NEWAPI_RATE_LIMIT_MAX_KEYS", "4")
	var l InMemoryRateLimiter
	l.Init(0)
	defer l.Close()
	for range 20 {
		if !l.request("CT", 20, 1200, 10) {
			t.Fatal("unexpected denial")
		}
	}
	if !l.request("EV", 2, 30, 10) {
		t.Fatal("low-limit denial")
	}
	for i := range 10000 {
		k := strconv.Itoa(i)
		if !l.request("GA"+k, 1800, 180, 11) || !l.request("CT"+k, 20, 1200, 11) {
			t.Fatal("cold admission")
		}
		if l.store["GA"+k] == nil || l.store["CT"+k] == nil {
			t.Fatal("paired route evicted its own global key")
		}
		if l.request("CT", 20, 1200, 11) {
			t.Fatal("hot budget lost during churn")
		}
	}
	if l.Len() != 4 || l.Stats().PeakKeys != 4 || l.Stats().Evictions != 19998 {
		t.Fatalf("capacity accounting %+v", l.Stats())
	}
	if !l.request("EV", 2, 30, 11) || l.request("EV", 2, 30, 11) {
		t.Fatal("low-limit history lost")
	}
	for _, key := range []string{"a", "b"} {
		if !l.request(key, 1, 60, 11) {
			t.Fatal("admission should replace a cold key")
		}
	}
	if l.request("new", 20, 1200, 40) || l.Stats().CapacityRejected != 1 {
		t.Fatal("all budgets protected")
	}
	if !l.request("new", 20, 1200, 41) || l.store["EV"] != nil || l.store["CT"] == nil {
		t.Fatal("earliest finished window not reclaimed")
	}
	if !l.request("CT", 20, 1200, 1210) || l.store["CT"].protected {
		t.Fatal("completed hot window did not cool down")
	}
}

func TestInMemoryRateLimiterSweep(t *testing.T) {
	t.Setenv("NEWAPI_RATE_LIMIT_MAX_KEYS", "200")
	var l InMemoryRateLimiter
	l.Init(1200 * time.Second)
	defer l.Close()
	l.mutex.Lock()
	defer l.mutex.Unlock()
	for i := range 100 {
		l.request(strconv.Itoa(i), 1800, 180, 10)
	}
	l.request("active", 20, 1200, 10)
	l.request("active", 20, 1200, 1100)
	l.request("long", 1, 2400, 10)
	l.sweep(1210)
	if len(l.store) != 102 || l.stats.Rebuilds != 0 {
		t.Fatal("early idle expiry")
	}
	l.sweep(1211)
	if len(l.store) != 2 || l.stats.Rebuilds != 1 || l.stats.Expired != 100 || l.store["active"].total != 2 || l.store["long"] == nil {
		t.Fatal("rebuild lost live budget")
	}
	if l.request("long", 1, 2400, 1212) || !l.request("active", 20, 1200, 1212) {
		t.Fatal("live budget changed")
	}
	l.sweep(2413)
	if len(l.store) != 0 || cap(l.hot) != 0 || cap(l.cold) != 0 || l.stats.Rebuilds != 2 {
		t.Fatal("empty table still retains heap arrays")
	}
}

func TestInMemoryRateLimiterConcurrency(t *testing.T) {
	t.Setenv("NEWAPI_RATE_LIMIT_MAX_KEYS", "64")
	var l InMemoryRateLimiter
	defer l.Close()
	if !l.Request("hot", 20, 1200) || !l.Request("hot", 20, 1200) {
		t.Fatal("initial budget")
	}
	var wg sync.WaitGroup
	var granted atomic.Int32
	for worker := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 1000 {
				l.Init(1200 * time.Second)
				if l.Request("hot", 20, 1200) {
					granted.Add(1)
				}
				l.Request(strconv.Itoa(worker*1000+i), 1800, 180)
				if l.Len() > 64 || l.Stats().PeakKeys > 64 {
					t.Error("capacity exceeded")
					return
				}
				if i%100 == 0 {
					l.mutex.Lock()
					l.sweep(time.Now().Unix())
					l.mutex.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	if granted.Load() != 18 || l.Len() != 64 || l.Stats().Rebuilds == 0 {
		t.Fatalf("concurrent state %+v, grants %d", l.Stats(), granted.Load())
	}
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			l.Init(time.Minute)
			l.Request("closing", 1, 1)
			l.Close()
		}()
	}
	wg.Wait()
	if l.Len() != 0 || l.timer != nil {
		t.Fatal("cleanup survived close")
	}
}
