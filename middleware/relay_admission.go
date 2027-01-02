package middleware

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/internal/admission"
	"github.com/QuantumNous/new-api/internal/compaction"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
)

const pendingRelayIdentityKey = "pending_relay_identity"

// RelayBodyAdmissionRoute matches only registered text generation routes.
// Gemini's wildcard also admits embedding routes, which retain the old path.
func RelayBodyAdmissionRoute(c *gin.Context) bool {
	if c.Request.Method != http.MethodPost {
		return false
	}
	switch c.FullPath() {
	case "/v1/completions", "/v1/chat/completions", "/v1/responses", "/v1/responses/compact", "/v1/messages", "/pg/chat/completions":
		return true
	case "/v1/models/*path", "/v1beta/models/*path":
		name, action, ok := strings.Cut(strings.TrimPrefix(c.Param("path"), "/"), ":")
		return ok && name != "" && !strings.Contains(name, "/") &&
			(action == "generateContent" || action == "streamGenerateContent")
	default:
		return false
	}
}

type relayIdentity struct {
	token      *model.Token
	user       *model.User
	usingGroup string
	channel    string
	specific   bool
}

func (identity relayIdentity) seat() bool {
	return model.IsCarpoolSeatGroup(identity.user.Group) ||
		(identity.token != nil && model.IsCarpoolSeatGroup(identity.token.Group))
}

func (identity relayIdentity) managedWallet() bool {
	if identity.token == nil || !model.IsCarpoolSeatGroup(identity.user.Group) || identity.usingGroup != identity.user.Group {
		return false
	}
	_, _, managed := billing_setting.ResolveCarpoolBilling(identity.usingGroup, "")
	return managed
}

func relayUsingGroup(c *gin.Context, userGroup, tokenGroup string) (string, bool) {
	if tokenGroup == "" {
		return userGroup, true
	}
	if !service.GroupInUserUsableGroups(userGroup, tokenGroup) {
		abortWithOpenAiMessage(c, http.StatusForbidden, fmt.Sprintf("无权访问 %s 分组", tokenGroup))
		return "", false
	}
	if tokenGroup != "auto" && !ratio_setting.ContainsGroupRatio(tokenGroup) {
		abortWithOpenAiMessage(c, http.StatusForbidden, fmt.Sprintf("分组 %s 已被弃用", tokenGroup))
		return "", false
	}
	return tokenGroup, true
}

func readRelayCaller(c *gin.Context, userID int) *model.User {
	user, err := model.ReadRelayUser(c.Request.Context(), userID)
	if err != nil {
		if c.Request.Context().Err() != nil {
			c.Abort()
		} else if errors.Is(err, model.ErrSeatAccessInactive) {
			abortInactiveSeat(c)
		} else {
			abortWithOpenAiMessage(c, http.StatusInternalServerError, common.TranslateMessage(c, i18n.MsgDatabaseError))
		}
		return nil
	}
	if user.Status != common.UserStatusEnabled {
		abortWithOpenAiMessage(c, http.StatusForbidden, common.TranslateMessage(c, i18n.MsgAuthUserBanned))
		return nil
	}
	return user
}

func abortInactiveSeat(c *gin.Context) {
	abortWithOpenAiMessage(c, http.StatusForbidden, "拼车座位已到期或已停用", types.ErrorCode("seat_access_inactive"))
}

func allowSeatAccess(c *gin.Context, userID int, group string) bool {
	err := model.CheckSeatAccess(c.Request.Context(), userID, group)
	switch {
	case err == nil:
		return true
	case c.Request.Context().Err() != nil:
		c.Abort()
	case errors.Is(err, model.ErrSeatAccessInactive):
		abortInactiveSeat(c)
	default:
		abortWithOpenAiMessage(c, http.StatusServiceUnavailable, "无法确认拼车座位状态，请稍后重试", types.ErrorCode("seat_access_unavailable"))
	}
	return false
}

func readRelayIdentity(c *gin.Context, key string, specific bool, channel string, initial bool) *relayIdentity {
	token, err := model.ReadRelayToken(c.Request.Context(), key)
	if token != nil && initial {
		c.Set("id", token.UserId)
	}
	transferring := token != nil && token.Status == model.TokenStatusSeatTransfer
	if err != nil && !transferring {
		switch {
		case c.Request.Context().Err() != nil:
			c.Abort()
		case errors.Is(err, model.ErrDatabase):
			abortWithOpenAiMessage(c, http.StatusInternalServerError, common.TranslateMessage(c, i18n.MsgDatabaseError))
		default:
			abortWithOpenAiMessage(c, http.StatusUnauthorized, common.TranslateMessage(c, i18n.MsgTokenInvalid))
		}
		return nil
	}
	if allowed := token.GetIpLimits(); len(allowed) != 0 {
		ip := net.ParseIP(c.ClientIP())
		if ip == nil {
			abortWithOpenAiMessage(c, http.StatusForbidden, "无法解析客户端 IP 地址")
			return nil
		}
		if !common.IsIpInCIDRList(ip, allowed) {
			abortWithOpenAiMessage(c, http.StatusForbidden, "您的 IP 不在令牌允许访问的列表中", types.ErrorCodeAccessDenied)
			return nil
		}
	}
	if transferring {
		abortSeatTransferRequest(c)
		return nil
	}
	user := readRelayCaller(c, token.UserId)
	if user == nil {
		return nil
	}
	usingGroup, ok := relayUsingGroup(c, user.Group, token.Group)
	if !ok {
		return nil
	}
	if specific && user.Role < common.RoleAdminUser {
		c.Header("specific_channel_version", "701e3ae1dc3f7975556d354e0675168d004891c8")
		abortWithOpenAiMessage(c, http.StatusForbidden, "普通用户不支持指定渠道")
		return nil
	}
	return &relayIdentity{token: token, user: user, usingGroup: usingGroup, specific: specific, channel: channel}
}

// RelayTokenAuth leaves authenticated text requests without any execution
// resources until CarpoolConcurrencyLimit has jointly admitted them.
func RelayTokenAuth() gin.HandlerFunc {
	legacy := TokenAuth()
	return func(c *gin.Context) {
		text := RelayBodyAdmissionRoute(c)
		if !text && (!relayPacer.Enabled() || !billableRelay(c)) {
			legacy(c)
			return
		}
		key, parts := relayTokenParts(c)
		channel := ""
		if len(parts) > 1 {
			channel = parts[1]
		}
		identity := readRelayIdentity(c, key, len(parts) > 1, channel, true)
		if identity == nil {
			return
		}
		if !text && !relayPacer.Targets(identity.user.Id, identity.pacingGroup()) {
			legacy(c)
			return
		}
		c.Set(pendingRelayIdentityKey, identity)
		c.Next()
	}
}

// PlaygroundRelayAdmission runs after session authentication. The playground
// retains its legacy policy unless explicitly enrolled for enforcement.
func PlaygroundRelayAdmission() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.GetBool("use_access_token") {
			abortWithOpenAiMessage(c, http.StatusForbidden, "暂不支持使用 access token", types.ErrorCodeAccessDenied)
			return
		}
		user := readRelayCaller(c, c.GetInt("id"))
		if user == nil {
			return
		}
		if user.Role < common.RoleCommonUser {
			abortWithOpenAiMessage(c, http.StatusForbidden, common.TranslateMessage(c, i18n.MsgAuthInsufficientPrivilege))
			return
		}
		sharedCarpoolLimiter.jointRelayAdmission(c, admission.Default, &relayIdentity{user: user}, false)
	}
}

// The first pass after pacing must not publish credentials into Gin.
// Only the locked second pass may install the current user/token snapshot.
func revalidateRelayIdentity(c *gin.Context, original *relayIdentity, publish bool) bool {
	if original.token == nil {
		user := readRelayCaller(c, original.user.Id)
		if user == nil {
			return false
		}
		if user.Role < common.RoleCommonUser {
			abortWithOpenAiMessage(c, http.StatusForbidden, common.TranslateMessage(c, i18n.MsgAuthInsufficientPrivilege))
			return false
		}
		if user.Group != original.user.Group {
			abortSeatTransferRequest(c)
			return false
		}
		if publish {
			user.ToBaseUser().WriteContext(c)
		}
		return true
	}
	fresh := readRelayIdentity(c, original.token.Key, original.specific, original.channel, false)
	if fresh == nil {
		return false
	}
	if fresh.token.Id != original.token.Id || fresh.token.UserId != original.token.UserId ||
		fresh.token.Group != original.token.Group || fresh.user.Group != original.user.Group ||
		fresh.usingGroup != original.usingGroup {
		abortSeatTransferRequest(c)
		return false
	}
	if !publish {
		return true
	}
	// A managed wallet is read within same-process seat protection. The actual
	// price (including free models), floor, and exclusive upgrade remain with billing.
	if fresh.managedWallet() {
		quota, err := model.ReadRelaySeatWallet(c.Request.Context(), fresh.user.Id)
		if err != nil {
			if c.Request.Context().Err() != nil {
				c.Abort()
			} else {
				abortWithOpenAiMessage(c, http.StatusInternalServerError, common.TranslateMessage(c, i18n.MsgDatabaseError))
			}
			return false
		}
		if d, ok := pacingDecision(c); ok && d.Enforced && d.Tier > 0 {
			fresh.user.Quota = quota
		}
	}
	fresh.user.ToBaseUser().WriteContext(c)
	common.SetContextKey(c, constant.ContextKeyUsingGroup, fresh.usingGroup)
	_ = SetupContextForToken(c, fresh.token)
	if fresh.specific {
		c.Set("specific_channel_id", fresh.channel)
	}
	return true
}

func bodyAdmissionLength(c *gin.Context) int64 {
	if encoding := c.Request.Header.Get("Content-Encoding"); encoding != "" && !strings.EqualFold(encoding, "identity") {
		return -1
	}
	return c.Request.ContentLength
}

func (l *carpoolLimiter) jointDeadline(scheduler *admission.Scheduler, started time.Time, userID int, declared int64, seatLimit bool) time.Time {
	var deadline time.Time
	if seatLimit {
		l.RefreshAndApply(func(p *carpoolPolicy, now time.Time, _ *[]string) {
			if mode, _ := p.forUser(userID, now); mode == "enforce" {
				deadline = started.Add(min(p.wait, 20*time.Second))
			}
		})
	}
	if scheduler == nil {
		return deadline
	}
	cfg := scheduler.Config()
	if cfg.Mode == admission.Enforce && declared > int64(cfg.ThresholdMiB)*admission.MiB {
		bodyDeadline := started.Add(min(cfg.Wait, 20*time.Second))
		if deadline.IsZero() || bodyDeadline.Before(deadline) {
			deadline = bodyDeadline
		}
	}
	return deadline
}

func (l *carpoolLimiter) jointRelayAdmission(c *gin.Context, scheduler *admission.Scheduler, identity *relayIdentity, seatLimit bool) {
	ctx := c.Request.Context()
	userID := identity.user.Id
	// Only the first entry waits. Retries after a reset / a busy seat must
	// neither repay pacing nor extend the existing admission deadline.
	if !paceRelay(c, identity) {
		return
	}
	if d, ok := pacingDecision(c); ok && d.Enforced {
		seatLimit = true
		if d.Tier > 0 && !revalidateRelayIdentity(c, identity, false) {
			return
		}
	}
	if !RelayBodyAdmissionRoute(c) {
		scheduler = nil
	}
	declared := bodyAdmissionLength(c)
	started := l.now()
	deadline := l.jointDeadline(scheduler, started, userID, declared, seatLimit)
	resetDeadline := deadline
	if resetDeadline.IsZero() {
		resetDeadline = started.Add(20 * time.Second)
	}
	for {
		if identity.seat() && !waitSeatReset(c, userID, resetDeadline) {
			return
		}
		if ctx.Err() != nil {
			c.Abort()
			return
		}
		var ticket *admission.Ticket
		var err error
		if scheduler != nil {
			ticket, err = scheduler.AcquireForBody(ctx, userID, declared, deadline, compaction.Candidate(c.Request.Method, c.FullPath()))
		}
		if err != nil {
			if ticket != nil {
				ticket.Close()
			}
			if ctx.Err() != nil {
				c.Abort()
			} else if !abortBodyAdmission(c, err) {
				abortBodyAdmission(c, admission.ErrCapacity)
			}
			return
		}
		retry, gate := l.tryJointRelay(c, identity, seatLimit, ticket)
		if gate {
			continue
		}
		if !retry {
			return
		}
		if updated := l.jointDeadline(scheduler, started, userID, declared, seatLimit); !updated.IsZero() && (deadline.IsZero() || updated.Before(deadline)) {
			deadline = updated
		}
		// Await seat availability with no ticket, in-flight transfer count
		// or seat concurrency lease, including while waking the next waiter.
		a := l.await(l.acquireWithBudget(ctx, userID, c.Request.URL.Path, deadline, carpoolWaitForAvailability))
		if abortCarpoolAdmission(c, a) {
			return
		}
	}
}

func waitSeatReset(c *gin.Context, id int, deadline time.Time) bool {
	if err := model.WaitSeatReset(c.Request.Context(), id, deadline); err != nil {
		if c.Request.Context().Err() != nil {
			c.Abort()
		} else {
			c.Header("Retry-After", "1")
			abortWithOpenAiMessage(c, http.StatusServiceUnavailable, "座位暂时繁忙，请稍后重试", types.ErrorCode("seat_busy"))
		}
		return false
	}
	return true
}

// Retry admission only after returning the ticket and any seat lease.
func (l *carpoolLimiter) tryJointRelay(c *gin.Context, identity *relayIdentity, seatLimit bool, ticket *admission.Ticket) (seatWait, gateWait bool) {
	committed := false
	defer func() {
		if !committed && ticket != nil {
			ticket.Close()
		}
	}()
	if identity.seat() {
		release, busy, gate := model.BeginSeatRelayChecked(identity.user.Id)
		if gate {
			return false, true
		}
		if release == nil {
			abortSeatAdmission(c, busy)
			return false, false
		}
		defer release()
	}
	if seatLimit {
		a := l.acquireWithBudget(c.Request.Context(), identity.user.Id, c.Request.URL.Path, time.Time{}, carpoolTryLease)
		if a.blocked {
			return true, false
		}
		if abortCarpoolAdmission(c, a) {
			return false, false
		}
		defer l.release(a.lease)
	}
	if identity.seat() {
		pending, err := model.RelaySeatTransferPending(c.Request.Context(), identity.user.Id)
		if pending || err != nil {
			if c.Request.Context().Err() != nil {
				c.Abort()
			} else {
				abortSeatTransferRequest(c)
			}
			return false, false
		}
	}
	if !revalidateRelayIdentity(c, identity, true) {
		return false, false
	}
	if c.Request.Context().Err() != nil {
		c.Abort()
		return false, false
	}
	if ticket != nil {
		c.Request = c.Request.WithContext(admission.WithTicket(c.Request.Context(), ticket))
	}
	committed = true
	c.Next()
	return false, false
}

func beginLegacySeat(c *gin.Context, id int) (func(), bool) {
	if release, busy, gate := model.BeginSeatRelayChecked(id); !gate {
		return release, busy
	}
	deadline := sharedCarpoolLimiter.jointDeadline(admission.Default, time.Now(), id, 0, true)
	if deadline.IsZero() {
		deadline = time.Now().Add(20 * time.Second)
	}
	c.Set("seat_wait_deadline", deadline)
	for {
		release, busy, gate := model.BeginSeatRelayChecked(id)
		if !gate {
			return release, busy
		}
		if !waitSeatReset(c, id, deadline) {
			return nil, false
		}
	}
}
