package model

import (
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestSeatAccessRenewalFenceAndWalletBoundary(t *testing.T) {
	_, op := resetFixture(t)
	ctx := t.Context()
	put := func(in SeatAccessInput) error {
		out, err := PutSeatAccess(ctx, 701, 123, common.RoleAdminUser, in)
		if err == nil {
			require.Equal(t, in, out)
		}
		return err
	}
	initial := SeatAccessInput{SeatID: 88, ExpectedGroup: walletTestGroup, Revision: 0, EffectiveUntil: time.Now().Add(time.Hour).Unix(), Enabled: true}
	require.NoError(t, CheckSeatAccess(ctx, 701, walletTestGroup))
	require.NoError(t, put(initial))
	require.NoError(t, put(initial))
	require.NoError(t, BeginSeatWallet(ctx, op))
	expired := initial
	expired.Revision, expired.EffectiveUntil = 1, time.Now().Unix()
	require.NoError(t, put(expired))
	require.ErrorIs(t, CheckSeatAccess(ctx, 701, walletTestGroup), ErrSeatAccessInactive)
	require.ErrorIs(t, DispatchSeatWallet(ctx, op.ID, 704, "127.0.0.1"), ErrSeatAccessInactive)
	require.NoError(t, RefundSeatWallet(ctx, op.ID))
	balance146(t, 1_000_000)
	_, err := OverrideUserQuota(701, 2_000_000)
	require.NoError(t, err)
	require.ErrorIs(t, CheckSeatAccess(ctx, 701, walletTestGroup), ErrSeatAccessInactive)
	require.ErrorIs(t, put(initial), ErrAdminResourceConflict)
	invalidRenewal := initial
	invalidRenewal.Revision = expired.Revision
	require.ErrorIs(t, put(invalidRenewal), ErrAdminResourceConflict)
	renewed := initial
	renewed.Revision = 2
	require.NoError(t, put(renewed))
	require.NoError(t, CheckSeatAccess(ctx, 701, walletTestGroup))
	paused := renewed
	paused.Revision, paused.Enabled = 3, false
	require.NoError(t, put(paused))
	require.ErrorIs(t, CheckSeatAccess(ctx, 701, walletTestGroup), ErrSeatAccessInactive)
	reattached := initial
	reattached.SeatID = 89
	require.NoError(t, put(reattached))
	require.ErrorIs(t, put(paused), ErrAdminResourceConflict)
	newer := op
	newer.ID = strings.Repeat("e", 64)
	require.NoError(t, BeginSeatWallet(ctx, newer))
}

func TestSeatAccessTransferPreservesExpiryAndPersonalTokenDeadline(t *testing.T) {
	seatTransferTestDB(t)
	t.Setenv("NEWAPI_SEAT_RESET_V2_ACTOR", "1")
	ctx := t.Context()
	require.NoError(t, DB.AutoMigrate(&SeatAccessPolicy{}))
	personalDeadline := time.Now().Add(time.Hour).Unix()
	token := Token{UserId: 91, Key: strings.Repeat("c", 48), Group: "carpool-source", Name: "personal", UnlimitedQuota: true, ExpiredTime: personalDeadline}
	require.NoError(t, DB.Create(&token).Error)
	in := SeatAccessInput{SeatID: 43, ExpectedGroup: token.Group, Revision: 4, EffectiveUntil: time.Now().Unix(), Enabled: true}
	_, err := PutSeatAccess(ctx, 91, 2, common.RoleAdminUser, in)
	require.ErrorIs(t, err, ErrAdminResourceConflict)
	_, err = PutSeatAccess(ctx, 91, 1, common.RoleAdminUser, in)
	require.NoError(t, err)
	prep := seatTransferTestOperation("prepare", 0)
	prep.SourceGroup, prep.TargetGroup, prep.TokenIDs = token.Group, "cptm-target", []int{token.Id}
	_, err = AdminSeatTransfer(91, 1, common.RoleAdminUser, prep)
	require.NoError(t, err)
	_, err = AdminSeatTransfer(91, 1, common.RoleAdminUser, seatTransferTestOperation("commit", 800))
	require.NoError(t, err)
	newToken, err := ValidateUserToken(token.Key)
	require.NoError(t, err)
	require.Equal(t, personalDeadline, newToken.ExpiredTime)
	require.Equal(t, prep.TargetGroup, newToken.Group)
	require.ErrorIs(t, CheckSeatAccess(ctx, 91, prep.TargetGroup), ErrSeatAccessInactive)
	_, err = PutSeatAccess(ctx, 91, 1, common.RoleAdminUser, in)
	require.ErrorIs(t, err, ErrAdminResourceConflict)
	in.ExpectedGroup, in.Revision, in.EffectiveUntil = prep.TargetGroup, in.Revision+1, 0
	_, err = PutSeatAccess(ctx, 91, 1, common.RoleAdminUser, in)
	require.NoError(t, err)
	require.NoError(t, CheckSeatAccess(ctx, 91, in.ExpectedGroup))
	require.Equal(t, common.TokenStatusExpired, newToken.relayValidationStatus(personalDeadline))
	newToken.Group = "default"
	require.Equal(t, common.TokenStatusEnabled, newToken.relayValidationStatus(personalDeadline))
}

func TestSeatAccessHonorsWriterLease(t *testing.T) {
	seatTransferTestDB(t)
	t.Setenv("NEWAPI_SEAT_RESET_V2_ACTOR", "1")
	require.NoError(t, DB.AutoMigrate(&SeatAccessPolicy{}))
	old := currentWriter.Swap(&writerFence{epoch: 5, valid: func() bool { return false }})
	t.Cleanup(func() { currentWriter.Store(old) })
	_, err := PutSeatAccess(t.Context(), 91, 1, common.RoleAdminUser, SeatAccessInput{SeatID: 43, ExpectedGroup: "carpool-source", Enabled: true})
	require.ErrorIs(t, err, ErrWriterUnavailable)
	var p SeatAccessPolicy
	require.ErrorIs(t, DB.First(&p, 91).Error, gorm.ErrRecordNotFound)
}

func TestSeatAccessRelayUserReadsPolicyAndKeepsIdentityScope(t *testing.T) {
	reset, _ := resetFixture(t)
	ctx := t.Context()
	// The relay query quotes the reserved group column through the dialect.
	oldGroup := commonGroupCol
	commonGroupCol = ""
	t.Cleanup(func() { commonGroupCol = oldGroup })
	input := SeatAccessInput{SeatID: 75, ExpectedGroup: walletTestGroup, Enabled: true}
	_, err := PutSeatAccess(ctx, 701, 123, common.RoleAdminUser, input)
	require.NoError(t, err)
	managed, err := ReadRelayUser(ctx, 701)
	require.NoError(t, err)
	require.Equal(t, walletTestGroup, managed.Group)
	ordinary := User{Id: 801, Group: "default", Username: "ordinary", AffCode: "ordinary", Quota: 42}
	require.NoError(t, DB.Create(&ordinary).Error)
	caller, err := ReadRelayUser(ctx, ordinary.Id)
	require.NoError(t, err)
	require.Equal(t, ordinary.Group, caller.Group)
	require.Equal(t, ordinary.Quota, caller.Quota)
	require.NoError(t, DB.Delete(&ordinary).Error)
	_, err = ReadRelayUser(ctx, ordinary.Id)
	require.ErrorIs(t, err, gorm.ErrRecordNotFound)
	input.Revision, input.Enabled = 1, false
	_, err = PutSeatAccess(ctx, 701, 123, common.RoleAdminUser, input)
	require.NoError(t, err)
	_, err = ReadRelayUser(ctx, 701)
	require.ErrorIs(t, err, ErrSeatAccessInactive)
	do139(t, reset, "prepare", "held")
}

func TestSeatAccessSequenceAcrossReactivation(t *testing.T) {
	resetFixture(t)
	ctx := t.Context()
	set := func(p SeatAccessInput) error {
		_, err := PutSeatAccess(ctx, 701, 123, common.RoleAdminUser, p)
		return err
	}
	old := SeatAccessInput{SeatID: 88, Sequence: 1, Revision: 8, ExpectedGroup: walletTestGroup, Enabled: true, EffectiveUntil: time.Now().Add(-time.Hour).Unix()}
	require.NoError(t, set(old))
	other := SeatAccessInput{SeatID: 99, Sequence: 2, ExpectedGroup: walletTestGroup, Enabled: true}
	require.NoError(t, set(other))
	cancelled := other
	cancelled.Sequence++
	cancelled.Enabled = false
	require.NoError(t, set(cancelled))
	require.ErrorIs(t, CheckSeatAccess(ctx, 701, walletTestGroup), ErrSeatAccessInactive)
	renewed := old
	renewed.Sequence = 4
	renewed.Revision++
	renewed.EffectiveUntil = time.Now().Add(time.Hour).Unix()
	require.NoError(t, set(renewed))
	require.NoError(t, set(renewed))
	require.NoError(t, CheckSeatAccess(ctx, 701, walletTestGroup))
	for _, late := range []SeatAccessInput{old, other, cancelled} {
		require.ErrorIs(t, set(late), ErrAdminResourceConflict)
	}
	other.Sequence = 0
	other.SeatID = 111
	require.ErrorIs(t, set(other), ErrAdminResourceConflict)
	suspended := renewed
	suspended.Enabled = false
	require.ErrorIs(t, set(suspended), ErrAdminResourceConflict)
	suspended.Sequence = 5
	require.NoError(t, set(suspended))
	require.ErrorIs(t, set(renewed), ErrAdminResourceConflict)
	require.ErrorIs(t, CheckSeatAccess(ctx, 701, walletTestGroup), ErrSeatAccessInactive)
	balance146(t, 1000000)
}
