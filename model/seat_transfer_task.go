package model

import (
	"fmt"
	"slices"

	"gorm.io/gorm"
)

func seatTransferPendingTask(tx *gorm.DB, userID int) (bool, error) {
	var count int64
	if err := tx.Model(&Task{}).Where("user_id = ? AND COALESCE(status, '') NOT IN ?", userID, []TaskStatus{TaskStatusSuccess, TaskStatusFailure}).Count(&count).Error; err != nil || count != 0 {
		return count != 0, err
	}
	wallet := HasSeatWalletLedger(tx)
	historical, blocked, err := seatTransferMidjourneyWallet(tx, userID, wallet)
	if err != nil || blocked {
		return blocked, err
	}

	var tasks []Midjourney
	if err := tx.Select("id", "channel_id", "mj_id", "quota", "status", "finish_time", "fail_reason").
		Where("user_id = ? AND COALESCE(status, '') <> ? AND (COALESCE(status, '') <> ? OR COALESCE(progress, '') <> ?)",
			userID, MidjourneySuccess, MidjourneyFailure, "100%").Find(&tasks).Error; err != nil {
		return false, err
	}
	for _, task := range tasks {
		if historical[task.Id] == task.ChannelId && historical[task.Id] != 0 {
			continue
		}
		if task.Status == MidjourneyUnknown && task.MjId == "" && task.Quota == 0 {
			continue
		}
		if !task.TerminalOutcome() {
			return true, nil
		}
		if task.Quota == 0 {
			continue
		}
		if !wallet {
			return true, nil
		}
		if err := tx.Model(&SeatWalletOperation{}).Where("user_id = ? AND task_ref = ? AND (isolated_at > 0 OR (state = ? AND adjustment = ? AND adjusted_quota = 0))",
			userID, fmt.Sprintf("mj:%d", task.Id), WalletSettled, "task").Count(&count).Error; err != nil || count != 1 {
			return count != 1, err
		}
	}
	return false, nil
}

func seatTransferMidjourneyWallet(tx *gorm.DB, userID int, wallet bool) (map[int]int, bool, error) {
	if !wallet {
		return nil, false, nil
	}
	pending := func() *gorm.DB {
		return tx.Model(&SeatWalletOperation{}).Where("user_id = ? AND task_ref <> '' AND (state NOT IN ? OR (state = ? AND COALESCE(adjustment, '') <> ?))",
			userID, []string{WalletSettled, WalletRefunded}, WalletSettled, "task")
	}
	var count int64
	if err := pending().Where("isolated_at = 0 AND task_ref NOT LIKE ?", "mj:%").Count(&count).Error; err != nil || count != 0 {
		return nil, count != 0, err
	}
	var ops []SeatWalletOperation
	if err := pending().Select("task_ref", "channel_id", "state", "log_id", "created_at", "token_id", "isolated_at").
		Where("task_ref LIKE ?", "mj:%").Find(&ops).Error; err != nil || len(ops) == 0 {
		return nil, false, err
	}
	var windows cycleWindows
	var floor int64
	if cycleLedgerEnabled() && slices.ContainsFunc(ops, func(op SeatWalletOperation) bool { return op.IsolatedAt == 0 }) {
		var err error
		windows, err = loadCycleWindows(tx, userID)
		if err != nil {
			return nil, false, err
		}
		if len(windows.Windows) == 0 {
			floor, err = legacyCycleFloor(tx, userID)
			if err != nil {
				return nil, false, err
			}
		}
	}
	// A late correction to a posted charge outside every retained window
	// cannot change the destination balance. Keep the task and its wallet
	// receipt pending for reconciliation.
	historical := make(map[int]int, len(ops))
	for _, op := range ops {
		if op.IsolatedAt == 0 {
			if op.State != WalletSettled || op.LogID <= 0 || op.CreatedAt <= 0 ||
				len(windows.Windows) == 0 && op.CreatedAt >= floor ||
				slices.ContainsFunc(windows.Windows, func(w cycleWindow) bool { return w.includes(&op) }) {
				return nil, true, nil
			}
		}
		if id := midjourneyTaskID(op.TaskRef); id > 0 {
			historical[id] = op.ChannelID
		}
	}
	return historical, false, nil
}
