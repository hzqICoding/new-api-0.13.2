package service

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/require"
)

func TestReviewWalletEstimatedUsageCannotBecomeConfirmedCharge(t *testing.T) {
	c, info := durableBillingFixture(t, 1000000)
	info.ForcePreConsume = true
	require.Nil(t, PreConsumeBilling(c, 100000, info))
	require.NoError(t, WalletDispatch(info, 203))
	require.NoError(t, WalletResponse(info, 200))
	// Mirrors the stream fallback when no explicit usage terminal arrived.
	common.SetContextKey(c, constant.ContextKeyLocalCountTokens, true)
	usage := &dto.Usage{PromptTokens: 1000, CompletionTokens: 100, TotalTokens: 1100}
	PostTextConsumeQuota(c, info, usage, nil)
	FinishSeatWallet(c, info)
	report, err := model.SeatWalletAudit(t.Context())
	require.NoError(t, err)
	require.Equal(t, model.SeatWalletReport{Unknown: 1, ReservedQuota: 100000}, report)
	require.Equal(t, 900000, getUserQuota(t, info.UserId))
}

func TestReviewWalletDisabledReplayAndUnpriced(t *testing.T) {
	_, info := durableBillingFixture(t, 1000000)
	info.ForcePreConsume = true
	info.PriceData.GroupRatioInfo.CarpoolPricedAt = 0
	_, failure := NewBillingSession(clientOperation(t, "unpriced", "fixture"), info, 100000)
	require.NotNil(t, failure)
	require.Equal(t, 503, failure.StatusCode)
	require.Equal(t, 1000000, getUserQuota(t, info.UserId))
	info.PriceData.GroupRatioInfo.CarpoolPricedAt = 1
	c := clientOperation(t, "previous", "fixture")
	require.Nil(t, PreConsumeBilling(c, 100000, info))
	require.NoError(t, WalletDispatch(info, 203))
	require.NoError(t, WalletResponse(info, 200))
	t.Setenv("NEWAPI_DURABLE_SEAT_WALLET_ENABLED", "false")
	require.NoError(t, info.Billing.Settle(66000))
	for _, body := range []string{"fixture", "different"} {
		_, failure = NewBillingSession(clientOperation(t, "previous", body), info, 100000)
		require.NotNil(t, failure)
		require.Equal(t, 409, failure.StatusCode)
	}
	require.Equal(t, 934000, getUserQuota(t, info.UserId))
}

func TestReviewWalletAdapterEstimate(t *testing.T) {
	c, info := durableBillingFixture(t, 1000000)
	info.ForcePreConsume = true
	require.Nil(t, PreConsumeBilling(c, 100000, info))
	require.NoError(t, WalletDispatch(info, 203))
	require.NoError(t, WalletResponse(info, 200))
	MarkWalletEstimate(info)
	PostTextConsumeQuota(c, info, &dto.Usage{PromptTokens: 1, TotalTokens: 1}, nil)
	report, err := model.SeatWalletAudit(t.Context())
	require.NoError(t, err)
	require.Equal(t, model.SeatWalletReport{Unknown: 1, ReservedQuota: 100000}, report)
}

func TestReviewWalletCloseAtMostOnce(t *testing.T) {
	c, info := durableBillingFixture(t, 1000000)
	info.ForcePreConsume = true
	require.Nil(t, PreConsumeBilling(c, 100000, info))
	require.NoError(t, info.Billing.Reserve(150000))
	for range 3 {
		FinishSeatWallet(c, info)
		info.Billing.Refund(c)
	}
	require.Error(t, info.Billing.Settle(1))
	report, err := model.SeatWalletAudit(t.Context())
	require.NoError(t, err)
	require.Equal(t, model.SeatWalletReport{Refunded: 1}, report)
	require.Equal(t, 1000000, getUserQuota(t, info.UserId))
}
