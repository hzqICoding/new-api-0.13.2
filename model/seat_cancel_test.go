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
	d := SeatUsageDecision{Disposition: WalletRefunded, Digest: strings.Repeat("c", 64), Cancel: &CancelDecision{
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
		{"zero", 0, 0, 0, 0, 0, CancelWaived}, {"normal", 69, 20, 0, 0, 0, CancelWaived},
		{"exact", 1499, 1, 11, 10, 1, CancelWaived}, {"over", 4000, 0, 0, 0, 0, "single_limit"}, {"reasoning", 1200, 301, 0, 0, 0, "single_limit"},
		{"hour", 1, 0, 12, 1, 10, "frequency_limit"}, {"day", 1, 0, 40, 1, 3800, "frequency_limit"},
		{"hour tokens", 1, 0, 6, 1000, 0, "token_budget"}, {"day tokens", 1, 0, 15, 1000, 4000, "token_budget"},
		{"aged out", 20, 0, 40, 1000, 86500, CancelWaived},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, d := cancellation(t, tc.out)
			d.Cancel.Reasoning = tc.reason
			for i := range tc.prior {
				require.NoError(t, DB.Create(&SeatCancelReceipt{OperationID: fmt.Sprintf("%064x", i), UserID: 701, CreatedAt: time.Now().Unix() - tc.offset, OutputEstimate: tc.priorCost, Outcome: CancelWaived}).Error)
			}
			before := Cancel499Stats()
			require.NoError(t, CommitSeatUsage(t.Context(), b, d, true))
			require.Error(t, CommitSeatUsage(t.Context(), b, d, true))
			var receipt SeatCancelReceipt
			require.NoError(t, DB.Take(&receipt, "operation_id = ?", b.Wallet.ID).Error)
			require.Equal(t, tc.want, receipt.Outcome)
			if tc.want == CancelWaived {
				walletAssert(t, 0, 0, 0)
				var event SeatWalletEvent
				require.NoError(t, DB.Where("action=?", CancelWaived).First(&event).Error)
				require.Equal(t, -100000, event.Delta)
				pendingPrepare(t, "held")
			} else {
				walletAssert(t, 100000, 0, 0)
				require.Equal(t, before[tc.want]+1, Cancel499Stats()[tc.want])
				pendingPrepare(t, "review")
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
		require.NoError(t, DB.Model(&SeatWalletEvent{}).Where("action=?", CancelWaived).Count(&n).Error)
		require.EqualValues(t, 1, n)
	}
}
