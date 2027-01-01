package middleware

import (
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/internal/admission"
	"github.com/QuantumNous/new-api/internal/compaction"
	"github.com/andybalholm/brotli"
	"github.com/gin-gonic/gin"
)

// NewReader may consume the header. Never do that until admission has
// completed and the handler starts reading the authenticated request.
type lazyDecodedBody struct {
	raw       io.ReadCloser
	coding    string
	reader    io.Reader
	gzip      *gzip.Reader
	once      sync.Once
	firstErr  error
	closeOnce sync.Once
	closeErr  error
}

func (b *lazyDecodedBody) Read(p []byte) (int, error) {
	b.once.Do(func() {
		if b.coding == "gzip" {
			b.gzip, b.firstErr = gzip.NewReader(b.raw)
			b.reader = b.gzip
		} else {
			b.reader = brotli.NewReader(b.raw)
		}
	})
	if b.firstErr != nil {
		return 0, b.firstErr
	}
	return b.reader.Read(p)
}
func (b *lazyDecodedBody) Close() error {
	b.closeOnce.Do(func() {
		if b.gzip != nil {
			_ = b.gzip.Close()
		}
		b.closeErr = b.raw.Close()
	})
	return b.closeErr
}

func DecompressRequestMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Body == nil || c.Request.Method == http.MethodGet {
			c.Next()
			return
		}
		limited := RelayBodyAdmissionRoute(c)
		maxBytes := relayRequestSizeLimit(c)
		if limited && c.Request.ContentLength > maxBytes {
			abortBodyAdmission(c, admission.ErrTooLarge)
			return
		}
		coding := strings.ToLower(strings.TrimSpace(c.GetHeader("Content-Encoding")))
		raw := c.Request.Body
		if limited {
			if len(c.Request.Header.Values("Content-Encoding")) > 1 || (coding != "" && coding != "identity" && coding != "gzip" && coding != "br") {
				abortWithOpenAiMessage(c, http.StatusUnsupportedMediaType, "不支持的请求压缩格式")
				return
			}
			raw = http.MaxBytesReader(c.Writer, raw, maxBytes)
		}
		if coding == "gzip" || coding == "br" {
			raw = &lazyDecodedBody{raw: raw, coding: coding}
			c.Request.Header.Del("Content-Encoding")
			c.Request.Header.Del("Content-Length")
			c.Request.ContentLength = -1
		}
		c.Request.Body = http.MaxBytesReader(c.Writer, raw, maxBytes)
		c.Next()
	}
}

func relayRequestSizeLimit(c *gin.Context) int64 {
	if !RelayBodyAdmissionRoute(c) {
		if constant.MaxRequestBodyMB > 0 {
			return int64(constant.MaxRequestBodyMB) << 20
		}
		return 32 * admission.MiB
	}
	if compaction.Candidate(c.Request.Method, c.FullPath()) {
		return admission.CompactBodyLimit
	}
	return common.RegularRelayBodyLimit()
}

// Abort before channel selection and precharge. Unknown parsing errors
// continue through the original protocol-specific error handler.
func abortBodyAdmission(c *gin.Context, err error) bool {
	switch {
	case common.IsRequestBodyTooLargeError(err), errors.Is(err, admission.ErrTooLarge):
		c.Set(relayFailureReasonKey, "request_too_large")
		limit := relayRequestSizeLimit(c)
		common.RejectRelayRequestSize(c, limit, limit == admission.CompactBodyLimit && compaction.Candidate(c.Request.Method, c.FullPath()))
	case errors.Is(err, admission.ErrCapacity), errors.Is(err, admission.ErrUser):
		status := http.StatusServiceUnavailable
		if errors.Is(err, admission.ErrUser) {
			status = http.StatusTooManyRequests
		}
		c.Header("Retry-After", "2")
		c.Set(relayFailureReasonKey, "rate_limit")
		abortWithOpenAiMessage(c, status, "请求处理繁忙，请稍后重试")
	default:
		return false
	}
	return true
}
