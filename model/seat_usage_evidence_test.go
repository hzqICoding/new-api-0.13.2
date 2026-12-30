package model

import (
	"context"
	"github.com/stretchr/testify/require"
	"strings"
	"sync"
	"testing"
)

func usageFixture(t *testing.T) SeatUsageBatch {
	_, op := resetFixture(t)
	ctx := context.Background()
	require.NoError(t, BeginSeatWallet(ctx, op))
	require.NoError(t, DispatchSeatWallet(ctx, op.ID, 704, ""))
	a := SeatUsageAttempt{ID: strings.Repeat("1", 32), OperationID: op.ID, UserID: op.UserID, TokenID: op.TokenID, ChannelID: 704, APIKeyID: 12, SeatGroup: op.SeatGroup, Binding: strings.Repeat("2", 64), RequestID: op.RequestID, ModelName: op.ModelName, UpstreamModel: op.ModelName, Protocol: "responses", Price: "synthetic"}
	require.NoError(t, RegisterSeatUsageAttempt(ctx, a))
	require.Error(t, RegisterSeatUsageAttempt(ctx, a))
	require.NoError(t, CaptureC2RequestID(ctx, a.ID, "synthetic"))
	require.NoError(t, MarkSeatWallet(ctx, op.ID, WalletUnknown, 704))
	batch, err := DueSeatUsage(ctx, 701)
	require.NoError(t, err)
	require.Len(t, batch, 1)
	require.Len(t, batch[0].Attempts, 1)
	return batch[0]
}
func decisionFixture() SeatUsageDecision {
	return SeatUsageDecision{Disposition: WalletSettled, Digest: strings.Repeat("3", 64), Entry: Log{Quota: 1234, ChannelId: 704, ModelName: "synthetic", PromptTokens: 100, CompletionTokens: 5}}
}
func TestSeatUsageOnePosting(t *testing.T) {
	b := usageFixture(t)
	d := decisionFixture()
	ctx := context.Background()
	var wg sync.WaitGroup
	results := make(chan error, 10)
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); results <- CommitSeatUsage(ctx, b, d, true) }()
	}
	wg.Wait()
	close(results)
	n := 0
	for err := range results {
		if err == nil {
			n++
		}
	}
	require.Equal(t, 1, n)
	walletAssert(t, d.Entry.Quota, d.Entry.Quota, 1)
	require.NoError(t, ResolveSeatWallet(ctx, b.Wallet.ID, "settle", 1234))
	require.Error(t, ResolveSeatWallet(ctx, b.Wallet.ID, "refund", 0))
	walletAssert(t, d.Entry.Quota, d.Entry.Quota, 1)
}
func TestSeatUsageShadowAndRefund(t *testing.T) {
	b := usageFixture(t)
	d := decisionFixture()
	ctx := context.Background()
	require.NoError(t, CommitSeatUsage(ctx, b, d, false))
	walletAssert(t, 100000, 0, 0)
	batch, err := DueSeatUsage(ctx, 701)
	require.NoError(t, err)
	require.Equal(t, "shadow_settled", batch[0].Attempts[0].Disposition)
	d.Disposition = WalletRefunded
	d.Entry = Log{}
	require.NoError(t, CommitSeatUsage(ctx, batch[0], d, true))
	walletAssert(t, 0, 0, 0)
}
func TestSeatUsageLostLinkOrConcurrentResolution(t *testing.T) {
	b := usageFixture(t)
	d := decisionFixture()
	ctx := context.Background()
	copied := b.Attempts[0]
	b.Attempts[0].ModelName = "changed"
	require.Error(t, CommitSeatUsage(ctx, b, d, true))
	b.Attempts[0] = copied
	require.NoError(t, ResolveSeatWallet(ctx, b.Wallet.ID, "refund", 0))
	require.Error(t, CommitSeatUsage(ctx, b, d, true))
	walletAssert(t, 0, 0, 0)
}
func TestSeatUsageNeverOverwritesExistingLog(t *testing.T) {
	b := usageFixture(t)
	require.NoError(t, DB.Create(&Log{UserId: 701, Type: LogTypeConsume, RequestId: b.Wallet.RequestID, Quota: 22}).Error)
	require.Error(t, CommitSeatUsage(context.Background(), b, decisionFixture(), true))
	var n int64
	require.NoError(t, DB.Model(&Log{}).Count(&n).Error)
	require.EqualValues(t, 1, n)
	var user User
	require.NoError(t, DB.First(&user, 701).Error)
	require.Equal(t, 900000, user.Quota)
	require.Zero(t, user.UsedQuota)
}
