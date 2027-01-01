package model

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
)

func Test144BRebaseZeroUnknownAndHold(t *testing.T) {
	in, op := resetFixture(t)
	in = setup146(t, in)
	ctx := t.Context()
	sync := func(high, expected, limit int64) bool {
		ok, e := RebaseSeatQuota(ctx, 701, 123, common.RoleAdminUser, walletTestGroup, high, expected, limit)
		require.NoError(t, e)
		return ok
	}
	op.ReservedQuota = 0
	op146(t, op, 1, time.Now().Unix(), WalletUnknown)
	require.True(t, sync(0, 1000000, 1100000))
	op.ReservedQuota = 100000
	later := op146(t, op, 2, time.Now().Unix(), WalletReserved)
	require.False(t, sync(0, 1100000, 1500000))
	require.True(t, sync(0, 1000000, 1500000))
	balance146(t, 1400000)
	require.NoError(t, RefundSeatWallet(ctx, later.ID))
	balance146(t, 1500000)
	settled := op146(t, op, 3, time.Now().Unix(), WalletAccepted)
	require.NoError(t, FinalizeSeatWallet(ctx, settled.ID, 25000, &Log{Quota: 25000, ChannelId: 704}))
	require.False(t, sync(0, 1475000, 2500000))
	balance146(t, 1475000)
	held := op146(t, op, 4, time.Now().Unix(), WalletReserved)
	_, e := OverrideUserQuota(701, 0)
	require.NoError(t, e)
	require.True(t, sync(1, 0, 3000000))
	require.NoError(t, RefundSeatWallet(ctx, held.ID))
	balance146(t, 3000000)
	_, e = RebaseSeatQuota(ctx, 701, 123, common.RoleAdminUser, "cptm-wrong", 1, 3000000, 4000000)
	require.Error(t, e)
}
func Test144BRebaseNoMint(t *testing.T) {
	in, op := resetFixture(t)
	setup146(t, in)
	ctx := t.Context()
	held := op146(t, op, 1, time.Now().Unix(), WalletReserved)
	ok, err := RebaseSeatQuota(ctx, 701, 123, common.RoleAdminUser, walletTestGroup, 0, 900000, 900)
	require.NoError(t, err)
	require.True(t, ok)
	balance146(t, -99100)
	require.NoError(t, RefundSeatWallet(ctx, held.ID))
	balance146(t, 900)
}
func mysqlSeatRebase(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	in := setup146(t, SeatResetRequest{OperationID: strings.Repeat("3", 32), ExpectedGroup: walletTestGroup, ActorID: 123, ActorRole: common.RoleAdminUser, TargetID: 701, BusinessKey: strings.Repeat("4", 64), Binding: strings.Repeat("5", 64), ExpiresAt: time.Now().Unix() + 900})
	op := SeatWalletOperation{Fingerprint: strings.Repeat("b", 64), UserID: 701, TokenID: 702, SeatGroup: walletTestGroup, ModelName: "synthetic", ReservedQuota: 100000}
	concurrentCycle146(t, in, op)
	op.ReservedQuota = 0
	op146(t, op, 3, time.Now().Unix(), WalletUnknown)
	start := make(chan struct{})
	errors := make(chan error, 200)
	for i := range 100 {
		op.ReservedQuota = 100
		active := op146(t, op, i+10, time.Now().Unix(), WalletAccepted)
		go func() { <-start; errors <- FinalizeSeatWallet(ctx, active.ID, 110, &Log{Quota: 110, ChannelId: 704}) }()
		go func() {
			<-start
			errors <- CreditSeat(ctx, 701, 123, common.RoleAdminUser, fmt.Sprintf("%032x", i%25+1), walletTestGroup, 1000)
		}()
	}
	close(start)
	var first error
	for range 200 {
		if e := <-errors; e != nil && first == nil {
			first = e
		}
	}
	require.NoError(t, first)
	balance146(t, 259889000)
	t.Log("100 concurrent credits, 25 unique receipts, 100 concurrent settlements, net +14000")
	mark, e := UserUsageWatermark(701)
	require.NoError(t, e)
	ok, e := RebaseSeatQuota(ctx, 701, 123, common.RoleAdminUser, walletTestGroup, mark, 259889000, 260000000)
	require.NoError(t, e)
	require.True(t, ok)
	balance146(t, 260000000)
	op.ReservedQuota = 100
	held := op146(t, op, 2001, time.Now().Unix(), WalletReserved)
	in.OperationID = strings.Repeat("6", 32)
	in.BusinessKey = strings.Repeat("7", 64)
	in.CycleStart = 0
	in.WindowSeconds = 0
	in.CeilingQuota = 250000000
	do139(t, in, "manual", "applied")
	require.NoError(t, RefundSeatWallet(ctx, held.ID))
	do139(t, in, "manual", "applied")
	balance146(t, 250000000)
	report, e := SeatWalletAudit(ctx)
	require.NoError(t, e)
	require.Zero(t, report.LogMismatch)
	t.Log("manual grant, late refund isolated, receipt replay, audit mismatch 0")
}

func Test144BCompatibilityOverride(t *testing.T) {
	in, op := resetFixture(t)
	setup146(t, in)
	op.ReservedQuota = 0
	op146(t, op, 1, time.Now().Unix()-1200, WalletUnknown)
	_, err := OverrideUserQuota(701, 1200000)
	require.NoError(t, err)
	op.ReservedQuota = 5000
	op146(t, op, 2, time.Now().Unix(), WalletAccepted)
	_, err = OverrideUserQuota(701, 2000000)
	require.ErrorIs(t, err, ErrAdminResourceConflict)
	balance146(t, 1195000)
}
