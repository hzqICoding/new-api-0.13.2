package model

import (
	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"time"
)

// Must hold the user row. Tag the exact set of outstanding operations,
// including pending task corrections, even when a new admission occurs
// in the very same second. Keep the original request and price unchanged.
func isolateOpen(tx *gorm.DB, u *User) error {
	if !IsCarpoolSeatGroup(u.Group) || !HasSeatWalletLedger(tx) {
		return nil
	}
	return tx.Model(&SeatWalletOperation{}).Where("user_id=? AND isolated_at=0 AND (state NOT IN ? OR (task_ref<>'' AND adjustment=''))", u.Id, []string{WalletRefunded, WalletSettled}).UpdateColumn("isolated_at", time.Now().Unix()).Error
}

// A committed transfer moves the secret and lifetime counters to a new row.
// Use that row for debits, never for the historical log or fresh admission.
func settlementToken(tx *gorm.DB, op *SeatWalletOperation, u *User, authorize bool) (*Token, error) {
	if authorize {
		return walletToken(tx, op, true)
	}
	if u.Group == op.SeatGroup {
		t, err := walletToken(tx, op, false)
		if err == nil || err != ErrWalletConflict {
			return t, err
		}
	}
	if op.TokenIdentity == "" || !IsCarpoolSeatGroup(u.Group) {
		return nil, ErrWalletConflict
	}
	var moves []SeatTransferOperation
	if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Where("user_id=? AND state=?", u.Id, seatTransferCommitted).Find(&moves).Error; err != nil {
		return nil, err
	}
	type link struct {
		id       int
		from, to string
	}
	links := map[int]link{}
	for _, m := range moves {
		var pairs []seatTransferToken
		if !IsCarpoolSeatGroup(m.SourceGroup) || !IsCarpoolSeatGroup(m.TargetGroup) || m.SourceGroup == m.TargetGroup || common.UnmarshalJsonStr(m.TokensJSON, &pairs) != nil {
			return nil, ErrWalletConflict
		}
		for _, p := range pairs {
			if p.OldID <= 0 || p.NewID <= p.OldID || links[p.OldID].id != 0 {
				return nil, ErrWalletConflict
			}
			links[p.OldID] = link{p.NewID, m.SourceGroup, m.TargetGroup}
		}
	}
	current := *op
	for {
		l, ok := links[current.TokenID]
		if !ok {
			break
		}
		if l.from != current.SeatGroup {
			return nil, ErrWalletConflict
		}
		var prior Token
		if err := tx.Unscoped().Clauses(clause.Locking{Strength: "SHARE"}).Select("id", "user_id", "group", "deleted_at").Where("id=? AND user_id=?", current.TokenID, u.Id).Take(&prior).Error; err != nil {
			return nil, err
		}
		if !prior.DeletedAt.Valid || prior.Group != l.from {
			return nil, ErrWalletConflict
		}
		current.TokenID, current.SeatGroup = l.id, l.to
	}
	if current.TokenID == op.TokenID || current.SeatGroup != u.Group {
		return nil, ErrWalletConflict
	}
	return walletToken(tx, &current, false)
}

// Offline, additive-only migration. Do not auto-alter the rest of the
// production ledger. An incompatible existing definition needs review.
func MigrateSeatIsolation(db *gorm.DB) error {
	if db == nil || !db.Migrator().HasTable(&SeatWalletOperation{}) {
		return ErrWalletUnavailable
	}
	if !db.Migrator().HasColumn(&SeatWalletOperation{}, "isolated_at") {
		if err := db.Migrator().AddColumn(&SeatWalletOperation{}, "IsolatedAt"); err != nil {
			return err
		}
	}
	if !SeatIsolationReady(db) {
		return ErrWalletUnavailable
	}
	return nil
}

func SeatIsolationReady(db *gorm.DB) bool {
	if db == nil {
		return false
	}
	if db.Dialector.Name() != "mysql" {
		return db.Migrator().HasColumn(&SeatWalletOperation{}, "isolated_at")
	}
	var n int64
	return db.Raw("SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='seat_wallet_operations' AND column_name='isolated_at' AND data_type='bigint' AND is_nullable='NO' AND column_default='0'").Scan(&n).Error == nil && n == 1
}
