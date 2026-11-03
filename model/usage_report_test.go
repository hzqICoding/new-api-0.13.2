package model

import (
	"context"
	"errors"
	"gorm.io/gorm"
	"reflect"
	"testing"
)

func reportRequest() UsageReportRequest {
	base := aggregateRequest()
	base.Version = 2
	return UsageReportRequest{UsageAggregateRequest: base, GroupBys: []string{"day", "model", "key"}, Timezone: "UTC"}
}

func TestUsageReportOneSelectAllViewsAndV1Parity(t *testing.T) {
	db := aggregateTestDB(t)
	logs := []Log{
		{Id: 1, Type: 2, TokenId: 11, CreatedAt: 0, ModelName: "", Quota: 4, PromptTokens: -2, CompletionTokens: 3, Other: `{"cache_tokens":"5"}`},
		{Id: 2, Type: 2, TokenId: 12, CreatedAt: 100, ModelName: "Model", Quota: 7, PromptTokens: 6, CompletionTokens: 1, Other: `{"cache_tokens":1,"cache_tokens":9}`},
		{Id: 3, Type: 2, TokenId: 13, CreatedAt: 50, ModelName: "model", Quota: 2, PromptTokens: 1, CompletionTokens: 2, Other: `{"cache_tokens":1.0}`},
		{Id: 4, Type: 5, TokenId: 11, CreatedAt: 1, Quota: 999},
		{Id: 5, Type: 2, TokenId: 99, CreatedAt: 1, Quota: -1},
		{Id: 6, Type: 2, TokenId: 11, CreatedAt: 101, Quota: -1},
		{Id: 7, Type: 2, TokenId: 11, CreatedAt: -1, Quota: -1},
	}
	if err := db.Create(&logs).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&Log{}).Where("id = 1").Update("created_at", 0).Error; err != nil {
		t.Fatal(err)
	}
	calls := 0
	if err := db.Callback().Row().Before("gorm:row").Register("report_count", func(*gorm.DB) { calls++ }); err != nil {
		t.Fatal(err)
	}
	q := reportRequest()
	got, err := readUsageReport(context.Background(), db, q, usageAggregateLimits{100, 1024})
	if err != nil || calls != 1 || !got.Complete || got.Version != 2 || !reflect.DeepEqual(q, got.Scope) || got.MaxCreatedAt == nil || *got.MaxCreatedAt != 100 {
		t.Fatalf("report=%+v calls=%d err=%v", got, calls, err)
	}
	want := UsageAggregateTotals{Requests: 3, InputTokens: 5, OutputTokens: 6, CachedTokens: 14, AmountMicro: 26}
	if got.Totals != want || len(got.Groups) != 3 || len(got.Groups[0].Items) != 1 || got.Groups[0].Items[0].Bucket != "1970-01-01" || len(got.Groups[1].Items) != 3 || got.Groups[1].Items[0].Bucket != "" || len(got.Groups[2].Items) != 2 {
		t.Fatalf("wrong views=%+v", got)
	}
	v1 := q.UsageAggregateRequest
	v1.Version = 1
	if old := aggregateRead(t, db, v1); old.Totals != got.Totals {
		t.Fatalf("v1=%+v v2=%+v", old, got)
	}
	q.AfterLogID, q.ThroughLogID = 1, aggregateInt(2)
	q.FromUnix, q.ToUnix = nil, nil
	got, err = readUsageReport(context.Background(), db, q, usageAggregateLimits{100, 1024})
	if err != nil || got.Totals.Requests != 1 || got.Totals.AmountMicro != 14 {
		t.Fatal(got, err)
	}
	q.ThroughLogID = aggregateInt(0)
	got, err = readUsageReport(context.Background(), nil, q, usageAggregateLimits{100, 1024})
	if err != nil || got.Totals.Requests != 0 || got.MaxCreatedAt != nil || len(got.Groups[2].Items) != 0 {
		t.Fatal(got, err)
	}
}

func TestUsageReportLimitsAndRequestProtocol(t *testing.T) {
	for _, change := range []func(*UsageReportRequest){
		func(q *UsageReportRequest) { q.Version = 1 }, func(q *UsageReportRequest) { q.Timezone = "Asia/Shanghai" }, func(q *UsageReportRequest) { q.GroupBys = []string{"day", "day", "key"} }, func(q *UsageReportRequest) { q.GroupBys = []string{"day", "key"} },
	} {
		q := reportRequest()
		change(&q)
		if q.Validate() == nil {
			t.Fatal("accepted invalid protocol", q)
		}
	}
	db := aggregateTestDB(t)
	if err := db.Create(&[]Log{{Id: 1, Type: 2, TokenId: 11, CreatedAt: 1, Other: "12345"}, {Id: 2, Type: 2, TokenId: 11, CreatedAt: 2, Other: "12345"}}).Error; err != nil {
		t.Fatal(err)
	}
	for _, limits := range []usageAggregateLimits{{1, 100}, {100, 9}} {
		got, err := readUsageReport(context.Background(), db, reportRequest(), limits)
		if got != nil || !errors.Is(err, ErrUsageAggregateLimit) {
			t.Fatal("partial leaked", got, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got, err := readUsageReport(ctx, db, reportRequest(), usageAggregateLimits{100, 100}); got != nil || !errors.Is(err, context.Canceled) {
		t.Fatal(got, err)
	}
}

func TestUsageReportUTCDateAndNegativeEpoch(t *testing.T) {
	db := aggregateTestDB(t)
	if err := db.Create(&[]Log{{Id: 1, Type: 2, TokenId: 11, CreatedAt: -1, Quota: 1}, {Id: 2, Type: 2, TokenId: 11, CreatedAt: 86400, Quota: 2}}).Error; err != nil {
		t.Fatal(err)
	}
	q := reportRequest()
	q.FromUnix = aggregateInt(-2)
	q.ToUnix = aggregateInt(86401)
	got, err := readUsageReport(context.Background(), db, q, usageAggregateLimits{100, 100})
	if err != nil || len(got.Groups[0].Items) != 2 || got.Groups[0].Items[0].Bucket != "1969-12-31" || got.Groups[0].Items[1].Bucket != "1970-01-02" {
		t.Fatal(got, err)
	}
	q.ToUnix = aggregateInt(0)
	got, err = readUsageReport(context.Background(), db, q, usageAggregateLimits{100, 100})
	if err != nil || got.MaxCreatedAt == nil || *got.MaxCreatedAt != -1 {
		t.Fatal(got, err)
	}
}
