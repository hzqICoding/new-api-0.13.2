package model

import (
	"context"
	"math"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The user row serializes all writes to this snapshot. Receipts stay immutable.
type SeatCycleWindowBalance struct {
	UserID   int    `gorm:"primaryKey;autoIncrement:false"`
	Snapshot string `gorm:"type:text;not null"`
}

type cycleWindow struct {
	Seconds, Start, AfterLog, Balance int64
	FirstToken                        int `json:",omitempty"`
}

type cycleWindows struct {
	// Immutable receipt most recently credited. Survives suspension and rebase.
	LastCreditID string `json:",omitempty"`
	Generation   string `json:",omitempty"`
	Windows      []cycleWindow
	LastRolled   map[int64]int64
	Group        string
}

func loadCycleWindows(tx *gorm.DB, id int) (cycleWindows, error) {
	var row SeatCycleWindowBalance
	var state cycleWindows
	// The user lock precedes the transaction's snapshot. A locking read of
	// a missing row here would gap-lock other users' first rollover in MySQL.
	err := tx.Where("user_id=?", id).Limit(1).Find(&row).Error
	if err != nil || row.UserID == 0 {
		return state, err
	}
	if common.UnmarshalJsonStr(row.Snapshot, &state) != nil {
		return state, ErrWalletConflict
	}
	return state, nil
}

func (s cycleWindows) floor() int64 {
	var oldestAllowed int64
	for _, w := range s.Windows {
		oldestAllowed = max(oldestAllowed, w.Start)
	}
	return oldestAllowed
}

func (s cycleWindows) save(tx *gorm.DB, id int) error {
	raw, err := common.Marshal(s)
	if err != nil {
		return err
	}
	return tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "user_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"snapshot"}),
	}).Create(&SeatCycleWindowBalance{UserID: id, Snapshot: string(raw)}).Error
}

func (s cycleWindows) minimum() int64 {
	amount := int64(math.MaxInt64)
	for _, w := range s.Windows {
		amount = min(amount, w.Balance)
	}
	return amount
}

func (w cycleWindow) includes(op *SeatWalletOperation) bool {
	return op.IsolatedAt == 0 && op.CreatedAt >= w.Start && (op.LogID == 0 || int64(op.LogID) > w.AfterLog) && op.TokenID >= w.FirstToken
}

// An actual transfer clamp is an added balance limit. Old reservations were
// never deducted from that limit, even if they still belong to a carried
// source window. Later admissions and settlements follow the new key rows.
func clampCycleWindows(tx *gorm.DB, user *User, ceiling int, pairs []seatTransferToken) error {
	if !cycleLedgerEnabled() || user.Quota <= ceiling || ceiling == 0 {
		return nil
	}
	state, err := loadCycleWindows(tx, user.Id)
	if err != nil || len(state.Windows) == 0 {
		return err
	}
	room, ok := seatTransferQuotaSum(int(state.minimum()), int64(ceiling-user.Quota))
	if !ok {
		return ErrWalletConflict
	}
	var firstToken int
	for _, p := range pairs {
		if firstToken == 0 || p.NewID < firstToken {
			firstToken = p.NewID
		}
	}
	if firstToken == 0 {
		var lastToken int64
		if err := tx.Unscoped().Model(&Token{}).Where("user_id=?", user.Id).Select("COALESCE(MAX(id),0)").Scan(&lastToken).Error; err != nil {
			return err
		}
		next, ok := seatTransferQuotaSum(int(lastToken), 1)
		if !ok {
			return ErrWalletConflict
		}
		firstToken = next
	}
	for i, w := range state.Windows {
		if w.FirstToken > 0 {
			state.Windows = append(state.Windows[:i], state.Windows[i+1:]...)
			break
		}
	}
	state.Windows = append(state.Windows, cycleWindow{Balance: int64(room), FirstToken: firstToken})
	return state.save(tx, user.Id)
}

// Only the difference of the two minima moves the scalar quota. A refund
// can free room in a nonlimiting window without increasing available quota.
func (s cycleWindows) post(tx *gorm.DB, op *SeatWalletOperation, delta int) (int, error) {
	before := s.minimum()
	changed := false
	for i := range s.Windows {
		w := &s.Windows[i]
		if !w.includes(op) {
			continue
		}
		next, ok := seatTransferQuotaSum(int(w.Balance), -int64(delta))
		if !ok {
			return 0, ErrWalletConflict
		}
		w.Balance = int64(next)
		changed = true
	}
	if !changed {
		return 0, nil
	}
	return int(before - s.minimum()), s.save(tx, op.UserID)
}

// Called once with the user locked, after resolving the credit operation ID.
func creditCycleWindow(tx *gorm.DB, id int, seconds, amount, transferIncrease int64) (int64, bool, error) {
	s, err := loadCycleWindows(tx, id)
	if err != nil {
		return 0, false, err
	}
	before := s.minimum()
	tracked, changed := false, false
	for i := range s.Windows {
		w := &s.Windows[i]
		var added int64
		switch {
		case w.Seconds == seconds:
			tracked, added = true, amount
		case w.FirstToken > 0:
			// CP's calculated increment can extend the temporary transfer
			// ceiling. A refund of an old reservation cannot extend it.
			added = transferIncrease
		}
		if added == 0 {
			continue
		}
		next, ok := seatTransferQuotaSum(int(w.Balance), added)
		if !ok {
			return 0, false, ErrWalletConflict
		}
		w.Balance, changed = int64(next), true
	}
	if !changed {
		return 0, tracked, nil
	}
	return s.minimum() - before, tracked, s.save(tx, id)
}

// Do not change the generation for ordinary traffic. A credit is valid only
// for the exact grant that CP observed, even if the next reset has the same
// end timestamp and routing group.
func (s cycleWindows) creditGeneration() string {
	if s.Generation == "" {
		return "initial"
	}
	return s.Generation
}
func SeatCreditGeneration(ctx context.Context, id int) (string, error) {
	if id <= 0 || !cycle146Enabled() || !DurableSeatWalletEnabled() || resetWriter() == 0 {
		return "", ErrWalletUnavailable
	}
	db, err := walletDB(ctx)
	if err != nil {
		return "", err
	}
	state, err := loadCycleWindows(db, id)
	if err != nil {
		return "", err
	}
	return state.creditGeneration(), nil
}
func advanceCreditGeneration(tx *gorm.DB, id int) error {
	if !cycleLedgerEnabled() {
		return nil
	}
	state, e := loadCycleWindows(tx, id)
	if e != nil {
		return e
	}
	state.Generation = common.GetUUID()
	return state.save(tx, id)
}
