package model

import (
	"math"
	"os"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// An automatic rollover never leases a process-local barrier. Its applied
// receipt doubles as the durable cut-off for late wallet operations.
const manualMarker = "seat-manual-144b"
const cycleMarker = "seat-cycle-146"

func cycle146Enabled() bool { return os.Getenv("NEWAPI_SEAT_CYCLE_146") == "true" }

// Stopping issuance must not remove the fence from a previously issued grant.
// The reset actor is configured only on deployments with the V2 tables.
func cycleLedgerEnabled() bool {
	return cycle146Enabled() || os.Getenv("NEWAPI_SEAT_RESET_V2_ACTOR") != "" && DurableSeatWalletEnabled()
}

// Call after locking the user. A current read is essential: mutateWallet may
// have resolved its operation ID under an older repeatable-read snapshot.
func cycleFloor(tx *gorm.DB, id int) (int64, error) {
	var r SeatResetIntent
	err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Select("cycle_start").
		Where("target_id=? AND state=? AND instance IN ?", id, "applied", []string{cycleMarker, manualMarker}).
		Order("cycle_start DESC").Limit(1).Find(&r).Error
	return r.CycleStart, err
}

// A reservation counts once while open. After closing it is replaced by its
// actual charge, including the absolute task correction, if any. No scan of
// old balances and no summing both usage logs and reservations.
func (in SeatResetRequest) rollover(tx *gorm.DB, u *User, r *SeatResetIntent, op *AdminQuotaResetOperation, epoch int64) error {
	now := time.Now().Unix()
	if u.Status != common.UserStatusEnabled || u.Role >= in.ActorRole || u.Group != in.ExpectedGroup ||
		!IsCarpoolSeatGroup(u.Group) || in.CycleStart > now || now >= in.ExpiresAt ||
		resetBlocksMutation(u.Id, false) {
		return ErrAdminResourceConflict
	}
	if moving, err := seatTransferPending(tx, u.Id); err != nil {
		return err
	} else if moving {
		return ErrWalletBusy
	}
	if common.BatchUpdateEnabled {
		var batch seatTransferQuotaChanges
		if batch.read(BatchUpdateTypeUserQuota, u.Id) != 0 {
			return ErrWalletBusy
		}
	}
	next := in.CeilingQuota
	if in.Manual {
		in.CycleStart = now
		if err := isolateOpen(tx, u); err != nil {
			return err
		}
	} else {
		var prev SeatResetIntent
		if err := tx.Select("cycle_start").Where("target_id=? AND state=? AND cycle_start>=?", u.Id, "applied", in.CycleStart).Limit(1).Find(&prev).Error; err != nil {
			return err
		}
		if prev.CycleStart > 0 {
			return ErrAdminResourceConflict
		}
		used, err := windowDebits(tx, u.Id, in.CycleStart, 0)
		if err != nil {
			return err
		}
		next -= used
		for _, c := range in.Constraints {
			if len(c) != 3 || c[0] <= 0 || c[0] > now || c[1] < 0 || c[2] < 0 {
				return ErrAdminResourceConflict
			}
			spent, err := windowDebits(tx, u.Id, c[0], c[2])
			if err != nil {
				return err
			}
			next = min(next, c[1]-spent)
		}
	}
	// Watermarks remain available to the audit trail. New cycles are
	// time-based, since completion ID order can differ from admission order.
	var high, boundary Log
	logs := func() *gorm.DB {
		return tx.Model(&Log{}).Select("id").Where("user_id=? AND type=?", u.Id, LogTypeConsume).Order("id DESC").Limit(1)
	}
	if err := logs().Find(&high).Error; err != nil {
		return err
	}
	if err := logs().Where("created_at<?", in.CycleStart).Find(&boundary).Error; err != nil {
		return err
	}

	before := int64(u.Quota)
	if before < 0 && next > math.MaxInt64+before || before > 0 && next < math.MinInt64+before {
		return ErrWalletConflict
	}
	r.Instance, r.Epoch, r.Version, r.State = cycleMarker, epoch, 1, "applied"
	if in.Manual {
		r.Instance = manualMarker
		boundary = high
	}
	r.TokenHash = in.constraintDigest()
	r.CycleStart, r.WindowSeconds = in.CycleStart, in.WindowSeconds
	r.LogID, r.BoundaryLogID = int64(high.Id), int64(boundary.Id)
	r.CeilingQuota, r.BeforeQuota, r.DeltaQuota, r.Quota = in.CeilingQuota, before, next-before, next
	if err := tx.Model(u).UpdateColumn("quota", next).Error; err != nil {
		return err
	}
	op.Applied, op.DeltaQuota, op.CeilingQuota, op.ExpectedGroup = true, r.DeltaQuota, r.CeilingQuota, r.ExpectedGroup
	return tx.Save(op).Error
}

func (in SeatResetRequest) constraintDigest() string {
	if len(in.Constraints) == 0 {
		return ""
	}
	b, _ := common.Marshal(in.Constraints)
	return digest139(string(b))
}
func (in SeatResetRequest) matchesDirect(r SeatResetIntent) bool {
	if r.CeilingQuota != in.CeilingQuota || r.TokenHash != in.constraintDigest() {
		return false
	}
	if in.Manual {
		return r.Instance == manualMarker
	}
	return r.Instance == cycleMarker && r.CycleStart == in.CycleStart && r.WindowSeconds == in.WindowSeconds
}

// Each non-rolling window retains its own independent balance and start.
// Include prior short-window spend in a still-open longer entitlement.
func windowDebits(tx *gorm.DB, id int, start, afterLog int64) (int64, error) {
	var used int64
	err := tx.Model(&SeatWalletOperation{}).Where("user_id=? AND created_at>=? AND (log_id=0 OR log_id>?)", id, start, afterLog).
		Select("COALESCE(SUM(CASE WHEN adjustment<>'' THEN adjusted_quota WHEN state=? THEN actual_quota WHEN state=? THEN 0 ELSE reserved_quota END),0)", WalletSettled, WalletRefunded).Scan(&used).Error
	if err != nil {
		return 0, err
	}
	if used < 0 {
		return 0, ErrWalletConflict
	}
	return used, nil
}
