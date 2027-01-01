package model

import (
	"context"
	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// Payment receipt and user credit stay in the caller's transaction.
func creditTopup(tx *gorm.DB, id int, delta int64, fields map[string]any) error {
	if err := AssertWriterLease(tx); err != nil {
		return err
	}
	u, err := walletUser(tx, id)
	if err != nil {
		return err
	}
	if _, ok := seatTransferQuotaSum(u.Quota, delta); !ok || delta <= 0 {
		return ErrAdminResourceConflict
	}
	if fields == nil {
		fields = map[string]any{}
	}
	fields["quota"] = gorm.Expr("quota + ?", delta)
	return tx.Model(u).Updates(fields).Error
}

// -2 distinguishes a CP increment from the legacy and V2 reset namespaces.
func CreditSeat(ctx context.Context, id, actor, role int, key, group string, delta int64) error {
	if len(key) != 32 || actor <= 0 || role < common.RoleAdminUser || !IsCarpoolSeatGroup(group) || delta <= 0 {
		return ErrAdminResourceConflict
	}
	err := walletTx(ctx, func(tx *gorm.DB) error {
		u, err := walletUser(tx, id)
		if err != nil {
			return err
		}
		if u.Role >= role || u.Group != group || u.Status != common.UserStatusEnabled {
			return ErrAdminResourceConflict
		}
		op, err := lockQuotaResetOperation(tx, key, actor, id)
		if err != nil {
			return err
		}
		if op.Applied && op.ExpiresAt == -2 && op.DeltaQuota == delta && op.ExpectedGroup == group {
			return nil
		}
		if op.Cancelled || op.Applied || op.ExpiresAt != 0 || resetBlocksMutation(id, false) {
			return ErrAdminResourceConflict
		}
		if _, ok := seatTransferQuotaSum(u.Quota, delta); !ok {
			return ErrAdminResourceConflict
		}
		if err = tx.Model(u).UpdateColumn("quota", gorm.Expr("quota + ?", delta)).Error; err != nil {
			return err
		}
		op.Applied, op.ExpiresAt, op.DeltaQuota, op.ExpectedGroup = true, -2, delta, group
		return tx.Save(op).Error
	})
	if err == nil {
		invalidateWallet(id)
	}
	return err
}
