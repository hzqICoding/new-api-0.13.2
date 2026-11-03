package controller

import (
	"context"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"net/http"
	"strings"
	"testing"
)

func TestUsageReportControllerBoundedAndFailClosed(t *testing.T) {
	_, db := aggregateControllerFixture(t)
	r := gin.New()
	r.POST("/aggregate", ReportUsage)
	body := `{"version":2,"tokens":[{"token_id":11,"bucket":"seat"}],"from_unix":0,"to_unix":100,"group_bys":["day","model","key"],"timezone":"UTC"}`
	t.Setenv("CARPOOL_USAGE_AGGREGATE_ENABLED", "false")
	if w := aggregateControllerCall(r, body, context.Background()); w.Code != 503 || !strings.Contains(w.Body.String(), "usage_report_disabled") {
		t.Fatal(w.Code, w.Body.String())
	}
	t.Setenv("CARPOOL_USAGE_AGGREGATE_ENABLED", "true")
	if w := aggregateControllerCall(r, strings.Replace(body, `"UTC"`, `"local"`, 1), context.Background()); w.Code != 400 {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := aggregateControllerCall(r, strings.Repeat(" ", usageAggregateMaxBodyBytes+1), context.Background()); w.Code != 413 {
		t.Fatal(w.Code)
	}
	usageAggregateSlots <- struct{}{}
	usageAggregateSlots <- struct{}{}
	w := aggregateControllerCall(r, body, context.Background())
	<-usageAggregateSlots
	<-usageAggregateSlots
	if w.Code != 503 || !strings.Contains(w.Body.String(), "usage_report_busy") {
		t.Fatal(w.Code, w.Body.String())
	}
	if err := db.Create(&model.Log{Id: 1, Type: 2, TokenId: 11, CreatedAt: 5, Quota: 7, ModelName: "model"}).Error; err != nil {
		t.Fatal(err)
	}
	w = aggregateControllerCall(r, body, context.Background())
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"version":2`) || !strings.Contains(w.Body.String(), `"max_created_at":5`) || !strings.Contains(w.Body.String(), `"amount_micro":14`) {
		t.Fatal(w.Code, w.Body.String())
	}
	if err := db.Model(&model.Log{}).Where("id = 1").Update("quota", -1).Error; err != nil {
		t.Fatal(err)
	}
	w = aggregateControllerCall(r, body, context.Background())
	if w.Code != 422 || strings.Contains(w.Body.String(), `"data"`) {
		t.Fatal(w.Code, w.Body.String())
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if w := aggregateControllerCall(r, body, ctx); w.Code != 503 || len(usageAggregateSlots) != 0 {
		t.Fatal(w.Code, w.Body.String())
	}
}
