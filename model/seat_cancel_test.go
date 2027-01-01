package model

import (
	"context"
	"fmt"
	"github.com/stretchr/testify/require"
	"strings"
	"sync"
	"testing"
	"time"
)

func cancellation(t *testing.T, tokens int64) (SeatUsageBatch, SeatUsageDecision) {
	t.Helper()
	b := usageFixture(t)
	a := &b.Attempts[0]
	a.Price = `{"Version":1,"Automatic":true}`
	a.PriceDigest = digest139(a.Price)
	require.NoError(t, DB.Model(a).Updates(map[string]any{"price": a.Price, "price_digest": a.PriceDigest}).Error)
	d := SeatUsageDecision{Disposition: CancelAwaitUsage, Digest: strings.Repeat("c", 64), Cancel: &CancelDecision{
		Source: "stream_499_v1", StartedMS: time.Now().Add(-7 * time.Minute).UnixMilli(), FinishedMS: time.Now().Add(-6 * time.Minute).UnixMilli(), Output: tokens,
		Budget: CancelBudget{Enabled: true, MaxTokens: 1500, HourCount: 12, DayCount: 40, HourTokens: 6000, DayTokens: 15000}}}
	return b, d
}
func pendingPrepare(t *testing.T, want string) {
	t.Helper()
	do139(t, SeatResetRequest{OperationID: strings.Repeat("b", 32), ExpectedGroup: walletTestGroup, ActorID: 123, ActorRole: 100, TargetID: 701, BusinessKey: strings.Repeat("4", 64), Binding: strings.Repeat("5", 64), ExpiresAt: time.Now().Unix() + 900}, "prepare", want)
}
func TestCancel499BudgetAndReset(t *testing.T) {
	for _, tc := range []struct {
		name        string
		out, reason int64
		prior       int
		priorCost   int64
		offset      int64
		want        string
	}{
		{"zero", 0, 0, 0, 0, 0, CancelAwaitUsage}, {"normal", 69, 20, 0, 0, 0, CancelAwaitUsage},
		{"exact", 1499, 1, 11, 10, 1, CancelAwaitUsage}, {"over", 4000, 0, 0, 0, 0, "single_limit"}, {"reasoning", 1200, 301, 0, 0, 0, "single_limit"},
		{"hour", 1, 0, 12, 1, 10, "frequency_limit"}, {"day", 1, 0, 40, 1, 3800, "frequency_limit"},
		{"hour tokens", 1, 0, 6, 1000, 0, "token_budget"}, {"day tokens", 1, 0, 15, 1000, 4000, "token_budget"},
		{"aged out", 20, 0, 40, 1000, 86500, CancelAwaitUsage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, d := cancellation(t, tc.out)
			d.Cancel.Reasoning = tc.reason
			for i := range tc.prior {
				require.NoError(t, DB.Create(&SeatCancelReceipt{OperationID: fmt.Sprintf("%064x", i), UserID: 701, CreatedAt: time.Now().Unix() - tc.offset, OutputEstimate: tc.priorCost, Outcome: CancelAwaitUsage}).Error)
			}
			before := Cancel499Stats()
			require.NoError(t, CommitSeatUsage(t.Context(), b, d, true))
			require.Error(t, CommitSeatUsage(t.Context(), b, d, true))
			var receipt SeatCancelReceipt
			require.NoError(t, DB.Take(&receipt, "operation_id = ?", b.Wallet.ID).Error)
			require.Equal(t, tc.want, receipt.Outcome)
			walletAssert(t, 0, 0, 0)
			var event SeatWalletEvent
			require.NoError(t, DB.Where("action=?", CancelHoldReleased).First(&event).Error)
			require.Equal(t, -100000, event.Delta)
			var op SeatWalletOperation
			require.NoError(t, DB.Where("id=?", b.Wallet.ID).Take(&op).Error)
			require.Equal(t, WalletUnknown, op.State)
			require.Zero(t, op.ReservedQuota)
			require.Equal(t, before["unpriced"]+1, Cancel499Stats()["unpriced"])
			if tc.want != CancelAwaitUsage {
				require.Equal(t, before[tc.want]+1, Cancel499Stats()[tc.want])
			}
			report, err := SeatWalletAudit(t.Context())
			require.NoError(t, err)
			require.Zero(t, report.LogMismatch)
		})
	}
}

func TestCancel499StaleOrUnsafe(t *testing.T) {
	for _, tc := range []string{"shadow", "age", "epoch", "unpriced", "duplicate-log", "invalid-budget", "cancelled"} {
		t.Run(tc, func(t *testing.T) {
			b, d := cancellation(t, 69)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch tc {
			case "age":
				d.Cancel.FinishedMS = time.Now().UnixMilli()
			case "epoch":
				old := currentWriter.Swap(nil)
				defer currentWriter.Store(old)
			case "invalid-budget":
				d.Cancel.Budget.MaxTokens = -1
			case "unpriced":
				b.Attempts[0].Price = "{}"
			case "duplicate-log":
				require.NoError(t, DB.Create(&Log{UserId: 701, Type: LogTypeConsume, RequestId: b.Wallet.RequestID, Quota: 5}).Error)
			case "cancelled":
				cancel()
			}
			require.Error(t, CommitSeatUsage(ctx, b, d, tc != "shadow"))
			var n int64
			require.NoError(t, DB.Model(&SeatCancelReceipt{}).Count(&n).Error)
			require.Zero(t, n)
		})
	}
}

func TestCancel499Concurrent100(t *testing.T) {
	for _, legacy := range []bool{true, false} {
		b, d := cancellation(t, 78)
		if legacy {
			d.Cancel.Source = "legacy_usage_499"
		}
		var wg sync.WaitGroup
		results := make(chan error, 100)
		for range 100 {
			wg.Go(func() { results <- CommitSeatUsage(t.Context(), b, d, true) })
		}
		wg.Wait()
		close(results)
		var successes int
		for err := range results {
			if err == nil {
				successes++
			}
		}
		require.Equal(t, 1, successes)
		walletAssert(t, 0, 0, 0)
		var n int64
		require.NoError(t, DB.Model(&SeatWalletEvent{}).Where("action=?", CancelHoldReleased).Count(&n).Error)
		require.EqualValues(t, 1, n)
	}
}

func TestCancel499LaterAuthority(t *testing.T) {
	for _, risk := range []bool{false, true} {
		t.Run(fmt.Sprint("flagged-", risk), func(t *testing.T) {
			b, d := cancellation(t, 68)
			if risk {
				d.Cancel.Output = 5000
			}
			ctx := t.Context()
			require.NoError(t, CommitSeatUsage(ctx, b, d, true))
			// Neither a duplicate confirmation nor the time-based orphan
			// rule can turn a review into free usage.
			batch := func() SeatUsageBatch {
				all, e := DueSeatUsage(ctx, 701)
				require.NoError(t, e)
				require.Len(t, all, 1)
				return all[0]
			}
			next := batch()
			require.Equal(t, CancelAwaitUsage, next.Attempts[0].Disposition)
			require.Equal(t, WalletUnknown, next.Wallet.State)
			require.Zero(t, next.Wallet.ReservedQuota)
			require.NoError(t, CommitSeatUsage(ctx, next, d, true))
			ambiguous := SeatUsageDecision{Disposition: "pending", Archive: ArchiveUnsealed, Digest: strings.Repeat("1", 64)}
			require.NoError(t, CommitSeatUsage(ctx, batch(), ambiguous, true))
			walletAssert(t, 0, 0, 0)
			var n int64
			require.NoError(t, DB.Model(&SeatWalletEvent{}).Where("action=?", CancelHoldReleased).Count(&n).Error)
			require.EqualValues(t, 1, n)
			next = batch()
			require.NoError(t, CommitSeatUsage(ctx, next, decisionFixture(), false))
			walletAssert(t, 0, 0, 0)
			require.NoError(t, CommitSeatUsage(ctx, next, decisionFixture(), true))
			require.Error(t, CommitSeatUsage(ctx, next, decisionFixture(), true))
			walletAssert(t, 1234, 1234, 1)
			report, err := SeatWalletAudit(ctx)
			require.NoError(t, err)
			require.Zero(t, report.LogMismatch)
		})
	}
}
func TestCancel499LegacyReviewIsNotForgiven(t *testing.T) {
	b, d := cancellation(t, 4500)
	ctx := t.Context()
	a := b.Attempts[0]
	require.NoError(t, DB.Model(&SeatUsageAttempt{}).Where("id=?", a.ID).Updates(map[string]any{"disposition": CancelReview, "receipt_digest": d.Digest, "due_at": 0}).Error)
	require.NoError(t, DB.Model(&SeatWalletOperation{}).Where("id=?", b.Wallet.ID).UpdateColumn("created_at", time.Now().Unix()-1800).Error)
	require.NoError(t, DB.Create(&SeatCancelReceipt{OperationID: b.Wallet.ID, UserID: 701, CreatedAt: time.Now().Unix() - 1000, Outcome: "single_limit", EvidenceDigest: d.Digest}).Error)
	for range 2 {
		require.NoError(t, ArchiveSeatOrphans(ctx, map[string]string{"701": a.Binding}, map[string]int64{"704": 12}))
	}
	walletAssert(t, 0, 0, 0)
	var row SeatWalletOperation
	require.NoError(t, DB.Where("id=?", b.Wallet.ID).Take(&row).Error)
	require.Equal(t, WalletUnknown, row.State)
	require.Zero(t, row.ReservedQuota)
	var follow SeatUsageAttempt
	require.NoError(t, DB.Where("id=?", a.ID).Take(&follow).Error)
	require.Equal(t, CancelAwaitUsage, follow.Disposition)
	require.Positive(t, follow.DueAt)
}

func TestScope4AbandonedCancelProof(t *testing.T) {
	for _, state := range []string{WalletAccepted, WalletDispatching} {
		t.Run(state, func(t *testing.T) {
			ctx := t.Context()
			b, d := cancellation(t, 68)
			setAge := func(sec int64) {
				stamp := time.Now().Unix() - sec
				require.NoError(t, DB.Model(&SeatWalletOperation{}).Where("id=?", b.Wallet.ID).UpdateColumns(map[string]any{"state": state, "created_at": stamp, "updated_at": stamp}).Error)
				require.NoError(t, DB.Where("id=?", b.Wallet.ID).Take(&b.Wallet).Error)
			}
			setAge(60)
			require.Error(t, CommitSeatUsage(ctx, b, d, true))
			setAge(7200)
			release := BeginSeatRelay(701)
			require.NotNil(t, release)
			require.Error(t, CommitSeatUsage(ctx, b, d, true))
			walletAssert(t, 100000, 0, 0)
			release()
			require.NoError(t, CommitSeatUsage(ctx, b, d, true))
			require.Error(t, CommitSeatUsage(ctx, b, d, true))
			walletAssert(t, 0, 0, 0)
			pending, err := DueSeatUsage(ctx, 701)
			require.NoError(t, err)
			require.Len(t, pending, 1)
			require.Equal(t, WalletUnknown, pending[0].Wallet.State)
			require.Equal(t, CancelAwaitUsage, pending[0].Attempts[0].Disposition)
			require.NoError(t, CommitSeatUsage(ctx, pending[0], decisionFixture(), true))
			walletAssert(t, 1234, 1234, 1)
		})
	}
}

func TestScope4LowWalletDoesNotReleaseFundsByAge(t *testing.T) {
	ctx := t.Context()
	in, op := resetFixture(t)
	setup146(t, in)
	op.ReservedQuota = 5000
	aged := time.Now().Unix() - 7200
	old := op146(t, op, 61, aged, WalletAccepted)
	require.NoError(t, DB.Model(&SeatWalletOperation{}).Where("id=?", old.ID).UpdateColumn("updated_at", aged).Error)
	require.NoError(t, DB.Model(&User{}).Where("id=701").UpdateColumn("quota", 225000).Error)
	op.ReservedQuota = 0
	op.Exclusive = true
	live := BeginSeatRelay(701)
	require.ErrorIs(t, BeginSeatWallet(ctx, op), ErrWalletBusy)
	live()
	enter := BeginSeatRelay(701)
	defer enter()
	require.True(t, TryExclusiveSeatRelay(701))
	require.NoError(t, BeginSeatWallet(ctx, op))
	balance146(t, 225000)
	var before SeatWalletOperation
	require.NoError(t, DB.Take(&before, "id=?", old.ID).Error)
	require.Equal(t, 5000, before.ReservedQuota)
	require.Nil(t, BeginSeatRelay(701))
}
