package model

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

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

// The sentinel separates a CP increment from reset receipts.
const seatCreditReceipt = -2

type SeatCreditInput struct {
	Generation    string `json:"generation"`
	OperationID   string `json:"operation_id"`
	ExpectedGroup string `json:"expected_group"`
	DeltaQuota    int64  `json:"delta_quota"`
	WindowSeconds int64  `json:"window_seconds"`
	WindowQuota   int64  `json:"window_delta_quota"`
	ValidUntil    int64  `json:"valid_until"`
}

type SeatCreditResult struct {
	OperationID string `json:"operation_id"`
	Applied     bool   `json:"applied"`
	Cancelled   bool   `json:"cancelled"`
}

func CreditSeat(ctx context.Context, id, actor, role int, key, group string, delta int64) error {
	result, err := ApplySeatCredit(ctx, id, actor, role, SeatCreditInput{OperationID: key, ExpectedGroup: group, DeltaQuota: delta}, false)
	if err == nil && !result.Applied {
		return ErrAdminResourceConflict
	}
	return err
}

func (in SeatCreditInput) Valid() bool {
	if len(in.OperationID) != 32 || !IsCarpoolSeatGroup(in.ExpectedGroup) || in.DeltaQuota < 0 {
		return false
	}
	if in.ValidUntil == 0 {
		return in.Generation == "" && in.WindowSeconds == 0 && in.WindowQuota == 0 && in.DeltaQuota > 0
	}
	return (in.Generation == "initial" || len(in.Generation) == 32) && in.ValidUntil > 0 && in.WindowSeconds > 0 && in.WindowQuota > 0 && in.DeltaQuota <= in.WindowQuota
}

func (in SeatCreditInput) binding() string {
	if in.ValidUntil == 0 {
		return ""
	}
	digest := sha256.Sum256(fmt.Appendf(nil, "%d:%d:%d:%s", in.WindowSeconds, in.WindowQuota, in.ValidUntil, in.Generation))
	return fmt.Sprintf("%x", digest)
}

func (in SeatCreditInput) receipt(op *AdminQuotaResetOperation, id, actor int) (SeatCreditResult, error) {
	if op.ActorID != actor || op.TargetID != id || op.ExpiresAt != seatCreditReceipt || op.DeltaQuota != in.DeltaQuota || op.ExpectedGroup != in.ExpectedGroup || op.CreditBinding != in.binding() {
		return SeatCreditResult{}, ErrAdminResourceConflict
	}
	return SeatCreditResult{Applied: op.Applied, Cancelled: op.Cancelled}, nil
}

func ApplySeatCredit(ctx context.Context, id, actor, role int, in SeatCreditInput, cancel bool) (result SeatCreditResult, err error) {
	if id <= 0 || actor <= 0 || role < common.RoleAdminUser || !in.Valid() || cancel && in.ValidUntil == 0 {
		return result, ErrAdminResourceConflict
	}
	var changed bool
	err = walletTx(ctx, func(tx *gorm.DB) error {
		var user *User
		var err error
		if !cancel {
			user, err = walletUser(tx, id)
			if errors.Is(err, gorm.ErrRecordNotFound) {
				// A deleted target cannot receive credit, but its prior result survives.
				var existing AdminQuotaResetOperation
				if err = tx.Take(&existing, "id = ?", in.OperationID).Error; err == nil {
					result, err = in.receipt(&existing, id, actor)
				}
				return err
			}
			if err != nil {
				return err
			}
		}
		op, err := lockQuotaResetOperation(tx, in.OperationID, actor, id)
		if err != nil {
			return err
		}
		if op.ExpiresAt != 0 || op.Applied || op.Cancelled {
			result, err = in.receipt(op, id, actor)
			return err
		}
		op.ExpiresAt, op.DeltaQuota, op.ExpectedGroup, op.CreditBinding = seatCreditReceipt, in.DeltaQuota, in.ExpectedGroup, in.binding()
		if !cancel && in.ValidUntil > 0 {
			windows, e := loadCycleWindows(tx, id)
			if e != nil {
				return e
			}
			cancel = windows.creditGeneration() != in.Generation
		}
		if cancel || in.ValidUntil > 0 && in.ValidUntil <= time.Now().Unix() {
			op.Cancelled = true
			result.Cancelled = true
			return tx.Save(op).Error
		}
		if user.Role >= role || user.Group != in.ExpectedGroup || user.Status != common.UserStatusEnabled || resetBlocksMutation(id, false) {
			return ErrAdminResourceConflict
		}
		delta := in.DeltaQuota
		if in.WindowSeconds > 0 {
			windowDelta, tracked, err := creditCycleWindow(tx, id, in.WindowSeconds, in.WindowQuota, in.DeltaQuota)
			if err != nil {
				return err
			}
			if tracked {
				delta = windowDelta
			}
		}
		if _, ok := seatTransferQuotaSum(user.Quota, delta); !ok {
			return ErrAdminResourceConflict
		}
		if delta > 0 {
			if err := tx.Model(user).UpdateColumn("quota", gorm.Expr("quota + ?", delta)).Error; err != nil {
				return err
			}
			changed = true
		}
		// Save this after computing the new minimum, under the same user lock.
		// An already-applied replay above never rewinds this marker.
		if in.ValidUntil > 0 {
			current, e := loadCycleWindows(tx, id)
			if e != nil {
				return e
			}
			current.LastCreditID = in.OperationID
			if e = current.save(tx, id); e != nil {
				return e
			}
		}
		op.Applied = true
		result.Applied = true
		return tx.Save(op).Error
	})
	if err == nil && changed {
		invalidateWallet(id)
	}
	return result, err
}
