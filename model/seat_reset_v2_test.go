package model

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func resetFixture(t *testing.T) (SeatResetRequest, SeatWalletOperation) {
	t.Helper()
	return resetFileFixture(t, ":memory:", true)
}

func resetFileFixture(t *testing.T, path string, seed bool) (SeatResetRequest, SeatWalletOperation) {
	t.Helper()
	op := walletTestDB(t, path, seed)
	t.Setenv("NEWAPI_SEAT_RESET_V2_USERS", "701")
	t.Setenv("NEWAPI_SEAT_RESET_V2_ACTOR", "123")
	old := currentWriter.Swap(&writerFence{epoch: 5, valid: func() bool { return true }, check: func(context.Context, gorm.ConnPool) error { return nil }})
	t.Cleanup(func() {
		currentWriter.Store(old)
		seatRelayAdmissions.Lock()
		endBarrierLocked(701, resetGates[701])
		seatRelayAdmissions.Unlock()
	})
	require.NoError(t, DB.AutoMigrate(&AdminQuotaResetOperation{}))
	require.NoError(t, MigrateSeatResetV2(DB))
	return SeatResetRequest{OperationID: strings.Repeat("a", 32), ExpectedGroup: walletTestGroup, ActorID: 123, ActorRole: common.RoleAdminUser, TargetID: 701, BusinessKey: strings.Repeat("c", 64), Binding: strings.Repeat("d", 64), ExpiresAt: time.Now().Unix() + 900}, op
}
func do139(t *testing.T, in SeatResetRequest, action, want string) SeatResetResult {
	t.Helper()
	out, e := SeatResetV2(context.Background(), action, in)
	require.NoError(t, e)
	require.Equal(t, want, out.State)
	return out
}
func issue139(t *testing.T, in SeatResetRequest) SeatResetRequest {
	t.Helper()
	h := do139(t, in, "prepare", "held")
	require.NotEmpty(t, h.ExecutionToken)
	in.ExecutionToken, in.LeaseID, in.ExpectedQuota, in.LogID, in.DeltaQuota, in.CeilingQuota = h.ExecutionToken, h.LeaseID, h.Quota, h.LogID, 500, 500
	return in
}
func TestResetV2DebtReplayAndLostResponse(t *testing.T) {
	in, _ := resetFixture(t)
	do139(t, in, "receipt", "missing")
	require.NoError(t, DB.Model(&User{}).Where("id=701").UpdateColumn("quota", -1).Error)
	in = issue139(t, in)
	out := do139(t, in, "apply", "applied")
	require.EqualValues(t, -1, out.BeforeQuota)
	require.EqualValues(t, 499, out.Quota)
	do139(t, in, "release", "applied")
	require.NoError(t, AdminAdjustUserQuota(701, -17))
	for i := 0; i < 100; i++ {
		out = do139(t, in, "apply", "applied")
		require.EqualValues(t, 499, out.Quota)
		require.EqualValues(t, 482, out.CurrentQuota)
	}
	require.Empty(t, do139(t, in, "receipt", "applied").ExecutionToken)
	in.DeltaQuota++
	do139(t, in, "apply", "conflict")
	in.OperationID = strings.Repeat("e", 32)
	do139(t, in, "prepare", "conflict")
}
func TestResetV2LeaseFence(t *testing.T) {
	in, _ := resetFixture(t)
	old := issue139(t, in)
	next := issue139(t, in)
	require.NotEqual(t, old.LeaseID, next.LeaseID)
	do139(t, old, "apply", "conflict")
	do139(t, old, "release", "conflict")
	require.Nil(t, BeginSeatRelay(701))
	require.ErrorIs(t, AdminAdjustUserQuota(701, 3), ErrAdminResourceConflict)
	// Independently changed balance must invalidate even a current lease.
	require.NoError(t, DB.Model(&User{}).Where("id = ?", 701).UpdateColumn("quota", 1000003).Error)
	do139(t, next, "apply", "conflict")
	do139(t, next, "release", "released")
	next = issue139(t, in)
	do139(t, next, "cancel", "cancelled")
	do139(t, next, "apply", "cancelled")
	release := BeginSeatRelay(701)
	require.NotNil(t, release)
	release()
	_, e := CancelAdminQuotaReset(in.OperationID, in.ActorID, in.ActorRole, 701)
	require.Error(t, e)
}
func TestResetV2UnknownAndBoundary(t *testing.T) {
	in, op := resetFixture(t)
	ctx := context.Background()
	in.CycleStart = time.Now().Unix() - 10
	require.NoError(t, BeginSeatWallet(ctx, op))
	require.NoError(t, DispatchSeatWallet(ctx, op.ID, 704, ""))
	require.NoError(t, MarkSeatWallet(ctx, op.ID, WalletUnknown, 704))
	do139(t, in, "prepare", "review")
	require.NoError(t, ResolveSeatWallet(ctx, op.ID, "settle", 123))
	h := do139(t, in, "prepare", "held")
	require.Zero(t, h.BoundaryLogID)
	require.Positive(t, h.LogID)
	in.LeaseID = h.LeaseID
	do139(t, in, "release", "released")
	require.NoError(t, DB.Model(&SeatWalletOperation{}).Where("id=?", op.ID).UpdateColumn("created_at", in.CycleStart-1).Error)
	do139(t, in, "prepare", "review")
}
func TestResetV2VersionAndCancelRace(t *testing.T) {
	in, _ := resetFixture(t)
	in = issue139(t, in)
	restore := currentWriter.Load()
	currentWriter.Store(&writerFence{epoch: 6, valid: restore.valid, check: restore.check})
	do139(t, in, "apply", "conflict")
	in = issue139(t, in)
	var done sync.WaitGroup
	errs := make(chan error, 2)
	for _, a := range []string{"apply", "cancel"} {
		done.Add(1)
		go func() {
			defer done.Done()
			out, e := SeatResetV2(context.Background(), a, in)
			if e == nil && out.State != "applied" && out.State != "cancelled" {
				e = fmt.Errorf("unexpected status %s", out.State)
			}
			errs <- e
		}()
	}
	done.Wait()
	require.NoError(t, <-errs)
	require.NoError(t, <-errs)
	result, e := SeatResetV2(context.Background(), "receipt", in)
	require.NoError(t, e)
	if result.State == "applied" {
		require.EqualValues(t, 500, result.CurrentQuota)
	} else {
		require.EqualValues(t, 1000000, result.CurrentQuota)
	}
}
func TestResetV2WaitNoResources(t *testing.T) {
	in, _ := resetFixture(t)
	active := BeginSeatRelay(701)
	require.NotNil(t, active)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch := make(chan error, 1)
	go func() { _, e := beginBarrier(ctx, 701, in.OperationID, in.ExpiresAt, 250*time.Millisecond); ch <- e }()
	require.Eventually(t, func() bool {
		seatRelayAdmissions.Lock()
		defer seatRelayAdmissions.Unlock()
		return resetGates[701] != nil
	}, time.Second, time.Millisecond)
	other := BeginSeatRelay(89)
	require.NotNil(t, other)
	other()
	require.Nil(t, BeginSeatRelay(701))
	waiter, cancelWait := context.WithCancel(ctx)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _ = WaitSeatReset(waiter, 701, time.Now().Add(time.Second)) }()
	}
	require.Eventually(t, func() bool { seatRelayAdmissions.Lock(); defer seatRelayAdmissions.Unlock(); return resetWaiting == 8 }, 200*time.Millisecond, time.Millisecond)
	require.ErrorIs(t, WaitSeatReset(ctx, 701, time.Time{}), ErrSeatResetBusy)
	cancelWait()
	wg.Wait()
	require.True(t, errors.Is(<-ch, ErrSeatResetBusy))
	active()
	require.Zero(t, resetWaiting)
}

func TestResetV2ShortBudgetYieldsToAdmittedRequest(t *testing.T) {
	in, _ := resetFixture(t)
	in = issue139(t, in)
	require.NoError(t, WaitSeatReset(context.Background(), 701, time.Now().Add(300*time.Millisecond)))
	do139(t, in, "apply", "conflict")
	do139(t, in, "receipt", "released")
}
func TestResetV2RealtimeRoundYieldsDrain(t *testing.T) {
	original := commonKeyCol
	commonKeyCol = "key"
	t.Cleanup(func() { commonKeyCol = original })
	in, op := resetFixture(t)
	active := BeginSeatRelay(701)
	defer active()
	ch := make(chan error, 1)
	go func() {
		_, e := beginBarrier(context.Background(), 701, in.OperationID, in.ExpiresAt, time.Second)
		ch <- e
	}()
	require.Eventually(t, func() bool { return resetBlocksMutation(701, false) }, time.Second, time.Millisecond)
	require.NoError(t, CheckSeatRealtimeRound(context.Background(), in.TargetID, op.TokenID, "fixture-702", in.ExpectedGroup))
	require.ErrorIs(t, <-ch, ErrSeatResetBusy)
	require.NoError(t, DB.Model(&Token{}).Where("id = ?", op.TokenID).UpdateColumn("status", common.TokenStatusDisabled).Error)
	require.Error(t, CheckSeatRealtimeRound(context.Background(), in.TargetID, op.TokenID, "fixture-702", in.ExpectedGroup))
}
func TestResetV2LegacyAndClosedSwitch(t *testing.T) {
	in, _ := resetFixture(t)
	t.Setenv("NEWAPI_SEAT_RESET_V2_USERS", "")
	_, e := SeatResetV2(context.Background(), "prepare", in)
	require.ErrorIs(t, e, ErrWalletUnavailable)
	old := AdminQuotaResetInput{OperationID: in.OperationID, ActorID: in.ActorID, ActorRole: in.ActorRole, TargetID: in.TargetID, ExpectedGroup: in.ExpectedGroup, ExpiresAt: in.ExpiresAt, DeltaQuota: 5, CeilingQuota: 2000000}
	out, e := ApplyAdminQuotaReset(old)
	require.NoError(t, e)
	require.EqualValues(t, 1000005, out.Quota)
	t.Setenv("NEWAPI_SEAT_RESET_V2_USERS", "701")
	do139(t, in, "prepare", "conflict")
	replay, e := ApplyAdminQuotaReset(old)
	require.NoError(t, e)
	require.Equal(t, out, replay)
}

func TestResetV2CrashRecovery(t *testing.T) {
	if phase := os.Getenv("TEST_WP139_PHASE"); phase != "" {
		in, _ := resetFileFixture(t, os.Getenv("TEST_WP139_DB"), true)
		in.ExpiresAt, _ = strconv.ParseInt(os.Getenv("TEST_WP139_EXPIRY"), 10, 64)
		in = issue139(t, in)
		wait := func() { fmt.Println("reset-boundary"); time.Sleep(time.Minute); os.Exit(4) }
		if phase == "prepared" {
			wait()
		}
		if phase == "mid-apply" {
			require.NoError(t, DB.Callback().Update().After("gorm:update").Register("wp139:test", func(tx *gorm.DB) {
				if tx.Statement.Table == "users" {
					wait()
				}
			}))
		}
		do139(t, in, "apply", "applied")
		wait()
		return
	}
	for _, phase := range []string{"prepared", "mid-apply", "committed"} {
		t.Run(phase, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "reboot.sqlite")
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			expires := time.Now().Unix() + 900
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestResetV2CrashRecovery$")
			cmd.Env = append(os.Environ(), "TEST_WP139_PHASE="+phase, "TEST_WP139_DB="+dbPath, "TEST_WP139_EXPIRY="+strconv.FormatInt(expires, 10))
			stdout, e := cmd.StdoutPipe()
			require.NoError(t, e)
			require.NoError(t, cmd.Start())
			scanner := bufio.NewScanner(stdout)
			reached := false
			for scanner.Scan() {
				if scanner.Text() == "reset-boundary" {
					reached = true
					break
				}
			}
			if reached {
				require.NoError(t, cmd.Process.Kill())
			}
			require.Error(t, cmd.Wait())
			require.True(t, reached)
			in, _ := resetFileFixture(t, dbPath, false)
			in.ExpiresAt = expires
			if phase == "committed" {
				receipt := do139(t, in, "receipt", "applied")
				require.EqualValues(t, 500, receipt.Quota)
				require.Empty(t, receipt.ExecutionToken)
				require.Empty(t, receipt.LeaseID)
			} else {
				old := do139(t, in, "receipt", "released")
				require.EqualValues(t, 1000000, old.CurrentQuota)
				in = issue139(t, in)
				do139(t, in, "apply", "applied")
			}
			var n int64
			require.NoError(t, DB.Model(&AdminQuotaResetOperation{}).Where("applied = ?", true).Count(&n).Error)
			require.EqualValues(t, 1, n)
		})
	}
}
func TestResetV2CannotRegrantEarlierWindow(t *testing.T) {
	in, _ := resetFixture(t)
	in.CycleStart = time.Now().Unix() - 60
	in = issue139(t, in)
	do139(t, in, "apply", "applied")
	do139(t, in, "release", "applied")
	in.OperationID = strings.Repeat("b", 32)
	in.BusinessKey = strings.Repeat("e", 64)
	in.CycleStart--
	do139(t, in, "prepare", "conflict")
}

func TestResetV2CancelledSuccessor(t *testing.T) {
	in, _ := resetFixture(t)
	first := issue139(t, in)
	successor := in
	successor.OperationID = strings.Repeat("e", 32)
	do139(t, successor, "prepare", "conflict")
	do139(t, first, "release", "released")
	do139(t, successor, "prepare", "conflict")
	do139(t, first, "cancel", "cancelled")
	successor = issue139(t, successor)
	do139(t, first, "receipt", "cancelled")
	do139(t, first, "apply", "cancelled")
	do139(t, first, "cancel", "cancelled")
	do139(t, successor, "apply", "applied")
	do139(t, successor, "cancel", "applied")
	third := in
	third.OperationID = strings.Repeat("9", 32)
	do139(t, third, "prepare", "conflict")
	var receipts []SeatResetIntent
	require.NoError(t, DB.Where("business_key = ?", in.BusinessKey).Find(&receipts).Error)
	require.Len(t, receipts, 2)
	for _, r := range receipts {
		if r.ID == in.OperationID {
			require.Nil(t, r.ActiveBusinessKey)
		} else {
			require.Equal(t, "applied", r.State)
			require.Equal(t, in.BusinessKey, *r.ActiveBusinessKey)
			r.ID = third.OperationID
			require.Error(t, DB.Create(&r).Error)
		}
	}
}
