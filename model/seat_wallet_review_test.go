package model

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
)

// A reset must not treat a provisional debit as permanent consumption.
// Otherwise a subsequent refund can raise the wallet above its entitlement.
func TestReviewWalletAdminMutationInterlock(t *testing.T) {
	for _, stage := range []string{WalletReserved, WalletDispatching, WalletAccepted, WalletUnknown, "task_pending"} {
		t.Run(stage, func(t *testing.T) {
			ctx := t.Context()
			op := walletTestDB(t, ":memory:", true)
			require.NoError(t, DB.AutoMigrate(&AdminQuotaResetOperation{}))
			reset := AdminQuotaResetInput{OperationID: "previous-reset", ActorID: 9, ActorRole: common.RoleAdminUser,
				TargetID: op.UserID, DeltaQuota: 1, CeilingQuota: 1000000, ExpectedGroup: op.SeatGroup, ExpiresAt: time.Now().Unix() + 60}
			result, err := ApplyAdminQuotaReset(reset)
			require.NoError(t, err)
			require.True(t, result.Applied)
			require.NoError(t, BeginSeatWallet(ctx, op))
			if stage != WalletReserved {
				require.NoError(t, MarkSeatWallet(ctx, op.ID, WalletDispatching, 704))
			}
			if stage == WalletAccepted || stage == "task_pending" {
				require.NoError(t, MarkSeatWallet(ctx, op.ID, WalletAccepted, 704))
			}
			if stage == WalletUnknown {
				require.NoError(t, ResolveSeatWallet(ctx, op.ID, "unknown", 0))
			}
			if stage == "task_pending" {
				task := &Task{TaskID: "fixture", UserId: op.UserID, ChannelId: 704, Quota: 100000, Group: op.SeatGroup}
				task.PrivateData.TokenId = op.TokenID
				require.NoError(t, FinalizeSeatWalletTask(ctx, op.ID, 100000, &Log{ChannelId: 704, Quota: 100000}, task))
			}
			for _, enabled := range []string{"true", "false"} {
				t.Setenv("NEWAPI_DURABLE_SEAT_WALLET_ENABLED", enabled)
				replay, err := ApplyAdminQuotaReset(reset)
				require.NoError(t, err)
				require.True(t, replay.Applied)
				require.EqualValues(t, 900000, replay.Quota)
				newer := reset
				newer.OperationID = "another-reset"
				_, err = ApplyAdminQuotaReset(newer)
				require.ErrorIs(t, err, ErrAdminResourceConflict)
				require.ErrorIs(t, AdminAdjustUserQuota(op.UserID, 1000), ErrAdminResourceConflict)
				require.ErrorIs(t, AdminAdjustUserQuota(op.UserID, -1000), ErrAdminResourceConflict)
				_, err = OverrideUserQuota(op.UserID, 1200000)
				require.ErrorIs(t, err, ErrAdminResourceConflict)
				require.ErrorIs(t, HardDeleteUserById(op.UserID), ErrAdminResourceConflict)
			}
			if stage == "task_pending" {
				require.NoError(t, ResolveSeatWallet(ctx, op.ID, "adjust", 0))
			} else {
				require.NoError(t, ResolveSeatWallet(ctx, op.ID, "refund", 0))
			}
			require.NoError(t, AdminAdjustUserQuota(op.UserID, 10))
			require.NoError(t, AdminAdjustUserQuota(op.UserID, -4))
			before, err := OverrideUserQuota(op.UserID, 999000)
			require.NoError(t, err)
			require.Equal(t, 1000006, before)
		})
	}
}

func TestReviewWalletDispatchRechecksTokenAndUser(t *testing.T) {
	for _, gate := range []string{"expired", "disabled", "blocked-model", "blocked-ip", "wrong-owner", "quota", "user", "token-replaced", "soft-deleted-user"} {
		t.Run(gate, func(t *testing.T) {
			op := walletTestDB(t, ":memory:", true)
			ctx := t.Context()
			require.NoError(t, BeginSeatWallet(ctx, op))
			tok := DB.Model(&Token{}).Where("id = ?", op.TokenID)
			var err error
			switch gate {
			case "expired":
				err = tok.Update("expired_time", time.Now().Unix()-1).Error
			case "disabled":
				err = tok.Update("status", common.TokenStatusDisabled).Error
			case "blocked-model":
				err = tok.Updates(map[string]any{"model_limits_enabled": true, "model_limits": "unrelated"}).Error
			case "blocked-ip":
				err = tok.Update("allow_ips", "192.0.2.33").Error
			case "wrong-owner":
				err = tok.Update("user_id", 708).Error
			case "quota":
				err = tok.Updates(map[string]any{"unlimited_quota": false, "remain_quota": -1}).Error
			case "user":
				err = DB.Model(&User{}).Where("id = ?", op.UserID).Update("status", common.UserStatusDisabled).Error
			case "token-replaced":
				err = tok.Update("key", "replacement-synthetic").Error
			case "soft-deleted-user":
				err = DB.Delete(&User{}, op.UserID).Error
			}
			require.NoError(t, err)
			require.Error(t, DispatchSeatWallet(ctx, op.ID, 704, "192.0.2.11"))
			if gate == "token-replaced" || gate == "wrong-owner" {
				require.Error(t, RefundSeatWallet(ctx, op.ID))
				var replacement Token
				require.NoError(t, DB.First(&replacement, op.TokenID).Error)
				require.Equal(t, 100000, replacement.UsedQuota)
				return
			}
			require.NoError(t, RefundSeatWallet(ctx, op.ID))
			var user User
			require.NoError(t, DB.Unscoped().First(&user, op.UserID).Error)
			require.Equal(t, 1000000, user.Quota)
			require.Equal(t, gate == "soft-deleted-user", user.DeletedAt.Valid)
		})
	}
}

func TestReviewWalletDisabledMJStillUsesOriginalReceipt(t *testing.T) {
	op := walletTestDB(t, ":memory:", true)
	ctx := t.Context()
	require.NoError(t, BeginSeatWallet(ctx, op))
	require.NoError(t, MarkSeatWallet(ctx, op.ID, WalletDispatching, 704))
	require.NoError(t, MarkSeatWallet(ctx, op.ID, WalletAccepted, 704))
	task := &Midjourney{UserId: op.UserID, ChannelId: 704, Quota: 100000, Status: "PENDING"}
	require.NoError(t, FinalizeSeatWalletTask(ctx, op.ID, 100000, &Log{ChannelId: 704, Quota: 100000}, task))
	t.Setenv("NEWAPI_DURABLE_SEAT_WALLET_ENABLED", "false")
	for range 2 {
		handled, err := FinalizeMidjourneySeatWallet(ctx, task, true)
		require.NoError(t, err)
		require.True(t, handled)
	}
	walletAssert(t, 0, 100000, 1)
}

func TestReviewWalletResetCannotSpendTemporaryHeadroom(t *testing.T) {
	for _, phase := range []string{WalletReserved, WalletUnknown} {
		t.Run(phase, func(t *testing.T) {
			op := walletTestDB(t, ":memory:", true)
			require.NoError(t, DB.AutoMigrate(&AdminQuotaResetOperation{}))
			ctx := t.Context()
			require.NoError(t, BeginSeatWallet(ctx, op))
			if phase == WalletUnknown {
				require.NoError(t, ResolveSeatWallet(ctx, op.ID, "unknown", 0))
			}
			in := AdminQuotaResetInput{OperationID: "reset-under-reservation", ActorID: 9, ActorRole: common.RoleAdminUser,
				TargetID: op.UserID, DeltaQuota: 100000, CeilingQuota: 1000000, ExpectedGroup: op.SeatGroup, ExpiresAt: time.Now().Unix() + 60}
			_, err := ApplyAdminQuotaReset(in)
			require.NoError(t, ResolveSeatWallet(ctx, op.ID, "refund", 0))
			var after User
			require.NoError(t, DB.First(&after, op.UserID).Error)
			require.LessOrEqual(t, int64(after.Quota), in.CeilingQuota, "refund exceeded ceiling, interim reset error=%v", err)
			// Retrying the same administrative action is safe after reconciliation.
			result, err := ApplyAdminQuotaReset(in)
			require.NoError(t, err)
			require.True(t, result.Applied)
			require.Equal(t, in.CeilingQuota, result.Quota)
			walletAssert(t, 0, 0, 0)
		})
	}
}

func TestReviewWalletReplicaCannotShareOrRefundAccepted(t *testing.T) {
	op := walletTestDB(t, ":memory:", true)
	ctx := t.Context()
	require.NoError(t, BeginSeatWallet(ctx, op))
	require.NoError(t, MarkSeatWallet(ctx, op.ID, WalletDispatching, 704))
	require.NoError(t, MarkSeatWallet(ctx, op.ID, WalletAccepted, 704))
	require.ErrorIs(t, BeginSeatWallet(ctx, op), ErrWalletReplay)
	require.ErrorIs(t, RefundSeatWallet(ctx, op.ID), ErrWalletConflict)
	require.NoError(t, ResolveSeatWallet(ctx, op.ID, "unknown", 0))
	require.ErrorIs(t, FinalizeSeatWallet(ctx, op.ID, 111, nil), ErrWalletConflict)
	require.NoError(t, ResolveSeatWallet(ctx, op.ID, "settle", 111))
	require.ErrorIs(t, ResolveSeatWallet(ctx, op.ID, "refund", 0), ErrWalletConflict)
	walletAssert(t, 111, 111, 1)
}

func TestReviewWalletRevokeProcess(t *testing.T) {
	if path := os.Getenv("WALLET_REVIEW_SUBPROCESS_FIXTURE"); path != "" {
		if !filepath.IsAbs(path) || filepath.Base(path) != "wallet-review.sqlite" {
			t.Fatal("expected a local fixture")
		}
		op := walletTestDB(t, path, false)
		require.NoError(t, AdminRevokeTokenAs(op.UserID, op.TokenID, common.RoleAdminUser))
		return
	}
	for _, phase := range []string{WalletReserved, WalletAccepted, WalletUnknown} {
		t.Run(phase, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "wallet-review.sqlite")
			op := walletTestDB(t, path, true)
			ctx := t.Context()
			require.NoError(t, BeginSeatWallet(ctx, op))
			if phase != WalletReserved {
				require.NoError(t, MarkSeatWallet(ctx, op.ID, WalletDispatching, 704))
				require.NoError(t, MarkSeatWallet(ctx, op.ID, WalletAccepted, 704))
				if phase == WalletUnknown {
					require.NoError(t, ResolveSeatWallet(ctx, op.ID, "unknown", 0))
				}
			}
			child, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(child, os.Args[0], "-test.run=^TestReviewWalletRevokeProcess$")
			cmd.Env = append(os.Environ(), "WALLET_REVIEW_SUBPROCESS_FIXTURE="+path)
			require.NoError(t, cmd.Run())
			var deleted Token
			require.NoError(t, DB.Unscoped().First(&deleted, op.TokenID).Error)
			require.True(t, deleted.DeletedAt.Valid)
			// A newly issued token for the user must neither be spent nor refunded.
			replacement := Token{Id: 705, UserId: op.UserID, Group: op.SeatGroup, Key: "new-fixture-only", RemainQuota: 500000, UnlimitedQuota: true, Status: common.TokenStatusEnabled}
			require.NoError(t, DB.Create(&replacement).Error)
			cost, logs := 0, 0
			switch phase {
			case WalletReserved:
				require.Error(t, MarkSeatWallet(ctx, op.ID, WalletDispatching, 704), "revoked token was allowed to begin a fresh dispatch")
				require.NoError(t, RefundSeatWallet(ctx, op.ID))
			case WalletAccepted:
				cost, logs = 127000, 1
				require.NoError(t, FinalizeSeatWallet(ctx, op.ID, cost, &Log{ChannelId: 704, Quota: cost}))
			case WalletUnknown:
				require.NoError(t, ResolveSeatWallet(ctx, op.ID, "refund", 0))
			}
			var user User
			require.NoError(t, DB.First(&user, op.UserID).Error)
			require.Equal(t, 1000000-cost, user.Quota)
			require.Equal(t, cost, user.UsedQuota)
			require.Equal(t, logs, user.RequestCount)
			require.NoError(t, DB.Unscoped().First(&deleted, op.TokenID).Error)
			require.True(t, deleted.DeletedAt.Valid)
			require.Equal(t, cost, deleted.UsedQuota)
			require.Equal(t, 300000-cost, deleted.RemainQuota)
			require.NoError(t, DB.First(&replacement, replacement.Id).Error)
			require.Equal(t, 500000, replacement.RemainQuota)
			require.Zero(t, replacement.UsedQuota)
		})
	}
}

func TestReviewWalletLegacyAdminWithoutLedger(t *testing.T) {
	walletTestDB(t, ":memory:", false)
	t.Setenv("NEWAPI_DURABLE_SEAT_WALLET_ENABLED", "false")
	require.NoError(t, DB.AutoMigrate(&User{}, &AdminQuotaResetOperation{}))
	require.NoError(t, DB.Create(&User{Id: 711, Group: walletTestGroup, Username: "legacy", Quota: 100000, Status: common.UserStatusEnabled}).Error)
	require.False(t, HasSeatWalletLedger(DB))
	require.NoError(t, AdminAdjustUserQuota(711, 100))
	require.NoError(t, AdminAdjustUserQuota(711, -70))
	before, err := OverrideUserQuota(711, 100000)
	require.NoError(t, err)
	require.Equal(t, 100030, before)
	in := AdminQuotaResetInput{OperationID: "unchanged-id", TargetID: 711, ActorID: 7, ActorRole: common.RoleAdminUser, DeltaQuota: 1000, CeilingQuota: 200000, ExpectedGroup: walletTestGroup, ExpiresAt: time.Now().Unix() + 60}
	for range 2 {
		result, err := ApplyAdminQuotaReset(in)
		require.NoError(t, err)
		require.True(t, result.Applied)
		require.EqualValues(t, 101000, result.Quota)
	}
	require.False(t, HasSeatWalletLedger(DB))
}

func TestReviewWalletProfileCannotOverwriteActiveBalance(t *testing.T) {
	op := walletTestDB(t, ":memory:", true)
	var stale User
	require.NoError(t, DB.First(&stale, op.UserID).Error)
	require.NoError(t, BeginSeatWallet(t.Context(), op))
	stale.DisplayName = "profile"
	require.NoError(t, stale.Update(false))
	walletAssert(t, 100000, 0, 0)
	stale.Group = "cptm-alternate"
	require.ErrorIs(t, stale.Edit(false), ErrAdminResourceConflict)
	require.NoError(t, RefundSeatWallet(t.Context(), op.ID))
	walletAssert(t, 0, 0, 0)
}
