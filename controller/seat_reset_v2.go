package controller

import (
	"bytes"
	"encoding/json"
	"io"
	"regexp"
	"strconv"
	"strings"

	"context"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"time"
)

var resetDigest = regexp.MustCompile("^[0-9a-f]{64}$")

func parseResetV2(c *gin.Context, action string, in *model.SeatResetRequest) bool {
	raw, e := io.ReadAll(io.LimitReader(c.Request.Body, 4097))
	var fields map[string]json.RawMessage
	if e != nil || len(raw) > 4096 || common.Unmarshal(raw, &fields) != nil || fields == nil {
		return false
	}
	allowed := map[string]any{"operation_id": &in.OperationID, "expected_group": &in.ExpectedGroup, "business_key": &in.BusinessKey, "binding": &in.Binding, "expires_at": &in.ExpiresAt}
	switch action {
	case "manual":
		allowed["ceiling_quota"] = &in.CeilingQuota
	case "rollover":
		if _, ok := fields["constraints"]; ok {
			allowed["constraints"] = &in.Constraints
		}
		allowed["window_seconds"] = &in.WindowSeconds
		allowed["cycle_start"] = &in.CycleStart
		allowed["ceiling_quota"] = &in.CeilingQuota
	case "prepare":
		if _, ok := fields["window_seconds"]; ok {
			allowed["window_seconds"] = &in.WindowSeconds
		}
		if _, ok := fields["cycle_start"]; ok {
			allowed["cycle_start"] = &in.CycleStart
		}
	case "apply":
		allowed["lease_id"] = &in.LeaseID
		allowed["execution_token"] = &in.ExecutionToken
		allowed["delta_quota"] = &in.DeltaQuota
		allowed["ceiling_quota"] = &in.CeilingQuota
		allowed["expected_quota"] = &in.ExpectedQuota
		allowed["log_id"] = &in.LogID
	case "release":
		allowed["lease_id"] = &in.LeaseID
	case "cancel", "receipt":
	default:
		return false
	}
	// All permitted keys and values are scalars without escaped delimiters.
	if len(fields) != len(allowed) || bytes.Count(raw, []byte(":")) != len(allowed) {
		return false
	}
	for key, dest := range allowed {
		val, ok := fields[key]
		if !ok || strings.TrimSpace(string(val)) == "null" || common.Unmarshal(val, dest) != nil {
			return false
		}
	}
	return adminOperationPattern.MatchString(in.OperationID) && resetDigest.MatchString(in.BusinessKey) &&
		resetDigest.MatchString(in.Binding) && in.ExpiresAt > 0 && len(in.ExpectedGroup) <= 64 && model.IsCarpoolSeatGroup(in.ExpectedGroup) && in.CycleStart >= 0 && in.WindowSeconds >= 0 && (in.WindowSeconds == 0 || in.CycleStart > 0) &&
		(action != "manual" || in.CeilingQuota >= 0) && (action != "rollover" || in.CycleStart > 0 && in.WindowSeconds > 0 && in.CeilingQuota >= 0) &&
		(action != "release" && action != "apply" || adminOperationPattern.MatchString(in.LeaseID)) &&
		(action != "apply" || resetDigest.MatchString(in.ExecutionToken) && in.CeilingQuota >= 0 && in.LogID >= 0)
}

func AdminSeatResetV2(c *gin.Context) {
	if !c.GetBool("use_access_token") || len(c.Request.Header.Values("Authorization")) != 1 {
		adminResourceError(c, 403, "service_auth_required")
		return
	}
	id, e := strconv.Atoi(c.Param("id"))
	action := c.Param("action")
	in := model.SeatResetRequest{ActorID: c.GetInt("id"), ActorRole: c.GetInt("role"), TargetID: id}
	if e != nil || id <= 0 || !parseResetV2(c, action, &in) {
		adminResourceError(c, 400, "invalid_request")
		return
	}
	if action == "prepare" && model.ResetV2Selected(id) && model.ResetV2Actor(in.ActorID) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 4*time.Second)
		// Preflight ignores the minute worker's due_at for this user, but
		// must never bypass the final transactional unknown/transfer check.
		if err := service.ReconcileSeatUsage(ctx, id); err != nil {
			common.SysLog("[seat_wallet] component=cancel499 event=prepare_review_pending")
		}
		cancel()
	}
	result, err := model.SeatResetV2(c.Request.Context(), action, in)
	if err != nil {
		adminResourceError(c, 503, "reset_unavailable")
		return
	}
	adminResourceResult(c, result)
}

func AdminSeatCredit(c *gin.Context) {
	if !c.GetBool("use_access_token") || len(c.Request.Header.Values("Authorization")) != 1 {
		adminResourceError(c, 403, "service_auth_required")
		return
	}
	var req struct {
		ID    string `json:"operation_id"`
		Group string `json:"expected_group"`
		Delta int64  `json:"delta_quota"`
	}
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 || c.ShouldBindJSON(&req) != nil || !adminOperationPattern.MatchString(req.ID) || req.Delta <= 0 || !model.IsCarpoolSeatGroup(req.Group) {
		adminResourceError(c, 400, "invalid_request")
		return
	}
	if err = model.CreditSeat(c.Request.Context(), id, c.GetInt("id"), c.GetInt("role"), req.ID, req.Group, req.Delta); err != nil {
		adminResourceError(c, 409, "credit_failed")
		return
	}
	c.JSON(200, gin.H{"success": true, "data": gin.H{"applied": true}})
}

func AdminSeatRebase(c *gin.Context) {
	if !c.GetBool("use_access_token") || len(c.Request.Header.Values("Authorization")) != 1 || !model.ResetV2Actor(c.GetInt("id")) {
		adminResourceError(c, 403, "service_auth_required")
		return
	}
	var req struct {
		Group    string `json:"expected_group"`
		Expected *int64 `json:"expected_quota"`
		Through  *int64 `json:"through_log_id"`
		Ceiling  *int64 `json:"ceiling_quota"`
	}
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 || c.ShouldBindJSON(&req) != nil || req.Expected == nil || req.Through == nil || req.Ceiling == nil || *req.Through < 0 || *req.Ceiling < 0 || !model.IsCarpoolSeatGroup(req.Group) {
		adminResourceError(c, 400, "invalid_request")
		return
	}
	ok, err := model.RebaseSeatQuota(c.Request.Context(), id, c.GetInt("id"), c.GetInt("role"), req.Group, *req.Through, *req.Expected, *req.Ceiling)
	if err != nil {
		adminResourceError(c, 409, "rebase_unavailable")
		return
	}
	adminResourceResult(c, gin.H{"applied": ok, "retry": !ok})
}
