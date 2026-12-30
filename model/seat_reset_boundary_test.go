package model

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestResetV2HistoricalRefundBoundary(t *testing.T) {
	for _, prior := range []bool{false, true} {
		t.Run(strconv.FormatBool(prior), func(t *testing.T) {
			in, op := resetFixture(t)
			in.CycleStart = time.Now().Unix() - 60
			var low int
			if prior {
				before := Log{UserId: 701, Type: LogTypeConsume, CreatedAt: in.CycleStart - 2}
				require.NoError(t, DB.Create(&before).Error)
				low = before.Id
			}
			require.NoError(t, DB.Create(&Log{UserId: 701, Type: LogTypeRefund, CreatedAt: in.CycleStart - 1, Quota: 10}).Error)
			r := do139(t, in, "prepare", "held")
			require.EqualValues(t, low, r.BoundaryLogID)
			in.LeaseID = r.LeaseID
			do139(t, in, "release", "released")
			require.NoError(t, BeginSeatWallet(t.Context(), op))
			require.NoError(t, DispatchSeatWallet(t.Context(), op.ID, 704, ""))
			require.NoError(t, FinalizeSeatWallet(t.Context(), op.ID, 50, &Log{Quota: 50, ChannelId: 704}))
			r = do139(t, in, "prepare", "held")
			require.EqualValues(t, low, r.BoundaryLogID)
			require.Greater(t, r.LogID, r.BoundaryLogID)
			in.LeaseID = r.LeaseID
			do139(t, in, "release", "released")
			require.NoError(t, DB.Create(&Log{UserId: 701, Type: LogTypeRefund, CreatedAt: in.CycleStart, Quota: 10}).Error)
			do139(t, in, "prepare", "review")
		})
	}
}

func TestResetV2TaskFinalBoundary(t *testing.T) {
	for _, target := range []int{100000, 110000, 90000} {
		t.Run(strconv.Itoa(target), func(t *testing.T) {
			in, op := resetFixture(t)
			in.CycleStart = time.Now().Unix() - 60
			ctx := t.Context()
			require.NoError(t, BeginSeatWallet(ctx, op))
			require.NoError(t, DispatchSeatWallet(ctx, op.ID, 704, ""))
			require.NoError(t, MarkSeatWallet(ctx, op.ID, WalletAccepted, 704))
			task := &Midjourney{UserId: 701, ChannelId: 704, Quota: 100000, Status: "PENDING"}
			require.NoError(t, FinalizeSeatWalletTask(ctx, op.ID, 100000, &Log{Quota: 100000, ChannelId: 704}, task))
			do139(t, in, "prepare", "review")
			task.Quota = target
			done, e := FinalizeMidjourneySeatWallet(ctx, task, false)
			require.NoError(t, e)
			require.True(t, done)
			if target < 100000 {
				do139(t, in, "prepare", "review")
				return
			}
			r := do139(t, in, "prepare", "held")
			in.LeaseID = r.LeaseID
			do139(t, in, "release", "released")
			if target > 100000 {
				require.NoError(t, DB.Model(&Log{}).Where("id=?", r.LogID).UpdateColumn("token_id", 703).Error)
				do139(t, in, "prepare", "review")
			}
		})
	}
}

func TestResetV2CommittedTransferBoundary(t *testing.T) {
	in, op := resetFixture(t)
	in.CycleStart = time.Now().Unix() - 60
	master, redis := common.IsMasterNode, common.RedisEnabled
	common.IsMasterNode, common.RedisEnabled = true, false
	t.Cleanup(func() { common.IsMasterNode, common.RedisEnabled = master, redis })
	require.NoError(t, DB.Model(&User{}).Where("id=701").UpdateColumn("role", common.RoleCommonUser).Error)
	require.NoError(t, DB.Model(&Token{}).Where("id=703").UpdateColumn("unlimited_quota", true).Error)
	ids := []int{702, 703}
	ctx := t.Context()
	for i, target := range []string{"cptm-middle", "cptm-target"} {
		op.ID = strings.Repeat(strconv.Itoa(i+1), 64)
		op.RequestID = "req-" + strconv.Itoa(i)
		op.TokenID = ids[0]
		op.SeatGroup = in.ExpectedGroup
		require.NoError(t, BeginSeatWallet(ctx, op))
		require.NoError(t, DispatchSeatWallet(ctx, op.ID, 704, ""))
		require.NoError(t, FinalizeSeatWallet(ctx, op.ID, 50, &Log{Quota: 50, ChannelId: 704}))
		input := SeatTransferInput{OperationID: strings.Repeat(strconv.Itoa(i+1), 32), Action: "prepare", SourceGroup: in.ExpectedGroup, TargetGroup: target, TokenIDs: ids}
		receipt, e := AdminSeatTransfer(701, 123, common.RoleAdminUser, input)
		require.NoError(t, e)
		require.Equal(t, seatTransferPrepared, receipt.State)
		ceiling := 1000000
		result, e := AdminSeatTransfer(701, 123, common.RoleAdminUser, SeatTransferInput{OperationID: input.OperationID, Action: "commit", CeilingQuota: &ceiling})
		require.NoError(t, e)
		require.Len(t, result.Tokens, 2)
		ids = []int{result.Tokens[0].NewID, result.Tokens[1].NewID}
		in.ExpectedGroup = target
	}
	r := do139(t, in, "prepare", "held")
	require.Zero(t, r.BoundaryLogID)
	require.Positive(t, r.LogID)
	in.LeaseID = r.LeaseID
	do139(t, in, "release", "released")
	require.NoError(t, DB.Model(&SeatTransferOperation{}).Where("source_group=?", walletTestGroup).UpdateColumn("state", seatTransferAborted).Error)
	do139(t, in, "prepare", "review")
}
