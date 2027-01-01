package model

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// RebaseSeatQuota replaces a plan balance measured through a known consume-log
// watermark, not a blind absolute write. The CP seat lock serializes plan
// operations; the wallet user lock serializes spending. Stale reads are retried
// by CP. An open reservation is money already held, not a reason to reject.
func RebaseSeatQuota(ctx context.Context, id, actor, role int, group string, after, expected, ceiling int64, windows ...[]int64) (bool, error) {
	return RebaseSeatSnapshot(ctx, id, actor, role, group, after, expected, ceiling, "", windows...)
}

// The caller must have accounted for the last applied CP credit. A matching
// log watermark and quota alone cannot detect an outdated grant calculation
// after a pause has reset the wallet to zero.
func RebaseSeatSnapshot(ctx context.Context, id, actor, role int, group string, after, expected, ceiling int64, creditID string, windows ...[]int64) (bool, error) {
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
		next, e := rebaseWindowBalances(tx, id, group, ceiling, windows, creditID)
		if e == errCreditChanged {
			return nil
		}
		if e != nil {
			return e
		}
		// Preserve a negative provisional remainder: clamping it to zero would
		// mint extra quota when a reservation larger than the new grant refunds.
		if e = tx.Model(user).UpdateColumn("quota", next).Error; e != nil {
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

var errCreditChanged = errors.New("credit changed during entitlement calculation")

func LatestSeatCredit(ctx context.Context, id int) (string, error) {
	if !cycle146Enabled() || !DurableSeatWalletEnabled() {
		return "", nil
	}
	db, e := walletDB(ctx)
	if e != nil {
		return "", e
	}
	state, e := loadCycleWindows(db, id)
	return state.LastCreditID, e
}

func rebaseWindowBalances(tx *gorm.DB, id int, group string, ceiling int64, windows [][]int64, creditID string) (int64, error) {
	state, err := loadCycleWindows(tx, id)
	if err != nil {
		return 0, err
	}
	if state.LastCreditID != creditID {
		return 0, errCreditChanged
	}
	if len(windows) == 0 {
		floor := state.floor()
		if len(state.Windows) > 1 {
			// An older scalar caller cannot describe which limit changed. Keep
			// the current window shape and subtract only the holds responsible
			// for its current minimum.
			withHolds, withoutHolds := state.minimum(), int64(math.MaxInt64)
			for _, w := range state.Windows {
				held, err := openWindowDebits(tx, id, w)
				if err != nil {
					return 0, err
				}
				room, ok := seatTransferQuotaSum(int(w.Balance), held)
				if !ok {
					return 0, ErrWalletConflict
				}
				withoutHolds = min(withoutHolds, int64(room))
			}
			return ceiling - (withoutHolds - withHolds), nil
		}
		if floor == 0 {
			floor, err = legacyCycleFloor(tx, id)
			if err != nil {
				return 0, err
			}
		}
		held, err := openWindowDebits(tx, id, cycleWindow{Start: floor})
		return ceiling - held, err
	}
	state.Windows = make([]cycleWindow, 0, len(windows))
	state.Group = group
	state.Generation = common.GetUUID()
	seen := make(map[int64]bool, len(windows))
	now, minimum := time.Now().Unix(), int64(math.MaxInt64)
	for _, w := range windows {
		if len(w) != 4 || w[0] <= 0 || w[1] < 0 || w[1] > now || w[2] < 0 || w[3] < 0 || seen[w[0]] {
			return 0, ErrAdminResourceConflict
		}
		held, err := openWindowDebits(tx, id, cycleWindow{Start: w[1]})
		if err != nil {
			return 0, err
		}
		seen[w[0]] = true
		minimum = min(minimum, w[2])
		state.Windows = append(state.Windows, cycleWindow{Seconds: w[0], Start: w[1], AfterLog: w[3], Balance: w[2] - held})
	}
	if minimum != ceiling {
		return 0, ErrAdminResourceConflict
	}
	return state.minimum(), state.save(tx, id)
}

func openWindowDebits(tx *gorm.DB, id int, window cycleWindow) (int64, error) {
	var held int64
	err := tx.Model(&SeatWalletOperation{}).Where("user_id=? AND isolated_at=0 AND created_at>=? AND token_id>=? AND state IN ?", id, window.Start, window.FirstToken, []string{WalletUnknown, WalletReserved, WalletAccepted, WalletDispatching}).
		Select("COALESCE(SUM(reserved_quota),0)").Scan(&held).Error
	if err == nil && held < 0 {
		err = ErrWalletConflict
	}
	return held, err
}
