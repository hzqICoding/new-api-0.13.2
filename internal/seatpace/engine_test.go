package seatpace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

const group = "carpool-a"

func seeded(t *testing.T, config string) *Engine {
	t.Helper()
	e := New(time.Now)
	require.NoError(t, e.Configure([]byte(config)))
	for _, id := range []int{1, 2, 3} {
		now := time.Now()
		s := &seat{start: now.Add(-90 * time.Minute), lastDone: now, updated: now, index: 90, hour: 500, twoHours: 500}
		s.buckets[90].requests = 500
		e.seats[id] = s
	}
	return e
}
func TestPacingThresholds(t *testing.T) {
	p, err := compile([]byte(`{"mode":"observe"}`))
	require.NoError(t, err)
	cases := []struct{ m, h, n, b, want int }{
		{89, 900, 900, 120, 0}, {90, 379, 380, 100, 0}, {90, 380, 380, 0, 1}, {90, 499, 499, 0, 1}, {90, 500, 500, 0, 2},
		{149, 0, 280, 85, 0}, {150, 0, 279, 84, 0}, {150, 0, 280, 0, 1}, {150, 0, 0, 85, 1},
		{239, 0, 320, 100, 1}, {240, 0, 319, 94, 1}, {240, 0, 320, 0, 2}, {240, 0, 0, 95, 2}}
	for _, tc := range cases {
		require.Equal(t, tc.want, p.classify(Decision{Streak: tc.m, Hour: tc.h, TwoHours: tc.n, BusyMinutes: tc.b}), "%+v", tc)
	}
}

func TestPacingIdleClearAndLiveStreams(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := seeded(t, `{"mode":"observe"}`)
		ctx := t.Context()
		e.seats[1].release = time.Now().Add(time.Hour)
		e.seats[1].busy = 98 * time.Minute
		time.Sleep(300 * time.Second)
		d, err := e.Wait(ctx, 1, group)
		require.NoError(t, err)
		require.Equal(t, 2, d.Tier)
		time.Sleep(time.Nanosecond)
		d, err = e.Wait(ctx, 1, group)
		require.NoError(t, err)
		require.Equal(t, Decision{}, d)
		require.True(t, e.seats[1].release.IsZero())
		require.True(t, e.seats[1].simulated.IsZero())
		first, second := e.Begin(1, group), e.Begin(1, group)
		time.Sleep(time.Hour)
		second()
		d, _ = e.Wait(ctx, 1, group)
		require.Equal(t, 120, d.BusyMinutes)
		require.Zero(t, d.Hour)
		require.Equal(t, 2, d.TwoHours)
		time.Sleep(90 * time.Minute)
		d, _ = e.Wait(ctx, 1, group)
		require.Equal(t, 1, d.Tier)
		require.Zero(t, d.TwoHours)
		time.Sleep(3 * time.Hour)
		e.Sweep()
		d, _ = e.Wait(ctx, 1, group)
		require.Equal(t, 2, d.Tier)
		require.Equal(t, 119, d.BusyMinutes)
		first()
		require.Zero(t, e.Snapshot().InFlight)
		time.Sleep(301 * time.Second)
		e.Sweep()
		require.Empty(t, e.seats)
	})
}

func TestPacingThreeWayStaggerAndCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := seeded(t, `{"mode":"enforce","tier2":{"delay_ms_range":[3000,3000]}}`)
		ch := make(chan Decision, 3)
		for range 3 {
			go func() { d, _ := e.Wait(t.Context(), 1, group); ch <- d }()
		}
		synctest.Wait()
		require.Equal(t, 3, e.Snapshot().Waiting)
		require.Zero(t, e.Snapshot().InFlight)
		v := []Decision{<-ch, <-ch, <-ch}
		sort.Slice(v, func(i, j int) bool { return v[i].ActualMS < v[j].ActualMS })
		require.EqualValues(t, 3000, v[0].ActualMS)
		require.GreaterOrEqual(t, v[1].ActualMS-v[0].ActualMS, int64(2000))
		require.LessOrEqual(t, v[1].ActualMS, int64(5300))
		require.True(t, v[2].Capped)
		require.EqualValues(t, 6000, v[2].ActualMS)
		require.Zero(t, e.Snapshot().Waiting)
		for _, d := range v {
			require.Equal(t, 2, d.Tier)
			require.Equal(t, d.WouldMS, d.ActualMS)
		}
	})
}

func TestPacingWaiterLimitCancellationAndOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := seeded(t, `{"mode":"enforce"}`)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := make(chan error, 11)
		for range 10 {
			go func() { _, err := e.Wait(ctx, 1, group); result <- err }()
		}
		synctest.Wait()
		require.Equal(t, 10, e.Snapshot().Waiting)
		_, err := e.Wait(ctx, 1, group)
		require.ErrorIs(t, err, ErrFull)
		start := time.Now()
		go func() { _, err := e.Wait(t.Context(), 2, group); result <- err }()
		synctest.Wait()
		require.Equal(t, 11, e.Snapshot().Waiting)
		cancel()
		for range 10 {
			require.ErrorIs(t, <-result, context.Canceled)
		}
		require.Equal(t, 1, e.Snapshot().Waiting)
		require.NoError(t, e.Configure([]byte(`{"mode":"off"}`)))
		require.NoError(t, <-result)
		require.Equal(t, start, time.Now())
		st := e.Snapshot()
		require.Zero(t, st.Waiting)
		require.EqualValues(t, 10, st.Cancelled)
		require.EqualValues(t, 1, st.Rejected)
	})
}

func TestPacingObserveCanaryAndExemption(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := seeded(t, `{"mode":"observe","enforce_user_ids":[1,2],"exempt_user_ids":[2]}`)
		ctx := t.Context()
		for _, g := range []string{"default", "fake-carpool-a", "carpool"} {
			require.False(t, e.Targets(1, g))
		}
		d, err := e.Wait(ctx, 3, "cptm-g")
		require.NoError(t, err)
		require.Zero(t, d.ActualMS)
		require.GreaterOrEqual(t, d.WouldMS, int64(3000))
		d, _ = e.Wait(ctx, 2, group)
		require.Equal(t, Decision{}, d)
		d, _ = e.Wait(ctx, 1, group)
		require.True(t, d.Enforced)
		require.InDelta(t, 4000, d.ActualMS, 1000)
		require.NoError(t, e.Configure([]byte(`{"mode":"enforce","groups":["carpool-x"],"max_sleep_ms":650}`)))
		require.False(t, e.Targets(1, group))
		d, _ = e.Wait(ctx, 1, "carpool-x")
		require.EqualValues(t, 650, d.ActualMS)
	})
}

func TestPacingConfigFailOpen(t *testing.T) {
	e := New(time.Now)
	for _, s := range []string{"", `{}`, `{"mode":"enforce"}{}`, `{"mode":"typo"}`, `{"mode":"observe","groups":["*"]}`,
		`{"mode":"enforce","max_sleep_ms":15001}`, `{"mode":"enforce","max_waiters_per_user":0}`, `{"mode":"enforce","tier1":{"delay_ms_range":[1]}}`,
		`{"mode":"observe","tier2":{"delay_ms_range":[4000,3000]}}`, `{"mode":"enforce","exemt_user_ids":[3]}`} {
		require.NoError(t, e.Configure([]byte(`{"mode":"enforce"}`)))
		require.Error(t, e.Configure([]byte(s)))
		require.False(t, e.Enabled())
	}
}

func TestPacingHotFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "control.json")
	e := New(time.Now)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); e.Run(ctx, path, nil) }()
	require.NoError(t, os.WriteFile(path, []byte(`{"mode":"observe"}`), 0600))
	require.Eventually(t, func() bool { return e.Snapshot().Mode == "observe" }, 3*time.Second, 20*time.Millisecond)
	require.NoError(t, os.WriteFile(path, []byte(`{"mode":"enforce"}`), 0600))
	require.Eventually(t, func() bool { return e.Snapshot().Mode == "enforce" }, 3*time.Second, 20*time.Millisecond)
	require.NoError(t, os.Remove(path))
	require.Eventually(t, func() bool { return !e.Enabled() }, 3*time.Second, 20*time.Millisecond)
	cancel()
	<-done
}

func TestPacingConcurrentReload(t *testing.T) {
	e := seeded(t, `{"mode":"observe"}`)
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			for i := range 180 {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				if _, err := e.Wait(ctx, 1, group); !errors.Is(err, context.Canceled) {
					t.Error("cancel")
				}
				_, _ = e.Wait(t.Context(), 2, group)
				e.Begin(i%4+1, group)()
				_ = e.Snapshot()
			}
		})
	}
	for range 100 {
		require.NoError(t, e.Configure([]byte(`{"mode":"observe","enforce_user_ids":[1]}`)))
		e.Sweep()
		require.NoError(t, e.Configure([]byte(`{"mode":"off"}`)))
	}
	wg.Wait()
	require.Zero(t, e.Snapshot().Waiting)
	require.Zero(t, e.Snapshot().InFlight)
}

func TestPacingTier1ThreeWayGap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := seeded(t, `{"mode":"enforce"}`)
		e.seats[1].hour = 380
		completed := make(chan Decision, 3)
		for range 3 {
			go func() { d, _ := e.Wait(t.Context(), 1, group); completed <- d }()
		}
		synctest.Wait()
		require.Equal(t, 3, e.Snapshot().Waiting)
		var last int64
		for range 3 {
			d := <-completed
			require.Equal(t, 1, d.Tier)
			require.GreaterOrEqual(t, d.ActualMS-last, int64(1000))
			require.LessOrEqual(t, d.ActualMS, int64(6000))
			require.False(t, d.Capped)
			last = d.ActualMS
		}
	})
}

func TestPacingIdleBoundaryWithOutstandingWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := seeded(t, `{"mode":"enforce"}`)
		e.seats[1].lastDone = time.Now().Add(-299 * time.Second)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() { defer close(done); _, _ = e.Wait(ctx, 1, group) }()
		synctest.Wait()
		time.Sleep(2 * time.Second)
		e.Sweep()
		require.Equal(t, 1, e.Snapshot().Waiting)
		require.Equal(t, 500, e.seats[1].hour)
		cancel()
		<-done
		d, err := e.Wait(t.Context(), 1, group)
		require.NoError(t, err)
		require.Zero(t, d.Tier)
		require.Zero(t, d.Hour)
	})
}
