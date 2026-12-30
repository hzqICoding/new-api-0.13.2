package model

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
)

func TestSeatTransferQuotaSumInt64(t *testing.T) {
	for _, tc := range []struct {
		initial int
		delta   int64
		want    int
		ok      bool
	}{
		{math.MaxInt64 - 1, 1, math.MaxInt64, true},
		{math.MinInt64 + 1, -1, math.MinInt64, true},
		{math.MaxInt64, 1, 0, false},
		{math.MinInt64, -1, 0, false},
		{0, math.MinInt64, math.MinInt64, true},
		{-1, math.MinInt64, 0, false},
		{1, math.MaxInt64, 0, false},
		{math.MaxInt64, math.MinInt64, -1, true},
		{math.MinInt64, math.MaxInt64, -1, true},
		{-6_200_000_000, -100_000, -6_200_100_000, true},
	} {
		got, ok := seatTransferQuotaSum(tc.initial, tc.delta)
		require.Equal(t, tc.ok, ok, "%d + %d", tc.initial, tc.delta)
		require.Equal(t, tc.want, got, "%d + %d", tc.initial, tc.delta)
	}
}

func TestSeatWalletInt64Balances(t *testing.T) {
	const (
		balance    = 3_500_000_000
		used       = 6_300_000_000
		tokenUsed  = 6_200_000_000
		requests   = math.MaxInt32 + 5
		actual     = 80_000
		correction = 30_000
	)
	for _, kind := range []string{"direct", "task"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			op := walletTestDB(t, ":memory:", true)
			require.NoError(t, DB.Model(&User{Id: op.UserID}).Updates(map[string]any{
				"quota": balance, "used_quota": used, "request_count": requests,
			}).Error)
			require.NoError(t, DB.Model(&Token{Id: op.TokenID}).Updates(map[string]any{
				"unlimited_quota": true, "remain_quota": -tokenUsed, "used_quota": tokenUsed,
			}).Error)
			require.NoError(t, DB.Model(&Channel{Id: 704}).UpdateColumn("used_quota", used).Error)

			check := func(charged, consumed int, amounts ...int) {
				t.Helper()
				var user User
				var token Token
				var channel Channel
				var logs []Log
				require.NoError(t, DB.First(&user, op.UserID).Error)
				require.NoError(t, DB.First(&token, op.TokenID).Error)
				require.NoError(t, DB.First(&channel, 704).Error)
				require.NoError(t, DB.Order("id").Find(&logs).Error)
				require.Equal(t, balance-charged, user.Quota)
				require.Equal(t, used+consumed, user.UsedQuota)
				require.Equal(t, requests+len(amounts), user.RequestCount)
				require.True(t, token.UnlimitedQuota)
				require.Equal(t, -tokenUsed-charged, token.RemainQuota)
				require.Equal(t, tokenUsed+charged, token.UsedQuota)
				require.EqualValues(t, used+consumed, channel.UsedQuota)
				require.Len(t, logs, len(amounts))
				for i, amount := range amounts {
					require.Equal(t, LogTypeConsume, logs[i].Type)
					require.Equal(t, amount, logs[i].Quota)
					require.Equal(t, op.RequestID, logs[i].RequestId)
					require.Equal(t, op.UserID, logs[i].UserId)
					require.Equal(t, op.TokenID, logs[i].TokenId)
					require.Equal(t, 704, logs[i].ChannelId)
				}
			}

			require.NoError(t, BeginSeatWallet(ctx, op))
			check(op.ReservedQuota, 0)
			require.NoError(t, ResizeSeatWallet(ctx, op.ID, op.ReservedQuota, 150_000))
			check(150_000, 0)
			require.NoError(t, MarkSeatWallet(ctx, op.ID, WalletDispatching, 704))
			require.NoError(t, MarkSeatWallet(ctx, op.ID, WalletAccepted, 704))
			entry := &Log{ChannelId: 704, ModelName: op.ModelName, Quota: actual}
			task := &Task{TaskID: "fixture", UserId: op.UserID, ChannelId: 704, Quota: actual, Group: op.SeatGroup}
			task.PrivateData.TokenId = op.TokenID
			for range 2 {
				if kind == "direct" {
					require.NoError(t, FinalizeSeatWallet(ctx, op.ID, actual, entry))
				} else {
					require.NoError(t, FinalizeSeatWalletTask(ctx, op.ID, actual, entry, task))
				}
			}
			check(actual, actual, actual)
			total := actual
			if kind == "task" {
				total += correction
				for range 2 {
					require.NoError(t, AdjustSeatWallet(ctx, op.ID, "task", fmt.Sprintf("task:%d", task.ID), total, Log{}))
				}
				check(total, total, actual, correction)
				var updated Task
				require.NoError(t, DB.First(&updated, task.ID).Error)
				require.Equal(t, total, updated.Quota)
			}
			report, err := SeatWalletAudit(ctx)
			require.NoError(t, err)
			require.Equal(t, SeatWalletReport{Settled: 1, SettledQuota: int64(total)}, report)
		})
	}
}

func TestSeatWalletOperationLimitDoesNotCapRequestCount(t *testing.T) {
	ctx := t.Context()
	op := walletTestDB(t, ":memory:", true)
	require.NoError(t, DB.Model(&User{Id: op.UserID}).Updates(map[string]any{
		"quota": 5_000_000_000, "request_count": math.MaxInt32,
	}).Error)
	const over = math.MaxInt32 + 1
	op.ReservedQuota = over
	require.ErrorIs(t, BeginSeatWallet(ctx, op), ErrWalletConflict)
	op.ReservedQuota = math.MaxInt32
	require.NoError(t, BeginSeatWallet(ctx, op))
	require.ErrorIs(t, ResizeSeatWallet(ctx, op.ID, op.ReservedQuota, over), ErrWalletConflict)
	entry := &Log{ChannelId: 704, Quota: over}
	require.ErrorIs(t, FinalizeSeatWallet(ctx, op.ID, over, entry), ErrWalletConflict)
	entry.Quota = math.MaxInt32
	require.NoError(t, FinalizeSeatWallet(ctx, op.ID, math.MaxInt32, entry))
	var user User
	require.NoError(t, DB.First(&user, op.UserID).Error)
	require.Equal(t, math.MaxInt32+1, user.RequestCount)
	require.Equal(t, math.MaxInt32, user.UsedQuota)
	require.Equal(t, 5_000_000_000-math.MaxInt32, user.Quota)
}

func TestSeatWalletInt64ConflictRollsBack(t *testing.T) {
	for _, tc := range []struct {
		column string
		value  int
	}{
		{"used_quota", math.MaxInt64},
		{"request_count", math.MaxInt64},
		{"request_count", -1},
	} {
		t.Run(fmt.Sprintf("%s_%d", tc.column, tc.value), func(t *testing.T) {
			ctx := t.Context()
			op := walletTestDB(t, ":memory:", true)
			require.NoError(t, DB.Model(&User{Id: op.UserID}).UpdateColumn(tc.column, tc.value).Error)
			require.NoError(t, BeginSeatWallet(ctx, op))
			require.NoError(t, MarkSeatWallet(ctx, op.ID, WalletDispatching, 704))
			require.NoError(t, MarkSeatWallet(ctx, op.ID, WalletAccepted, 704))
			var before, after User
			require.NoError(t, DB.First(&before, op.UserID).Error)
			require.ErrorIs(t, FinalizeSeatWallet(ctx, op.ID, 1, &Log{ChannelId: 704, Quota: 1}), ErrWalletConflict)
			require.NoError(t, DB.First(&after, op.UserID).Error)
			require.Equal(t, before, after)
			var token Token
			require.NoError(t, DB.First(&token, op.TokenID).Error)
			require.Equal(t, op.ReservedQuota, token.UsedQuota)
			require.Equal(t, 300_000-op.ReservedQuota, token.RemainQuota)
			var n int64
			require.NoError(t, DB.Model(&Log{}).Count(&n).Error)
			require.Zero(t, n)
			var receipt SeatWalletOperation
			require.NoError(t, DB.First(&receipt, "id = ?", op.ID).Error)
			require.Equal(t, WalletAccepted, receipt.State)
		})
	}
}

func TestSeatTransferInt64Ceiling(t *testing.T) {
	seatTransferTestDB(t)
	const ceiling = 5_000_000_000
	require.False(t, seatTransferTestOperation("commit", -1).Valid())
	require.NoError(t, DB.Model(&User{Id: 91}).UpdateColumn("quota", ceiling+100).Error)
	prep := seatTransferTestOperation("prepare", ceiling)
	prep.SourceGroup, prep.TargetGroup, prep.TokenIDs = "carpool-source", "cptm-target", []int{}
	_, err := AdminSeatTransfer(91, 1, common.RoleAdminUser, prep)
	require.NoError(t, err)
	result, err := AdminSeatTransfer(91, 1, common.RoleAdminUser, seatTransferTestOperation("commit", ceiling))
	require.NoError(t, err)
	require.Equal(t, seatTransferCommitted, result.State)
	user, err := GetUserById(91, false)
	require.NoError(t, err)
	require.Equal(t, prep.TargetGroup, user.Group)
	require.Equal(t, ceiling, user.Quota)
}

func TestAdminQuotaResetInt64(t *testing.T) {
	const ceiling = 5_000_000_000
	for _, tc := range []struct {
		name     string
		initial  int
		delta    int64
		want     int
		conflict bool
	}{
		{"clamp", 100, ceiling, ceiling, false},
		{"debt", 100, -ceiling, 100 - ceiling, false},
		{"overflow before clamp", math.MaxInt64, 1, math.MaxInt64, true},
		{"underflow", -1, math.MinInt64, -1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op := walletTestDB(t, ":memory:", true)
			require.NoError(t, DB.AutoMigrate(&AdminQuotaResetOperation{}))
			require.NoError(t, DB.Model(&User{Id: op.UserID}).UpdateColumn("quota", tc.initial).Error)
			in := AdminQuotaResetInput{OperationID: "reset", ActorID: 9, ActorRole: common.RoleAdminUser,
				TargetID: op.UserID, DeltaQuota: tc.delta, CeilingQuota: ceiling, ExpectedGroup: op.SeatGroup, ExpiresAt: time.Now().Unix() + 60}
			result, err := ApplyAdminQuotaReset(in)
			if tc.conflict {
				require.ErrorIs(t, err, ErrAdminResourceConflict)
			} else {
				require.NoError(t, err)
				require.True(t, result.Applied)
				require.EqualValues(t, tc.want, result.Quota)
			}
			var user User
			require.NoError(t, DB.First(&user, op.UserID).Error)
			require.Equal(t, tc.want, user.Quota)
		})
	}
}
