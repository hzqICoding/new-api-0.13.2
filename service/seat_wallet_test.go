package service

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func seatWalletFixture(t *testing.T, balance int) (*gin.Context, *relaycommon.RelayInfo) {
	t.Helper()
	truncate(t)
	const group, name = "cptm-example", "gpt-6.3-astra"
	const expr = `len <= 272000 ? tier("0_272k", p * 8 + cr * 0.8 + cc * 10 + c * 40) : tier("272k_plus", p * 16 + cr * 1.6 + cc * 20 + c * 60)`
	seedUser(t, 201, balance)
	seedToken(t, 202, 201, "seat-wallet-test", 0)
	require.NoError(t, model.DB.Model(&model.Token{}).Where("id = 202").Update("unlimited_quota", true).Error)
	seedChannel(t, 203)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	snap := &billingexpr.BillingSnapshot{
		BillingMode: billing_setting.BillingModeTieredExpr, ModelName: name, ExprString: expr,
		ExprHash: billingexpr.ExprHashString(expr), ExprVersion: billingexpr.ExprVersion(expr),
		GroupRatio: 1.15, QuotaPerUnit: common.QuotaPerUnit, EstimatedPromptTokens: 214779,
		EstimatedCompletionTokens: 65536, EstimatedQuotaAfterGroup: 2495311,
	}
	return ctx, &relaycommon.RelayInfo{
		UserId: 201, TokenId: 202, TokenKey: "seat-wallet-test", TokenUnlimited: true,
		ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 203}, StartTime: time.Now(),
		UserGroup: group, TokenGroup: group, UsingGroup: group, OriginModelName: name,
		RelayMode: relayconstant.RelayModeChatCompletions, UserSetting: dto.UserSetting{BillingPreference: "wallet_only"},
		PriceData:             types.PriceData{QuotaToPreConsume: 2495311, GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 1.15, CarpoolPricedAt: time.Now().Unix()}},
		TieredBillingSnapshot: snap, BillingRequestInput: &billingexpr.RequestInput{},
	}
}

func TestSeatWalletChatActualSettlement(t *testing.T) {
	ctx, info := seatWalletFixture(t, 2488112)
	release := model.BeginSeatRelay(info.UserId)
	defer release()
	require.Nil(t, PreConsumeBilling(ctx, 2495311, info))
	require.Zero(t, info.FinalPreConsumedQuota)
	require.Nil(t, model.BeginSeatRelay(info.UserId))
	usage := &dto.Usage{PromptTokens: 232566, CompletionTokens: 27, TotalTokens: 232593, PromptTokensDetails: dto.InputTokenDetails{CachedTokens: 229376}}
	PostTextConsumeQuota(ctx, info, usage, nil)
	row := getLastLog(t)
	require.Equal(t, 120808, row.Quota)
	require.Contains(t, row.Other, seatDeferredEstimate)
	require.Equal(t, 2488112-120808, getUserQuota(t, info.UserId))
	info.Billing.Refund(ctx)
	require.NoError(t, info.Billing.Settle(120808))
	require.Equal(t, 2488112-120808, getUserQuota(t, info.UserId))
}

func TestSeatWalletBoundaryAndDebt(t *testing.T) {
	ctx, info := seatWalletFixture(t, 50000)
	info.RelayMode = relayconstant.RelayModeResponses
	release := model.BeginSeatRelay(info.UserId)
	defer release()
	snap := info.TieredBillingSnapshot
	snap.EstimatedPromptTokens, snap.EstimatedCompletionTokens, snap.EstimatedQuotaAfterGroup = 1000, 4096, 98808
	require.Nil(t, PreConsumeBilling(ctx, 98808, info))
	require.NoError(t, info.Billing.Settle(107500))
	require.Equal(t, -57500, getUserQuota(t, info.UserId))
	_, apiErr := NewBillingSession(ctx, info, 1)
	require.Equal(t, http.StatusForbidden, apiErr.StatusCode)
	require.Equal(t, "quota_insufficient", ctx.GetString("relay_failure_reason"))
}

func TestSeatWalletHotPrefixAndFailure(t *testing.T) {
	ctx, info := seatWalletFixture(t, 50000)
	now := time.Now().Unix()
	row := model.Log{UserId: info.UserId, TokenId: info.TokenId, ModelName: info.OriginModelName, Type: model.LogTypeConsume, Quota: 120808, PromptTokens: 232566, CreatedAt: now, Other: `{"cache_tokens":229376}`}
	for _, change := range []func(*model.Log){
		func(l *model.Log) { l.CreatedAt -= 901 },
		func(l *model.Log) { l.TokenId++ },
		func(l *model.Log) { l.Quota = 250001 },
		func(l *model.Log) { l.PromptTokens = 300000; l.Other = `{"cache_tokens":299000}` },
		func(l *model.Log) { l.UserId++ },
		func(l *model.Log) { l.ModelName = "other" },
		func(l *model.Log) { l.Other = `{"cache_tokens":100}` },
		func(l *model.Log) { l.PromptTokens = 1000; l.Other = `{"cache_tokens":990}` },
	} {
		bad := row
		change(&bad)
		require.NoError(t, model.LOG_DB.Create(&bad).Error)
		release := model.BeginSeatRelay(info.UserId)
		_, apiErr := NewBillingSession(ctx, info, 2495311)
		release()
		require.NotNil(t, apiErr)
		require.Equal(t, http.StatusForbidden, apiErr.StatusCode)
	}
	require.NoError(t, model.LOG_DB.Create(&row).Error)
	release := model.BeginSeatRelay(info.UserId)
	defer release()
	session, apiErr := NewBillingSession(ctx, info, 2495311)
	require.Nil(t, apiErr)
	session.Refund(ctx)
	require.Equal(t, 50000, getUserQuota(t, info.UserId))
}

func TestSeatWalletExclusions(t *testing.T) {
	for name, change := range map[string]func(*relaycommon.RelayInfo){
		"regular": func(i *relaycommon.RelayInfo) {
			i.UserGroup, i.TokenGroup, i.UsingGroup = "default", "default", "default"
		},
		"unregistered":     func(i *relaycommon.RelayInfo) { i.PriceData.GroupRatioInfo.CarpoolPricedAt = 0 },
		"mixed group":      func(i *relaycommon.RelayInfo) { i.TokenGroup = "carpool-other" },
		"limited":          func(i *relaycommon.RelayInfo) { i.TokenUnlimited = false },
		"forced":           func(i *relaycommon.RelayInfo) { i.ForcePreConsume = true },
		"image":            func(i *relaycommon.RelayInfo) { i.RelayMode = relayconstant.RelayModeImagesGenerations },
		"oversized input":  func(i *relaycommon.RelayInfo) { i.TieredBillingSnapshot.EstimatedPromptTokens = 272001 },
		"oversized output": func(i *relaycommon.RelayInfo) { i.TieredBillingSnapshot.EstimatedCompletionTokens = 65537 },
		"oversized price": func(i *relaycommon.RelayInfo) {
			i.PriceData.QuotaToPreConsume = 3000001
			i.TieredBillingSnapshot.EstimatedQuotaAfterGroup = 3000001
		},
		"missing expression": func(i *relaycommon.RelayInfo) { i.TieredBillingSnapshot = nil },
	} {
		t.Run(name, func(t *testing.T) {
			ctx, info := seatWalletFixture(t, 2488112)
			change(info)
			release := model.BeginSeatRelay(info.UserId)
			defer release()
			_, apiErr := NewBillingSession(ctx, info, info.PriceData.QuotaToPreConsume)
			require.NotNil(t, apiErr)
			require.Equal(t, http.StatusForbidden, apiErr.StatusCode)
			require.Equal(t, 2488112, getUserQuota(t, info.UserId))
		})
	}
}

func TestSeatWalletBusyAndFloor(t *testing.T) {
	ctx, info := seatWalletFixture(t, 50000)
	done1, done2 := model.BeginSeatRelay(info.UserId), model.BeginSeatRelay(info.UserId)
	defer done1()
	defer done2()
	_, apiErr := NewBillingSession(ctx, info, 1)
	require.Equal(t, http.StatusTooManyRequests, apiErr.StatusCode)
	require.Equal(t, "1", ctx.Writer.Header().Get("Retry-After"))
	require.NoError(t, model.DecreaseUserQuota(info.UserId, 1, true))
	_, apiErr = NewBillingSession(ctx, info, 1)
	require.Equal(t, http.StatusForbidden, apiErr.StatusCode)
}

func TestSeatWalletNormalReserveAndConcurrency(t *testing.T) {
	ctx, info := seatWalletFixture(t, 3000000)
	done := model.BeginSeatRelay(info.UserId)
	defer done()
	second := model.BeginSeatRelay(info.UserId)
	defer second()
	wallet, reserve, exclusive, apiErr := seatWalletAdmission(ctx, info, 2495311)
	require.Nil(t, apiErr)
	require.Equal(t, 3000000, wallet)
	require.Equal(t, 2495311, reserve)
	require.False(t, exclusive)
	require.Zero(t, ctx.GetInt(seatDeferredEstimate))
}

func TestSeatWalletImmediateUnderBatch(t *testing.T) {
	ctx, info := seatWalletFixture(t, 50000)
	defer model.BeginSeatRelay(info.UserId)()
	previous := common.BatchUpdateEnabled
	common.BatchUpdateEnabled = true
	defer func() { common.BatchUpdateEnabled = previous }()
	funding := &WalletFunding{userId: info.UserId, immediate: true}
	require.NoError(t, funding.PreConsume(10000))
	require.Equal(t, 40000, getUserQuota(t, info.UserId))
	require.NoError(t, funding.Refund())
	require.Equal(t, 50000, getUserQuota(t, info.UserId))
	require.NoError(t, funding.Settle(107500))
	require.Equal(t, -57500, getUserQuota(t, info.UserId))
	_, apiErr := NewBillingSession(ctx, info, 1)
	require.Equal(t, http.StatusForbidden, apiErr.StatusCode)
}
