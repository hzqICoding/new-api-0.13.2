package model

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Turning admission off must not discard existing receipts. A legacy
// database which never installed the feature has no wallet tables at all.
func HasSeatWalletLedger(db *gorm.DB) bool {
	return DurableSeatWalletEnabled() || db != nil && db.Migrator().HasTable(&SeatWalletOperation{})
}

// The caller must lock the user first, in the same order as BeginSeatWallet.
// A pending debit is temporary headroom, not an entitlement. Read with a
// lock so a preceding read in a repeatable-read transaction cannot hide it.
func guardWalletMutation(tx *gorm.DB, user *User) error {
	if resetBlocksMutation(user.Id, false) {
		return ErrAdminResourceConflict
	}
	return nil
}

func guardWalletPending(tx *gorm.DB, user *User) error {
	if !IsCarpoolSeatGroup(user.Group) || !HasSeatWalletLedger(tx) {
		return nil
	}
	var pending SeatWalletOperation
	q := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").
		Where("user_id = ? AND isolated_at = 0 AND (state NOT IN ? OR (task_ref <> ? AND adjustment = ?))",
			user.Id, []string{WalletSettled, WalletRefunded}, "", "")
	if cycleLedgerEnabled() {
		state, err := loadCycleWindows(tx, user.Id)
		if err != nil {
			return err
		}
		var floor int64
		if len(state.Windows) == 0 {
			floor, err = legacyCycleFloor(tx, user.Id)
			if err != nil {
				return err
			}
		} else {
			floor = state.Windows[0].Start
			for _, w := range state.Windows[1:] {
				if w.FirstToken == 0 {
					floor = min(floor, w.Start)
				}
			}
		}
		// Even the compatibility override must not require clearing a zero
		// hold anomaly. A real reservation in any live window can refund.
		q = q.Where("created_at>=? AND (state<>? OR reserved_quota<>0 OR task_ref<>'')", floor, WalletUnknown)
	}
	result := q.Limit(1).Find(&pending)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 0 {
		return ErrAdminResourceConflict
	}
	return nil
}

// AdminAdjustUserQuota is the administrator's signed adjustment path.
// Existing non-seat and unprovisioned installations keep the original
// immediate update and cache handling.
func AdminAdjustUserQuota(userID, delta int) error {
	if userID <= 0 || delta == 0 {
		return ErrAdminResourceConflict
	}
	if !HasSeatWalletLedger(DB) {
		if delta > 0 {
			return IncreaseUserQuota(userID, delta, true)
		}
		return DecreaseUserQuota(userID, -delta, true)
	}
	err := walletTx(context.Background(), func(tx *gorm.DB) error {
		user, err := walletUser(tx, userID)
		if err != nil {
			return err
		}
		if err := guardWalletMutation(tx, user); err != nil {
			return err
		}
		next, ok := seatTransferQuotaSum(user.Quota, int64(delta))
		if !ok {
			return ErrAdminResourceConflict
		}
		if next == 0 && delta < 0 {
			if err := isolateOpen(tx, user); err != nil {
				return err
			}
		}
		return tx.Model(user).UpdateColumn("quota", gorm.Expr("quota + ?", delta)).Error
	})
	if err == nil && common.RedisEnabled {
		return adminCacheResult(InvalidateUserCache(userID))
	}
	return err
}

// Record only an opaque identity check. A recreated row with the same ID
// must never inherit a pending settlement for the old credential.
func SeatWalletTokenIdentity(key string) string {
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("seat-wallet-token-v1\x00" + key))
	return hex.EncodeToString(sum[:])
}

func walletToken(tx *gorm.DB, op *SeatWalletOperation, authorize bool) (*Token, error) {
	q := tx
	if !authorize {
		// A revoked credential cannot issue a new request but its original row
		// still owns historical debits/refunds. Never remove deleted_at.
		q = q.Unscoped()
	}
	var token Token
	if err := q.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ? AND user_id = ?", op.TokenID, op.UserID).Take(&token).Error; err != nil {
		return nil, err
	}
	identity := SeatWalletTokenIdentity(token.Key)
	if token.Group != op.SeatGroup || identity == "" || op.TokenIdentity != "" && op.TokenIdentity != identity {
		return nil, ErrWalletConflict
	}
	if op.TokenIdentity == "" && op.Version > 0 && token.CreatedTime > op.CreatedAt {
		return nil, ErrWalletConflict
	}
	if op.TokenIdentity == "" && op.Version == 0 {
		op.TokenIdentity = identity
	}
	return &token, nil
}

func authorizeWallet(user *User, token *Token, op *SeatWalletOperation, ip string, held int) error {
	if user.DeletedAt.Valid || user.Group != op.SeatGroup || user.Status != common.UserStatusEnabled ||
		token.Status != common.TokenStatusEnabled || token.ExpiredTime != -1 && token.ExpiredTime <= time.Now().Unix() {
		return ErrWalletConflict
	}
	if token.ModelLimitsEnabled && !token.GetModelLimitsMap()[ratio_setting.FormatMatchingModelName(op.ModelName)] {
		return ErrWalletConflict
	}
	if allowed := token.GetIpLimits(); len(allowed) > 0 {
		client := net.ParseIP(ip)
		if client == nil || !common.IsIpInCIDRList(client, allowed) {
			return ErrWalletConflict
		}
	}
	if user.Quota < 0 || int64(user.Quota)+int64(held) < int64(common.QuotaPerUnit/10) {
		return ErrWalletFunds
	}
	if !token.UnlimitedQuota && (token.RemainQuota < 0 || int64(token.RemainQuota)+int64(held) <= 0) {
		return ErrWalletToken
	}
	return nil
}

func DispatchSeatWallet(ctx context.Context, id string, channelID int, ip string) error {
	return markSeatWallet(ctx, id, WalletDispatching, channelID, ip)
}
