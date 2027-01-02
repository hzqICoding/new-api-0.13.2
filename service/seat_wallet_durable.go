package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
)

type durableWallet struct {
	automaticEvidence bool
	estimated         bool
	clientIP          string
	id, state, group  string
	userID, tokenID   int
	actual, progress  int
}

func durableSession(info *relaycommon.RelayInfo) *BillingSession {
	if info == nil {
		return nil
	}
	s, ok := info.Billing.(*BillingSession)
	if !ok || s == nil || s.wallet == nil {
		return nil
	}
	return s
}

func DurableWalletID(info *relaycommon.RelayInfo) string {
	if s := durableSession(info); s != nil {
		return s.wallet.id
	}
	return ""
}

func walletAPIError(err error) *types.NewAPIError {
	code, status, message := "seat_wallet_unavailable", http.StatusServiceUnavailable, "拼车钱包暂时不可用，请联系管理员核对"
	switch {
	case errors.Is(err, model.ErrWalletReplay):
		code, status, message = "seat_wallet_replay", http.StatusConflict, "此业务操作已登记，请勿重复提交"
	case errors.Is(err, model.ErrSeatAccessInactive):
		code, status, message = "seat_access_inactive", http.StatusForbidden, "拼车座位已到期或已停用"
	case errors.Is(err, model.ErrWalletConflict):
		code, status, message = "seat_wallet_conflict", http.StatusConflict, "业务操作号冲突或钱包状态已变化"
	case errors.Is(err, model.ErrWalletBusy):
		code, status, message = "seat_wallet_pending", http.StatusConflict, "该钱包尚有请求需要结算或核对"
	case errors.Is(err, model.ErrWalletFunds):
		code, status, message = string(types.ErrorCodeInsufficientUserQuota), http.StatusForbidden, "拼车钱包额度不足"
	case errors.Is(err, model.ErrWalletToken):
		code, status, message = string(types.ErrorCodePreConsumeTokenQuotaFailed), http.StatusForbidden, "令牌额度不足"
	}
	return types.NewErrorWithStatusCode(errors.New(message), types.ErrorCode(code), status, types.ErrOptionWithSkipRetry(), types.ErrOptionWithNoRecordErrorLog())
}

// The idempotency scope is the authenticated user, across all of that
// user's keys. A fingerprint only detects misuse of an existing operation
// ID. Identical bodies under different operation IDs remain distinct.
func walletOperation(c *gin.Context, info *relaycommon.RelayInfo) (model.SeatWalletOperation, error) {
	var op model.SeatWalletOperation
	op.UserID, op.TokenID, op.SeatGroup = info.UserId, info.TokenId, info.UserGroup
	op.ModelName, op.RequestID = info.OriginModelName, info.RequestId
	op.TokenIdentity = model.SeatWalletTokenIdentity(info.TokenKey)
	op.ClientIP = c.ClientIP()
	if op.RequestID == "" {
		op.RequestID = c.GetString(common.RequestIdKey)
	}
	if op.RequestID == "" {
		op.RequestID = c.GetString("seat_wallet_request_id")
		if op.RequestID == "" {
			op.RequestID = common.GetUUID()
			c.Set("seat_wallet_request_id", op.RequestID)
		}
	}
	origin, key := "server", op.RequestID
	keys := c.Request.Header.Values("Idempotency-Key")
	if len(keys) > 0 {
		if len(keys) != 1 || len(keys[0]) == 0 || len(keys[0]) > 128 || strings.IndexFunc(keys[0], func(r rune) bool { return r < 33 || r > 126 }) >= 0 {
			return op, model.ErrWalletConflict
		}
		origin, key = "client", keys[0]
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("wallet.v1\x00%d\x00%s\x00%s", op.UserID, origin, key)))
	op.ID = hex.EncodeToString(sum[:])
	hash := sha256.New()
	fmt.Fprintf(hash, "%d\x00%d\x00%s\x00%s\x00%s\x00%s\x00", op.UserID, op.TokenID, op.SeatGroup, op.ModelName, c.Request.Method, c.Request.URL.RequestURI())
	// Use the decoded storage already charged to the body scheduler. Never
	// allocate a full additional body, or persist its contents in the ledger.
	if origin == "client" && c.Request.Body != nil {
		storage, err := common.GetBodyStorage(c)
		if err != nil {
			return op, err
		}
		_, copyErr := io.Copy(hash, storage)
		if _, err = storage.Seek(0, io.SeekStart); err != nil {
			return op, err
		}
		if copyErr != nil {
			return op, copyErr
		}
	}
	op.Fingerprint = hex.EncodeToString(hash.Sum(nil))
	return op, nil
}

func (s *BillingSession) beginWallet(c *gin.Context, op model.SeatWalletOperation, reserve int, exclusive bool) *types.NewAPIError {
	s.trusted = s.shouldTrust(c)
	if s.trusted {
		reserve = 0
	}
	op.ReservedQuota, op.Exclusive = reserve, exclusive
	if err := model.BeginSeatWallet(c.Request.Context(), op); err != nil {
		return walletAPIError(err)
	}
	s.wallet = &durableWallet{clientIP: op.ClientIP, id: op.ID, state: model.WalletReserved, group: op.SeatGroup, userID: op.UserID, tokenID: op.TokenID}
	s.preConsumedQuota, s.tokenConsumed = reserve, reserve
	s.syncRelayInfo()
	c.Header("X-Carpool-Operation-ID", op.ID)
	return nil
}

func (s *BillingSession) reserveWalletLocked(target int) error {
	if target <= s.preConsumedQuota {
		return nil
	}
	if err := model.ResizeSeatWallet(context.Background(), s.wallet.id, s.preConsumedQuota, target); err != nil {
		return walletAPIError(err)
	}
	s.extraReserved += target - s.preConsumedQuota
	s.preConsumedQuota, s.tokenConsumed = target, target
	s.syncRelayInfo()
	return nil
}

// A dispatched request may have been received even if no response ever
// arrives. Only a confirmed pre-dispatch failure can refund automatically.
func (s *BillingSession) refundWalletLocked(c *gin.Context) {
	if s.settled || s.refunded {
		return
	}
	if s.wallet.state != model.WalletReserved {
		s.unknownWalletLocked(c)
		return
	}
	if err := model.RefundSeatWallet(context.Background(), s.wallet.id); err != nil {
		logger.LogError(c, "seat_wallet event=refund_pending")
		return
	}
	s.refunded = true
	s.wallet.state = model.WalletRefunded
}

func (s *BillingSession) unknownWalletLocked(c *gin.Context) {
	if s.settled || s.refunded {
		return
	}
	s.wallet.state = model.WalletUnknown
	if err := model.MarkSeatWallet(context.Background(), s.wallet.id, model.WalletUnknown, 0); err != nil {
		logger.LogError(c, "seat_wallet event=review_marker_pending")
	}
}

func WalletDispatch(info *relaycommon.RelayInfo, channelID int) error {
	s := durableSession(info)
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wallet.state != model.WalletReserved || info.UserId != s.wallet.userID || info.TokenId != s.wallet.tokenID || info.UserGroup != s.wallet.group || info.TokenGroup != s.wallet.group || info.UsingGroup != s.wallet.group {
		return model.ErrWalletConflict
	}
	if err := model.DispatchSeatWallet(context.Background(), s.wallet.id, channelID, s.wallet.clientIP); err != nil {
		return model.ErrWalletUnavailable
	}
	s.wallet.automaticEvidence = false // Routing retries start with the legacy rejection policy.
	s.wallet.state = model.WalletDispatching
	return nil
}

// A final success header is sufficient to prohibit replay, not to infer
// usage. Only explicit request rejection permits a routing retry.
func WalletResponse(info *relaycommon.RelayInfo, status int) error {
	s := durableSession(info)
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	stage := model.WalletUnknown
	if status == http.StatusSwitchingProtocols || status >= 200 && status < 300 {
		stage = model.WalletAccepted
	} else if !s.wallet.automaticEvidence && status >= 400 && status < 500 && status != 408 && status != 409 {
		stage = model.WalletReserved
	}
	if s.wallet.state == stage {
		return nil
	}
	if s.wallet.state != model.WalletDispatching {
		return model.ErrWalletConflict
	}
	if err := model.MarkSeatWallet(context.Background(), s.wallet.id, stage, info.ChannelId); err != nil {
		s.wallet.state = model.WalletUnknown
		return model.ErrWalletUnavailable
	}
	s.wallet.state = stage
	return nil
}

func WalletRetryUnsafe(info *relaycommon.RelayInfo) bool {
	s := durableSession(info)
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.wallet.state != model.WalletReserved
}

// Complete successful, failed and panic exits with a durable disposition.
// If the process dies before this runs the non-terminal row is still auditable.
func FinishSeatWallet(c *gin.Context, info *relaycommon.RelayInfo) {
	s := durableSession(info)
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.settled && !s.refunded && s.wallet.state != model.WalletUnknown {
		s.refundWalletLocked(c)
	}
}

func (s *BillingSession) settleWalletLocked(actual int, entry *model.Log, task any) error {
	if s.settled && s.wallet.actual == actual {
		return nil
	}
	if s.refunded || s.settled || s.wallet.state == model.WalletUnknown {
		return model.ErrWalletConflict
	}
	if s.wallet.estimated {
		s.wallet.state = model.WalletUnknown
		_ = model.MarkSeatWallet(context.Background(), s.wallet.id, model.WalletUnknown, 0)
		return model.ErrWalletUnavailable
	}
	if entry == nil {
		if s.relayInfo.ChannelMeta == nil {
			return model.ErrWalletUnavailable
		}
		entry = &model.Log{ChannelId: s.relayInfo.ChannelId, Quota: actual, ModelName: s.relayInfo.OriginModelName}
	}
	if err := model.FinalizeSeatWalletTask(context.Background(), s.wallet.id, actual, entry, task); err != nil {
		// A lost commit acknowledgement is not evidence that a refund is safe.
		s.wallet.state = model.WalletUnknown
		_ = model.MarkSeatWallet(context.Background(), s.wallet.id, model.WalletUnknown, 0)
		return model.ErrWalletUnavailable
	}
	s.wallet.actual, s.wallet.state = actual, model.WalletSettled
	s.settled, s.fundingSettled = true, true
	return nil
}

// MarkWalletEstimate is internal provenance, not a field accepted in JSON.
func MarkWalletEstimate(info *relaycommon.RelayInfo) {
	if s := durableSession(info); s != nil {
		s.mu.Lock()
		s.wallet.estimated = true
		s.mu.Unlock()
	}
}

func recordBilledConsumption(c *gin.Context, info *relaycommon.RelayInfo, params model.RecordConsumeLogParams, known bool) error {
	if s := durableSession(info); s != nil {
		s.mu.Lock()
		estimated := s.wallet.estimated
		s.mu.Unlock()
		if estimated || common.GetContextKeyBool(c, constant.ContextKeyLocalCountTokens) {
			known = false
		}
	}
	return recordWalletAndTask(c, info, params, known, nil)
}
func recordWalletAndTask(c *gin.Context, info *relaycommon.RelayInfo, params model.RecordConsumeLogParams, known bool, task any) error {
	s := durableSession(info)
	if s == nil {
		model.RecordConsumeLog(c, info.UserId, params)
		return nil
	}
	if !known {
		s.mu.Lock()
		s.unknownWalletLocked(c)
		s.mu.Unlock()
		return model.ErrWalletUnavailable
	}
	entry := model.BuildConsumeLog(c, info.UserId, params)
	s.mu.Lock()
	previous := s.settled
	reserved := s.preConsumedQuota
	err := s.settleWalletLocked(params.Quota, entry, task)
	s.mu.Unlock()
	if err != nil {
		logger.LogError(c, "seat_wallet event=settlement_pending")
		return err
	}
	if !previous && params.Quota != 0 {
		checkAndSendQuotaNotify(info, params.Quota-reserved, reserved)
	}
	return nil
}

// CheckPreviousSeatPayment covers paths that can skip the billing session,
// including a request whose model became free after a previous attempt.
func CheckPreviousSeatPayment(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	if !model.IsCarpoolSeatGroup(info.UserGroup) || c.Request.Header.Get("Idempotency-Key") == "" || !model.HasSeatWalletLedger(model.DB) {
		return nil
	}
	op, err := walletOperation(c, info)
	if err == nil {
		err = model.CheckSeatWalletReplay(c.Request.Context(), op)
	}
	if err != nil {
		return walletAPIError(err)
	}
	return nil
}

// PostConsumeLegacyMidjourneyQuota returns only a confirmed user-balance debit.
func PostConsumeLegacyMidjourneyQuota(info *relaycommon.RelayInfo, quota int) (int, error) {
	if !common.BatchUpdateEnabled || quota <= 0 || info.BillingSource == BillingSourceSubscription {
		if err := PostConsumeQuota(info, quota, 0, true); err != nil {
			return 0, err
		}
		if info.BillingSource == BillingSourceSubscription {
			return 0, nil
		}
		return max(0, quota), nil
	}
	// The task receipt must not outlive a debit still queued in memory.
	if err := model.DecreaseUserQuota(info.UserId, quota, true); err != nil {
		return 0, err
	}
	if !info.IsPlayground {
		if err := model.DecreaseTokenQuota(info.TokenId, info.TokenKey, quota); err != nil {
			return 0, err
		}
	}
	checkAndSendQuotaNotify(info, quota, 0)
	return quota, nil
}

// Fixed-price Midjourney historically debits the wallet directly and does
// not choose a subscription. Preserve this funding choice for managed seats.
func BeginMidjourneyWallet(c *gin.Context, info *relaycommon.RelayInfo, price types.PriceData) error {
	if !seatWalletScope(info) {
		return nil
	}
	if !model.DurableSeatWalletEnabled() {
		if err := CheckPreviousSeatPayment(c, info); err != nil {
			return err
		}
		return nil
	}
	info.PriceData = price
	if err := RequireSeatWalletPrice(info); err != nil {
		return err
	}
	if price.FreeModel {
		if err := CheckPreviousSeatPayment(c, info); err != nil {
			return err
		}
		return nil
	}
	prior := info.UserSetting.BillingPreference
	info.UserSetting.BillingPreference = "wallet_only"
	defer func() { info.UserSetting.BillingPreference = prior }()
	if err := PreConsumeBilling(c, price.Quota, info); err != nil {
		return err
	}
	return WalletDispatch(info, info.ChannelId)
}
func FinalizeMidjourneyWallet(c *gin.Context, info *relaycommon.RelayInfo, task *model.Midjourney, params model.RecordConsumeLogParams) error {
	return recordWalletAndTask(c, info, params, true, task)
}
