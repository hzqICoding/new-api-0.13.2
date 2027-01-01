package model

import (
	"context"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// RebaseSeatQuota replaces a plan balance measured through a known consume-log
// watermark, not a blind absolute write. The CP seat lock serializes plan
// operations; the wallet user lock serializes spending. Stale reads are retried
// by CP. An open reservation is money already held, not a reason to reject.
func RebaseSeatQuota(ctx context.Context, id, actor, role int, group string, after, expected, ceiling int64) (bool, error) {
	if id <= 0 || !ResetV2Actor(actor) || role < common.RoleAdminUser || !IsCarpoolSeatGroup(group) ||
		!cycle146Enabled() || !DurableSeatWalletEnabled() || common.RedisEnabled || resetWriter() == 0 ||
		after < 0 || ceiling < 0 {
		return false, ErrWalletUnavailable
	}
	applied := false
	err := walletTx(ctx, func(tx *gorm.DB) error {
		user, e := walletUser(tx, id)
		if e != nil {
			return e
		}
		if user.Group != group || user.Status != common.UserStatusEnabled || user.Role >= role || resetBlocksMutation(id, false) {
			return ErrAdminResourceConflict
		}
		moving, e := seatTransferPending(tx, id)
		if e != nil {
			return e
		}
		if moving {
			return ErrAdminResourceConflict
		}
		if common.BatchUpdateEnabled {
			var batch seatTransferQuotaChanges
			if batch.read(BatchUpdateTypeUserQuota, id) != 0 {
				return ErrWalletBusy
			}
		}
		if int64(user.Quota) != expected {
			return nil
		}
		var maxLog int64
		if e = tx.Model(&Log{}).Where("user_id=? AND type=?", id, LogTypeConsume).Select("COALESCE(MAX(id),0)").Scan(&maxLog).Error; e != nil {
			return e
		}
		if maxLog != after {
			return nil
		}
		floor, e := cycleFloor(tx, id)
		if e != nil {
			return e
		}
		var held int64
		e = tx.Model(&SeatWalletOperation{}).Where("user_id=? AND isolated_at=0 AND created_at>=? AND state IN ?", id, floor, []string{WalletUnknown, WalletReserved, WalletAccepted, WalletDispatching}).
			Select("COALESCE(SUM(reserved_quota),0)").Scan(&held).Error
		if e != nil {
			return e
		}
		if held < 0 {
			return ErrWalletConflict
		}
		// Preserve a negative provisional remainder: clamping it to zero would
		// mint extra quota when a reservation larger than the new grant refunds.
		if e = tx.Model(user).UpdateColumn("quota", ceiling-held).Error; e != nil {
			return e
		}
		applied = true
		return AssertWriterLease(tx)
	})
	if err != nil {
		return false, err
	}
	if applied {
		invalidateWallet(id)
	}
	return applied, nil
}
