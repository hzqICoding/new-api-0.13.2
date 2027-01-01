package model

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// FinalizeSeatWallet commits the receipt, money, token, statistics and
// immutable consumption log together. A duplicate commit returns success
// for the same amount, without re-emitting the log or usage counters.
func FinalizeSeatWallet(ctx context.Context, id string, actual int, log *Log) error {
	return finalizeWallet(ctx, id, WalletSettled, actual, log, false)
}

func RefundSeatWallet(ctx context.Context, id string) error {
	return finalizeWallet(ctx, id, WalletRefunded, 0, nil, false)
}

// FinalizeSeatWalletTask binds a newly accepted asynchronous task to its
// debit inside the same transaction. No orphan task can be redelivered on
// a retry after the commit acknowledgement was lost.
func FinalizeSeatWalletTask(ctx context.Context, id string, actual int, log *Log, task any) error {
	return finalizeWallet(ctx, id, WalletSettled, actual, log, false, task)
}
func finalizeWallet(ctx context.Context, id, state string, actual int, log *Log, manual bool, attachment ...any) error {
	if actual < 0 || actual > MaxSeatWalletOperationQuota {
		return ErrWalletConflict
	}
	return mutateWallet(ctx, id, func(tx *gorm.DB, op *SeatWalletOperation, user *User) error {
		return postWalletFinal(tx, op, user, state, actual, log, manual, false, attachment...)
	})
}

func postWalletFinal(tx *gorm.DB, op *SeatWalletOperation, user *User, state string, actual int, log *Log, manual, automatic bool, attachment ...any) error {
	if op.State == WalletSettled || op.State == WalletRefunded {
		if op.State == state && op.ActualQuota == actual && (log == nil || log.Quota == actual && log.ChannelId == op.ChannelID) {
			return nil
		}
		return ErrWalletConflict
	}
	if !manual && !automatic && (op.State == WalletUnknown || state == WalletRefunded && op.State != WalletReserved) {
		return ErrWalletConflict
	}
	delta := actual - op.ReservedQuota
	if err := postSeatWallet(tx, op, user, delta, false); err != nil {
		return err
	}
	if state == WalletSettled {
		if log == nil {
			log = &Log{ChannelId: op.ChannelID, ModelName: op.ModelName, Quota: actual, Content: "Reconciled wallet usage"}
		}
		if log.Quota != actual || log.ChannelId <= 0 || op.ChannelID != 0 && op.ChannelID != log.ChannelId {
			return ErrWalletConflict
		}
		entry := *log
		entry.Id = 0
		entry.Type = LogTypeConsume
		entry.UserId, entry.TokenId, entry.Group = user.Id, op.TokenID, op.SeatGroup
		entry.Username, entry.RequestId = user.Username, op.RequestID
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
		op.ChannelID, op.LogID = entry.ChannelId, entry.Id
		if len(attachment) > 0 && attachment[0] != nil {
			switch task := attachment[0].(type) {
			case *Task:
				if task.UserId != op.UserID || task.PrivateData.TokenId != op.TokenID || task.Quota != actual || task.ChannelId != op.ChannelID {
					return ErrWalletConflict
				}
				if err := tx.Create(task).Error; err != nil {
					return err
				}
				op.TaskRef = fmt.Sprintf("task:%d", task.ID)
			case *Midjourney:
				if task.UserId != op.UserID || task.ChannelId != op.ChannelID || task.Quota != actual {
					return ErrWalletConflict
				}
				if err := tx.Create(task).Error; err != nil {
					return err
				}
				op.TaskRef = fmt.Sprintf("mj:%d", task.Id)
				if task.Status == "SUCCESS" {
					op.Adjustment, op.AdjustedQuota = "task", actual
				}
			default:
				return ErrWalletConflict
			}
		}
	}
	op.State, op.ActualQuota = state, actual
	action := state
	if automatic {
		action = "evidence_v1_" + state
	} else if manual {
		action = "manual_" + state
	}
	return persistWallet(tx, op, action, delta, op.LogID)
}

func writeWalletLog(tx *gorm.DB, user *User, entry *Log) error {
	if entry.Type == LogTypeConsume {
		if common.DataExportEnabled {
			// The per-user wallet lock serializes creation for this hourly key.
			hour := entry.CreatedAt - entry.CreatedAt%3600
			var bucket QuotaData
			err := tx.Where("user_id = ? AND username = ? AND model_name = ? AND created_at = ?", user.Id, user.Username, entry.ModelName, hour).First(&bucket).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				bucket = QuotaData{UserID: user.Id, Username: user.Username, ModelName: entry.ModelName, CreatedAt: hour, Quota: entry.Quota, TokenUsed: entry.PromptTokens + entry.CompletionTokens, Count: 1}
				if err = tx.Create(&bucket).Error; err != nil {
					return err
				}
			} else if err != nil {
				return err
			} else {
				if err = tx.Model(&bucket).Updates(map[string]any{"quota": gorm.Expr("quota + ?", entry.Quota), "count": gorm.Expr("count + 1"), "token_used": gorm.Expr("token_used + ?", entry.PromptTokens+entry.CompletionTokens)}).Error; err != nil {
					return err
				}
			}
		}
		used, ok := seatTransferQuotaSum(user.UsedQuota, int64(entry.Quota))
		if !ok || user.RequestCount < 0 || user.RequestCount == math.MaxInt64 {
			return ErrWalletConflict
		}
		if err := tx.Unscoped().Model(user).Updates(map[string]any{"used_quota": used, "request_count": user.RequestCount + 1}).Error; err != nil {
			return err
		}
		if entry.Quota > 0 {
			res := tx.Model(&Channel{}).Where("id = ?", entry.ChannelId).UpdateColumn("used_quota", gorm.Expr("used_quota + ?", entry.Quota))
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected != 1 {
				return ErrWalletConflict
			}
		}
	}
	return tx.Create(entry).Error
}

type SeatWalletReport struct {
	Pending       int64 `json:"pending"`
	Unknown       int64 `json:"unknown"`
	Settled       int64 `json:"settled"`
	Refunded      int64 `json:"refunded"`
	LogMismatch   int64 `json:"log_mismatch"`
	ReservedQuota int64 `json:"reserved_quota"`
	SettledQuota  int64 `json:"settled_quota"`
}

type SeatWalletPending struct {
	RequestID     string `json:"request_id"`
	ChannelID     int    `json:"channel_id"`
	ActualQuota   int    `json:"actual_quota"`
	TaskRef       string `json:"task_ref,omitempty"`
	ID            string `json:"id"`
	State         string `json:"state"`
	UserID        int    `json:"user_id"`
	TokenID       int    `json:"token_id"`
	ReservedQuota int    `json:"reserved_quota"`
	UpdatedAt     int64  `json:"updated_at"`
}

// Pending includes posted tasks awaiting their final correction. Their
// provisional charges are already in SettledQuota. ReservedQuota includes
// only unposted payments, including unknown upstream outcomes.
func SeatWalletAudit(ctx context.Context) (SeatWalletReport, error) {
	var result SeatWalletReport
	db, err := walletDB(ctx)
	if err != nil {
		return result, err
	}
	type summary struct {
		State                                        string
		N, Reserved, Actual, Mismatches, TaskPending int64
	}
	var rows []summary
	err = db.Table("seat_wallet_operations AS w").Joins("LEFT JOIN logs AS l ON l.id = w.log_id").Joins("LEFT JOIN logs AS a ON a.id = w.adjustment_log_id").
		Select("w.state, count(*) AS n, coalesce(sum(w.reserved_quota),0) AS reserved, "+
			"sum(CASE WHEN w.task_ref <> '' AND w.adjustment = '' THEN 1 ELSE 0 END) AS task_pending, "+
			"coalesce(sum(CASE WHEN w.adjustment <> '' THEN w.adjusted_quota ELSE w.actual_quota END),0) AS actual, "+
			"sum(CASE WHEN w.state = ? AND (l.id IS NULL OR l.type <> ? OR l.user_id <> w.user_id OR l.token_id <> w.token_id OR l.channel_id <> w.channel_id OR l.quota <> w.actual_quota) "+
			"OR (w.adjustment <> '' AND w.actual_quota <> w.adjusted_quota AND (a.id IS NULL OR a.user_id <> w.user_id OR a.token_id <> w.token_id OR a.channel_id <> w.channel_id OR a.quota <> abs(w.adjusted_quota-w.actual_quota) OR a.type <> CASE WHEN w.adjusted_quota < w.actual_quota THEN ? ELSE ? END)) THEN 1 ELSE 0 END) AS mismatches",
			WalletSettled, LogTypeConsume, LogTypeRefund, LogTypeConsume).
		Group("w.state").Scan(&rows).Error
	if err != nil {
		return result, err
	}
	for _, row := range rows {
		switch row.State {
		case WalletSettled:
			result.Settled = row.N
			result.Pending += row.TaskPending
			result.SettledQuota += row.Actual
			result.LogMismatch += row.Mismatches
		case WalletRefunded:
			result.Refunded = row.N
			result.SettledQuota += row.Actual
			result.LogMismatch += row.Mismatches
		case WalletUnknown:
			result.Unknown = row.N
			result.ReservedQuota += row.Reserved
		default:
			result.Pending += row.N
			result.ReservedQuota += row.Reserved
		}
	}
	return result, nil
}

func PendingSeatWalletOperations(ctx context.Context, limit int) ([]SeatWalletPending, error) {
	db, err := walletDB(ctx)
	if err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	rows := make([]SeatWalletPending, 0)
	err = db.Model(&SeatWalletOperation{}).Select("id,request_id,channel_id,actual_quota,task_ref, CASE WHEN state = ? THEN ? ELSE state END AS state,user_id,token_id,reserved_quota,updated_at", WalletSettled, "task_pending").
		Where("state NOT IN ? OR (task_ref <> ? AND adjustment = ?)", []string{WalletSettled, WalletRefunded}, "", "").Order("updated_at ASC, id ASC").Limit(limit).Scan(&rows).Error
	return rows, err
}

// Only an operator with independent evidence may resolve ambiguous calls.
// No timeout, restart or retry infers that an upstream did or did not charge.
func ResolveSeatWallet(ctx context.Context, id, action string, actualQuota int) error {
	switch action {
	case "unknown":
		if actualQuota != 0 {
			return ErrWalletConflict
		}
		return MarkSeatWallet(ctx, id, WalletUnknown, 0)
	case "adjust":
		return AdjustSeatWallet(ctx, id, "manual_task", "", actualQuota, Log{Content: "Reconciled task usage"})
	case "refund":
		if actualQuota != 0 {
			return ErrWalletConflict
		}
		return finalizeWallet(ctx, id, WalletRefunded, 0, nil, true)
	case "settle":
		return finalizeWallet(ctx, id, WalletSettled, actualQuota, nil, true)
	default:
		return errors.New("invalid wallet resolution")
	}
}
