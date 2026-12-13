package model

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSeatWalletPendingAndFlushed(t *testing.T) {
	seatTransferTestDB(t)
	addNewRecord(BatchUpdateTypeUserQuota, 91, -1200)
	quota, err := GetSeatWalletQuota(91)
	require.NoError(t, err)
	require.Equal(t, -200, quota)
	batchUpdate()
	quota, err = GetSeatWalletQuota(91)
	require.NoError(t, err)
	require.Equal(t, -200, quota)
	addNewRecord(BatchUpdateTypeUserQuota, 91, 500)
	quota, err = GetSeatWalletQuota(91)
	require.NoError(t, err)
	require.Equal(t, -200, quota, "a queued refund alone must not reopen the wallet")
	batchUpdate()
}

func TestSeatWalletExclusiveAcrossKeysAndTransfer(t *testing.T) {
	const id = 7017
	require.False(t, TryExclusiveSeatRelay(id))
	done1, done2 := BeginSeatRelay(id), BeginSeatRelay(id)
	require.False(t, TryExclusiveSeatRelay(id))
	done2()
	require.True(t, TryExclusiveSeatRelay(id))
	_, err := beginSeatTransfer(id)
	require.ErrorIs(t, err, ErrAdminResourceConflict)
	var wg sync.WaitGroup
	for range 24 {
		wg.Go(func() {
			release, busy := BeginSeatRelayWithStatus(id)
			if release != nil || !busy {
				t.Error("exclusive admission lost")
			}
		})
	}
	wg.Wait()
	other := BeginSeatRelay(id + 1)
	require.NotNil(t, other)
	other()
	done1()
	finish, err := beginSeatTransfer(id)
	require.NoError(t, err)
	release, busy := BeginSeatRelayWithStatus(id)
	require.Nil(t, release)
	require.False(t, busy)
	finish()
}
