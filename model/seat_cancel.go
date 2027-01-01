package model

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Only the reviewed migration command creates this table. A receipt shares
// the wallet transaction, is immutable, and survives process restarts.
type SeatCancelReceipt struct {
	OperationID       string `gorm:"size:64;primaryKey"`
	UserID            int    `gorm:"index:idx_cancel_budget,priority:1"`
	CreatedAt         int64  `gorm:"index:idx_cancel_budget,priority:2"`
	OutputEstimate    int64
	ReasoningEstimate int64
	EvidenceDigest    string `gorm:"size:64"`
	Source            string `gorm:"size:24"`
	Outcome           string `gorm:"size:32"`
}

const (
	// Historical outcome only. Never mint a waiver from an estimate.
	CancelWaived                = "cancel499_waived"
	CancelAwaitUsage            = "cancel499_unpriced"
	CancelHoldReleased          = "cancel499_release_hold"
	CancelReview                = "cancel499_review"
	LegacyStaticMaxTokens int64 = 300
	CancelStartMS         int64 = 1798660220807
)

type CancelBudget struct {
	Enabled    bool  `json:"enabled"`
	MaxTokens  int64 `json:"max_tokens"`
	HourCount  int   `json:"hour_count"`
	DayCount   int   `json:"day_count"`
	HourTokens int64 `json:"hour_tokens"`
	DayTokens  int64 `json:"day_tokens"`
}

func (p CancelBudget) Valid() bool {
	return p.Enabled && p.MaxTokens > 0 && p.MaxTokens <= 100000 && p.HourCount > 0 && p.DayCount >= p.HourCount && p.DayCount <= 10000 && p.HourTokens > 0 && p.DayTokens >= p.HourTokens && p.DayTokens <= 1000000000
}

type CancelDecision struct {
	Source                string
	Output, Reasoning     int64
	StartedMS, FinishedMS int64
	Budget                CancelBudget
}

var cancelStats struct{ waived, large, frequent, volume, unpriced atomic.Uint64 }

func Cancel499Stats() map[string]uint64 {
	return map[string]uint64{"unpriced": cancelStats.unpriced.Load(), "waived": cancelStats.waived.Load(), "single_limit": cancelStats.large.Load(), "frequency_limit": cancelStats.frequent.Load(), "token_budget": cancelStats.volume.Load()}
}
func reportCancel(ctx context.Context, outcome string) {
	msg := "[seat_wallet] component=cancel499 event=" + outcome
	if outcome != CancelWaived {
		cancelStats.unpriced.Add(1)
	}
	switch outcome {
	case CancelAwaitUsage:
		logger.LogInfo(ctx, msg)
		return
	case CancelWaived:
		cancelStats.waived.Add(1)
		logger.LogInfo(ctx, msg)
		return
	case "single_limit":
		cancelStats.large.Add(1)
	case "frequency_limit":
		cancelStats.frequent.Add(1)
	case "token_budget":
		cancelStats.volume.Add(1)
	default:
		return
	}
	logger.LogWarn(ctx, msg+" disposition=review")
}

// The user row is already locked by mutateWallet. A locking (current)
// read here is essential even after that lock under MySQL repeatable read.
func cancelOutcome(tx *gorm.DB, uid int, now int64, c *CancelDecision) (string, error) {
	p := c.Budget
	total := c.Output + c.Reasoning
	if total > p.MaxTokens {
		return "single_limit", nil
	}
	var prior []SeatCancelReceipt
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("user_id = ? AND created_at > ? AND outcome IN ?", uid, now-86400, []string{CancelWaived, CancelAwaitUsage, "single_limit", "frequency_limit", "token_budget"}).Order("created_at DESC").Limit(p.DayCount).Find(&prior).Error
	if err != nil {
		return "", err
	}
	var hour int
	h, d := total, total
	for _, v := range prior {
		n := v.OutputEstimate + v.ReasoningEstimate
		if v.CreatedAt > now-3600 {
			hour++
			h += n
		}
		d += n
	}
	if hour >= p.HourCount || len(prior) >= p.DayCount {
		return "frequency_limit", nil
	}
	if h > p.HourTokens || d > p.DayTokens {
		return "token_budget", nil
	}
	return CancelAwaitUsage, nil
}

// A sealed downstream cancellation can outlive the handler or the
// process. Age alone is never sufficient evidence for a balance change.
func CanReviewCancellation(op *SeatWalletOperation, now time.Time) bool {
	switch op.State {
	case WalletUnknown:
		return true
	case WalletDispatching, WalletAccepted:
		last := max(op.CreatedAt, op.UpdatedAt)
		return last > 0 && last <= now.Unix()-900 && !seatActive(op.UserID)
	}
	return false
}

func commitCancel(tx *gorm.DB, op *SeatWalletOperation, user *User, a SeatUsageAttempt, d SeatUsageDecision) (string, error) {
	c := d.Cancel
	var frozen struct {
		Automatic, ExtraMeters bool
		Version                int
		ExtraMeterReason       string
		ImageDeclared          bool
		WebSearch              *struct{ Price *float64 }
	}
	now := time.Now()
	if op.ReservedQuota > MaxSeatWalletOperationQuota || !c.Budget.Valid() || (c.Source != "stream_499_v1" && c.Source != "legacy_usage_499") ||
		c.Output < 0 || c.Reasoning < 0 || c.Output > 1<<40 || c.Reasoning > 1<<40 ||
		c.StartedMS < CancelStartMS || c.FinishedMS < c.StartedMS || now.UnixMilli()-c.FinishedMS < 300000 ||
		common.UnmarshalJsonStr(a.Price, &frozen) != nil || !frozen.Automatic || frozen.Version != 1 || frozen.ExtraMeters || frozen.ExtraMeterReason != "" ||
		!CanReviewCancellation(op, now) || op.TaskRef != "" || op.Adjustment != "" || op.AdjustmentLogID != 0 || op.AdjustedQuota != 0 || op.LogID != 0 || op.ActualQuota != 0 || op.ReservedQuota < 0 || op.ChannelID != a.ChannelID ||
		op.RequestID == "" || a.DueAt <= 0 || d.Entry.Quota != 0 || d.Disposition != CancelAwaitUsage {
		return "", ErrWalletConflict
	}
	// Work on a private policy copy. Concurrent foreground and periodic
	// checks can share the same decision and must not mutate each other.
	bounded := *c
	if c.Source == "legacy_usage_499" {
		if a.Protocol != "responses" || frozen.WebSearch != nil && (frozen.WebSearch.Price == nil || *frozen.WebSearch.Price < 0) {
			return "", ErrWalletConflict
		}
		if frozen.WebSearch != nil || frozen.ImageDeclared {
			bounded.Budget.MaxTokens = min(c.Budget.MaxTokens, LegacyStaticMaxTokens)
		}
	}
	var existing Log
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").Where("user_id = ? AND type = ? AND request_id = ?", op.UserID, LogTypeConsume, op.RequestID).Take(&existing).Error
	if err == nil {
		return "", ErrWalletConflict
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return "", err
	}
	outcome, err := cancelOutcome(tx, op.UserID, now.Unix(), &bounded)
	if err != nil {
		return "", err
	}
	receipt := SeatCancelReceipt{OperationID: op.ID, UserID: op.UserID, CreatedAt: now.Unix(), OutputEstimate: c.Output, ReasoningEstimate: c.Reasoning, Source: c.Source, Outcome: outcome, EvidenceDigest: d.Digest}
	if err := tx.Create(&receipt).Error; err != nil {
		return "", err
	}
	// The exact operation, dispatch count, evidence and version have
	// been checked under lock. Persist the state transition and release in
	// the same transaction without inventing a successful settlement.
	op.State = WalletUnknown
	if err := releaseCancelHold(tx, op, user); err != nil {
		return "", err
	}
	if err := scheduleCancelProof(tx, a, d.Digest, now.Unix(), true); err != nil {
		return "", err
	}
	return outcome, AssertWriterLease(tx)
}

// A downstream disconnect is neither a provider usage receipt nor proof
// that the request was free. Release the hold exactly once, preserving
// unknown and the immutable cancellation evidence for later settlement.
func releaseCancelHold(tx *gorm.DB, op *SeatWalletOperation, u *User) error {
	if op.State != WalletUnknown || op.ActualQuota != 0 || op.LogID != 0 || op.Adjustment != "" || op.TaskRef != "" || op.ReservedQuota < 0 || op.ReservedQuota > MaxSeatWalletOperationQuota {
		return ErrWalletConflict
	}
	held := op.ReservedQuota
	if err := postSeatWallet(tx, op, u, -held, false); err != nil {
		return err
	}
	op.ReservedQuota = 0
	return persistWallet(tx, op, CancelHoldReleased, -held, 0)
}

// Bound retries independently of earlier pending checks. The final audit
// row is not a terminal refund and cannot re-enter orphan waivers.
func scheduleCancelProof(tx *gorm.DB, a SeatUsageAttempt, proof string, now int64, first bool) error {
	due := int64(0)
	if first {
		due = now + 120
	} else if a.CreatedAt > 0 && now-a.CreatedAt < 3600 {
		due = now + 900
	}
	res := tx.Model(&SeatUsageAttempt{}).Where("id=? AND operation_id=? AND disposition=? AND due_at=?", a.ID, a.OperationID, a.Disposition, a.DueAt).
		Updates(map[string]any{"due_at": due, "disposition": CancelAwaitUsage, "receipt_digest": proof, "check_count": gorm.Expr("check_count + 1")})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return fmt.Errorf("cancel receipt: %w", ErrWalletConflict)
	}
	return nil
}
