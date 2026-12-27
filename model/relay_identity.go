package model

import (
	"context"
	"errors"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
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

// ReadRelayUser reads only the caller identity and policy fields.
func ReadRelayUser(ctx context.Context, userID int) (*User, error) {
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
