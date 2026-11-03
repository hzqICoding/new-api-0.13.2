package controller

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
)

func ReportUsage(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if !strings.EqualFold(strings.TrimSpace(os.Getenv("CARPOOL_USAGE_AGGREGATE_ENABLED")), "true") {
		usageAggregateError(c, http.StatusServiceUnavailable, "usage_report_disabled")
		return
	}
	reader := http.MaxBytesReader(c.Writer, c.Request.Body, usageAggregateMaxBodyBytes)
	defer reader.Close()
	body, err := io.ReadAll(reader)
	if err != nil {
		var oversized *http.MaxBytesError
		if errors.As(err, &oversized) {
			usageAggregateError(c, http.StatusRequestEntityTooLarge, "usage_report_request_too_large")
		} else {
			usageAggregateError(c, http.StatusBadRequest, "invalid_usage_report_request")
		}
		return
	}
	var request model.UsageReportRequest
	if !utf8.Valid(body) || common.Unmarshal(body, &request) != nil || request.Validate() != nil {
		usageAggregateError(c, http.StatusBadRequest, "invalid_usage_report_request")
		return
	}
	// Share v1's admission budget: report traffic cannot double DB concurrency.
	select {
	case usageAggregateSlots <- struct{}{}:
		defer func() { <-usageAggregateSlots }()
	default:
		usageAggregateError(c, http.StatusServiceUnavailable, "usage_report_busy")
		return
	}
	result, err := model.ReadUsageReport(c.Request.Context(), request)
	if err != nil {
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			usageAggregateError(c, http.StatusGatewayTimeout, "usage_report_timeout")
		case errors.Is(err, context.Canceled):
			usageAggregateError(c, http.StatusServiceUnavailable, "usage_report_cancelled")
		case errors.Is(err, model.ErrUsageAggregateLimit):
			usageAggregateError(c, http.StatusUnprocessableEntity, "usage_report_limit_exceeded")
		case errors.Is(err, model.ErrUsageAggregateData):
			usageAggregateError(c, http.StatusUnprocessableEntity, "usage_report_invalid_data")
		default:
			usageAggregateError(c, http.StatusInternalServerError, "usage_report_unavailable")
		}
		return
	}
	common.ApiSuccess(c, result)
}
