package model

import (
	"math"
	"os"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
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

// Call after locking the user, before any snapshot from an earlier state.
func cycleFloor(tx *gorm.DB, id int) (int64, error) {
	windows, err := loadCycleWindows(tx, id)
	if err != nil || len(windows.Windows) > 0 {
		return windows.floor(), err
	}
	return legacyCycleFloor(tx, id)
}

func legacyCycleFloor(tx *gorm.DB, id int) (int64, error) {
	var r SeatResetIntent
	err := tx.Select("cycle_start").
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
	// A completed manual grant can predate delivery of an early upstream
	// rollover. Fence the obsolete single-window command permanently. This
	// does not assert that CP may extend the cycle: CP must prove ownership,
	// its original grant and receipt separately. Never suppress other windows.
	if !in.Manual && len(in.RolledWindows) == 0 && len(in.Constraints) == 0 {
		var prior SeatResetIntent
		q := tx.Where("target_id=? AND actor_id=? AND expected_group=? AND state=? AND instance=? AND cycle_start>=? AND cycle_start<? AND ceiling_quota=?",
			u.Id, in.ActorID, u.Group, "applied", manualMarker, in.CycleStart, in.ExpiresAt, in.CeilingQuota).
			Order("cycle_start DESC").Limit(1).Find(&prior)
		if q.Error != nil {
			return q.Error
		}
		if prior.ID != "" && prior.ActiveBusinessKey != nil && prior.BusinessKey == *prior.ActiveBusinessKey && prior.Quota == in.CeilingQuota {
			r.ActiveBusinessKey = nil
			r.State, r.Instance, r.Epoch, r.Version = "cancelled", "manual-covered", epoch, 1
			r.CycleStart, r.WindowSeconds = in.CycleStart, in.WindowSeconds
			op.Cancelled = true
			return tx.Save(op).Error
		}
	}
	next := in.CeilingQuota
	windows, err := loadCycleWindows(tx, u.Id)
	if err != nil {
		return err
	}
	windows.Generation = common.GetUUID()
	if in.Manual {
		in.CycleStart = now
		if err := isolateOpen(tx, u); err != nil {
			return err
		}
		windows.Windows = nil
		if err := windows.save(tx, u.Id); err != nil {
			return err
		}
	} else {
		if err := in.applyWindows(tx, u.Id, now, &windows); err != nil {
			return err
		}
		next = windows.minimum()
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

func (in SeatResetRequest) applyWindows(tx *gorm.DB, id int, now int64, state *cycleWindows) error {
	rolled := in.RolledWindows
	if len(rolled) == 0 {
		rolled = [][]int64{{in.WindowSeconds, in.CycleStart, in.CeilingQuota}}
	}
	if state.LastRolled == nil {
		state.LastRolled = map[int64]int64{}
	}
	var prior []cycleWindow
	if state.Group == in.ExpectedGroup {
		prior = state.Windows
	}
	state.Group = in.ExpectedGroup
	state.Windows = make([]cycleWindow, 0, len(rolled)+len(in.Constraints))
	seen := make(map[int64]bool, cap(state.Windows))
	primary, ceiling := false, int64(math.MaxInt64)
	for _, w := range rolled {
		if len(w) != 3 || w[0] <= 0 || w[1] <= 0 || w[1] > now || w[2] < 0 ||
			in.ExpiresAt <= w[1] || in.ExpiresAt-w[1] > w[0] || seen[w[0]] || state.LastRolled[w[0]] >= w[1] {
			return ErrAdminResourceConflict
		}
		var prev SeatResetIntent
		if err := tx.Select("id").Where("target_id=? AND state=? AND cycle_start>=? AND (window_seconds=? OR window_seconds=0)", id, "applied", w[1], w[0]).Limit(1).Find(&prev).Error; err != nil {
			return err
		}
		if prev.ID != "" {
			return ErrAdminResourceConflict
		}
		seen[w[0]] = true
		state.LastRolled[w[0]] = w[1]
		primary = primary || w[0] == in.WindowSeconds && w[1] == in.CycleStart
		ceiling = min(ceiling, w[2])
		state.Windows = append(state.Windows, cycleWindow{Seconds: w[0], Start: w[1], Balance: w[2]})
	}
	if !primary || ceiling != in.CeilingQuota {
		return ErrAdminResourceConflict
	}
	for _, c := range in.Constraints {
		if (len(c) != 3 && len(c) != 4) || c[0] <= 0 || c[0] > now || c[1] < 0 || c[2] < 0 {
			return ErrAdminResourceConflict
		}
		var seconds int64
		if len(c) == 4 {
			seconds = c[3]
			if seconds <= 0 || seen[seconds] {
				return ErrAdminResourceConflict
			}
			seen[seconds] = true
		}
		state.Windows = append(state.Windows, cycleWindow{Seconds: seconds, Start: c[0], AfterLog: c[2], Balance: c[1]})
	}
	for i := range state.Windows {
		w := &state.Windows[i]
		if i >= len(rolled) {
			preserved := false
			for _, old := range prior {
				if w.Seconds == old.Seconds && w.Start == old.Start && w.AfterLog == old.AfterLog {
					w.Balance, preserved = old.Balance, true
					break
				}
			}
			if preserved {
				continue
			}
		}
		spent, err := windowDebits(tx, id, w.Start, w.AfterLog)
		if err != nil {
			return err
		}
		w.Balance -= spent
	}
	return state.save(tx, id)
}

func (in SeatResetRequest) constraintDigest() string {
	if len(in.RolledWindows) != 0 {
		b, _ := common.Marshal([][][]int64{in.RolledWindows, in.Constraints})
		return digest139(string(b))
	}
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
		Where("isolated_at=0 OR (isolated_at>? AND state IN ?)", start, []string{WalletSettled, WalletRefunded}).
		Select("COALESCE(SUM(CASE WHEN adjustment<>'' THEN adjusted_quota WHEN state=? THEN actual_quota WHEN state=? THEN 0 ELSE reserved_quota END),0)", WalletSettled, WalletRefunded).Scan(&used).Error
	if err != nil {
		return 0, err
	}
	if used < 0 {
		return 0, ErrWalletConflict
	}
	return used, nil
}
