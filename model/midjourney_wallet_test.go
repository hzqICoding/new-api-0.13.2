package model

import (
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"

	"github.com/stretchr/testify/require"
)

func postedMidjourneyTask(t *testing.T, op SeatWalletOperation) *Midjourney {
	t.Helper()
	require.NoError(t, BeginSeatWallet(t.Context(), op))
	require.NoError(t, DispatchSeatWallet(t.Context(), op.ID, 704, ""))
	require.NoError(t, MarkSeatWallet(t.Context(), op.ID, WalletAccepted, 704))
	task := &Midjourney{UserId: op.UserID, ChannelId: 704, MjId: "synthetic", Quota: op.ReservedQuota, Status: "IN_PROGRESS", Progress: "40%"}
	require.NoError(t, FinalizeSeatWalletTask(t.Context(), op.ID, op.ReservedQuota, &Log{Quota: op.ReservedQuota, ChannelId: 704}, task))
	return task
}

func TestMidjourneyTerminalWalletRetry(t *testing.T) {
	for _, status := range []string{MidjourneySuccess, MidjourneyFailure} {
		t.Run(status, func(t *testing.T) {
			op := walletTestDB(t, ":memory:", true)
			task := postedMidjourneyTask(t, op)
			// Simulate a crash after saving the outcome, with a stale row quota.
			task.Status, task.FinishTime, task.Progress, task.Quota = status, time.Now().UnixMilli(), "100%", op.ReservedQuota+12
			require.NoError(t, task.Update())
			require.Empty(t, GetAllUnFinishTasks())
			page, err := ListMidjourneyWalletTasks(t.Context(), "", 1)
			require.NoError(t, err)
			require.Len(t, page, 1)
			require.Equal(t, task.Id, page[0].Task.Id)
			require.Equal(t, op.ID, page[0].OperationID)
			require.NoError(t, DB.Exec(`CREATE TRIGGER fail_task_event BEFORE INSERT ON seat_wallet_events WHEN NEW.action = 'task' BEGIN SELECT RAISE(ABORT, 'simulated writer failure'); END;`).Error)
			handled, err := ReconcileMidjourneySeatWallet(t.Context(), page[0].Task)
			require.True(t, handled)
			require.Error(t, err)
			walletAssert(t, op.ReservedQuota, op.ReservedQuota, 1)
			require.NoError(t, DB.Exec(`DROP TRIGGER fail_task_event`).Error)

			var workers sync.WaitGroup
			errs := make(chan error, 6)
			for range cap(errs) {
				workers.Go(func() {
					_, err := ReconcileMidjourneySeatWallet(t.Context(), page[0].Task)
					errs <- err
				})
			}
			workers.Wait()
			close(errs)
			for err := range errs {
				require.NoError(t, err)
			}
			want, refunds := op.ReservedQuota, 0
			if status == MidjourneyFailure {
				want, refunds = 0, 1
			}
			walletAssert(t, want, op.ReservedQuota, 1)
			var n int64
			require.NoError(t, DB.Model(&Log{}).Where("type = ?", LogTypeRefund).Count(&n).Error)
			require.EqualValues(t, refunds, n)
			blocked, err := seatTransferPendingTask(DB, op.UserID)
			require.NoError(t, err)
			require.False(t, blocked)
			audit, err := SeatWalletAudit(t.Context())
			require.NoError(t, err)
			require.Zero(t, audit.Pending)
			require.Zero(t, audit.LogMismatch)
		})
	}
}

func TestMidjourneyUnknownWalletRespectsRetainedWindows(t *testing.T) {
	_, op := resetFixture(t)
	task := postedMidjourneyTask(t, op)
	var charge SeatWalletOperation
	require.NoError(t, DB.First(&charge, "id = ?", op.ID).Error)
	charge.CreatedAt -= 60
	require.NoError(t, DB.Model(&charge).UpdateColumn("created_at", charge.CreatedAt).Error)
	require.NoError(t, DB.Model(&Log{}).Where("id = ?", charge.LogID).UpdateColumn("created_at", charge.CreatedAt).Error)
	task.Status, task.Progress, task.FailReason = MidjourneyFailure, "100%", "fixture channel unavailable"
	require.NoError(t, task.Update())
	require.Empty(t, GetAllUnFinishTasks())
	require.False(t, task.TerminalOutcome())
	handled, err := ReconcileMidjourneySeatWallet(t.Context(), task)
	require.NoError(t, err)
	require.True(t, handled)
	walletAssert(t, op.ReservedQuota, op.ReservedQuota, 1)
	blocked, err := seatTransferPendingTask(DB, op.UserID)
	require.NoError(t, err)
	require.True(t, blocked)
	other, err := seatTransferPendingTask(DB, op.UserID+1)
	require.NoError(t, err)
	require.False(t, other)

	windows := cycleWindows{Windows: []cycleWindow{
		{Start: charge.CreatedAt + 1, Balance: 900000},
		{Start: charge.CreatedAt - 10, Balance: 900000},
	}}
	require.NoError(t, windows.save(DB, op.UserID))
	blocked, err = seatTransferPendingTask(DB, op.UserID)
	require.NoError(t, err)
	require.True(t, blocked, "long retained window still owns the posted charge")
	oldMaster, oldRedis := common.IsMasterNode, common.RedisEnabled
	common.IsMasterNode, common.RedisEnabled = true, false
	t.Cleanup(func() { common.IsMasterNode, common.RedisEnabled = oldMaster, oldRedis })
	require.NoError(t, DB.Model(&Token{}).Where("id = ?", 703).UpdateColumn("unlimited_quota", true).Error)
	prepare := seatTransferTestOperation("prepare", 0)
	prepare.SourceGroup, prepare.TargetGroup, prepare.TokenIDs = op.SeatGroup, "cptm-mj-target", []int{702, 703}
	_, err = AdminSeatTransfer(op.UserID, 123, common.RoleAdminUser, prepare)
	require.ErrorIs(t, err, ErrAdminResourceConflict)
	windows.Windows[1].Start = charge.CreatedAt + 1
	require.NoError(t, windows.save(DB, op.UserID))
	blocked, err = seatTransferPendingTask(DB, op.UserID)
	require.NoError(t, err)
	require.False(t, blocked)
	audit, err := SeatWalletAudit(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 1, audit.Pending)
	require.EqualValues(t, op.ReservedQuota, audit.SettledQuota)
	require.NoError(t, DB.First(&charge, "id = ?", op.ID).Error)
	require.Empty(t, charge.Adjustment)
	require.Zero(t, charge.IsolatedAt)
	prepared, err := AdminSeatTransfer(op.UserID, 123, common.RoleAdminUser, prepare)
	require.NoError(t, err)
	require.Equal(t, seatTransferPrepared, prepared.State)
	committed, err := AdminSeatTransfer(op.UserID, 123, common.RoleAdminUser, seatTransferTestOperation("commit", 900000))
	require.NoError(t, err)
	require.Equal(t, seatTransferCommitted, committed.State)

	// A separately verified late failure adjusts the original charge without
	// increasing the current allowance.
	task.FinishTime = time.Now().UnixMilli()
	require.NoError(t, task.Update())
	handled, err = ReconcileMidjourneySeatWallet(t.Context(), task)
	require.NoError(t, err)
	require.True(t, handled)
	var user User
	require.NoError(t, DB.First(&user, op.UserID).Error)
	require.Equal(t, 900000, user.Quota)
	require.Equal(t, prepare.TargetGroup, user.Group)
	var refund Log
	require.NoError(t, DB.Take(&refund, "type = ?", LogTypeRefund).Error)
	require.Equal(t, op.SeatGroup, refund.Group)
	require.Equal(t, op.TokenID, refund.TokenId)
	audit, err = SeatWalletAudit(t.Context())
	require.NoError(t, err)
	require.Zero(t, audit.Pending)
	require.Zero(t, audit.SettledQuota)
	require.Zero(t, audit.LogMismatch)
}
