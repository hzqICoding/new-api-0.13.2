package model

import (
	"context"
	"fmt"
	"github.com/QuantumNous/new-api/common"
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

func Test144BRetainedWindowLateSettlement(t *testing.T) {
	for _, typed := range []bool{false, true} {
		t.Run(fmt.Sprint(typed), func(t *testing.T) {
			in, op := resetFixture(t)
			in = setup146(t, in)
			in.WindowSeconds, in.CeilingQuota = 18000, 150000
			longStart := in.CycleStart - 86400
			in.Constraints = [][]int64{{longStart, 250000, 0}}
			if typed {
				in.Constraints[0] = append(in.Constraints[0], 604800)
			}
			ctx := t.Context()
			refund := op146(t, op, 1, in.CycleStart-1, WalletReserved)
			op.ReservedQuota = 0
			late := op146(t, op, 2, in.CycleStart-1, WalletAccepted)
			current := op146(t, op, 3, in.CycleStart, WalletAccepted)
			require.EqualValues(t, 150000, do139(t, in, "rollover", "applied").Quota)
			require.NoError(t, FinalizeSeatWallet(ctx, current.ID, 60000, &Log{Quota: 60000, ChannelId: 704}))
			balance146(t, 90000)
			require.NoError(t, FinalizeSeatWallet(ctx, late.ID, 50000, &Log{Quota: 50000, ChannelId: 704}))
			balance146(t, 40000)
			require.NoError(t, RefundSeatWallet(ctx, refund.ID))
			require.NoError(t, RefundSeatWallet(ctx, refund.ID))
			balance146(t, 90000)
			var event SeatWalletEvent
			require.NoError(t, DB.Where("operation_id=? AND action=?", refund.ID, WalletRefunded).Take(&event).Error)
			require.Equal(t, -50000, event.Delta, "refund only increases the limiting balance")
			require.EqualValues(t, 150000, do139(t, in, "rollover", "applied").Quota)
		})
	}
}

func Test144BStaggeredRolloverAndRebase(t *testing.T) {
	in, op := resetFixture(t)
	in = setup146(t, in)
	ctx := t.Context()
	longStart := in.CycleStart - 60
	in.WindowSeconds, in.CeilingQuota = 18000, 200000
	in.RolledWindows = [][]int64{{18000, in.CycleStart, 500000}, {604800, longStart, 200000}}
	held := op146(t, op, 1, longStart+1, WalletReserved)
	require.EqualValues(t, 100000, do139(t, in, "rollover", "applied").Quota)
	stale := in
	stale.OperationID, stale.BusinessKey = strings.Repeat("1", 32), strings.Repeat("1", 64)
	stale.CycleStart, stale.WindowSeconds, stale.RolledWindows = longStart, 604800, nil
	do139(t, stale, "rollover", "conflict")
	next := in
	next.OperationID, next.BusinessKey = strings.Repeat("2", 32), strings.Repeat("2", 64)
	next.CycleStart, next.CeilingQuota, next.RolledWindows = in.CycleStart+30, 500000, nil
	next.Constraints = [][]int64{{longStart, 200000, 0, 604800}}
	require.EqualValues(t, 100000, do139(t, next, "rollover", "applied").Quota)
	changed, err := RebaseSeatQuota(ctx, in.TargetID, in.ActorID, in.ActorRole, in.ExpectedGroup, 0, 100000, 180000,
		[]int64{18000, next.CycleStart, 180000, 0}, []int64{604800, longStart, 200000, 0})
	require.NoError(t, err)
	require.True(t, changed)
	balance146(t, 100000)
	require.NoError(t, RefundSeatWallet(ctx, held.ID))
	balance146(t, 180000)
}

func Test144BTransferClampDoesNotRefundOldHold(t *testing.T) {
	in, op := resetFixture(t)
	in = setup146(t, in)
	in.WindowSeconds, in.CeilingQuota = 18000, 500000
	in.Constraints = [][]int64{{in.CycleStart - 86400, 300000, 0, 604800}}
	ctx := t.Context()
	held := op146(t, op, 1, in.CycleStart-1, WalletReserved)
	require.EqualValues(t, 200000, do139(t, in, "rollover", "applied").Quota)
	master := common.IsMasterNode
	common.IsMasterNode = true
	defer func() { common.IsMasterNode = master }()
	group, token := op.SeatGroup, op.TokenID
	require.NoError(t, DB.Delete(&Token{}, 703).Error)
	for i, target := range []string{"cptm-next", "cptm-final"} {
		key := fmt.Sprintf("%032x", i+20)
		_, err := AdminSeatTransfer(op.UserID, in.ActorID, in.ActorRole, SeatTransferInput{OperationID: key, Action: "prepare", SourceGroup: group, TargetGroup: target, TokenIDs: []int{token}})
		require.NoError(t, err)
		ceiling := 100000
		out, err := AdminSeatTransfer(op.UserID, in.ActorID, in.ActorRole, SeatTransferInput{OperationID: key, Action: "commit", CeilingQuota: &ceiling})
		require.NoError(t, err)
		group, token = target, out.Tokens[0].NewID
	}
	op.SeatGroup, op.TokenID, op.ReservedQuota = group, token, 0
	op.Exclusive = true
	current := op146(t, op, 2, time.Now().Unix(), WalletAccepted)
	require.NoError(t, FinalizeSeatWallet(ctx, current.ID, 20000, &Log{Quota: 20000, ChannelId: 704}))
	require.NoError(t, RefundSeatWallet(ctx, held.ID))
	balance146(t, 80000)
}

func Test144BManualResetsClearRetainedWindow(t *testing.T) {
	in, op := resetFixture(t)
	in = setup146(t, in)
	in.WindowSeconds, in.CeilingQuota = 18000, 500000
	in.Constraints = [][]int64{{in.CycleStart - 86400, 300000, 0, 604800}}
	held := op146(t, op, 1, in.CycleStart-1, WalletReserved)
	do139(t, in, "rollover", "applied")
	in.RolledWindows, in.Constraints, in.WindowSeconds, in.CycleStart = nil, nil, 0, 0
	in.OperationID, in.BusinessKey = strings.Repeat("1", 32), strings.Repeat("1", 64)
	do139(t, in, "manual", "applied")
	sameSecond := op146(t, op, 2, time.Now().Unix(), WalletReserved)
	in.OperationID, in.BusinessKey = strings.Repeat("2", 32), strings.Repeat("2", 64)
	do139(t, in, "manual", "applied")
	require.NoError(t, RefundSeatWallet(t.Context(), held.ID))
	require.NoError(t, RefundSeatWallet(t.Context(), sameSecond.ID))
	balance146(t, in.CeilingQuota)
}

func TestScope4DelayedOfficialAfterManual(t *testing.T) {
	in, _ := resetFixture(t)
	in = setup146(t, in)
	manual := in
	manual.CycleStart, manual.WindowSeconds = 0, 0
	grant := do139(t, manual, "manual", "applied")
	require.NoError(t, AdminAdjustUserQuota(701, -700))
	in.OperationID = strings.Repeat("9", 32)
	in.BusinessKey = strings.Repeat("8", 64)
	in.ExpiresAt = in.CycleStart + in.WindowSeconds
	for _, action := range []string{"rollover", "receipt", "rollover", "cancel"} {
		r := do139(t, in, action, "cancelled")
		require.Equal(t, grant.Quota-700, r.CurrentQuota)
	}
	balance146(t, grant.Quota-700)
	var grants int64
	require.NoError(t, DB.Model(&SeatResetIntent{}).Where("state=?", "applied").Count(&grants).Error)
	require.EqualValues(t, 1, grants)
}
