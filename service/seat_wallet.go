package service

import (
	"fmt"
	"math"
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
)

const seatDeferredEstimate = "carpool_deferred_estimate"

func seatWalletScope(info *relaycommon.RelayInfo) bool {
	return info.UserId > 0 && info.TokenId > 0 && model.IsCarpoolSeatGroup(info.UserGroup) &&
		info.TokenGroup == info.UserGroup && info.UsingGroup == info.UserGroup && !info.IsPlayground
}

func managedSeatWallet(info *relaycommon.RelayInfo) bool {
	return seatWalletScope(info) && info.PriceData.GroupRatioInfo.CarpoolPricedAt > 0
}

// Even a legacy-looking free price cannot bypass a missing managed price
// snapshot after the durable switch is enabled.
func RequireSeatWalletPrice(info *relaycommon.RelayInfo) *types.NewAPIError {
	if model.DurableSeatWalletEnabled() && seatWalletScope(info) && !managedSeatWallet(info) {
		return walletAPIError(model.ErrWalletUnavailable)
	}
	return nil
}

// Only a frozen tiered text price can qualify. These bounds apply solely to
// requests that would otherwise have failed the full precharge.
func canDeferSeatCharge(c *gin.Context, info *relaycommon.RelayInfo, wallet, estimate int) bool {
	if !info.TokenUnlimited || info.ForcePreConsume ||
		(info.RelayMode != relayconstant.RelayModeChatCompletions && info.RelayMode != relayconstant.RelayModeResponses) {
		return false
	}
	s := info.TieredBillingSnapshot
	if s == nil || s.BillingMode != billing_setting.BillingModeTieredExpr || s.ModelName != info.OriginModelName ||
		info.BillingRequestInput == nil || s.QuotaPerUnit != common.QuotaPerUnit || s.GroupRatio <= 0 ||
		s.EstimatedQuotaAfterGroup != estimate || estimate > int(6*s.QuotaPerUnit) ||
		s.EstimatedPromptTokens <= 0 || s.EstimatedPromptTokens > 272000 ||
		s.EstimatedCompletionTokens < 0 || s.EstimatedCompletionTokens > 65536 {
		return false
	}
	// Reprice input alone without changing the frozen price or output limit.
	p := float64(s.EstimatedPromptTokens)
	raw, _, err := billingexpr.RunExprWithRequest(s.ExprString, billingexpr.TokenParams{P: p, Len: p}, *info.BillingRequestInput)
	inputCost := raw / 1e6 * s.QuotaPerUnit * s.GroupRatio
	if err != nil || math.IsNaN(inputCost) || inputCost <= 0 || inputCost > float64(estimate)+0.5 {
		return false
	}
	if billingexpr.QuotaRound(inputCost) <= wallet && (estimate <= int(s.QuotaPerUnit) || estimate <= 5*wallet) {
		return true
	}
	// A recent hot prefix is evidence, never a promise of a hit. A tiny
	// prompt with a disproportionate output limit cannot use this exception.
	if s.EstimatedPromptTokens < 1024 {
		return false
	}
	// Do not extend credit based on a previous request that was itself
	// expensive, even if almost all its input came from cache.
	maxRecentCost := max(int(s.QuotaPerUnit/2), 2*wallet)
	hit, err := model.RecentSeatCacheHit(c.Request.Context(), info.UserId, info.TokenId, info.OriginModelName, s.EstimatedPromptTokens, maxRecentCost)
	if err != nil {
		logger.LogError(c, fmt.Sprintf("carpool low balance cache check failed userId=%d tokenId=%d: %v", info.UserId, info.TokenId, err))
		return false
	}
	return hit
}

// Admission is per wallet, not per key. Re-read after promotion because a
// previous request may have finished between the first read and promotion.
func seatWalletAdmission(c *gin.Context, info *relaycommon.RelayInfo, estimate int) (wallet, reserve int, exclusive bool, apiErr *types.NewAPIError) {
	wallet, err := model.GetSeatWalletQuota(info.UserId)
	if err != nil {
		return 0, 0, false, types.NewError(err, types.ErrorCodeQueryDataError, types.ErrOptionWithSkipRetry())
	}
	floor := int(common.QuotaPerUnit / 10)
	if wallet >= floor && (wallet <= int(common.QuotaPerUnit/2) || wallet-estimate < floor) {
		if !model.TryExclusiveSeatRelay(info.UserId) {
			c.Header("Retry-After", "1")
			return 0, 0, false, types.NewErrorWithStatusCode(fmt.Errorf("拼车余额较低，请等待上一笔请求结算后重试"),
				types.ErrorCode("carpool_low_balance_busy"), http.StatusTooManyRequests, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
		}
		exclusive = true
		wallet, err = model.GetSeatWalletQuota(info.UserId)
		if err != nil {
			return 0, 0, false, types.NewError(err, types.ErrorCodeQueryDataError, types.ErrOptionWithSkipRetry())
		}
	}
	if wallet < floor {
		return 0, 0, false, types.NewErrorWithStatusCode(fmt.Errorf("拼车余额低于 $0.10，额度不足"),
			types.ErrorCodeInsufficientUserQuota, http.StatusForbidden, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
	}
	if exclusive && estimate > wallet && canDeferSeatCharge(c, info, wallet, estimate) {
		// No synthetic credit/refund. WalletFunding posts the actual cost
		// synchronously while the middleware still holds exclusive admission.
		c.Set(seatDeferredEstimate, estimate)
		logger.LogInfo(c, fmt.Sprintf("carpool low balance deferred userId=%d tokenId=%d wallet=%d estimate=%d", info.UserId, info.TokenId, wallet, estimate))
		return wallet, 0, true, nil
	}
	return wallet, estimate, exclusive, nil
}
