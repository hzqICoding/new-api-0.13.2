package model

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// MidjourneyWalletTask links one posted charge pending its final outcome to
// the local task. A missing or mismatched row remains in the wallet audit.
type MidjourneyWalletTask struct {
	OperationID string
	Task        *Midjourney
}

func midjourneyTaskID(ref string) int {
	raw, ok := strings.CutPrefix(ref, "mj:")
	id, err := strconv.Atoi(raw)
	if !ok || err != nil || id <= 0 || raw != strconv.Itoa(id) {
		return 0
	}
	return id
}

func ListMidjourneyWalletTasks(ctx context.Context, after string, limit int) ([]MidjourneyWalletTask, error) {
	if !HasSeatWalletLedger(DB) {
		return nil, nil
	}
	db, err := walletDB(ctx)
	if err != nil {
		return nil, err
	}
	var ops []SeatWalletOperation
	if err := db.Select("id", "user_id", "channel_id", "task_ref").
		Where("id > ? AND state = ? AND task_ref LIKE ? AND COALESCE(adjustment, '') = ''", after, WalletSettled, "mj:%").
		Order("id").Limit(limit).Find(&ops).Error; err != nil || len(ops) == 0 {
		return nil, err
	}
	var ids []int
	for _, op := range ops {
		if id := midjourneyTaskID(op.TaskRef); id != 0 {
			ids = append(ids, id)
		}
	}
	var rows []*Midjourney
	if len(ids) > 0 {
		if err := db.Where("id IN ?", ids).Find(&rows).Error; err != nil {
			return nil, err
		}
	}
	byID := make(map[int]*Midjourney, len(rows))
	for _, row := range rows {
		byID[row.Id] = row
	}
	tasks := make([]MidjourneyWalletTask, 0, len(ops))
	for _, op := range ops {
		task := MidjourneyWalletTask{OperationID: op.ID}
		if row := byID[midjourneyTaskID(op.TaskRef)]; row != nil && row.UserId == op.UserID && row.ChannelId == op.ChannelID {
			task.Task = row
		}
		tasks = append(tasks, task)
	}
	return tasks, nil
}

// Use the local row ID because provider task IDs can collide across channels.
func findMidjourneySeatWallet(ctx context.Context, row *Midjourney) (SeatWalletOperation, bool, error) {
	if !HasSeatWalletLedger(DB) {
		return SeatWalletOperation{}, false, nil
	}
	db, err := walletDB(ctx)
	if err != nil {
		return SeatWalletOperation{}, true, err
	}
	ref := fmt.Sprintf("mj:%d", row.Id)
	var ops []SeatWalletOperation
	if err := db.Select("id", "task_ref", "channel_id", "state", "actual_quota", "adjustment").
		Where("task_ref = ? AND user_id = ?", ref, row.UserId).Limit(2).Find(&ops).Error; err != nil {
		return SeatWalletOperation{}, true, err
	}
	if len(ops) == 0 {
		return SeatWalletOperation{}, false, nil
	}
	op := ops[0]
	if len(ops) != 1 || op.ChannelID != row.ChannelId || op.State != WalletSettled {
		return SeatWalletOperation{}, true, ErrWalletConflict
	}
	return op, true, nil
}

func FinalizeMidjourneySeatWallet(ctx context.Context, row *Midjourney, refund bool) (bool, error) {
	op, handled, err := findMidjourneySeatWallet(ctx, row)
	if err != nil || !handled {
		return handled, err
	}
	target := row.Quota
	if refund {
		target = 0
	}
	return true, AdjustSeatWallet(ctx, op.ID, "task", op.TaskRef, target, Log{Content: "Midjourney task outcome"})
}

// ReconcileMidjourneySeatWallet closes a confirmed task at the original
// posted price or refunds a confirmed failure. Only the ledger can identify
// a charge, and the final adjustment uses an absolute, idempotent target.
func ReconcileMidjourneySeatWallet(ctx context.Context, row *Midjourney) (bool, error) {
	op, handled, err := findMidjourneySeatWallet(ctx, row)
	if err != nil || !handled || op.Adjustment != "" || !row.TerminalOutcome() {
		return handled, err
	}
	target := op.ActualQuota
	if row.Status == MidjourneyFailure {
		target = 0
	}
	return true, AdjustSeatWallet(ctx, op.ID, "task", op.TaskRef, target, Log{Content: "Midjourney task outcome"})
}
