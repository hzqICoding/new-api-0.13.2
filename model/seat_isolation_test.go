package model

import (
	"fmt"
	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
	"math"
	"strings"
	"sync"
	"testing"
	"time"
)

func Test144BConcurrentCredit(t *testing.T) {
	_, op := resetFixture(t)
	ctx := t.Context()
	op = op146(t, op, 1, time.Now().Unix(), WalletAccepted)
	var wg sync.WaitGroup
	errs := make(chan error, 101)
	for i := 0; i < 100; i++ {
		wg.Go(func() {
			if i%2 == 0 {
				errs <- AdminAdjustUserQuota(701, 1000)
				return
			}
			key := fmt.Sprintf("%032x", i)
			for range 2 {
				if e := CreditSeat(ctx, 701, 123, common.RoleAdminUser, key, walletTestGroup, 1000); e != nil {
					errs <- e
					return
				}
			}
		})
	}
	wg.Go(func() { errs <- FinalizeSeatWallet(ctx, op.ID, 123456, &Log{Quota: 123456, ChannelId: 704}) })
	wg.Wait()
	close(errs)
	for e := range errs {
		require.NoError(t, e)
	}
	balance146(t, 976544)
	require.Error(t, AdminAdjustUserQuota(701, math.MaxInt64))
	balance146(t, 976544)
}
func Test144BLowWallet(t *testing.T) {
	_, op := resetFixture(t)
	ctx := t.Context()
	op.ReservedQuota = 0
	op146(t, op, 1, time.Now().Unix(), WalletUnknown)
	op146(t, op, 2, time.Now().Unix(), WalletDispatching)
	require.NoError(t, DB.Model(&SeatWalletOperation{}).Where("state=?", WalletDispatching).UpdateColumn("updated_at", time.Now().Unix()-2000).Error)
	require.NoError(t, DB.Model(&User{}).Where("id=701").UpdateColumn("quota", 150000).Error)
	op.Exclusive = true
	op.ReservedQuota = 50000
	require.NoError(t, BeginSeatWallet(ctx, op))
	other := op
	other.ID = strings.Repeat("f", 64)
	require.ErrorIs(t, BeginSeatWallet(ctx, other), ErrWalletBusy)
	require.NoError(t, MarkSeatWallet(ctx, op.ID, WalletUnknown, 704))
	require.ErrorIs(t, BeginSeatWallet(ctx, other), ErrWalletBusy)
}
func Test144BStopAndClose(t *testing.T) {
	for _, mode := range []string{"zero", "disable", "delete", "hard", "key"} {
		t.Run(mode, func(t *testing.T) {
			b := usageFixture(t)
			ctx := t.Context()
			op := b.Wallet
			op.ID = strings.Repeat("d", 64)
			op.RequestID = "active"
			op = op146(t, op, 2, time.Now().Unix(), WalletAccepted)
			var u User
			require.NoError(t, DB.First(&u, 701).Error)
			switch mode {
			case "zero":
				_, err := OverrideUserQuota(701, 0)
				require.NoError(t, err)
			case "disable":
				u.Status = common.UserStatusDisabled
				require.NoError(t, u.Update(false))
			case "delete":
				require.NoError(t, u.Delete())
			case "hard":
				require.NoError(t, u.HardDelete())
			case "key":
				require.NoError(t, AdminRevokeTokenAs(701, 702, common.RoleAdminUser))
			}
			other := op
			other.ID = strings.Repeat("f", 64)
			require.Error(t, BeginSeatWallet(ctx, other))
			require.NoError(t, FinalizeSeatWallet(ctx, op.ID, 130000, &Log{Quota: 130000, ChannelId: 704}))
			d := decisionFixture()
			d.Disposition = WalletRefunded
			d.Entry = Log{}
			require.NoError(t, CommitSeatUsage(ctx, b, d, true))
			var saved User
			require.NoError(t, DB.Unscoped().First(&saved, 701).Error)
			require.Equal(t, 130000, saved.UsedQuota)
			if mode == "zero" || mode == "delete" || mode == "hard" {
				require.Zero(t, saved.Quota)
			}
			if mode == "disable" {
				require.Equal(t, common.UserStatusDisabled, saved.Status)
			}
			if mode == "delete" || mode == "hard" {
				require.True(t, saved.DeletedAt.Valid)
			}
			if mode == "key" {
				var tok Token
				require.NoError(t, DB.Unscoped().First(&tok, 702).Error)
				require.True(t, tok.DeletedAt.Valid)
			}
			require.Error(t, BeginSeatWallet(ctx, other))
		})
	}
}
func Test144BTransferLateSettlement(t *testing.T) {
	b := usageFixture(t)
	ctx := t.Context()
	prior := common.IsMasterNode
	common.IsMasterNode = true
	defer func() { common.IsMasterNode = prior }()
	require.NoError(t, DB.Delete(&Token{}, 703).Error)
	op := op146(t, b.Wallet, 3, time.Now().Unix(), WalletAccepted)
	release := BeginSeatRelay(701)
	require.NotNil(t, release)
	defer release()
	id, group := 702, walletTestGroup
	for n, target := range []string{"carpool-next", "cptm-last"} {
		key := fmt.Sprintf("%032x", n+15)
		_, err := AdminSeatTransfer(701, 123, common.RoleAdminUser, SeatTransferInput{OperationID: key, Action: "prepare", SourceGroup: group, TargetGroup: target, TokenIDs: []int{id}})
		require.NoError(t, err)
		cap := 1000000
		receipt, err := AdminSeatTransfer(701, 123, common.RoleAdminUser, SeatTransferInput{OperationID: key, Action: "commit", CeilingQuota: &cap})
		require.NoError(t, err)
		id = receipt.Tokens[0].NewID
		group = target
	}
	balance146(t, 800000)
	require.NoError(t, FinalizeSeatWallet(ctx, op.ID, 80000, &Log{ChannelId: 704, Quota: 80000}))
	require.NoError(t, CommitSeatUsage(ctx, b, decisionFixture(), true))
	balance146(t, 918766)
	var tok Token
	require.NoError(t, DB.First(&tok, id).Error)
	require.Equal(t, "fixture-702", tok.Key)
	require.Equal(t, 81234, tok.UsedQuota)
	var count int64
	require.NoError(t, DB.Model(&Log{}).Where("token_id=702 AND channel_id=704").Count(&count).Error)
	require.EqualValues(t, 2, count)
}
func Test144BManualAndCompound(t *testing.T) {
	in, op := resetFixture(t)
	in = setup146(t, in)
	ctx := t.Context()
	old := op146(t, op, 1, time.Now().Unix(), WalletAccepted)
	pending := op146(t, op, 2, time.Now().Unix(), WalletUnknown)
	release := BeginSeatRelay(701)
	require.NotNil(t, release)
	defer release()
	in.Constraints = [][]int64{{in.CycleStart - 86400, 400000, 0}}
	first := do139(t, in, "rollover", "applied")
	require.EqualValues(t, 200000, first.Quota)
	in.Constraints = nil
	in.OperationID = strings.Repeat("3", 32)
	in.BusinessKey = strings.Repeat("4", 64)
	in.CycleStart = 0
	in.WindowSeconds = 0
	out := do139(t, in, "manual", "applied")
	require.Positive(t, out.Started)
	require.NoError(t, FinalizeSeatWallet(ctx, old.ID, 140000, &Log{ChannelId: 704, Quota: 140000}))
	require.NoError(t, ResolveSeatWallet(ctx, pending.ID, "refund", 0))
	balance146(t, in.CeilingQuota)
	require.NoError(t, AdminAdjustUserQuota(701, 5))
	replay := do139(t, in, "manual", "applied")
	require.Equal(t, out.Quota, replay.Quota)
	balance146(t, in.CeilingQuota+5)
}
func Test144BArchive(t *testing.T) {
	for _, reason := range []string{ArchiveMeter, ArchiveImage, ArchiveUnsealed} {
		t.Run(reason, func(t *testing.T) {
			b := usageFixture(t)
			ctx := t.Context()
			d := SeatUsageDecision{Disposition: "pending", Archive: reason, Digest: strings.Repeat("4", 64)}
			require.NoError(t, DB.Model(&SeatWalletOperation{}).Where("id=?", b.Wallet.ID).UpdateColumn("created_at", time.Now().Unix()-901).Error)
			require.NoError(t, CommitSeatUsage(ctx, b, d, true))
			balance146(t, 1000000)
			var a SeatUsageAttempt
			require.NoError(t, DB.First(&a).Error)
			require.Zero(t, a.DueAt)
			require.Equal(t, reason, a.Disposition)
			require.Error(t, CommitSeatUsage(ctx, b, d, true))
		})
	}
}
func Test144BReviewBudgetSurvivesArchive(t *testing.T) {
	b, d := cancellation(t, 10)
	ctx := t.Context()
	d.Cancel.Budget.HourCount = 1
	require.NoError(t, DB.Create(&SeatCancelReceipt{OperationID: "prior", UserID: 701, CreatedAt: time.Now().Unix(), Outcome: CancelWaived}).Error)
	before := Cancel499Stats()["frequency_limit"]
	require.NoError(t, CommitSeatUsage(ctx, b, d, true))
	require.Equal(t, before+1, Cancel499Stats()["frequency_limit"])
	t.Setenv("NEWAPI_SEAT_ARCHIVE_MINUTES", "1")
	require.NoError(t, DB.Model(&SeatWalletOperation{}).Where("id=?", b.Wallet.ID).UpdateColumn("created_at", time.Now().Unix()-65).Error)
	require.NoError(t, ArchiveSeatOrphans(ctx, map[string]string{"701": b.Attempts[0].Binding}, map[string]int64{"704": 12}))
	balance146(t, 1000000)
	var a SeatUsageAttempt
	require.NoError(t, DB.First(&a).Error)
	require.Equal(t, CancelAwaitUsage, a.Disposition)
	var n int64
	require.NoError(t, DB.Model(&SeatCancelReceipt{}).Count(&n).Error)
	require.EqualValues(t, 2, n)
	outcome, err := cancelOutcome(DB, 701, time.Now().Unix(), d.Cancel)
	require.NoError(t, err)
	require.Equal(t, "frequency_limit", outcome)
}

func Test144BOrphanAndLiveIsolation(t *testing.T) {
	_, op := resetFixture(t)
	ctx := t.Context()
	op = op146(t, op, 10, time.Now().Unix()-1000, WalletDispatching)
	sweep := func() error {
		return ArchiveSeatOrphans(ctx, map[string]string{"701": strings.Repeat("a", 64)}, map[string]int64{"704": 12})
	}
	release := BeginSeatRelay(701)
	require.NotNil(t, release)
	require.NoError(t, sweep())
	balance146(t, 900000)
	release()
	require.NoError(t, sweep())
	require.NoError(t, sweep())
	balance146(t, 1000000)
	var row SeatUsageAttempt
	require.NoError(t, DB.First(&row).Error)
	require.Equal(t, ArchiveUnsealed, row.Disposition)
	require.Zero(t, row.DueAt)
}
func Test144BLeaseFailureAndExpiredSeat(t *testing.T) {
	_, op := resetFixture(t)
	ctx := t.Context()
	require.NoError(t, BeginSeatWallet(ctx, op))
	old := currentWriter.Swap(&writerFence{epoch: 2, valid: func() bool { return false }})
	defer currentWriter.Store(old)
	require.ErrorIs(t, AdminAdjustUserQuota(701, 500), ErrWriterUnavailable)
	_, err := OverrideUserQuota(701, 0)
	require.ErrorIs(t, err, ErrWriterUnavailable)
	balance146(t, 900000)
	currentWriter.Store(old)
	_, err = OverrideUserQuota(701, 0)
	require.NoError(t, err)
	require.Error(t, DispatchSeatWallet(ctx, op.ID, 704, ""))
	_, err = OverrideUserQuota(701, 500000)
	require.NoError(t, err)
	require.NoError(t, RefundSeatWallet(ctx, op.ID))
	balance146(t, 500000)
}

func Test144BConcurrentStreams(t *testing.T) {
	_, op := resetFixture(t)
	ctx := t.Context()
	op.ReservedQuota = 1000
	jobs := make([]SeatWalletOperation, 100)
	for i := range jobs {
		jobs[i] = op146(t, op, i+1, time.Now().Unix(), WalletAccepted)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 200)
	for _, j := range jobs {
		wg.Go(func() { errs <- AdminAdjustUserQuota(701, 250) })
		wg.Go(func() { errs <- FinalizeSeatWallet(ctx, j.ID, 1100, &Log{ChannelId: 704, Quota: 1100}) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	balance146(t, 915000)
	var u User
	require.NoError(t, DB.First(&u, 701).Error)
	require.Equal(t, 110000, u.UsedQuota)
	require.Equal(t, 100, u.RequestCount)
}
func Test144BCleanupAndDisableKey(t *testing.T) {
	for _, mode := range []string{"status", "cleanup"} {
		t.Run(mode, func(t *testing.T) {
			b := usageFixture(t)
			if mode == "status" {
				var key Token
				require.NoError(t, DB.First(&key, 702).Error)
				key.Status = common.TokenStatusDisabled
				key.RemainQuota = 1
				require.NoError(t, key.UpdateStatus())
			} else {
				require.NoError(t, DB.AutoMigrate(&AdminResourceOperation{}))
				op := AdminResourceOperation{ID: strings.Repeat("d", 32), Kind: "user", TargetID: 701, ActorID: 123}
				require.NoError(t, DB.Create(&op).Error)
				require.NoError(t, AdminCleanupOperation(op.ID, 123, common.RoleAdminUser))
			}
			require.NoError(t, CommitSeatUsage(t.Context(), b, decisionFixture(), true))
			var tok Token
			require.NoError(t, DB.Unscoped().First(&tok, 702).Error)
			if mode == "status" {
				require.Equal(t, common.TokenStatusDisabled, tok.Status)
				require.Equal(t, 300000-1234, tok.RemainQuota)
			} else {
				require.True(t, tok.DeletedAt.Valid)
			}
		})
	}
}
