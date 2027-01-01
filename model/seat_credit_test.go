package model

import (
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
)

func TestSeatCreditReceiptSurvivesPauseAndFencesDelayedApply(t *testing.T) {
	resetFixture(t)
	ctx := t.Context()
	credit := SeatCreditInput{Generation: "initial", OperationID: strings.Repeat("1", 32), ExpectedGroup: walletTestGroup,
		DeltaQuota: 100, WindowSeconds: 18000, WindowQuota: 100, ValidUntil: time.Now().Add(time.Minute).Unix()}
	apply := func(credit SeatCreditInput, cancel bool) (SeatCreditResult, error) {
		return ApplySeatCredit(ctx, 701, 123, common.RoleAdminUser, credit, cancel)
	}
	first, err := apply(credit, false)
	require.NoError(t, err)
	require.True(t, first.Applied)
	balance146(t, 1000100)
	require.NoError(t, DB.Model(&User{}).Where("id = ?", 701).UpdateColumn("status", common.UserStatusDisabled).Error)
	got, err := apply(credit, true)
	require.NoError(t, err)
	require.Equal(t, first, got)
	changed := credit
	changed.WindowSeconds = 604800
	_, err = apply(changed, true)
	require.ErrorIs(t, err, ErrAdminResourceConflict)
	changed = credit
	changed.OperationID = strings.Repeat("2", 32)
	cancelled, err := apply(changed, true)
	require.NoError(t, err)
	require.True(t, cancelled.Cancelled)
	require.NoError(t, DB.Model(&User{}).Where("id = ?", 701).UpdateColumn("status", common.UserStatusEnabled).Error)
	got, err = apply(changed, false)
	require.NoError(t, err)
	require.Equal(t, cancelled, got)
	balance146(t, 1000100)
}

func TestSeatCreditTracksNonlimitingWindowAndUsesGatewayMinimum(t *testing.T) {
	resetFixture(t)
	ctx := t.Context()
	state := cycleWindows{Group: walletTestGroup, Windows: []cycleWindow{
		{Seconds: 18000, Balance: 1000000}, {Seconds: 604800, Balance: 1200000},
	}}
	require.NoError(t, state.save(DB, 701))
	long := SeatCreditInput{Generation: "initial", OperationID: strings.Repeat("3", 32), ExpectedGroup: walletTestGroup,
		DeltaQuota: 0, WindowSeconds: 604800, WindowQuota: 40, ValidUntil: time.Now().Add(time.Minute).Unix()}
	for range 2 {
		got, err := ApplySeatCredit(ctx, 701, 123, common.RoleAdminUser, long, false)
		require.NoError(t, err)
		require.True(t, got.Applied)
	}
	balance146(t, 1000000)
	short := long
	short.OperationID, short.WindowSeconds, short.WindowQuota = strings.Repeat("4", 32), 18000, 300000
	got, err := ApplySeatCredit(ctx, 701, 123, common.RoleAdminUser, short, false)
	require.NoError(t, err)
	require.True(t, got.Applied)
	balance146(t, 1200040)
	latest, err := loadCycleWindows(DB, 701)
	require.NoError(t, err)
	require.EqualValues(t, 1200040, latest.minimum())
}

func TestSeatCreditDelayedAfterSameEndManual(t *testing.T) {
	in, _ := resetFixture(t)
	in = setup146(t, in)
	ctx := t.Context()
	generation, err := SeatCreditGeneration(ctx, 701)
	require.NoError(t, err)
	delayed := SeatCreditInput{OperationID: strings.Repeat("e", 32), ExpectedGroup: walletTestGroup, DeltaQuota: 200, WindowSeconds: 604800, WindowQuota: 200, ValidUntil: in.ExpiresAt, Generation: generation}
	in.WindowSeconds = 0
	in.CycleStart = 0
	do139(t, in, "manual", "applied")
	for i := range 2 {
		r, err := ApplySeatCredit(ctx, 701, 123, common.RoleAdminUser, delayed, i == 1)
		require.NoError(t, err)
		require.True(t, r.Cancelled)
		require.False(t, r.Applied)
	}
	balance146(t, in.CeilingQuota)
	next, e := SeatCreditGeneration(ctx, 701)
	require.NoError(t, e)
	require.NotEqual(t, generation, next)
	delayed.Generation = next
	delayed.OperationID = strings.Repeat("f", 32)
	r, e := ApplySeatCredit(ctx, 701, 123, common.RoleAdminUser, delayed, false)
	require.NoError(t, e)
	require.True(t, r.Applied)
	balance146(t, in.CeilingQuota+200)
}

func TestScope4StaleRestoreMustIncludeAppliedCredit(t *testing.T) {
	in, _ := resetFixture(t)
	setup146(t, in)
	ctx := t.Context()
	g, e := SeatCreditGeneration(ctx, 701)
	require.NoError(t, e)
	op := SeatCreditInput{OperationID: strings.Repeat("7", 32), Generation: g, ExpectedGroup: walletTestGroup, DeltaQuota: 100000, WindowSeconds: 604800, WindowQuota: 100000, ValidUntil: time.Now().Unix() + 3600}
	r, e := ApplySeatCredit(ctx, 701, 123, common.RoleAdminUser, op, false)
	require.NoError(t, e)
	require.True(t, r.Applied)
	_, e = OverrideUserQuota(701, 0)
	require.NoError(t, e)
	ok, e := RebaseSeatQuota(ctx, 701, 123, common.RoleAdminUser, walletTestGroup, 0, 0, 1000000, []int64{604800, time.Now().Unix() - 120, 1000000, 0})
	require.NoError(t, e)
	require.False(t, ok)
	balance146(t, 0)
	r, e = ApplySeatCredit(ctx, 701, 123, common.RoleAdminUser, op, true)
	require.NoError(t, e)
	require.True(t, r.Applied)
	mark, e := LatestSeatCredit(ctx, 701)
	require.NoError(t, e)
	require.Equal(t, op.OperationID, mark)
	ok, e = RebaseSeatSnapshot(ctx, 701, 123, common.RoleAdminUser, walletTestGroup, 0, 0, 1100000, mark, []int64{604800, time.Now().Unix() - 120, 1100000, 0})
	require.NoError(t, e)
	require.True(t, ok)
	balance146(t, 1100000)
}
