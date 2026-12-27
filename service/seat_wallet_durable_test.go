package service

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func durableBillingFixture(t *testing.T, balance int) (*gin.Context, *relaycommon.RelayInfo) {
	t.Helper()
	t.Setenv("NEWAPI_DURABLE_SEAT_WALLET_ENABLED", "true")
	t.Setenv("LOG_SQL_DSN", "")
	c, info := seatWalletFixture(t, balance)
	require.NoError(t, model.DB.AutoMigrate(&model.SeatTransferOperation{}, &model.QuotaData{}))
	require.NoError(t, model.MigrateSeatWallet(model.DB))
	oldBatch := common.BatchUpdateEnabled
	common.BatchUpdateEnabled = true
	t.Cleanup(func() {
		common.BatchUpdateEnabled = oldBatch
		model.DB.Exec("DELETE FROM seat_wallet_events")
		model.DB.Exec("DELETE FROM seat_wallet_operations")
		model.DB.Exec("DELETE FROM quota_data")
	})
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", info.UserId).Update("group", info.UserGroup).Error)
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = ?", info.TokenId).Update("group", info.TokenGroup).Error)
	release := model.BeginSeatRelay(info.UserId)
	require.NotNil(t, release)
	t.Cleanup(release)
	return c, info
}

func clientOperation(t *testing.T, key, body string) *gin.Context {
	t.Helper()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	if key != "" {
		c.Request.Header.Set("Idempotency-Key", key)
	}
	t.Cleanup(func() { common.CleanupBodyStorage(c) })
	return c
}

func TestDurableSeatClientReplayAndConflicts(t *testing.T) {
	_, info := durableBillingFixture(t, 3000000)
	info.ForcePreConsume = true
	c := clientOperation(t, "business-1", "synthetic")
	require.Nil(t, PreConsumeBilling(c, 100000, info))
	require.NoError(t, info.Billing.Reserve(150000))
	require.NoError(t, info.Billing.Reserve(150000))
	require.Equal(t, 2850000, getUserQuota(t, info.UserId))
	require.NoError(t, WalletDispatch(info, 203))
	require.NoError(t, WalletResponse(info, http.StatusTooManyRequests))
	require.False(t, WalletRetryUnsafe(info))
	require.NoError(t, WalletDispatch(info, 203))
	require.NoError(t, WalletResponse(info, http.StatusOK))
	require.True(t, WalletRetryUnsafe(info))
	require.NoError(t, info.Billing.Settle(120000))
	FinishSeatWallet(c, info)
	info.Billing.Refund(c)
	for range 3 {
		retry := *info
		retry.Billing = nil
		retry.RequestId = common.GetUUID()
		c := clientOperation(t, "business-1", "synthetic")
		err := PreConsumeBilling(c, 100000, &retry)
		require.NotNil(t, err)
		require.Equal(t, "seat_wallet_replay", string(err.GetErrorCode()))
		require.Equal(t, 409, err.StatusCode)
		require.Nil(t, retry.Billing)
	}
	conflict := clientOperation(t, "business-1", "different")
	_, apiErr := NewBillingSession(conflict, info, 100000)
	require.NotNil(t, apiErr)
	require.Equal(t, "seat_wallet_conflict", string(apiErr.GetErrorCode()))
	require.Equal(t, 2880000, getUserQuota(t, info.UserId))
	report, err := model.SeatWalletAudit(t.Context())
	require.NoError(t, err)
	require.Equal(t, model.SeatWalletReport{Settled: 1, SettledQuota: 120000}, report)
	// No body-based deduplication, even for two identical anonymous retries.
	for _, key := range []string{"business-2", "", ""} {
		c := clientOperation(t, key, "synthetic")
		s, apiErr := NewBillingSession(c, info, 100000)
		require.Nil(t, apiErr)
		s.Refund(c)
	}
	report, err = model.SeatWalletAudit(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 3, report.Refunded)
}

func TestDurableSeatLowBalanceAndTrustedLog(t *testing.T) {
	c, info := durableBillingFixture(t, 2488112)
	require.Nil(t, PreConsumeBilling(c, 2495311, info))
	require.Zero(t, info.FinalPreConsumedQuota)
	require.NoError(t, WalletDispatch(info, 203))
	require.NoError(t, WalletResponse(info, 200))
	usage := &dto.Usage{PromptTokens: 232566, CompletionTokens: 27, TotalTokens: 232593, PromptTokensDetails: dto.InputTokenDetails{CachedTokens: 229376}}
	PostTextConsumeQuota(c, info, usage, nil)
	row := getLastLog(t)
	require.Equal(t, 120808, row.Quota)
	require.Contains(t, row.Other, seatDeferredEstimate)
	require.Equal(t, 2488112-120808, getUserQuota(t, info.UserId))
	require.NoError(t, info.Billing.Settle(120808))
	info.Billing.Refund(c)
	report, err := model.SeatWalletAudit(t.Context())
	require.NoError(t, err)
	require.Equal(t, model.SeatWalletReport{Settled: 1, SettledQuota: 120808}, report)
}

func TestDurableSeatUnknownUsageAndRecovery(t *testing.T) {
	c, info := durableBillingFixture(t, 1000000)
	info.ForcePreConsume = true
	require.Nil(t, PreConsumeBilling(c, 100000, info))
	require.NoError(t, WalletDispatch(info, 203))
	require.NoError(t, WalletResponse(info, 200))
	info.SetEstimatePromptTokens(400)
	PostTextConsumeQuota(c, info, nil, nil)
	info.Billing.Refund(c)
	FinishSeatWallet(c, info)
	require.Equal(t, 900000, getUserQuota(t, info.UserId))
	report, err := model.SeatWalletAudit(t.Context())
	require.NoError(t, err)
	require.Equal(t, model.SeatWalletReport{Unknown: 1, ReservedQuota: 100000}, report)
	require.True(t, errors.Is(info.Billing.Settle(1), model.ErrWalletConflict))
	id := DurableWalletID(info)
	for range 2 {
		require.NoError(t, model.ResolveSeatWallet(t.Context(), id, "settle", 70000))
	}
	require.Equal(t, 930000, getUserQuota(t, info.UserId))
	require.Equal(t, 70000, getLastLog(t).Quota)
}

func TestDurableSeatAsyncTaskSettlement(t *testing.T) {
	c, info := durableBillingFixture(t, 1000000)
	info.ForcePreConsume = true
	info.TaskRelayInfo = &relaycommon.TaskRelayInfo{Action: "synthetic"}
	info.PriceData.Quota = 100000
	require.Nil(t, PreConsumeBilling(c, 100000, info))
	require.NoError(t, WalletDispatch(info, 203))
	require.NoError(t, WalletResponse(info, 200))
	task := &model.Task{TaskID: "test-id", UserId: 201, Group: info.UsingGroup, ChannelId: 203, Quota: 100000}
	task.PrivateData.TokenId = 202
	task.PrivateData.BillingContext = &model.TaskBillingContext{WalletOperationID: DurableWalletID(info), OriginModelName: info.OriginModelName}
	LogTaskConsumption(c, info, task)
	require.Positive(t, task.ID)
	pending, err := model.PendingSeatWalletOperations(t.Context(), 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, "task_pending", pending[0].State)
	require.Equal(t, 100000, pending[0].ActualQuota)
	require.NotEmpty(t, pending[0].TaskRef)
	var bucket model.QuotaData
	require.NoError(t, model.DB.Where("user_id = ?", info.UserId).First(&bucket).Error)
	require.Equal(t, 100000, bucket.Quota)
	require.Equal(t, 1, bucket.Count)

	stale := *task
	RecalculateTaskQuota(t.Context(), task, 70000, "fixture")
	RecalculateTaskQuota(t.Context(), &stale, 70000, "fixture")
	require.Equal(t, 930000, getUserQuota(t, info.UserId))
	require.NoError(t, model.ResolveSeatWallet(t.Context(), DurableWalletID(info), "adjust", 70000))
	require.ErrorIs(t, model.ResolveSeatWallet(t.Context(), DurableWalletID(info), "adjust", 50000), model.ErrWalletConflict)
	report, err := model.SeatWalletAudit(t.Context())
	require.NoError(t, err)
	require.Equal(t, model.SeatWalletReport{Settled: 1, SettledQuota: 70000}, report)
	var logs int64
	require.NoError(t, model.DB.Model(&model.Log{}).Count(&logs).Error)
	require.EqualValues(t, 2, logs)
}

func TestDurableSeatRealtimeNoDoubleCharge(t *testing.T) {
	c, info := durableBillingFixture(t, 1000000)
	info.ForcePreConsume = true
	info.OriginModelName = "gpt-5.2"
	info.TieredBillingSnapshot = nil
	require.Nil(t, PreConsumeBilling(c, 1, info))
	require.NoError(t, WalletDispatch(info, 203))
	require.NoError(t, WalletResponse(info, 101))
	usage := &dto.RealtimeUsage{InputTokens: 1000, OutputTokens: 100, TotalTokens: 1100}
	usage.InputTokenDetails.TextTokens = 1000
	usage.OutputTokenDetails.TextTokens = 100
	require.NoError(t, PreWssConsumeQuota(c, info, usage))
	first := info.Billing.GetPreConsumedQuota()
	require.Greater(t, first, 1)
	require.NoError(t, PreWssConsumeQuota(c, info, usage))
	require.Equal(t, 2*first, info.Billing.GetPreConsumedQuota())
	require.Equal(t, 1000000-2*first, getUserQuota(t, info.UserId))
	require.NoError(t, info.Billing.Settle(2*first))
	require.Equal(t, 1000000-2*first, getUserQuota(t, info.UserId))
	require.Equal(t, 2*first, getLastLog(t).Quota)
}

func TestDurableSeatAmbiguousTransport(t *testing.T) {
	for _, status := range []int{0, 408, 409, 500, 503} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			c, info := durableBillingFixture(t, 1000000)
			info.ForcePreConsume = true
			require.Nil(t, PreConsumeBilling(c, 100000, info))
			require.NoError(t, WalletDispatch(info, 203))
			if status > 0 {
				require.NoError(t, WalletResponse(info, status))
			}
			require.True(t, WalletRetryUnsafe(info))
			info.Billing.Refund(c)
			FinishSeatWallet(c, info)
			report, err := model.SeatWalletAudit(t.Context())
			require.NoError(t, err)
			require.Equal(t, model.SeatWalletReport{Unknown: 1, ReservedQuota: 100000}, report)
			require.Equal(t, 900000, getUserQuota(t, info.UserId))
		})
	}
}
func TestDurableSeatInsufficientAndDebt(t *testing.T) {
	c, info := durableBillingFixture(t, 50000)
	snap := info.TieredBillingSnapshot
	snap.EstimatedPromptTokens, snap.EstimatedCompletionTokens, snap.EstimatedQuotaAfterGroup = 1000, 4096, 98808
	require.Nil(t, PreConsumeBilling(c, 98808, info))
	require.Zero(t, info.FinalPreConsumedQuota)
	require.NoError(t, info.Billing.Settle(107500))
	require.Equal(t, -57500, getUserQuota(t, info.UserId))
	_, apiErr := NewBillingSession(clientOperation(t, "new-id", ""), info, 1)
	require.NotNil(t, apiErr)
	require.Equal(t, http.StatusForbidden, apiErr.StatusCode)
}

func TestDurableSeatRejectsChangedSegmentBeforeDispatch(t *testing.T) {
	c, info := durableBillingFixture(t, 1000000)
	info.ForcePreConsume = true
	require.Nil(t, PreConsumeBilling(c, 100000, info))
	info.UsingGroup = "carpool-other"
	require.ErrorIs(t, WalletDispatch(info, 203), model.ErrWalletConflict)
	FinishSeatWallet(c, info)
	require.Equal(t, 1000000, getUserQuota(t, info.UserId))
}

func TestDurableSeatScopeAndDisabled(t *testing.T) {
	c, info := durableBillingFixture(t, 1000000)
	info.UsingGroup = "default"
	s, err := NewBillingSession(c, info, 0)
	require.Nil(t, err)
	require.Nil(t, s.wallet)
	t.Setenv("NEWAPI_DURABLE_SEAT_WALLET_ENABLED", "false")
	info.UsingGroup = info.UserGroup
	s, err = NewBillingSession(c, info, 0)
	require.Nil(t, err)
	require.Nil(t, s.wallet)
}
