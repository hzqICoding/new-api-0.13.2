package model

import (
	"fmt"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestSeatTransferMidjourneyWaitsForLinkedSettlement(t *testing.T) {
	_, op := resetFixture(t)
	row := Midjourney{UserId: op.UserID, Status: "FAILURE", Progress: "0%", FinishTime: 1234, Quota: 10}
	require.NoError(t, DB.Create(&row).Error)
	op.State, op.TaskRef = WalletSettled, fmt.Sprintf("mj:%d", row.Id)
	require.NoError(t, DB.Create(&op).Error)
	pending, err := seatTransferPendingTask(DB, op.UserID)
	require.NoError(t, err)
	require.True(t, pending)
	require.NoError(t, DB.Model(&op).UpdateColumn("adjustment", "task").Error)
	pending, err = seatTransferPendingTask(DB, op.UserID)
	require.NoError(t, err)
	require.False(t, pending)
	require.NoError(t, DB.Model(&op).Updates(map[string]any{"adjustment": "", "isolated_at": 1235}).Error)
	pending, err = seatTransferPendingTask(DB, op.UserID)
	require.NoError(t, err)
	require.False(t, pending)
}

func TestMidjourneyLegacyPaymentMigration(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	defer sqlDB.Close()
	require.NoError(t, MigrateMidjourneyLegacyPayment(db))
	require.True(t, MidjourneyLegacyPaymentReady(db))
	type oldTask struct {
		ID    int
		Quota int
	}
	const table = "midjourneys"
	require.NoError(t, db.Table(table).AutoMigrate(&oldTask{}))
	require.NoError(t, db.Table(table).Create(&oldTask{ID: 1, Quota: 100}).Error)
	require.False(t, MidjourneyLegacyPaymentReady(db))
	require.NoError(t, MigrateMidjourneyLegacyPayment(db))
	require.NoError(t, MigrateMidjourneyLegacyPayment(db))
	require.True(t, MidjourneyLegacyPaymentReady(db))
	var saved Midjourney
	require.NoError(t, db.First(&saved, 1).Error)
	require.Zero(t, saved.LegacyPaidQuota)
	require.Equal(t, 100, saved.Quota)
}

func TestSeatTransferMidjourneyReliableTerminalOutcome(t *testing.T) {
	for _, test := range []struct {
		name    string
		row     Midjourney
		blocked bool
	}{
		{"terminal_failure", Midjourney{Status: "FAILURE", Progress: "0%", FinishTime: 1234}, false},
		{"failure_without_end", Midjourney{Status: "FAILURE", Progress: "0%"}, true},
		{"failure_holds_unproved_charge", Midjourney{Status: "FAILURE", Progress: "0%", FinishTime: 1234, Quota: 10}, true},
		{"nonterminal_full_progress", Midjourney{Status: "IN_PROGRESS", Progress: "100%", FinishTime: 1234}, true},
		{"terminal_success", Midjourney{Status: "SUCCESS", Progress: "100%", FinishTime: 1234}, false},
		{"uncharged_edit_without_id", Midjourney{Status: MidjourneyUnknown, Action: constant.MjActionInPaint, Code: 1, Quota: 10}, false},
		{"explicit_rejection_without_id", Midjourney{Code: 24, Quota: 10}, false},
		{"uncharged_swap_duplicate_without_id", Midjourney{Status: MidjourneyUnknown, Action: constant.MjActionSwapFace, Code: 21, Quota: 10}, false},
		{"possibly_charged_duplicate_without_id", Midjourney{Status: MidjourneyUnknown, Action: constant.MjActionImagine, Code: 21, Quota: 10}, true},
		{"uncharged_edit_with_id", Midjourney{Status: MidjourneyUnknown, Action: constant.MjActionCustomZoom, Code: 1, MjId: "synthetic-id"}, true},
		{"paid_without_id", Midjourney{Status: MidjourneyUnknown, Action: constant.MjActionImagine, Code: 1, LegacyPaidQuota: 10}, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			seatTransferTestDB(t)
			test.row.UserId = 91
			require.NoError(t, DB.Create(&test.row).Error)
			prep := seatTransferTestOperation("prepare", 0)
			prep.SourceGroup, prep.TargetGroup, prep.TokenIDs = "carpool-source", "cptm-target", []int{}
			result, err := AdminSeatTransfer(91, 1, common.RoleAdminUser, prep)
			if test.blocked {
				require.ErrorIs(t, err, ErrAdminResourceConflict)
				return
			}
			require.NoError(t, err)
			require.Equal(t, seatTransferPrepared, result.State)
		})
	}
}
