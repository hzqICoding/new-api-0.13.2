package model

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

// MaxSeatWalletOperationQuota limits one request (including all frames of a
// realtime session) or task. Balances and lifetime counters use signed BIGINT.
const MaxSeatWalletOperationQuota = math.MaxInt32

const (
	WalletReserved    = "reserved"
	WalletDispatching = "dispatching"
	WalletAccepted    = "accepted"
	WalletUnknown     = "unknown"
	WalletSettled     = "settled"
	WalletRefunded    = "refunded"
)

var (
	ErrWalletUnavailable = errors.New("durable wallet unavailable")
	ErrWalletConflict    = errors.New("wallet operation conflict")
	ErrWalletReplay      = errors.New("wallet operation already recorded")
	ErrWalletBusy        = errors.New("wallet has an unresolved operation")
	ErrWalletFunds       = errors.New("insufficient wallet quota")
	ErrWalletToken       = errors.New("insufficient token quota")
)

// The primary key is a user-scoped operation digest, never the client's
// raw key, token or request. Retain terminal receipts across process restarts.
type SeatWalletOperation struct {
	IsolatedAt      int64 `gorm:"not null;default:0" json:"-"`
	ArchivedPeriod  bool  `gorm:"-" json:"-"`
	walletDelta     int
	TokenIdentity   string `gorm:"size:64" json:"-"`
	ClientIP        string `gorm:"-" json:"-"`
	ID              string `gorm:"size:64;primaryKey"`
	Fingerprint     string `gorm:"size:64;not null"`
	UserID          int    `gorm:"index:idx_wallet_user_state"`
	TokenID         int    `gorm:"index"`
	SeatGroup       string `gorm:"size:64"`
	ModelName       string `gorm:"size:255"`
	RequestID       string `gorm:"size:64"`
	State           string `gorm:"size:16;index:idx_wallet_user_state;index:idx_wallet_state_updated"`
	Exclusive       bool   `gorm:"column:is_exclusive"`
	ChannelID       int
	ReservedQuota   int
	ActualQuota     int
	LogID           int
	TaskRef         string `gorm:"size:128;index"`
	Adjustment      string `gorm:"size:16"`
	AdjustedQuota   int
	AdjustmentLogID int
	Version         int64
	CreatedAt       int64
	UpdatedAt       int64 `gorm:"index:idx_wallet_state_updated"`
}

// Delta is the signed amount deducted, so a refund has a negative delta.
// Initial reservation, every transition and the receipt share one transaction.
type SeatWalletEvent struct {
	ID                          string `gorm:"size:96;primaryKey"`
	OperationID                 string `gorm:"size:64;index"`
	Action                      string `gorm:"size:32"`
	State                       string `gorm:"size:16"`
	Delta, ReservedQuota, LogID int
	CreatedAt                   int64
}

func DurableSeatWalletEnabled() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("NEWAPI_DURABLE_SEAT_WALLET_ENABLED")), "true")
}

func MigrateSeatWallet(db *gorm.DB) error {
	if db == nil || os.Getenv("LOG_SQL_DSN") != "" {
		return ErrWalletUnavailable
	}
	return db.AutoMigrate(&SeatWalletOperation{}, &SeatWalletEvent{})
}

func walletDB(ctx context.Context) (*gorm.DB, error) {
	if DB == nil || os.Getenv("LOG_SQL_DSN") != "" || LOG_DB != nil && LOG_DB != DB {
		return nil, ErrWalletUnavailable
	}
	return DB.WithContext(ctx).Session(&gorm.Session{Logger: logger.Default.LogMode(logger.Silent)}), nil
}

// All wallet writes, including administrative reconciliation, use the same
// writer fence. Never call the asynchronous batch helpers from here.
func walletTx(ctx context.Context, fn func(*gorm.DB) error) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	db, err := walletDB(ctx)
	if err != nil {
		return err
	}
	batchQuotaFlushMu.RLock()
	defer batchQuotaFlushMu.RUnlock()
	return db.Transaction(func(tx *gorm.DB) error {
		if err := AssertWriterLease(tx); err != nil {
			return err
		}
		return fn(tx)
	})
}

func walletReplay(found, request *SeatWalletOperation) error {
	if found.UserID != request.UserID || found.TokenID != request.TokenID || found.SeatGroup != request.SeatGroup ||
		found.Fingerprint != request.Fingerprint || found.ModelName != request.ModelName {
		return ErrWalletConflict
	}
	return ErrWalletReplay
}

// The early check ensures an already-settled operation cannot fall through
// to another funding source merely because its payment depleted the wallet.
// The authoritative check still runs under the user-row lock in Begin.
func CheckSeatWalletReplay(ctx context.Context, request SeatWalletOperation) error {
	db, err := walletDB(ctx)
	if err != nil {
		return err
	}
	var op SeatWalletOperation
	err = db.Take(&op, "id = ?", request.ID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return walletReplay(&op, &request)
}

func walletUser(tx *gorm.DB, id int) (*User, error) {
	var user User
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", id).Take(&user).Error
	if err != nil {
		return nil, err
	}
	return &user, nil
}

func walletOpen(tx *gorm.DB, userID int, exclusiveOnly bool) (bool, error) {
	q := tx.Model(&SeatWalletOperation{}).Where("user_id = ? AND state IN ?", userID, []string{WalletReserved, WalletDispatching, WalletAccepted, WalletUnknown})
	if cycleLedgerEnabled() {
		start, err := cycleFloor(tx, userID)
		if err != nil {
			return false, err
		}
		if start > 0 {
			q = q.Where("created_at >= ?", start)
		}
	}
	// Reservations have already reduced users.quota. A stale operation
	// must not reserve the remaining balance too. Never refund by age.
	// The single writer's low-balance lease proves the only active handler
	// is the incoming request. Keep the guard for genuine sibling streams.
	cutoff := time.Now().Unix() - 900
	q = q.Where("isolated_at=0")
	seatRelayAdmissions.Lock()
	live := seatRelayAdmissions.users[userID]
	otherLive := live != nil && live.active > 0
	if otherLive {
		if exclusiveOnly {
			// A live exclusive request holds this bit for its entire lifetime.
			otherLive = live.lowBalance
		} else if live.active == 1 && live.lowBalance {
			otherLive = false
		}
	}
	seatRelayAdmissions.Unlock()
	if otherLive {
		q = q.Where("reserved_quota>0 OR state<>?", WalletUnknown)
	} else {
		q = q.Where("updated_at>=? AND (reserved_quota>0 OR state<>?)", cutoff, WalletUnknown)
	}
	if exclusiveOnly {
		q = q.Where("is_exclusive = ?", true)
	}
	var count int64
	err := q.Count(&count).Error
	return count > 0, err
}

func BeginSeatWallet(ctx context.Context, in SeatWalletOperation) error {
	if !DurableSeatWalletEnabled() || len(in.ID) != 64 || len(in.Fingerprint) != 64 || in.UserID <= 0 || in.TokenID <= 0 ||
		!IsCarpoolSeatGroup(in.SeatGroup) || in.ReservedQuota < 0 || in.ReservedQuota > MaxSeatWalletOperationQuota {
		return ErrWalletConflict
	}
	err := walletTx(ctx, func(tx *gorm.DB) error {
		user, err := walletUser(tx, in.UserID)
		if err != nil {
			return err
		}
		var found SeatWalletOperation
		err = tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&found, "id = ?", in.ID).Error
		if err == nil {
			return walletReplay(&found, &in)
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if resetBlocksMutation(in.UserID, true) {
			return ErrWalletBusy
		}
		if user.Group != in.SeatGroup || user.Status != common.UserStatusEnabled {
			return ErrWalletConflict
		}
		if moving, err := seatTransferPending(tx, user.Id); err != nil {
			return err
		} else if moving {
			return ErrWalletBusy
		}
		if open, err := walletOpen(tx, user.Id, !in.Exclusive); err != nil {
			return err
		} else if open {
			return ErrWalletBusy
		}
		if user.Quota < int(common.QuotaPerUnit/10) || user.Quota < in.ReservedQuota {
			return ErrWalletFunds
		}
		if !in.Exclusive && (user.Quota <= int(common.QuotaPerUnit/2) || user.Quota-in.ReservedQuota < int(common.QuotaPerUnit/10)) {
			return ErrWalletBusy
		}
		in.IsolatedAt, in.ArchivedPeriod = 0, false
		in.State = WalletReserved
		in.ActualQuota, in.LogID, in.Version = 0, 0, 0
		in.TaskRef, in.Adjustment, in.AdjustedQuota, in.AdjustmentLogID = "", "", 0, 0
		in.CreatedAt = time.Now().Unix()
		if err := postSeatWallet(tx, &in, user, in.ReservedQuota, true); err != nil {
			return err
		}
		return persistWallet(tx, &in, "precharge", in.ReservedQuota, 0)
	})
	if err == nil {
		invalidateWallet(in.UserID)
	}
	return err
}

func postSeatWallet(tx *gorm.DB, op *SeatWalletOperation, user *User, delta int, authorize bool) error {
	op.ArchivedPeriod = op.IsolatedAt > 0
	var windows cycleWindows
	if cycleLedgerEnabled() {
		var err error
		windows, err = loadCycleWindows(tx, user.Id)
		if err != nil {
			return err
		}
		if op.Version > 0 {
			floor := windows.floor()
			if floor == 0 {
				floor, err = legacyCycleFloor(tx, user.Id)
				if err != nil {
					return err
				}
				op.ArchivedPeriod = op.ArchivedPeriod || op.CreatedAt < floor
			}
			// A late settlement can belong to a retained window, but it must
			// never extend the admission granted under the previous window.
			if authorize && delta > 0 && (op.ArchivedPeriod || op.CreatedAt < floor) {
				return ErrWalletFunds
			}
		}
	}
	if authorize && (user.Group != op.SeatGroup || op.ArchivedPeriod) {
		return ErrWalletConflict
	}
	token, err := settlementToken(tx, op, user, authorize)
	if err != nil {
		return err
	}
	if authorize && op.Version == 0 {
		if err := authorizeWallet(user, token, op, op.ClientIP, 0); err != nil {
			return err
		}
	}
	if authorize {
		if err := checkSeatAccess(tx, user.Id, user.Group); err != nil {
			return err
		}
		if user.DeletedAt.Valid || user.Status != common.UserStatusEnabled || token.Status != common.TokenStatusEnabled ||
			token.ExpiredTime > 0 && token.ExpiredTime <= time.Now().Unix() {
			return ErrWalletConflict
		}
		if user.Quota < delta {
			return ErrWalletFunds
		}
		if !token.UnlimitedQuota && token.RemainQuota < delta {
			return ErrWalletToken
		}
	}
	if common.BatchUpdateEnabled {
		// A process changing modes must drain pending legacy writes first.
		var batch seatTransferQuotaChanges
		if batch.read(BatchUpdateTypeUserQuota, user.Id) != 0 || batch.read(BatchUpdateTypeTokenQuota, token.Id) != 0 {
			return ErrWalletBusy
		}
	}
	if delta == 0 {
		return nil
	}
	// Confirmed actual usage can overdraw a low-balance wallet, as before.
	// Token limits and all-time usage still track the original request.
	debit := delta
	if op.ArchivedPeriod {
		debit = 0
	} else if len(windows.Windows) > 0 {
		debit, err = windows.post(tx, op, delta)
		if err != nil {
			return err
		}
	}
	wallet, ok1 := seatTransferQuotaSum(user.Quota, -int64(debit))
	remain, ok2 := seatTransferQuotaSum(token.RemainQuota, -int64(delta))
	used, ok3 := seatTransferQuotaSum(token.UsedQuota, int64(delta))
	if !ok1 || !ok2 || !ok3 {
		return ErrWalletConflict
	}
	if err := tx.Unscoped().Model(user).UpdateColumn("quota", wallet).Error; err != nil {
		return err
	}
	result := tx.Unscoped().Model(token).Where("user_id = ?", op.UserID).Updates(map[string]any{"remain_quota": remain, "used_quota": used, "accessed_time": time.Now().Unix()})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return ErrWalletConflict
	}
	op.walletDelta = debit
	return nil
}

func invalidateWallet(userID int) {
	if common.RedisEnabled {
		if err := InvalidateUserCache(userID); err != nil {
			common.SysError("seat_wallet event=user_cache_invalidation_failed")
		}
		if err := InvalidateUserTokensCache(userID); err != nil {
			common.SysError("seat_wallet event=token_cache_invalidation_failed")
		}
	}
}

func persistWallet(tx *gorm.DB, op *SeatWalletOperation, action string, delta, logID int) error {
	op.Version++
	op.UpdatedAt = time.Now().Unix()
	if op.Version == 1 {
		if err := tx.Create(op).Error; err != nil {
			return err
		}
	} else {
		res := tx.Model(op).Where("version = ?", op.Version-1).Select("State", "ChannelID", "ReservedQuota", "ActualQuota", "LogID", "Adjustment", "AdjustedQuota", "AdjustmentLogID", "TaskRef", "Version", "UpdatedAt").Updates(op)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return ErrWalletConflict
		}
	}
	if delta != 0 {
		delta = op.walletDelta
	}
	return tx.Create(&SeatWalletEvent{
		ID: fmt.Sprintf("%s:%d", op.ID, op.Version), OperationID: op.ID, Action: action, State: op.State,
		Delta: delta, ReservedQuota: op.ReservedQuota, LogID: logID, CreatedAt: op.UpdatedAt,
	}).Error
}

func mutateWallet(ctx context.Context, id string, fn func(*gorm.DB, *SeatWalletOperation, *User) error) error {
	if len(id) != 64 {
		return ErrWalletConflict
	}
	db, err := walletDB(ctx)
	if err != nil {
		return err
	}
	// Resolve the immutable owner before opening a transaction. The first
	// snapshot in the write transaction must follow the user-row lock.
	var locator SeatWalletOperation
	if err = db.Select("user_id").Take(&locator, "id = ?", id).Error; err != nil {
		return err
	}
	err = walletTx(ctx, func(tx *gorm.DB) error {
		user, err := walletUser(tx.Unscoped(), locator.UserID)
		if err != nil {
			return err
		}
		var op SeatWalletOperation
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Take(&op, "id = ? AND user_id = ?", id, user.Id).Error; err != nil {
			return err
		}
		return fn(tx, &op, user)
	})
	if err == nil {
		invalidateWallet(locator.UserID)
	}
	return err
}

// ResizeSeatWallet uses absolute targets. Reducing a reservation is allowed
// only for an explicit, matching undo before an upstream could have accepted.
func ResizeSeatWallet(ctx context.Context, id string, from, to int) error {
	if from < 0 || to < 0 || to > MaxSeatWalletOperationQuota {
		return ErrWalletConflict
	}
	return mutateWallet(ctx, id, func(tx *gorm.DB, op *SeatWalletOperation, user *User) error {
		if op.State != WalletReserved && op.State != WalletAccepted && op.State != WalletDispatching {
			return ErrWalletConflict
		}
		if op.ReservedQuota == to {
			return nil
		}
		if op.ReservedQuota != from {
			return ErrWalletConflict
		}
		action := "reserve"
		if to < from {
			if op.State != WalletReserved {
				return ErrWalletConflict
			}
			action = "undo_reserve"
		}
		if err := postSeatWallet(tx, op, user, to-from, to > from); err != nil {
			return err
		}
		op.ReservedQuota = to
		return persistWallet(tx, op, action, to-from, 0)
	})
}

func MarkSeatWallet(ctx context.Context, id, stage string, channelID int) error {
	return markSeatWallet(ctx, id, stage, channelID, "")
}
func markSeatWallet(ctx context.Context, id, stage string, channelID int, ip string) error {
	return mutateWallet(ctx, id, func(tx *gorm.DB, op *SeatWalletOperation, user *User) error {
		if op.State == stage && stage != WalletDispatching && (stage == WalletUnknown || op.ChannelID == channelID) {
			return nil
		}
		switch stage {
		case WalletDispatching:
			if op.IsolatedAt > 0 || op.State != WalletReserved || channelID <= 0 || user.Group != op.SeatGroup {
				return ErrWalletConflict
			}
			token, err := walletToken(tx, op, true)
			if err != nil {
				return err
			}
			if err := authorizeWallet(user, token, op, ip, op.ReservedQuota); err != nil {
				return err
			}
			if err := checkSeatAccess(tx, user.Id, user.Group); err != nil {
				return err
			}
			if moving, err := seatTransferPending(tx, op.UserID); err != nil {
				return err
			} else if moving {
				return ErrWalletBusy
			}
			op.ChannelID = channelID
		case WalletAccepted, WalletReserved:
			if op.State != WalletDispatching || op.ChannelID != channelID {
				return ErrWalletConflict
			}
		case WalletUnknown:
			if op.State == WalletSettled || op.State == WalletRefunded {
				return ErrWalletConflict
			}
		default:
			return ErrWalletConflict
		}
		op.State = stage
		return persistWallet(tx, op, stage, 0, 0)
	})
}
