package middleware

import (
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/internal/compaction"
	"github.com/gin-gonic/gin"
)

// Validate the authenticated and budgeted body before selecting a channel.
func validateRelayBody(c *gin.Context) bool {
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		return rejectRelayBodyRead(c, err)
	}
	normal := common.RegularRelayBodyLimit()
	if c.FullPath() != "/v1/responses" || storage.Size() <= normal {
		return true
	}
	body, err := storage.Bytes()
	if err != nil {
		return rejectRelayBodyRead(c, err)
	}
	if !compaction.Inline(body, c.GetHeader(compaction.TurnMetadataHeader)) {
		c.Set(relayFailureReasonKey, "request_too_large")
		common.RejectRelayRequestSize(c, normal, false)
		return false
	}
	return true
}

func rejectRelayBodyRead(c *gin.Context, err error) bool {
	if !abortBodyAdmission(c, err) {
		abortWithOpenAiMessage(c, http.StatusBadRequest, "请求体无效")
	}
	return false
}
