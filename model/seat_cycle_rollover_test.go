package model

import (
	"context"
	"fmt"
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
	"time"
)

func setup146(t *testing.T, in SeatResetRequest) SeatResetRequest {
	t.Helper()
	t.Setenv("NEWAPI_SEAT_CYCLE_146", "true")
	t.Setenv("NEWAPI_SEAT_RESET_V2_USERS", "333")
	t.Setenv("NEWAPI_SEAT_RESET_V2_ACTOR", "123")
	in.CycleStart = time.Now().Unix() - 60
	in.WindowSeconds = 604800
	in.CeilingQuota = 260000000
	return in
}

func op146(t *testing.T, op SeatWalletOperation, n int, created int64, stage string) SeatWalletOperation {
	t.Helper()
	op.ID = fmt.Sprintf("%064x", n)
	op.RequestID = fmt.Sprintf("case-%d", n)
	require.NoError(t, BeginSeatWallet(t.Context(), op))
	require.NoError(t, DB.Model(&SeatWalletOperation{}).Where("id=?", op.ID).UpdateColumn("created_at", created).Error)
	if stage != WalletReserved {
		require.NoError(t, MarkSeatWallet(t.Context(), op.ID, WalletDispatching, 704))
		if stage != WalletDispatching {
			require.NoError(t, MarkSeatWallet(t.Context(), op.ID, stage, 704))
		}
	}
	return op
}

func balance146(t *testing.T, want int64) {
	t.Helper()
	var got int64
	require.NoError(t, DB.Model(&User{}).Select("quota").Where("id=701").Scan(&got).Error)
	require.Equal(t, want, got)
}

func TestCycle146OpenAndLateOrders(t *testing.T) {
	in, op := resetFixture(t)
	in = setup146(t, in)
	ctx := t.Context()
	oldRefund := op146(t, op, 1, in.CycleStart-1, WalletUnknown)
	oldSettle := op146(t, op, 2, in.CycleStart-5, WalletAccepted)
	oldDispatch := op146(t, op, 3, in.CycleStart-3, WalletDispatching)
	settled := op146(t, op, 4, in.CycleStart, WalletAccepted)
	current := op146(t, op, 5, in.CycleStart+1, WalletUnknown)
	require.NoError(t, FinalizeSeatWallet(ctx, settled.ID, 80000, &Log{Quota: 80000, ChannelId: 704}))
	require.NoError(t, DB.Model(&User{}).Where("id=701").UpdateColumn("quota", 555555551).Error)
	out := do139(t, in, "rollover", "applied")
	require.EqualValues(t, 555555551, out.BeforeQuota)
	require.EqualValues(t, 259820000, out.Quota)
	require.Empty(t, out.LeaseID)
	balance146(t, 259820000)
	t.Setenv("NEWAPI_SEAT_CYCLE_146", "false")
	require.NoError(t, ResolveSeatWallet(ctx, oldRefund.ID, "refund", 0))
	balance146(t, 259820000)
	t.Setenv("NEWAPI_SEAT_CYCLE_146", "true")
	require.NoError(t, FinalizeSeatWallet(ctx, oldSettle.ID, 130000, &Log{Quota: 130000, ChannelId: 704}))
	require.NoError(t, MarkSeatWallet(ctx, oldDispatch.ID, WalletUnknown, 704))
	balance146(t, 259820000)
	require.NoError(t, ResolveSeatWallet(ctx, current.ID, "settle", 40000))
	balance146(t, 259880000)
	// A previous-cycle open request no longer blocks a low-balance exclusive reservation.
	op.Exclusive = true
	fresh := op146(t, op, 6, in.CycleStart+30, WalletReserved)
	require.NoError(t, RefundSeatWallet(ctx, fresh.ID))
	replay := do139(t, in, "rollover", "applied")
	require.EqualValues(t, 259820000, replay.Quota)
	require.EqualValues(t, 259880000, replay.CurrentQuota)
	var total int64
	require.NoError(t, DB.Model(&Log{}).Select("SUM(quota)").Where("type=? AND created_at>=?", LogTypeConsume, in.CycleStart).Scan(&total).Error)
	require.EqualValues(t, 120000, total)
	audit, e := SeatWalletAudit(ctx)
	require.NoError(t, e)
	require.Zero(t, audit.LogMismatch)
	require.EqualValues(t, 1, audit.Unknown)
	in.CeilingQuota++
	do139(t, in, "rollover", "conflict")
	in.OperationID = strings.Repeat("2", 32)
	in.BusinessKey = strings.Repeat("3", 64)
	do139(t, in, "rollover", "conflict")
	balance146(t, 259880000)
}

func TestCycle146RejectExpiredDifferentGroupAndRollback(t *testing.T) {
	in, _ := resetFixture(t)
	in = setup146(t, in)
	bad := in
	bad.ExpectedGroup = "cptm-wrong"
	do139(t, bad, "rollover", "conflict")
	bad = in
	bad.ExpiresAt = time.Now().Unix() - 1
	do139(t, bad, "rollover", "conflict")
	bad = in
	bad.ActorID++
	_, err := SeatResetV2(t.Context(), "rollover", bad)
	require.Error(t, err)
	require.NoError(t, DB.Exec("CREATE TRIGGER fail146 BEFORE INSERT ON seat_reset_intents BEGIN SELECT RAISE(ABORT,'failure'); END").Error)
	_, err = SeatResetV2(t.Context(), "rollover", in)
	require.Error(t, err)
	balance146(t, 1000000)
	require.NoError(t, DB.Exec("DROP TRIGGER fail146").Error)
	do139(t, in, "rollover", "applied")
	balance146(t, 260000000)
}

func TestCycle146ConcurrentSQLite(t *testing.T) {
	in, op := resetFixture(t)
	concurrentCycle146(t, setup146(t, in), op)
}

func concurrentCycle146(t *testing.T, in SeatResetRequest, op SeatWalletOperation) {
	old := op146(t, op, 1, in.CycleStart-1, WalletReserved)
	post := op146(t, op, 2, in.CycleStart, WalletAccepted)
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	start := make(chan struct{})
	errs := make(chan error, 102)
	go func() { <-start; errs <- RefundSeatWallet(ctx, old.ID) }()
	go func() { <-start; errs <- FinalizeSeatWallet(ctx, post.ID, 125000, &Log{Quota: 125000, ChannelId: 704}) }()
	for range 100 {
		go func() {
			<-start
			out, e := SeatResetV2(ctx, "rollover", in)
			if e == nil && out.State != "applied" {
				e = fmt.Errorf("rollover: %s", out.State)
			}
			errs <- e
		}()
	}
	close(start)
	for range 102 {
		require.NoError(t, <-errs)
	}
	balance146(t, 259875000)
	var n int64
	require.NoError(t, DB.Model(&SeatResetIntent{}).Count(&n).Error)
	require.EqualValues(t, 1, n)
	audit, e := SeatWalletAudit(t.Context())
	require.NoError(t, e)
	require.Zero(t, audit.LogMismatch)
	t.Log("100 replays + previous refund + current settlement, one receipt, correct quota")
}
