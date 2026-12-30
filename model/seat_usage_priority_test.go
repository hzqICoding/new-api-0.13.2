package model

import (
	"fmt"
	"github.com/stretchr/testify/require"
	"testing"
	"time"
)

func TestSeatUsagePriorityIndependentBudgets(t *testing.T) {
	_, origin := resetFixture(t)
	now := time.Now().Unix()
	var ops []SeatWalletOperation
	var rows []SeatUsageAttempt
	for i := 0; i < 240; i++ {
		op := origin
		op.ID = fmt.Sprintf("%064x", i+10)
		op.State = WalletSettled
		ops = append(ops, op)
		a := SeatUsageAttempt{ID: fmt.Sprintf("%032x", i+10), OperationID: op.ID, DispatchVersion: 1, UserID: origin.UserID, DueAt: now - 5, Disposition: "awaiting"}
		if i < 120 {
			a.CheckCount = 4
			a.DueAt = now - 3600
			a.Disposition = "pending"
		}
		rows = append(rows, a)
	}
	require.NoError(t, DB.CreateInBatches(&ops, 25).Error)
	require.NoError(t, DB.CreateInBatches(&rows, 25).Error)
	ctx := t.Context()
	first, e := DueSeatUsage(ctx, 0)
	require.NoError(t, e)
	require.Len(t, first, 100)
	old, e := RetrySeatUsage(ctx)
	require.NoError(t, e)
	require.Len(t, old, 100)
	seen := map[string]bool{}
	for _, b := range first {
		require.Zero(t, b.Attempts[0].CheckCount)
		seen[b.Wallet.ID] = true
	}
	for _, b := range old {
		require.Equal(t, 4, b.Attempts[0].CheckCount)
		require.False(t, seen[b.Wallet.ID])
	}
	// Once old rows are deferred they cannot occupy this or the next tick.
	require.NoError(t, DB.Model(&SeatUsageAttempt{}).Where("check_count>0").UpdateColumn("due_at", now+300).Error)
	old, e = RetrySeatUsage(ctx)
	require.NoError(t, e)
	require.Empty(t, old)
	first, e = DueSeatUsage(ctx, 0)
	require.NoError(t, e)
	require.Len(t, first, 100)
}
func TestSeatUsagePriorityNeverSplitAttempts(t *testing.T) {
	b := usageFixture(t)
	ctx := t.Context()
	due := time.Now().Unix() - 2
	first := b.Attempts[0]
	require.NoError(t, DB.Model(&SeatUsageAttempt{}).Where("id=?", first.ID).Updates(map[string]any{"check_count": 1, "due_at": due}).Error)
	sibling := first
	sibling.ID = fmt.Sprintf("%032x", 11)
	sibling.DispatchVersion++
	sibling.CheckCount = 0
	sibling.DueAt = due
	require.NoError(t, DB.Create(&sibling).Error)
	fresh, err := DueSeatUsage(ctx, 0)
	require.NoError(t, err)
	require.Len(t, fresh, 1)
	require.Len(t, fresh[0].Attempts, 2)
	require.Equal(t, first.ID, fresh[0].Attempts[0].ID)
	retry, err := RetrySeatUsage(ctx)
	require.NoError(t, err)
	require.Empty(t, retry)
	require.NoError(t, DB.Model(&SeatUsageAttempt{}).Where("operation_id=?", first.OperationID).Updates(map[string]any{"check_count": 2, "due_at": due + 600}).Error)
	fresh, err = DueSeatUsage(ctx, 0)
	require.NoError(t, err)
	require.Empty(t, fresh)
	retry, err = RetrySeatUsage(ctx)
	require.NoError(t, err)
	require.Empty(t, retry)
	// Explicit seat reconciliation retains the ability to inspect unresolved operations during backoff.
	manual, err := DueSeatUsage(ctx, 701)
	require.NoError(t, err)
	require.Len(t, manual, 1)
	require.Len(t, manual[0].Attempts, 2)
	manual, err = DueSeatUsage(ctx, 702)
	require.NoError(t, err)
	require.Empty(t, manual)
}
