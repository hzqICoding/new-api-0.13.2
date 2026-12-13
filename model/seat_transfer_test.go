package model

import (
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func seatTransferTestDB(t *testing.T) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	oldDB, oldBatch, oldMaster, oldRedis, oldKeyCol := DB, common.BatchUpdateEnabled, common.IsMasterNode, common.RedisEnabled, commonKeyCol
	DB, common.BatchUpdateEnabled, common.IsMasterNode, common.RedisEnabled = db, true, true, false
	commonKeyCol = "`key`"
	t.Cleanup(func() {
		DB, common.BatchUpdateEnabled, common.IsMasterNode, common.RedisEnabled = oldDB, oldBatch, oldMaster, oldRedis
		commonKeyCol = oldKeyCol
		_ = sqlDB.Close()
	})
	require.NoError(t, db.AutoMigrate(&User{}, &Token{}, &Task{}, &Midjourney{}, &SeatTransferOperation{}))
	require.NoError(t, db.Create(&User{Id: 91, Username: "seat", AffCode: "seat", Group: "carpool-source", Quota: 1000}).Error)
}

func seatTransferTestOperation(action string, ceiling int) SeatTransferInput {
	return SeatTransferInput{OperationID: strings.Repeat("a", 32), Action: action, CeilingQuota: &ceiling}
}

func TestSeatTransferPreservesKeysAndFlushesBatchBeforeClamp(t *testing.T) {
	seatTransferTestDB(t)
	originals := []Token{
		{UserId: 91, Key: strings.Repeat("a", 48), Group: "carpool-source", Name: "primary", UnlimitedQuota: true, ExpiredTime: -1, CreatedTime: 29},
		{UserId: 91, Key: strings.Repeat("b", 48), Group: "carpool-source", Name: "backup", UnlimitedQuota: true, ExpiredTime: -1, Status: common.TokenStatusDisabled},
	}
	require.NoError(t, DB.Create(&originals).Error)
	addNewRecord(BatchUpdateTypeUserQuota, 91, -120)
	addNewRecord(BatchUpdateTypeTokenQuota, originals[0].Id, -120)
	prep := seatTransferTestOperation("prepare", 0)
	prep.SourceGroup, prep.TargetGroup = "carpool-source", "cptm-target"
	prep.TokenIDs = []int{originals[1].Id, originals[0].Id}

	release := BeginSeatRelay(91)
	_, err := AdminSeatTransfer(91, 1, common.RoleAdminUser, prep)
	require.ErrorIs(t, err, ErrAdminResourceConflict)
	release()
	receipt, err := AdminSeatTransfer(91, 1, common.RoleAdminUser, prep)
	require.NoError(t, err)
	require.Equal(t, seatTransferPrepared, receipt.State)
	require.Len(t, receipt.Tokens, 2)
	require.Equal(t, originals[0].Id, receipt.Tokens[0].OldID)
	require.NotEqual(t, originals[0].Id, receipt.Tokens[0].NewID)
	again, err := AdminSeatTransfer(91, 1, common.RoleAdminUser, prep)
	require.NoError(t, err)
	require.Equal(t, receipt, again)
	frozen, err := ValidateUserToken(originals[0].Key)
	require.ErrorIs(t, err, ErrTokenInvalid)
	require.Equal(t, TokenStatusSeatTransfer, frozen.Status)
	_, err = AdminSeatTransfer(91, 2, common.RoleAdminUser, seatTransferTestOperation("commit", 870))
	require.ErrorIs(t, err, ErrAdminResourceConflict)

	commit := seatTransferTestOperation("commit", 870)
	result, err := AdminSeatTransfer(91, 1, common.RoleAdminUser, commit)
	require.NoError(t, err)
	require.Equal(t, SeatTransferResult{State: seatTransferCommitted, Tokens: receipt.Tokens}, result)
	active, err := ValidateUserToken(originals[0].Key)
	require.NoError(t, err)
	require.Equal(t, receipt.Tokens[0].NewID, active.Id)
	require.Equal(t, "cptm-target", active.Group)
	require.Equal(t, "primary", active.Name)
	require.Equal(t, int64(29), active.CreatedTime)
	require.Equal(t, 120, active.UsedQuota)
	require.Equal(t, -120, active.RemainQuota)
	disabled, err := ValidateUserToken(originals[1].Key)
	require.ErrorIs(t, err, ErrTokenInvalid)
	require.Equal(t, receipt.Tokens[1].NewID, disabled.Id)
	var old Token
	require.NoError(t, DB.Unscoped().First(&old, originals[0].Id).Error)
	require.True(t, old.DeletedAt.Valid)
	require.NotEqual(t, originals[0].Key, old.Key)
	batchUpdate()
	user, err := GetUserById(91, false)
	require.NoError(t, err)
	require.Equal(t, "cptm-target", user.Group)
	require.Equal(t, 870, user.Quota)
	require.NoError(t, DB.Model(&User{}).Where("id = ?", 91).Update("quota", 100).Error)
	release = BeginSeatRelay(91)
	again, err = AdminSeatTransfer(91, 1, common.RoleAdminUser, commit)
	release()
	require.NoError(t, err)
	require.Equal(t, result, again)
	user, err = GetUserById(91, false)
	require.NoError(t, err)
	require.Equal(t, 100, user.Quota)
}

func TestSeatTransferAbortRestoresTokenAndFencesDelayedPrepare(t *testing.T) {
	seatTransferTestDB(t)
	key := Token{UserId: 91, Group: "carpool-source", Key: strings.Repeat("b", 48), UnlimitedQuota: true, ExpiredTime: -1}
	require.NoError(t, DB.Create(&key).Error)
	prep := seatTransferTestOperation("prepare", 0)
	prep.SourceGroup, prep.TargetGroup = "carpool-source", "cptm-target"
	prep.TokenIDs = []int{key.Id}
	abort := seatTransferTestOperation("abort", 0)
	result, err := AdminSeatTransfer(91, 1, common.RoleAdminUser, abort)
	require.NoError(t, err)
	require.Equal(t, seatTransferAborted, result.State)
	_, err = AdminSeatTransfer(91, 1, common.RoleAdminUser, prep)
	require.ErrorIs(t, err, ErrAdminResourceConflict)

	prep.OperationID, abort.OperationID = strings.Repeat("b", 32), strings.Repeat("b", 32)
	p, err := AdminSeatTransfer(91, 1, common.RoleAdminUser, prep)
	require.NoError(t, err)
	_, err = AdminSeatTransfer(91, 1, common.RoleAdminUser, abort)
	require.NoError(t, err)
	token, err := ValidateUserToken(key.Key)
	require.NoError(t, err)
	require.Equal(t, key.Id, token.Id)
	require.Equal(t, "carpool-source", token.Group)
	require.ErrorIs(t, DB.Unscoped().First(&Token{}, p.Tokens[0].NewID).Error, gorm.ErrRecordNotFound)
	user, err := GetUserById(91, false)
	require.NoError(t, err)
	require.Equal(t, 1000, user.Quota)
}

func TestSeatTransferEmptyTokenListAndExplicitZeroCeiling(t *testing.T) {
	seatTransferTestDB(t)
	prep := seatTransferTestOperation("prepare", 0)
	prep.SourceGroup, prep.TargetGroup, prep.TokenIDs = "carpool-source", "cptm-target", []int{}
	p, err := AdminSeatTransfer(91, 1, common.RoleAdminUser, prep)
	require.NoError(t, err)
	require.NotNil(t, p.Tokens)
	require.Empty(t, p.Tokens)
	_, err = AdminSeatTransfer(91, 1, common.RoleAdminUser, seatTransferTestOperation("commit", 0))
	require.NoError(t, err)
	user, err := GetUserById(91, false)
	require.NoError(t, err)
	require.Equal(t, "cptm-target", user.Group)
	require.Zero(t, user.Quota)
}

func TestSeatTransferPrepareRollbackKeepsPendingQuota(t *testing.T) {
	seatTransferTestDB(t)
	originals := []Token{
		{UserId: 91, Key: strings.Repeat("a", 48), Group: "carpool-source", UnlimitedQuota: true, ExpiredTime: -1},
		{UserId: 91, Key: strings.Repeat("b", 48), Group: "carpool-source", UnlimitedQuota: true, ExpiredTime: -1},
	}
	require.NoError(t, DB.Create(&originals).Error)
	addNewRecord(BatchUpdateTypeUserQuota, 91, -80)
	addNewRecord(BatchUpdateTypeTokenQuota, originals[0].Id, -80)
	prep := seatTransferTestOperation("prepare", 0)
	prep.SourceGroup, prep.TargetGroup = "carpool-source", "cptm-target"
	// The first token has already been reserved when the second ID mismatches.
	prep.TokenIDs = []int{originals[0].Id, originals[1].Id + 100}
	_, err := AdminSeatTransfer(91, 1, common.RoleAdminUser, prep)
	require.ErrorIs(t, err, ErrAdminResourceConflict)
	old, err := ValidateUserToken(originals[0].Key)
	require.NoError(t, err)
	require.Equal(t, originals[0].Id, old.Id)
	require.Zero(t, old.UsedQuota)
	var tokenCount int64
	require.NoError(t, DB.Unscoped().Model(&Token{}).Count(&tokenCount).Error)
	require.EqualValues(t, 2, tokenCount)

	batchUpdate()
	user, err := GetUserById(91, false)
	require.NoError(t, err)
	require.Equal(t, 920, user.Quota)
	old, err = ValidateUserToken(originals[0].Key)
	require.NoError(t, err)
	require.Equal(t, 80, old.UsedQuota)
}
