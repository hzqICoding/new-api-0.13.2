package model

import (
	"context"
	"errors"
	"os"
	"strconv"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	ArchiveImage    = "archived_image_call"
	ArchiveMeter    = "archived_extra_meter"
	ArchiveUnsealed = "archived_unsealed"
	ArchiveTier     = "archived_tier"
)

func isArchive(s string) bool {
	switch s {
	case ArchiveImage, ArchiveMeter, ArchiveUnsealed, ArchiveTier:
		return true
	}
	return false
}
func reportArchive(ctx context.Context, reason string) {
	logger.LogWarn(ctx, "[seat_wallet] component=usage event="+reason)
}
func archiveAge() int64 {
	minutes, err := strconv.Atoi(os.Getenv("NEWAPI_SEAT_ARCHIVE_MINUTES"))
	if err != nil || minutes < 1 || minutes > 43200 {
		return 900
	}
	return int64(minutes) * 60
}
func archiveDue(op *SeatWalletOperation) bool {
	return op.CreatedAt > 0 && op.CreatedAt <= time.Now().Unix()-archiveAge() && (op.State == WalletUnknown || op.State == WalletDispatching || op.State == WalletAccepted)
}

// Never use archival to overwrite actual usage or a task adjustment.
func archiveLocked(tx *gorm.DB, op *SeatWalletOperation, u *User, reason string) error {
	if !archiveDue(op) || !isArchive(reason) || usageInFlight(op) || op.TaskRef != "" || op.Adjustment != "" || op.LogID != 0 || op.ActualQuota != 0 || op.AdjustmentLogID != 0 || op.ReservedQuota < 0 || op.ReservedQuota > MaxSeatWalletOperationQuota || op.RequestID == "" || op.TokenIdentity == "" {
		return ErrWalletConflict
	}
	var log Log
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").Where("user_id=? AND type=? AND request_id=?", u.Id, LogTypeConsume, op.RequestID).Take(&log).Error
	if err == nil {
		return ErrWalletConflict
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if err := postSeatWallet(tx, op, u, -op.ReservedQuota, false); err != nil {
		return err
	}
	op.State = WalletRefunded
	return persistWallet(tx, op, reason, -op.ReservedQuota, 0)
}

// Separate lane for pre-existing review receipts (already due_at=0) and
// interrupted dispatches which never reached attempt registration.
func ArchiveSeatOrphans(ctx context.Context, users map[string]string, channels map[string]int64) error {
	if resetWriter() == 0 {
		return ErrWriterUnavailable
	}
	db, err := walletDB(ctx)
	if err != nil {
		return err
	}
	var ids, chs []int
	for k := range users {
		if id, e := strconv.Atoi(k); e == nil && id > 0 {
			ids = append(ids, id)
		}
	}
	for k := range channels {
		if id, e := strconv.Atoi(k); e == nil && id > 0 {
			chs = append(chs, id)
		}
	}
	if len(ids) == 0 || len(chs) == 0 {
		return nil
	}
	var rows []SeatWalletOperation
	q := db.Where("user_id IN ? AND channel_id IN ? AND state IN ? AND created_at > 0 AND created_at <= ? AND task_ref = ''", ids, chs, []string{WalletUnknown, WalletAccepted, WalletDispatching}, time.Now().Unix()-archiveAge()).
		Where("NOT EXISTS (SELECT 1 FROM seat_usage_attempts a WHERE a.operation_id=seat_wallet_operations.id AND a.disposition<>?)", CancelReview)
	if err = q.Order("created_at,id").Limit(100).Find(&rows).Error; err != nil {
		return err
	}
	var failed error
	for _, row := range rows {
		if seatActive(row.UserID) {
			continue
		}
		reason := ArchiveUnsealed
		err := mutateWallet(ctx, row.ID, func(tx *gorm.DB, op *SeatWalletOperation, u *User) error {
			if op.Version != row.Version || op.State != row.State || seatActive(op.UserID) || resetWriter() == 0 {
				return ErrWalletBusy
			}
			var attempts []SeatUsageAttempt
			if e := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("operation_id=?", op.ID).Find(&attempts).Error; e != nil {
				return e
			}
			if len(attempts) > 0 {
				a := attempts[0]
				if len(attempts) != 1 || a.Disposition != CancelReview || !a.matches(op) || a.Binding != users[strconv.Itoa(u.Id)] || a.APIKeyID != channels[strconv.Itoa(a.ChannelID)] {
					return ErrWalletConflict
				}
				var receipt SeatCancelReceipt
				if e := tx.Clauses(clause.Locking{Strength: "SHARE"}).Where("operation_id=? AND user_id=?", op.ID, u.Id).Take(&receipt).Error; e != nil {
					return e
				}
				if receipt.Outcome == CancelWaived || receipt.EvidenceDigest != a.ReceiptDigest {
					return ErrWalletConflict
				}
				// Old 142 review receipts may still hold funds. Preserve the
				// review and its risk classification, never force a refund.
				if e := releaseCancelHold(tx, op, u); e != nil {
					return e
				}
				reason = CancelAwaitUsage
				if e := scheduleCancelProof(tx, a, a.ReceiptDigest, time.Now().Unix(), true); e != nil {
					return e
				}
				return AssertWriterLease(tx)
			} else {
				// Synthetic audit record, deliberately not queryable as C2 evidence.
				a := SeatUsageAttempt{ID: common.GetUUID(), OperationID: op.ID, DispatchVersion: op.Version, UserID: u.Id, TokenID: op.TokenID, TokenIdentity: op.TokenIdentity, ChannelID: op.ChannelID, SeatGroup: op.SeatGroup, RequestID: op.RequestID, ModelName: op.ModelName, Disposition: reason}
				if e := tx.Create(&a).Error; e != nil {
					return e
				}
			}
			if e := archiveLocked(tx, op, u, reason); e != nil {
				return e
			}
			return AssertWriterLease(tx)
		})
		if err != nil {
			failed = err
		} else {
			reportArchive(ctx, reason)
		}
	}
	return failed
}
