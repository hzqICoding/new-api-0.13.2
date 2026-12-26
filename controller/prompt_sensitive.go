package controller

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/internal/sensitive"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
)

const (
	promptBlockedMessage     = "请求包含敏感内容，已被拦截。请删除或替换当前消息及历史对话中的相关内容后重试。如仍有问题，请联系管理员。"
	promptUnavailableMessage = "内容检查服务暂不可用，请稍后重试。"
)

func checkPromptPolicy(c *gin.Context, policy sensitive.Snapshot, request dto.Request) *types.NewAPIError {
	if policy.State != sensitive.Ready || policy.Compiled == nil {
		logger.LogError(c, fmt.Sprintf("%s event=sensitive_blocked policy_version=%d reason=uninitialized", sensitive.LogTag, policy.Version))
		return types.NewErrorWithStatusCode(errors.New(promptUnavailableMessage), types.ErrorCodeSensitiveUnavailable, http.StatusServiceUnavailable, types.ErrOptionWithSkipRetry())
	}
	hit := service.ScanPromptSensitive(request, policy.Compiled)
	if hit.Blocked {
		logger.LogWarn(c, fmt.Sprintf("%s event=sensitive_blocked policy_version=%d rule_tier=%s reason=%s blocked_hits=%d exempt_hits=%d", sensitive.LogTag, policy.Version, hit.Tier, hit.Reason, hit.BlockedHits, hit.ExemptHits))
		return types.NewErrorWithStatusCode(errors.New(promptBlockedMessage), types.ErrorCodeSensitiveWordsDetected, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
	}
	if hit.ExemptHits > 0 {
		logger.LogInfo(c, fmt.Sprintf("%s event=sensitive_exempted policy_version=%d rule_tier=contextual reason=allowed blocked_hits=0 exempt_hits=%d", sensitive.LogTag, policy.Version, hit.ExemptHits))
	}
	return nil
}
