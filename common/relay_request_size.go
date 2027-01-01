package common

import (
	"fmt"
	"net/http"

	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/internal/admission"
	"github.com/gin-gonic/gin"
)

func RegularRelayBodyLimit() int64 {
	if mb := constant.MaxRequestBodyMB; mb > 0 && mb < 64 {
		return int64(mb) * admission.MiB
	}
	return admission.RegularBodyLimit
}

func RejectRelayRequestSize(c *gin.Context, limit int64, hard bool) {
	mib := limit / admission.MiB
	message := fmt.Sprintf("会话上下文或附件体积已超过 %d MiB 上限，请先执行 /compact 压缩上下文，或新开会话后重试。", mib)
	if hard {
		message = fmt.Sprintf("单次请求体积已超过 %d MiB 硬上限，无法继续远程压缩，请新开会话或清理超大图片/附件后重试。", mib)
	}
	c.AbortWithStatusJSON(http.StatusRequestEntityTooLarge, gin.H{"error": gin.H{
		"message": message, "type": "invalid_request_error", "param": nil, "code": "request_too_large",
	}})
}
