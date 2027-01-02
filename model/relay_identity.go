package model

import (
	"context"
	"errors"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

func relayIdentityDB(ctx context.Context) *gorm.DB {
	return DB.WithContext(ctx).Session(&gorm.Session{Logger: logger.Discard})
}

// ReadRelayToken validates the current primary row without changing token
// status or writing Redis. A queued request must not reauthorize from cache.
func ReadRelayToken(ctx context.Context, key string) (*Token, error) {
	if key == "" {
		return nil, ErrTokenNotProvided
	}
	if DB == nil {
		return nil, ErrDatabase
	}
	var token Token
	err := relayIdentityDB(ctx).Where(commonKeyCol+" = ?", key).Take(&token).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrTokenInvalid
	}
	if err != nil {
		return nil, ErrDatabase
	}
	if token.relayValidationStatus(common.GetTimestamp()) != common.TokenStatusEnabled {
		return &token, ErrTokenInvalid
	}
	return &token, nil
}

// ReadRelayUser reads the caller identity and enforces the admission policy.
func ReadRelayUser(ctx context.Context, userID int) (*User, error) {
	if DB == nil {
		return nil, ErrDatabase
	}
	if seatAccessDB.Load() != DB {
		return readRelayUserIdentity(ctx, userID)
	}
	var row struct {
		User          `gorm:"embedded"`
		PolicyUserID  int
		PolicyGroup   string
		PolicyUntil   int64
		PolicyEnabled bool
	}
	var columns []clause.Column
	for _, name := range []string{"id", "group", "email", "quota", "role", "status", "username", "setting"} {
		columns = append(columns, clause.Column{Table: "users", Name: name})
	}
	columns = append(columns,
		clause.Column{Table: "seat_access", Name: "user_id", Alias: "policy_user_id"},
		clause.Column{Table: "seat_access", Name: "expected_group", Alias: "policy_group"},
		clause.Column{Table: "seat_access", Name: "effective_until", Alias: "policy_until"},
		clause.Column{Table: "seat_access", Name: "enabled", Alias: "policy_enabled"},
	)
	err := relayIdentityDB(ctx).Model(&User{}).Clauses(clause.Select{Columns: columns}).
		Joins("LEFT JOIN seat_access_policies AS seat_access ON seat_access.user_id = users.id").
		Where("users.id = ?", userID).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, gorm.ErrRecordNotFound
	}
	if err != nil {
		return nil, ErrDatabase
	}
	if row.PolicyUserID != 0 {
		if err := evaluateSeatAccess(row.Group, row.PolicyGroup, row.PolicyUntil, row.PolicyEnabled); err != nil {
			return nil, err
		}
	}
	return &row.User, nil
}

// Control-plane checks read the account identity independently of relay admission.
func readRelayUserIdentity(ctx context.Context, userID int) (*User, error) {
	if DB == nil {
		return nil, ErrDatabase
	}
	var user User
	err := relayIdentityDB(ctx).Select("id", "group", "email", "quota", "role", "status", "username", "setting").
		Where("id = ?", userID).Take(&user).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, gorm.ErrRecordNotFound
	}
	if err != nil {
		return nil, ErrDatabase
	}
	return &user, nil
}

// RelaySeatTransferPending checks the durable transfer marker under the
// request's same-process seat protection.
func RelaySeatTransferPending(ctx context.Context, userID int) (bool, error) {
	return seatTransferPending(relayIdentityDB(ctx), userID)
}
