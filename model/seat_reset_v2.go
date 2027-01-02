package model

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// One intent per entitlement. Versioned, single-use capabilities are issued
// only after the previous consumption boundary is stable. A boot ID prevents
// replay of a process-local gate after a restart in the same writer epoch.
type SeatResetIntent struct {
	CycleStart, BoundaryLogID, WindowSeconds int64
	ID                                       string `gorm:"size:32;primaryKey"`
	BusinessKey                              string `gorm:"size:64;index:idx_reset_business_audit;not null"`
	// A cancellation preserves the immutable receipt but atomically frees
	// the unique slot. SQL NULLs are distinct in all three supported engines.
	ActiveBusinessKey                                   *string `gorm:"size:64;uniqueIndex"`
	Binding                                             string  `gorm:"size:64;not null"`
	ActorID                                             int
	TargetID                                            int    `gorm:"index"`
	ExpectedGroup                                       string `gorm:"size:64"`
	ExpiresAt                                           int64
	LeaseID                                             string `gorm:"size:32"`
	TokenHash                                           string `gorm:"size:64"`
	Instance                                            string `gorm:"size:32"`
	Epoch, Version, LeaseUntil                          int64
	State                                               string `gorm:"size:16"`
	BeforeQuota, Quota, LogID, DeltaQuota, CeilingQuota int64
	CreatedAt, UpdatedAt                                int64
}

type SeatResetRequest struct {
	Constraints                                      [][]int64
	RolledWindows                                    [][]int64
	Manual                                           bool
	CycleStart, WindowSeconds                        int64
	ActorID, ActorRole, TargetID                     int
	OperationID, ExpectedGroup, BusinessKey, Binding string
	ExpiresAt                                        int64
	ExecutionToken, LeaseID                          string
	ExpectedQuota, LogID, DeltaQuota, CeilingQuota   int64
}

type SeatResetResult struct {
	Started        int64  `json:"started,omitempty"`
	BoundaryLogID  int64  `json:"boundary_log_id"`
	OperationID    string `json:"operation_id"`
	BusinessKey    string `json:"business_key"`
	Binding        string `json:"binding"`
	State          string `json:"state"`
	Quota          int64  `json:"quota"`
	CurrentQuota   int64  `json:"current_quota"`
	BeforeQuota    int64  `json:"before_quota"`
	LogID          int64  `json:"log_id"`
	DeltaQuota     int64  `json:"delta_quota"`
	CeilingQuota   int64  `json:"ceiling_quota"`
	LeaseID        string `json:"lease_id,omitempty"`
	ExecutionToken string `json:"execution_token,omitempty"`
	LeaseUntil     int64  `json:"lease_until,omitempty"`
}

var resetInstance = common.GetUUID()

func ResetV2Actor(id int) bool {
	return id > 0 && os.Getenv("NEWAPI_SEAT_RESET_V2_ACTOR") == strconv.Itoa(id)
}
func ResetV2Selected(id int) bool {
	return id > 0 && seatListed("NEWAPI_SEAT_RESET_V2_USERS", id)
}
func seatListed(name string, id int) bool {
	list := os.Getenv(name)
	if list == "" || id <= 0 {
		return false
	}
	for _, s := range strings.Split(list, ",") {
		if strings.TrimSpace(s) == strconv.Itoa(id) {
			return true
		}
	}
	return false
}

func resetWriter() int64 {
	if w := currentWriter.Load(); w != nil && w.valid() {
		return w.epoch
	}
	return 0
}

func digest139(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func MigrateSeatResetV2(db *gorm.DB) error {
	if db == nil || os.Getenv("LOG_SQL_DSN") != "" {
		return ErrWalletUnavailable
	}
	return db.AutoMigrate(&SeatResetIntent{}, &SeatUsageAttempt{}, &SeatCancelReceipt{}, &SeatCycleWindowBalance{}, &SeatAccessPolicy{})
}

func (in SeatResetRequest) result(state string) SeatResetResult {
	return SeatResetResult{OperationID: in.OperationID, BusinessKey: in.BusinessKey, Binding: in.Binding, State: state}
}

func (r *SeatResetIntent) matches(in SeatResetRequest) bool {
	return r.ID == in.OperationID && r.ActorID == in.ActorID && r.TargetID == in.TargetID && r.BusinessKey == in.BusinessKey && r.Binding == in.Binding && r.ExpectedGroup == in.ExpectedGroup && r.ExpiresAt == in.ExpiresAt
}
func (r *SeatResetIntent) held() bool {
	return r.Instance == resetInstance && r.Epoch > 0 && r.Epoch == resetWriter() && r.LeaseUntil > time.Now().Unix() && currentBarrier(r.TargetID, r.LeaseID)
}

func (r *SeatResetIntent) receipt(in SeatResetRequest) SeatResetResult {
	out := in.result(r.State)
	if r.State == "held" && !r.held() {
		out.State = "released"
	}
	if r.State == "applied" || out.State == "held" {
		out.BoundaryLogID = r.BoundaryLogID
		if r.Instance == manualMarker {
			out.Started = r.CycleStart
		}
		out.BeforeQuota, out.Quota, out.LogID = r.BeforeQuota, r.Quota, r.LogID
		out.DeltaQuota, out.CeilingQuota = r.DeltaQuota, r.CeilingQuota
		if r.held() {
			out.LeaseID, out.LeaseUntil = r.LeaseID, r.LeaseUntil
		}
	}
	return out
}

func readReset(db *gorm.DB, in SeatResetRequest) (SeatResetIntent, error) {
	var r SeatResetIntent
	// Old cancelled IDs continue to resolve after the next holder appears.
	err := db.Session(&gorm.Session{}).Where("id = ?", in.OperationID).Take(&r).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		var holder SeatResetIntent
		q := db.Session(&gorm.Session{}).Select("id").Where("active_business_key = ?", in.BusinessKey).Limit(1).Find(&holder)
		if q.Error != nil {
			return r, q.Error
		}
		if holder.ID != "" {
			return r, ErrAdminResourceConflict
		}
		return r, nil
	}
	if err == nil && (!r.matches(in) || (r.State == "cancelled") != (r.ActiveBusinessKey == nil) || r.ActiveBusinessKey != nil && *r.ActiveBusinessKey != r.BusinessKey) {
		return r, ErrAdminResourceConflict
	}
	return r, err
}

func resetBoundary(tx *gorm.DB, user *User, in SeatResetRequest) (int64, error) {
	if user.Status != common.UserStatusEnabled || user.Role >= in.ActorRole || user.Group != in.ExpectedGroup || user.DeletedAt.Valid {
		return 0, ErrAdminResourceConflict
	}
	if pending, err := seatTransferPending(tx, user.Id); err != nil {
		return 0, err
	} else if pending {
		return 0, ErrAdminResourceConflict
	}
	if err := guardWalletPending(tx, user); err != nil {
		if errors.Is(err, ErrAdminResourceConflict) {
			return 0, ErrWalletBusy
		}
		return 0, err
	}
	if common.BatchUpdateEnabled {
		var pending seatTransferQuotaChanges
		if pending.read(BatchUpdateTypeUserQuota, user.Id) != 0 {
			return 0, ErrAdminResourceConflict
		}
	}
	var watermark int64
	err := tx.Model(&Log{}).Where("user_id = ? AND type = ?", user.Id, LogTypeConsume).Select("COALESCE(MAX(id), 0)").Scan(&watermark).Error
	return watermark, err
}

func (in SeatResetRequest) read(ctx context.Context) (SeatResetResult, error) {
	db, err := walletDB(ctx)
	if err != nil {
		return SeatResetResult{}, err
	}
	r, err := readReset(db, in)
	if errors.Is(err, ErrAdminResourceConflict) {
		return in.result("conflict"), nil
	}
	if err != nil {
		return SeatResetResult{}, err
	}
	if r.ID == "" {
		var legacy AdminQuotaResetOperation
		q := db.Select("id").Where("id = ?", in.OperationID).Limit(1).Find(&legacy)
		if q.Error != nil {
			return SeatResetResult{}, q.Error
		}
		if legacy.ID != "" {
			return in.result("conflict"), nil
		}
		return in.result("missing"), nil
	}
	out := r.receipt(in)
	err = db.Unscoped().Model(&User{}).Where("id = ?", in.TargetID).Select("quota").Scan(&out.CurrentQuota).Error
	return out, err
}

// Called only after authentication. A release never cancels the entitlement.
// A cancelled intent remains a tombstone, even if no prepare arrived first.
func SeatResetV2(ctx context.Context, action string, in SeatResetRequest) (SeatResetResult, error) {
	if in.ActorID <= 0 || in.ActorRole < common.RoleAdminUser || in.TargetID <= 0 || !IsCarpoolSeatGroup(in.ExpectedGroup) || len(in.OperationID) != 32 || len(in.Binding) != 64 || len(in.BusinessKey) != 64 || in.ExpiresAt <= 0 ||
		!ResetV2Actor(in.ActorID) {
		return SeatResetResult{}, ErrWalletUnavailable
	}
	switch action {
	case "receipt":
		return in.read(ctx)
	case "manual":
		if !cycle146Enabled() || common.RedisEnabled || !DurableSeatWalletEnabled() || in.CeilingQuota < 0 || in.WindowSeconds != 0 || in.CycleStart != 0 || len(in.Constraints) != 0 || len(in.RolledWindows) != 0 {
			return SeatResetResult{}, ErrWalletUnavailable
		}
		in.Manual = true
		action = "rollover"
	case "rollover":
		if in.Manual || !cycle146Enabled() || common.RedisEnabled || !DurableSeatWalletEnabled() ||
			in.WindowSeconds <= 0 || in.CycleStart <= 0 || in.CeilingQuota < 0 ||
			in.ExpiresAt <= in.CycleStart || in.ExpiresAt-in.CycleStart > in.WindowSeconds {
			return SeatResetResult{}, ErrWalletUnavailable
		}
	case "cancel", "release", "prepare", "apply":
	default:
		return in.result("conflict"), nil
	}
	if resetWriter() == 0 {
		return SeatResetResult{}, ErrWriterUnavailable
	}
	var gate *resetBarrier
	if action == "prepare" || action == "apply" {
		if !ResetV2Selected(in.TargetID) || common.RedisEnabled || !DurableSeatWalletEnabled() {
			return SeatResetResult{}, ErrWalletUnavailable
		}
		if action == "prepare" {
			prior, err := in.read(ctx)
			if err != nil || prior.State == "applied" || prior.State == "cancelled" || prior.State == "conflict" {
				return prior, err
			}
			if in.ExpiresAt <= time.Now().Unix() {
				return in.result("conflict"), nil
			}
			user, e := readRelayUserIdentity(ctx, in.TargetID)
			if e != nil {
				return SeatResetResult{}, e
			}
			if user.Group != in.ExpectedGroup || user.Role >= in.ActorRole || user.Status != common.UserStatusEnabled {
				return in.result("conflict"), nil
			}
			{
				var pending SeatWalletOperation
				closed := []string{WalletSettled, WalletRefunded}
				if seatActive(in.TargetID) {
					closed = append(closed, WalletReserved, WalletAccepted, WalletDispatching)
				}
				q := DB.WithContext(ctx).Select("id").Where("user_id = ? AND (state NOT IN ? OR (task_ref <> ? AND adjustment = ?))", in.TargetID, closed, "", "").Limit(1).Find(&pending)
				if q.Error != nil {
					return SeatResetResult{}, q.Error
				}
				if pending.ID != "" {
					return in.result("review"), nil
				}
			}
			gate, err = beginBarrier(ctx, in.TargetID, in.OperationID, in.ExpiresAt, 15*time.Second)
			if err != nil {
				return in.result("busy"), nil
			}
		}
	}
	result, err := in.commit(ctx, action, gate)
	if gate != nil {
		seatRelayAdmissions.Lock()
		gate.preparing = false
		if err != nil || result.State != "held" {
			endBarrierLocked(in.TargetID, gate)
		}
		seatRelayAdmissions.Unlock()
	}
	if errors.Is(err, ErrWalletBusy) {
		return in.result("review"), nil
	}
	if errors.Is(err, ErrAdminResourceConflict) {
		return in.result("conflict"), nil
	}
	if err == nil {
		if action == "cancel" && result.State == "cancelled" {
			releaseBarrier(in.TargetID, in.OperationID, "")
		}
		if action == "release" && result.State != "conflict" {
			releaseBarrier(in.TargetID, in.OperationID, in.LeaseID)
		}
	}
	return result, err
}

func (in SeatResetRequest) commit(ctx context.Context, action string, gate *resetBarrier) (out SeatResetResult, err error) {
	err = walletTx(ctx, func(tx *gorm.DB) error {
		epoch := resetWriter()
		if epoch == 0 {
			return ErrWriterUnavailable
		}
		// Take the seat lock before the first snapshot read. Reservations and
		// completions serialize on this row, never on the network lifetime of a stream.
		var cycleUser *User
		if action == "rollover" {
			u, err := walletUser(tx, in.TargetID)
			if err != nil {
				return err
			}
			cycleUser = u
		}
		legacy, e := lockQuotaResetOperation(tx, in.OperationID, in.ActorID, in.TargetID)
		if e != nil {
			return e
		}
		r, e := readReset(tx.Clauses(clause.Locking{Strength: "UPDATE"}), in)
		if e != nil {
			return e
		}
		create := r.ID == ""
		if create {
			if (action != "prepare" && action != "cancel" && action != "rollover") || legacy.Applied || legacy.Cancelled || legacy.ExpiresAt != 0 {
				return ErrAdminResourceConflict
			}
			r = SeatResetIntent{ID: in.OperationID, BusinessKey: in.BusinessKey, ActiveBusinessKey: &in.BusinessKey, Binding: in.Binding, TargetID: in.TargetID, ActorID: in.ActorID, ExpectedGroup: in.ExpectedGroup, ExpiresAt: in.ExpiresAt}
			legacy.ExpiresAt = -1 // Reserved V2 namespace, also fences the legacy POST and DELETE.
			if e = tx.Save(legacy).Error; e != nil {
				return e
			}
		}
		if legacy.ExpiresAt != -1 || legacy.Applied != (r.State == "applied") || legacy.Cancelled != (r.State == "cancelled") {
			return ErrAdminResourceConflict
		}
		if action == "release" {
			if in.LeaseID == "" || r.LeaseID != in.LeaseID {
				return ErrAdminResourceConflict
			}
			r.LeaseUntil, r.TokenHash = 0, ""
			if r.State == "held" {
				r.State = "released"
			}
		} else if r.State == "applied" || r.State == "cancelled" {
			if r.State == "applied" && action == "rollover" && (!in.matchesDirect(r)) {
				return ErrAdminResourceConflict
			}
			if r.State == "applied" && action == "apply" && (in.DeltaQuota != r.DeltaQuota || in.CeilingQuota != r.CeilingQuota || in.ExpectedQuota != r.BeforeQuota || in.LogID != r.LogID) {
				return ErrAdminResourceConflict
			}
			out = r.receipt(in)
			return tx.Unscoped().Model(&User{}).Select("quota").Where("id = ?", in.TargetID).Scan(&out.CurrentQuota).Error
		} else if action == "rollover" {
			if !create {
				return ErrAdminResourceConflict
			}
			if e = in.rollover(tx, cycleUser, &r, legacy, epoch); e != nil {
				return e
			}
		} else if action == "cancel" {
			r.ActiveBusinessKey = nil
			r.State, r.TokenHash, r.LeaseUntil = "cancelled", "", 0
			legacy.Cancelled = true
			if e = tx.Save(legacy).Error; e != nil {
				return e
			}
		} else {
			user, e := walletUser(tx, in.TargetID)
			if e != nil {
				return e
			}
			watermark, e := resetBoundary(tx, user, in)
			if e != nil {
				return e
			}
			if action == "prepare" && r.Version > 0 && (r.CycleStart != in.CycleStart || r.WindowSeconds != in.WindowSeconds) {
				return ErrAdminResourceConflict
			}
			if action == "prepare" {
				r.CycleStart = in.CycleStart
				r.WindowSeconds = in.WindowSeconds
			}
			if r.CycleStart > 0 {
				var prior SeatResetIntent
				newer := tx.Select("id").Where("target_id = ? AND state = ? AND cycle_start >= ? AND id <> ? AND (window_seconds = ? OR window_seconds = 0 OR ? = 0)", in.TargetID, "applied", r.CycleStart, r.ID, r.WindowSeconds, r.WindowSeconds).Limit(1).Find(&prior)
				if newer.Error != nil {
					return newer.Error
				}
				if prior.ID != "" {
					return ErrAdminResourceConflict
				}
			}
			boundary, e := cycleBoundary(tx, user.Id, user.Group, r.CycleStart, watermark)
			if e != nil {
				return e
			}
			switch action {
			case "prepare":
				if gate == nil || !currentBarrier(user.Id, gate.lease) || gate.until.Unix() <= time.Now().Unix() {
					return ErrAdminResourceConflict
				}
				token := common.GetUUID() + common.GetUUID()
				r.BoundaryLogID = boundary
				r.Version++
				r.TokenHash, r.LeaseID, r.LeaseUntil, r.Instance, r.Epoch = digest139(token), gate.lease, gate.until.Unix(), resetInstance, epoch
				r.State, r.LogID, r.Quota, r.BeforeQuota = "held", watermark, int64(user.Quota), int64(user.Quota)
				out = r.receipt(in)
				out.ExecutionToken = token
			case "apply":
				if r.BoundaryLogID != boundary || r.State != "held" || !r.held() || r.LeaseID != in.LeaseID || subtle.ConstantTimeCompare([]byte(digest139(in.ExecutionToken)), []byte(r.TokenHash)) != 1 ||
					r.LogID != watermark || watermark != in.LogID || r.BeforeQuota != int64(user.Quota) || r.BeforeQuota != in.ExpectedQuota || in.CeilingQuota < 0 {
					return ErrAdminResourceConflict
				}
				sum, ok := seatTransferQuotaSum(user.Quota, in.DeltaQuota)
				if !ok {
					return ErrAdminResourceConflict
				}
				r.DeltaQuota, r.CeilingQuota, r.Quota = in.DeltaQuota, in.CeilingQuota, min(int64(sum), in.CeilingQuota)
				r.State, r.TokenHash = "applied", ""
				if e = tx.Model(user).UpdateColumn("quota", r.Quota).Error; e != nil {
					return e
				}
				legacy.Applied, legacy.DeltaQuota, legacy.CeilingQuota, legacy.ExpectedGroup = true, r.DeltaQuota, r.CeilingQuota, r.ExpectedGroup
				if e = tx.Save(legacy).Error; e != nil {
					return e
				}
				out = r.receipt(in)
			default:
				return ErrAdminResourceConflict
			}
			out.CurrentQuota = r.Quota
		}
		if create {
			e = tx.Create(&r).Error
		} else {
			e = tx.Save(&r).Error
		}
		if e != nil {
			return e
		}
		if action == "prepare" || action == "apply" {
			if !r.held() || !ResetV2Selected(in.TargetID) {
				return ErrAdminResourceConflict
			}
		} else {
			out = r.receipt(in)
			if e = tx.Unscoped().Model(&User{}).Where("id = ?", in.TargetID).Select("quota").Scan(&out.CurrentQuota).Error; e != nil {
				return e
			}
		}
		return AssertWriterLease(tx)
	})
	return out, err
}

// The gateway cannot synthesize ownership from time proximity. Any missing
// ledger link, unresolved correction, out-of-order log or late previous-cycle
// operation makes this boundary unsafe to use for an entitlement grant.
func cycleBoundary(tx *gorm.DB, id int, group string, start, high int64) (int64, error) {
	if start == 0 {
		return high, nil
	}
	if start < 0 || start > time.Now().Unix() {
		return 0, ErrAdminResourceConflict
	}
	var low int64
	if err := tx.Model(&Log{}).Where("user_id = ? AND type = ? AND created_at < ?", id, LogTypeConsume, start).Select("COALESCE(MAX(id), 0)").Scan(&low).Error; err != nil {
		return 0, err
	}
	// The watermark indexes consumption only. A pre-period refund may have
	// any ID relative to low, including when there was no previous consumption.
	// A current refund still needs review: CP aggregates positive consume rows.
	if low > high {
		return 0, ErrWalletBusy
	}
	var bad, logs int64
	if err := tx.Model(&Log{}).Where("user_id = ? AND created_at >= ? AND ((type = ? AND id <= ?) OR type = ?)", id, start, LogTypeConsume, low, LogTypeRefund).Limit(1).Select("id").Scan(&bad).Error; err != nil {
		return 0, err
	}
	if bad != 0 {
		return 0, ErrWalletBusy
	}
	if low == high {
		return low, nil
	}
	if err := tx.Model(&Log{}).Where("user_id = ? AND type = ? AND id > ? AND id <= ?", id, LogTypeConsume, low, high).Count(&logs).Error; err != nil {
		return 0, err
	}
	var counts struct{ N, DistinctLogs, Matches, Transfers, Tasks int64 }
	err := tx.Table("seat_wallet_operations AS w").Joins("LEFT JOIN logs AS l ON l.id = w.log_id").
		Where("w.user_id = ? AND w.log_id > ? AND w.log_id <= ?", id, low, high).
		Select("COUNT(*) AS n, COUNT(DISTINCT w.log_id) AS distinct_logs, "+
			"COALESCE(SUM(CASE WHEN w.state = ? AND w.created_at >= ? AND l.created_at >= ? AND ? = w.seat_group AND l.type = ? AND l.user_id = w.user_id AND l.token_id = w.token_id AND l.channel_id = w.channel_id AND l.quota = w.actual_quota AND l.request_id = w.request_id THEN 1 ELSE 0 END),0) AS matches, "+
			"COALESCE(SUM(CASE WHEN w.seat_group <> ? THEN 1 ELSE 0 END),0) AS transfers, "+
			"COALESCE(SUM(CASE WHEN w.task_ref <> '' OR w.adjustment <> '' THEN 1 ELSE 0 END),0) AS tasks",
			WalletSettled, start, start, clause.Column{Table: "l", Name: "group"}, LogTypeConsume, group).Scan(&counts).Error
	if err != nil {
		return 0, err
	}
	if counts.N != counts.DistinctLogs || counts.N != counts.Matches {
		return 0, ErrWalletBusy
	}
	if counts.Transfers > 0 {
		if err := verifyCycleTransfers(tx, id, group, low, high); err != nil {
			return 0, err
		}
	}
	var extra int64
	if counts.Tasks > 0 {
		extra, err = verifyCycleTasks(tx, id, start, low, high)
		if err != nil {
			return 0, err
		}
	}
	if counts.N+extra != logs {
		return 0, ErrWalletBusy
	}
	return low, nil
}

// A completed task is safe when it has a final receipt, and any additional
// charge is linked to exactly one distinct in-period consumption log.
func verifyCycleTasks(tx *gorm.DB, id int, start, low, high int64) (int64, error) {
	var tasks []SeatWalletOperation
	q := tx.Select("task_ref", "adjustment", "actual_quota", "adjusted_quota", "adjustment_log_id", "log_id", "token_id", "channel_id", "seat_group", "request_id").
		Where("user_id = ? AND log_id > ? AND log_id <= ? AND (task_ref <> '' OR adjustment <> '')", id, low, high)
	if e := q.Find(&tasks).Error; e != nil {
		return 0, e
	}
	extra := map[int]SeatWalletOperation{}
	for _, w := range tasks {
		kind, raw, ok := strings.Cut(w.TaskRef, ":")
		tid, err := strconv.ParseInt(raw, 10, 64)
		if !ok || err != nil || tid <= 0 || (kind != "task" && kind != "mj") || w.Adjustment != "task" || w.AdjustedQuota < w.ActualQuota || w.ActualQuota < 0 || w.AdjustedQuota > MaxSeatWalletOperationQuota {
			return 0, ErrWalletBusy
		}
		if w.AdjustedQuota == w.ActualQuota {
			if w.AdjustmentLogID != 0 {
				return 0, ErrWalletBusy
			}
			continue
		}
		if _, dup := extra[w.AdjustmentLogID]; dup || w.AdjustmentLogID <= w.LogID || int64(w.AdjustmentLogID) > high {
			return 0, ErrWalletBusy
		}
		extra[w.AdjustmentLogID] = w
	}
	keys := make([]int, 0, len(extra))
	for k := range extra {
		keys = append(keys, k)
	}
	for len(keys) > 0 {
		size := min(len(keys), 250)
		ids := keys[:size]
		keys = keys[size:]
		var overlap int64
		if e := tx.Model(&SeatWalletOperation{}).Where("user_id=? AND log_id IN ?", id, ids).Count(&overlap).Error; e != nil {
			return 0, e
		}
		if overlap != 0 {
			return 0, ErrWalletBusy
		}
		var rows []Log
		if e := tx.Select("id", "user_id", "group", "token_id", "channel_id", "request_id", "quota", "type", "created_at").Where("id IN ?", ids).Find(&rows).Error; e != nil {
			return 0, e
		}
		if len(rows) != size {
			return 0, ErrWalletBusy
		}
		for _, l := range rows {
			w := extra[l.Id]
			if l.UserId != id || l.Group != w.SeatGroup || l.TokenId != w.TokenID || l.ChannelId != w.ChannelID || l.RequestId != w.RequestID || l.Type != LogTypeConsume || l.CreatedAt < start || l.Quota != w.AdjustedQuota-w.ActualQuota {
				return 0, ErrWalletBusy
			}
		}
	}
	return int64(len(extra)), nil
}

// A group name alone proves nothing. Follow committed old -> new token IDs
// for this user only, including multiple moves. No credential data is read.
func verifyCycleTransfers(tx *gorm.DB, id int, group string, low, high int64) error {
	type segment struct {
		TokenID   int
		SeatGroup string
	}
	var from []segment
	if e := tx.Model(&SeatWalletOperation{}).Distinct("token_id", "seat_group").Where("user_id = ? AND log_id > ? AND log_id <= ? AND seat_group <> ?", id, low, high, group).Find(&from).Error; e != nil {
		return e
	}
	var history []SeatTransferOperation
	if e := tx.Select("source_group", "target_group", "tokens_json").Where("user_id = ? AND state = ?", id, seatTransferCommitted).Find(&history).Error; e != nil {
		return e
	}
	next := map[int]segment{}
	groups := map[int]string{}
	origins := map[int]bool{}
	for _, op := range history {
		var pairs []seatTransferToken
		if !IsCarpoolSeatGroup(op.SourceGroup) || !IsCarpoolSeatGroup(op.TargetGroup) || op.SourceGroup == op.TargetGroup || common.UnmarshalJsonStr(op.TokensJSON, &pairs) != nil {
			return ErrWalletBusy
		}
		for _, p := range pairs {
			if _, exists := next[p.OldID]; exists || origins[p.NewID] || p.OldID <= 0 || p.NewID <= p.OldID {
				return ErrWalletBusy
			}
			origins[p.NewID] = true
			groups[p.OldID] = op.SourceGroup
			next[p.OldID] = segment{p.NewID, op.TargetGroup}
		}
	}
	required := map[int]string{}
	for _, s := range from {
		for {
			required[s.TokenID] = s.SeatGroup
			dst, ok := next[s.TokenID]
			if !ok {
				break
			}
			if groups[s.TokenID] != s.SeatGroup {
				return ErrWalletBusy
			}
			s = dst
		}
		if s.SeatGroup != group {
			return ErrWalletBusy
		}
	}
	ids := make([]int, 0, len(required))
	for k := range required {
		ids = append(ids, k)
	}
	for len(ids) > 0 {
		n := min(len(ids), 250)
		var rows []Token
		if e := tx.Unscoped().Select("id", "group", "deleted_at").Where("user_id=? AND id IN ?", id, ids[:n]).Find(&rows).Error; e != nil {
			return e
		}
		if len(rows) != n {
			return ErrWalletBusy
		}
		for _, t := range rows {
			_, moved := next[t.Id]
			if t.Group != required[t.Id] || moved && !t.DeletedAt.Valid {
				return ErrWalletBusy
			}
		}
		ids = ids[n:]
	}
	return nil
}
