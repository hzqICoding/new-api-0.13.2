package model

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
)

// AdjustSeatWallet applies one terminal task correction, or a separate
// violation fee after a confirmed refund. The target is absolute: a retry
// cannot apply a delta to an already adjusted amount.
func AdjustSeatWallet(ctx context.Context, id, kind, taskRef string, target int, entry Log) error {
	if target < 0 || target > MaxSeatWalletOperationQuota {
		return ErrWalletConflict
	}
	return mutateWallet(ctx, id, func(tx *gorm.DB, op *SeatWalletOperation, user *User) error {
		if kind == "manual_task" {
			kind, taskRef = "task", op.TaskRef
		}
		switch kind {
		case "task":
			if op.State != WalletSettled || op.TaskRef == "" || op.TaskRef != taskRef {
				return ErrWalletConflict
			}
		case "violation":
			if op.State != WalletRefunded || target <= 0 || taskRef != "" {
				return ErrWalletConflict
			}
		default:
			return ErrWalletConflict
		}
		if op.Adjustment != "" {
			if op.Adjustment == kind && op.AdjustedQuota == target {
				return nil
			}
			return ErrWalletConflict
		}
		delta := target - op.ActualQuota
		if delta != 0 {
			if err := postSeatWallet(tx, op, user, delta, false); err != nil {
				return err
			}
			entry.Id = 0
			entry.Type, entry.Quota = LogTypeConsume, delta
			if delta < 0 {
				entry.Type, entry.Quota = LogTypeRefund, -delta
			}
			entry.UserId, entry.Username, entry.TokenId = user.Id, user.Username, op.TokenID
			entry.Group, entry.ChannelId, entry.RequestId = op.SeatGroup, op.ChannelID, op.RequestID
			if entry.ModelName == "" {
				entry.ModelName = op.ModelName
			}
			entry.CreatedAt = time.Now().Unix()
			if cycleLedgerEnabled() && op.CreatedAt > 0 {
				entry.CreatedAt = op.CreatedAt
				if op.IsolatedAt > 0 && entry.CreatedAt >= op.IsolatedAt {
					entry.CreatedAt = op.IsolatedAt - 1
				}
			}
			if err := writeWalletLog(tx, user, &entry); err != nil {
				return err
			}
			op.AdjustmentLogID = entry.Id
		}
		if rowID, ok := strings.CutPrefix(op.TaskRef, "task:"); ok {
			id, err := strconv.ParseInt(rowID, 10, 64)
			if err != nil || id <= 0 {
				return ErrWalletConflict
			}
			if err := tx.Model(&Task{}).Where("id = ? AND user_id = ?", id, op.UserID).UpdateColumn("quota", target).Error; err != nil {
				return err
			}
		}
		op.Adjustment, op.AdjustedQuota = kind, target
		return persistWallet(tx, op, kind, delta, op.AdjustmentLogID)
	})
}

// Use the local row ID, never a vendor task ID that can collide between
// channels. Legacy tasks without a wallet receipt retain their old path.
func FinalizeMidjourneySeatWallet(ctx context.Context, row *Midjourney, refund bool) (bool, error) {
	if !HasSeatWalletLedger(DB) {
		return false, nil
	}
	db, err := walletDB(ctx)
	if err != nil {
		return true, err
	}
	ref := fmt.Sprintf("mj:%d", row.Id)
	var op SeatWalletOperation
	err = db.Select("id").Take(&op, "task_ref = ? AND user_id = ?", ref, row.UserId).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return false, nil
	}
	if err != nil {
		return true, err
	}
	target := row.Quota
	if refund {
		target = 0
	}
	return true, AdjustSeatWallet(ctx, op.ID, "task", ref, target, Log{Content: "Midjourney task outcome"})
}
