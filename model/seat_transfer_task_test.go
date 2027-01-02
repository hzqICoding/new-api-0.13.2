package model

import (
	"fmt"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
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
