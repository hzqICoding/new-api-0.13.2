package model

import (
	"fmt"

	"gorm.io/gorm"
)

func seatTransferPendingTask(tx *gorm.DB, userID int) (bool, error) {
	var count int64
	if err := tx.Model(&Task{}).Where("user_id = ? AND COALESCE(status, '') NOT IN ?", userID, []TaskStatus{TaskStatusSuccess, TaskStatusFailure}).Count(&count).Error; err != nil || count != 0 {
		return count != 0, err
	}
	if err := tx.Model(&Midjourney{}).Where("user_id = ? AND (COALESCE(status, '') NOT IN ? OR (COALESCE(progress, '') <> ? AND (status <> ? OR COALESCE(finish_time, 0) <= 0)))",
		userID, []string{"SUCCESS", "FAILURE"}, "100%", "FAILURE").Count(&count).Error; err != nil || count != 0 {
		return count != 0, err
	}
	var incompleteProgress []Midjourney
	if err := tx.Select("id").Where("user_id = ? AND status = ? AND COALESCE(progress, '') <> ? AND COALESCE(quota, 0) <> 0",
		userID, "FAILURE", "100%").Find(&incompleteProgress).Error; err != nil {
		return false, err
	}
	if !HasSeatWalletLedger(tx) {
		return len(incompleteProgress) != 0, nil
	}
	// A verified terminal outcome can have stale progress. A task that was
	// charged still needs its final wallet adjustment before the seat moves.
	if err := tx.Model(&SeatWalletOperation{}).Where("user_id = ? AND isolated_at = 0 AND task_ref <> '' AND (state NOT IN ? OR (state = ? AND COALESCE(adjustment, '') <> ?))",
		userID, []string{WalletSettled, WalletRefunded}, WalletSettled, "task").Count(&count).Error; err != nil || count != 0 {
		return count != 0, err
	}
	for _, row := range incompleteProgress {
		if err := tx.Model(&SeatWalletOperation{}).Where("user_id = ? AND task_ref = ? AND (isolated_at > 0 OR (state = ? AND adjustment = ? AND adjusted_quota = 0))",
			userID, fmt.Sprintf("mj:%d", row.Id), WalletSettled, "task").Count(&count).Error; err != nil || count != 1 {
			return count != 1, err
		}
	}
	return false, nil
}
