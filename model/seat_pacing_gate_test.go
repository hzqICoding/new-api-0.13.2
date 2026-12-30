package model

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/internal/seatpace"
	"github.com/stretchr/testify/require"
)

// Exercise the real prepare/held/release transitions against an isolated
// durable wallet, including a reset initiated *after* the pacing reservation.
func TestPacingResetWhileAsleep(t *testing.T) {
	in, wallet := resetFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var seeded atomic.Bool
	e := seatpace.New(func() time.Time {
		if !seeded.Load() {
			return time.Now().Add(-91 * time.Minute)
		}
		return time.Now()
	})
	require.NoError(t, e.Configure([]byte(`{"mode":"enforce","tier2":{"extreme_window_1h_requests":1,"delay_ms_range":[500,500]}}`)))
	finish := e.Begin(701, walletTestGroup)
	seeded.Store(true)
	finish()
	e.Begin(701, walletTestGroup)()
	done := make(chan error, 1)
	go func() {
		if _, err := e.Wait(ctx, 701, walletTestGroup); err != nil {
			done <- err
			return
		}
		done <- WaitSeatReset(ctx, 701, time.Now().Add(5*time.Second))
	}()
	require.Eventually(t, func() bool { return e.Snapshot().Waiting == 1 }, time.Second, time.Millisecond)
	require.False(t, seatActive(701))
	in = issue139(t, in)
	require.Eventually(t, func() bool {
		seatRelayAdmissions.Lock()
		defer seatRelayAdmissions.Unlock()
		return len(resetQueues[701]) == 1
	}, 2*time.Second, time.Millisecond)
	require.Zero(t, e.Snapshot().Waiting)
	require.Zero(t, e.Snapshot().InFlight)
	release, _, blocked := BeginSeatRelayChecked(701)
	require.Nil(t, release)
	require.True(t, blocked)
	var count int64
	require.NoError(t, DB.Model(&SeatWalletOperation{}).Count(&count).Error)
	require.Zero(t, count)
	releaseBarrier(701, in.OperationID, in.LeaseID)
	require.NoError(t, <-done)
	release, _, blocked = BeginSeatRelayChecked(701)
	require.False(t, blocked)
	require.NotNil(t, release)
	defer release()
	// Model pricing remains authoritative. A wallet depleted during a wait
	// cannot create a paid reservation from its former funded snapshot.
	require.NoError(t, DB.Model(&User{}).Where("id=?", in.TargetID).Update("quota", 0).Error)
	require.ErrorIs(t, BeginSeatWallet(ctx, wallet), ErrWalletFunds)
	require.NoError(t, DB.Model(&SeatWalletOperation{}).Count(&count).Error)
	require.Zero(t, count)
}
