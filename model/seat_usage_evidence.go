package model

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// No customer API keys, payloads, service tokens, URLs or raw provider replies.
// TokenID identifies the CP seat segment, including after a transfer replaces
// the key row. UserID, SeatGroup, TokenIdentity and Binding cannot be remapped.
type SeatUsageAttempt struct {
	ID                         string `gorm:"size:32;primaryKey"`
	OperationID                string `gorm:"size:64;uniqueIndex:uidx_usage_dispatch"`
	DispatchVersion            int64  `gorm:"uniqueIndex:uidx_usage_dispatch"`
	UserID                     int    `gorm:"index:idx_usage_user_due"`
	TokenID, ChannelID         int
	APIKeyID                   int64
	TokenIdentity, Binding     string `gorm:"size:64"`
	SubscriptionID             int
	SeatGroup                  string `gorm:"size:64"`
	RequestID, C2RequestID     string `gorm:"size:80"`
	ModelName, UpstreamModel   string `gorm:"size:255"`
	Protocol                   string `gorm:"size:24"`
	Price                      string `gorm:"type:text"`
	PriceDigest, ReceiptDigest string `gorm:"size:64"`
	Disposition                string `gorm:"size:32"`
	CheckCount                 int
	DueAt                      int64 `gorm:"index;index:idx_usage_user_due"`
	CreatedAt                  int64
}

func RegisterSeatUsageAttempt(ctx context.Context, a SeatUsageAttempt) error {
	if len(a.ID) != 32 || a.ChannelID <= 0 || a.APIKeyID <= 0 || a.Price == "" || a.RequestID == "" || a.ModelName == "" || a.UpstreamModel == "" || len(a.UpstreamModel) > 255 || a.Protocol == "" || len(a.Binding) != 64 {
		return ErrWalletConflict
	}
	return mutateWallet(ctx, a.OperationID, func(tx *gorm.DB, op *SeatWalletOperation, user *User) error {
		if op.State != WalletDispatching || op.UserID != a.UserID || op.TokenID != a.TokenID || op.RequestID != a.RequestID || op.ModelName != a.ModelName || op.ChannelID != a.ChannelID || user.Group != op.SeatGroup || a.SeatGroup != op.SeatGroup || op.TokenIdentity == "" {
			return ErrWalletConflict
		}
		a.TokenIdentity, a.DispatchVersion = op.TokenIdentity, op.Version
		a.PriceDigest = digest139(a.Price)
		a.Disposition = "awaiting"
		a.DueAt = time.Now().Unix()
		return tx.Create(&a).Error
	})
}

func CaptureC2RequestID(ctx context.Context, id, c2id string) error {
	return walletTx(ctx, func(tx *gorm.DB) error {
		res := tx.Model(&SeatUsageAttempt{}).Where("id = ? AND c2_request_id = ?", id, "").UpdateColumn("c2_request_id", c2id)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return ErrWalletConflict
		}
		return nil
	})
}

type SeatUsageBatch struct {
	Wallet   SeatWalletOperation
	Attempts []SeatUsageAttempt
}

// First checks and backoff have independent attempt budgets. A positive
// userID remains the existing pre-reset priority path, regardless of backoff.
func DueSeatUsage(ctx context.Context, userID int) ([]SeatUsageBatch, error) {
	return dueSeatUsage(ctx, userID, false)
}
func RetrySeatUsage(ctx context.Context) ([]SeatUsageBatch, error) {
	return dueSeatUsage(ctx, 0, true)
}

func dueSeatUsage(ctx context.Context, userID int, retry bool) ([]SeatUsageBatch, error) {
	db, err := walletDB(ctx)
	if err != nil {
		return nil, err
	}
	q := db.Where("seat_usage_attempts.due_at > 0 AND seat_usage_attempts.due_at <= ?", time.Now().Unix())
	if userID > 0 {
		q = db.Where("user_id = ? AND due_at > 0 AND operation_id IN (?)", userID, db.Model(&SeatWalletOperation{}).Select("id").Where("user_id = ? AND state IN ?", userID, []string{WalletDispatching, WalletUnknown, WalletAccepted}))
	} else if retry {
		q = q.Where("check_count > 0")
	} else {
		q = q.Where("check_count = 0")
	}
	// Fetch metadata first; never page an operation's attempts across C2 calls.
	// Avoid an extra two round trips per pending transaction on the remote DB.
	const limit = 100
	var due []SeatUsageAttempt
	// Order before LIMIT on both lanes so old settled proof checks
	// cannot displace newly due unresolved operations.
	if userID == 0 {
		q = q.Joins("JOIN seat_wallet_operations AS wallet ON wallet.id = seat_usage_attempts.operation_id").
			Order("CASE WHEN wallet.state = 'unknown' THEN 0 WHEN wallet.state IN ('dispatching','accepted','reserved') THEN 1 ELSE 2 END")
	}
	if err = q.Select("seat_usage_attempts.operation_id").Order("seat_usage_attempts.due_at ASC,seat_usage_attempts.id ASC").Limit(limit).Find(&due).Error; err != nil || len(due) == 0 {
		return nil, err
	}
	ids := make([]string, 0, len(due))
	seen := make(map[string]bool)
	for _, r := range due {
		if !seen[r.OperationID] {
			ids = append(ids, r.OperationID)
			seen[r.OperationID] = true
		}
	}
	var ops []SeatWalletOperation
	if err = db.Where("id IN ?", ids).Find(&ops).Error; err != nil {
		return nil, err
	}
	wallets := make(map[string]SeatWalletOperation, len(ops))
	for _, op := range ops {
		if !usageInFlight(&op) {
			wallets[op.ID] = op
		}
	}
	var sizes []struct {
		OperationID string
		N           int
		MinChecks   int
	}
	if err = db.Model(&SeatUsageAttempt{}).Where("operation_id IN ?", ids).
		Select("operation_id, COUNT(*) as n, MIN(check_count) as min_checks").Group("operation_id").Scan(&sizes).Error; err != nil {
		return nil, err
	}
	counts := make(map[string]int)
	for _, r := range sizes {
		if userID == 0 && retry != (r.MinChecks > 0) {
			continue
		}
		counts[r.OperationID] = r.N
	}
	budget := limit
	selected := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, ok := wallets[id]; !ok || counts[id] == 0 || counts[id] > budget {
			continue
		}
		budget -= counts[id]
		selected = append(selected, id)
	}
	if len(selected) == 0 {
		return nil, nil
	}
	var attempts []SeatUsageAttempt
	if err = db.Where("operation_id IN ?", selected).Order("operation_id ASC,dispatch_version ASC").Limit(limit + 1).Find(&attempts).Error; err != nil {
		return nil, err
	}
	if len(attempts) > limit {
		return nil, ErrWalletBusy
	}
	groups := make(map[string][]SeatUsageAttempt, len(selected))
	for _, a := range attempts {
		groups[a.OperationID] = append(groups[a.OperationID], a)
	}
	result := make([]SeatUsageBatch, 0, len(selected))
	for _, id := range selected {
		if len(groups[id]) != counts[id] {
			continue
		}
		result = append(result, SeatUsageBatch{Wallet: wallets[id], Attempts: groups[id]})
	}
	return result, nil
}

func usageInFlight(op *SeatWalletOperation) bool {
	return (op.State == WalletDispatching || op.State == WalletAccepted || op.State == WalletReserved) && seatActive(op.UserID)
}

type SeatUsageDecision struct {
	Archive     string
	Cancel      *CancelDecision
	Disposition string
	Digest      string
	Entry       Log
}

func (a SeatUsageAttempt) matches(op *SeatWalletOperation) bool {
	return a.UserID == op.UserID && a.TokenID == op.TokenID && a.TokenIdentity != "" && a.TokenIdentity == op.TokenIdentity &&
		a.ModelName == op.ModelName && a.SeatGroup == op.SeatGroup && a.RequestID == op.RequestID && a.PriceDigest == digest139(a.Price)
}

// Validate everything a second time under the original user/operation locks.
// Both normal and manual settlement use the same posting function. Audit
// shadow comparisons and the evidence digest commit with the disposition.
func CommitSeatUsage(ctx context.Context, b SeatUsageBatch, d SeatUsageDecision, automatic bool) error {
	if len(b.Attempts) == 0 || len(d.Digest) != 64 || resetWriter() == 0 {
		return ErrWalletUnavailable
	}
	var outcome string
	err := mutateWallet(ctx, b.Wallet.ID, func(tx *gorm.DB, op *SeatWalletOperation, user *User) error {
		if op.Version != b.Wallet.Version || op.State != b.Wallet.State || usageInFlight(op) {
			return ErrWalletBusy
		}
		if _, err := settlementToken(tx, op, user, false); err != nil {
			return err
		}
		var attempts []SeatUsageAttempt
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("operation_id = ?", op.ID).Order("dispatch_version ASC").Limit(101).Find(&attempts).Error; err != nil {
			return err
		}
		if len(attempts) != len(b.Attempts) {
			return ErrWalletConflict
		}
		for i, a := range attempts {
			if a != b.Attempts[i] || !a.matches(op) {
				return ErrWalletConflict
			}
		}
		var dispatches int64
		if err := tx.Model(&SeatWalletEvent{}).Where("operation_id = ? AND action = ?", op.ID, WalletDispatching).Count(&dispatches).Error; err != nil {
			return err
		}
		// Once a cancellation has been recorded, only a fully priced,
		// authoritative completion can move money. Repeated 499s, absence of
		// evidence and contradictory no-forward reports must not waive it.
		if len(attempts) == 1 && (attempts[0].Disposition == CancelAwaitUsage || attempts[0].Disposition == CancelReview) && (d.Disposition != WalletSettled || !automatic) {
			if attempts[0].Disposition == CancelReview || !automatic || attempts[0].DueAt <= 0 {
				return nil
			}
			if err := scheduleCancelProof(tx, attempts[0], attempts[0].ReceiptDigest, time.Now().Unix(), false); err != nil {
				return err
			}
			return AssertWriterLease(tx)
		}
		if automatic && d.Archive != "" && d.Cancel == nil && d.Disposition == "pending" && len(attempts) == int(dispatches) && archiveDue(op) {
			if err := archiveLocked(tx, op, user, d.Archive); err != nil {
				return err
			}
			outcome = d.Archive
		}
		if d.Cancel != nil {
			if !automatic || dispatches != 1 || len(attempts) != 1 {
				return ErrWalletConflict
			}
			var err error
			outcome, err = commitCancel(tx, op, user, attempts[0], d)
			return err
		}
		disposition := d.Disposition
		due := time.Now().Add(time.Duration(min(1<<min(max(attempts[0].CheckCount, 0), 5), 30)) * time.Minute).Unix()
		if dispatches != int64(len(attempts)) || op.TaskRef != "" {
			disposition = "ambiguous"
		}
		if disposition == WalletRefunded || disposition == WalletSettled {
			if op.State == WalletSettled || op.State == WalletRefunded {
				due = 0
				if op.State == disposition && op.ActualQuota == d.Entry.Quota {
					disposition = "matched"
				} else {
					disposition = "audit_difference"
				}
			} else if !automatic {
				disposition = "shadow_" + disposition
			} else if op.State == WalletUnknown || op.State == WalletDispatching || op.State == WalletAccepted {
				if op.LogID != 0 || op.TaskRef != "" || op.Adjustment != "" || d.Entry.Quota < 0 || d.Entry.Quota > MaxSeatWalletOperationQuota ||
					(disposition == WalletRefunded && d.Entry.Quota != 0) || (disposition == WalletSettled && (d.Entry.Quota <= 0 || d.Entry.ModelName != op.ModelName || d.Entry.ChannelId != op.ChannelID)) {
					return ErrWalletConflict
				}
				var existing Log
				err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("user_id = ? AND type = ? AND request_id = ?", user.Id, LogTypeConsume, op.RequestID).Select("id").Take(&existing).Error
				if err == nil {
					return ErrWalletConflict
				}
				if !errors.Is(err, gorm.ErrRecordNotFound) {
					return err
				}
				if err = postWalletFinal(tx, op, user, disposition, d.Entry.Quota, &d.Entry, false, true); err != nil {
					return err
				}
				due = 0
			} else {
				disposition = "ambiguous"
			}
		}
		if outcome != "" {
			disposition, due = outcome, 0
		} else if automatic && disposition == "pending" {
			due = min(due, max(time.Now().Unix()+1, op.CreatedAt+archiveAge()))
		}
		res := tx.Model(&SeatUsageAttempt{}).Where("operation_id = ?", op.ID).Updates(map[string]any{
			"disposition": disposition, "receipt_digest": d.Digest, "due_at": due, "check_count": gorm.Expr("check_count + 1")})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != int64(len(attempts)) {
			return ErrWalletConflict
		}
		return AssertWriterLease(tx)
	})
	if err == nil && outcome != "" {
		if isArchive(outcome) {
			reportArchive(ctx, outcome)
		} else {
			reportCancel(ctx, outcome)
		}
	}
	return err
}
