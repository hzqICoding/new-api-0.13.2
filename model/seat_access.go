package model

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

var ErrSeatAccessInactive = errors.New("seat access is inactive")

// Runtime setup verifies the schema once. Reads must fail closed on a database
// error once the gateway has activated the policy.
var seatAccessDB atomic.Pointer[gorm.DB]

type SeatAccessInput struct {
	// Ordered per gateway user across reactivations, pool transitions and reused seats.
	Sequence       int64  `json:"sequence,omitempty" gorm:"column:access_sequence;not null;default:0"`
	SeatID         int64  `json:"seat_id" gorm:"not null;uniqueIndex"`
	ExpectedGroup  string `json:"expected_group" gorm:"size:64;not null"`
	Revision       int64  `json:"revision" gorm:"not null"`
	EffectiveUntil int64  `json:"effective_until" gorm:"not null"`
	Enabled        bool   `json:"enabled" gorm:"not null"`
}

type SeatAccessPolicy struct {
	UserID          int `gorm:"primaryKey;autoIncrement:false"`
	SeatAccessInput `gorm:"embedded"`
}

func (in SeatAccessInput) Valid() bool {
	return in.Sequence >= 0 && in.SeatID > 0 && len(in.ExpectedGroup) <= 64 && IsCarpoolSeatGroup(in.ExpectedGroup) && in.Revision >= 0 && in.EffectiveUntil >= 0
}

func initializeSeatAccess(db *gorm.DB, required bool) error {
	if !db.Migrator().HasTable(&SeatAccessPolicy{}) {
		if required {
			return ErrWriterUnavailable
		}
		return nil
	}
	var probe SeatAccessPolicy
	if err := db.Select("user_id", "seat_id", "access_sequence", "expected_group", "revision", "effective_until", "enabled").Limit(1).Find(&probe).Error; err != nil {
		return ErrWriterUnavailable
	}
	seatAccessDB.Store(db)
	return nil
}

func PutSeatAccess(ctx context.Context, userID, actorID, actorRole int, in SeatAccessInput) (SeatAccessInput, error) {
	if userID <= 0 || !ResetV2Actor(actorID) || actorRole < common.RoleAdminUser || !in.Valid() {
		return SeatAccessInput{}, ErrAdminResourceConflict
	}
	if DB == nil {
		return SeatAccessInput{}, ErrWriterUnavailable
	}
	if seatAccessDB.Load() != DB {
		if err := initializeSeatAccess(DB, true); err != nil {
			return SeatAccessInput{}, err
		}
	}
	err := relayIdentityDB(ctx).Transaction(func(tx *gorm.DB) error {
		if err := AssertWriterLease(tx); err != nil {
			return err
		}
		user, err := walletUser(tx, userID)
		if err != nil {
			return err
		}
		if user.Role != common.RoleCommonUser || user.Role >= actorRole || user.Group != in.ExpectedGroup {
			return ErrAdminResourceConflict
		}
		var current SeatAccessPolicy
		err = tx.Take(&current, "user_id = ?", userID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return tx.Create(&SeatAccessPolicy{UserID: userID, SeatAccessInput: in}).Error
		}
		if err != nil {
			return err
		}
		if current.Sequence != 0 || in.Sequence != 0 {
			// Never downgrade to the legacy comparator once the authoritative
			// publisher has assigned a sequence. Exact retries are harmless.
			if in.Sequence < current.Sequence || (in.Sequence == current.Sequence && in != current.SeatAccessInput) {
				return ErrAdminResourceConflict
			}
			if in.Sequence == current.Sequence {
				return nil
			}
			if in.SeatID == current.SeatID && in.Revision < current.Revision {
				return ErrAdminResourceConflict
			}
		} else {
			if in.SeatID < current.SeatID || (in.SeatID == current.SeatID && in.Revision < current.Revision) {
				return ErrAdminResourceConflict
			}
			if in.SeatID == current.SeatID && in.Revision == current.Revision {
				if in != current.SeatAccessInput {
					return ErrAdminResourceConflict
				}
				return nil
			}
		}
		current.SeatAccessInput = in
		return tx.Save(&current).Error
	})
	if err != nil {
		return SeatAccessInput{}, err
	}
	return in, nil
}

func CheckSeatAccess(ctx context.Context, userID int, group string) error {
	if DB == nil || seatAccessDB.Load() != DB || !IsCarpoolSeatGroup(group) {
		return nil
	}
	return checkSeatAccess(relayIdentityDB(ctx), userID, group)
}

func checkSeatAccess(tx *gorm.DB, userID int, group string) error {
	if DB == nil || seatAccessDB.Load() != DB || !IsCarpoolSeatGroup(group) {
		return nil
	}
	var p SeatAccessPolicy
	err := tx.Take(&p, "user_id = ?", userID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return evaluateSeatAccess(group, p.ExpectedGroup, p.EffectiveUntil, p.Enabled)
}

func evaluateSeatAccess(group, expected string, until int64, enabled bool) error {
	if group == expected && enabled && (until == 0 || until > time.Now().Unix()) {
		return nil
	}
	return ErrSeatAccessInactive
}

// Transfer owns the user row and moves this policy in the same transaction as
// routing and token IDs. Its expiry, enabled state and revision stay intact.
func moveSeatAccess(tx *gorm.DB, userID int, source, target string) error {
	if seatAccessDB.Load() != DB {
		return nil
	}
	var p SeatAccessPolicy
	err := tx.Take(&p, "user_id = ?", userID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if p.ExpectedGroup != source {
		return ErrAdminResourceConflict
	}
	return tx.Model(&p).UpdateColumn("expected_group", target).Error
}
