package model

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"sort"
	"time"
	"unicode/utf8"

	"gorm.io/gorm"
)

const UsageReportMaxBuckets = 4096

type UsageReportRequest struct {
	UsageAggregateRequest
	GroupBys []string `json:"group_bys"`
	Timezone string   `json:"timezone"`
}

func (r UsageReportRequest) Validate() error {
	v1 := r.UsageAggregateRequest
	v1.Version = 1
	if r.Version != 2 || r.Timezone != "UTC" || v1.Validate() != nil || len(r.GroupBys) != 3 {
		return ErrUsageAggregateRequest
	}
	seen := map[string]bool{}
	for _, group := range r.GroupBys {
		if seen[group] || group != "day" && group != "model" && group != "key" {
			return ErrUsageAggregateRequest
		}
		seen[group] = true
	}
	return nil
}

type UsageReportGroup struct {
	GroupBy string               `json:"group_by"`
	Items   []UsageAggregateItem `json:"items"`
}

type UsageReportResult struct {
	Version      int                  `json:"version"`
	Complete     bool                 `json:"complete"`
	Scope        UsageReportRequest   `json:"scope"`
	Totals       UsageAggregateTotals `json:"totals"`
	Groups       []UsageReportGroup   `json:"groups"`
	MaxCreatedAt *int64               `json:"max_created_at"`
}

func ReadUsageReport(ctx context.Context, request UsageReportRequest) (*UsageReportResult, error) {
	ctx, cancel := context.WithTimeout(ctx, UsageAggregateTimeout)
	defer cancel()
	return readUsageReport(ctx, LOG_DB, request, usageAggregateLimits{UsageAggregateMaxRows, UsageAggregateMaxOtherBytes})
}

// Read all report views from one narrow, bounded consumption SELECT. No
// pagination, SQL JSON coercion, approximate sums or partial success is allowed.
func readUsageReport(ctx context.Context, db *gorm.DB, request UsageReportRequest, limits usageAggregateLimits) (*UsageReportResult, error) {
	if err := request.Validate(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result := &UsageReportResult{Version: 2, Scope: request, Groups: []UsageReportGroup{}}
	groups := map[string]map[string]*UsageAggregateItem{}
	for _, group := range request.GroupBys {
		groups[group] = map[string]*UsageAggregateItem{}
	}
	tokens := map[int64]string{}
	ids := []int64{}
	for _, token := range request.Tokens {
		tokens[token.TokenID] = token.Bucket
		ids = append(ids, token.TokenID)
	}
	if len(ids) > 0 && !(request.ThroughLogID != nil && *request.ThroughLogID <= request.AfterLogID) {
		if db == nil {
			return nil, errors.New("usage report storage unavailable")
		}
		columns := "id, token_id, quota, prompt_tokens, completion_tokens, other, created_at, model_name"
		if db.Dialector.Name() == "mysql" {
			columns = "/*+ MAX_EXECUTION_TIME(4000) */ " + columns
		}
		rows, err := usageAggregateQuery(db.WithContext(ctx), request.UsageAggregateRequest, ids, limits.rows).Select(columns).Rows()
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var count, bucketCount, bucketBytes int
		var usedBytes, previousID int64
		for rows.Next() {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			count++
			if count > limits.rows {
				return nil, ErrUsageAggregateLimit
			}
			var id, tokenID int64
			var quota, input, output, created sql.NullInt64
			var other sql.RawBytes
			var model sql.NullString
			if err := rows.Scan(&id, &tokenID, &quota, &input, &output, &other, &created, &model); err != nil {
				return nil, err
			}
			key, found := tokens[tokenID]
			if !found || id <= request.AfterLogID || previousID != 0 && id >= previousID || request.ThroughLogID != nil && id > *request.ThroughLogID || request.FromUnix != nil && (created.Int64 < *request.FromUnix || created.Int64 >= *request.ToUnix) || quota.Int64 < 0 || quota.Int64 > math.MaxInt64/2 {
				return nil, ErrUsageAggregateData
			}
			previousID = id
			if int64(len(other)) > limits.otherBytes-usedBytes || len(model.String) > 4096 {
				return nil, ErrUsageAggregateLimit
			}
			if !utf8.ValidString(model.String) {
				return nil, ErrUsageAggregateData
			}
			usedBytes += int64(len(other))
			value := UsageAggregateTotals{Requests: 1, InputTokens: input.Int64, OutputTokens: output.Int64, CachedTokens: usageAggregateCachedTokens(other), AmountMicro: quota.Int64 * 2}
			if err := addUsageAggregateTotals(&result.Totals, value); err != nil {
				return nil, err
			}
			buckets := map[string]string{"day": time.Unix(created.Int64, 0).UTC().Format("2006-01-02"), "model": model.String, "key": key}
			for group, bucket := range buckets {
				item := groups[group][bucket]
				if item == nil {
					bucketCount++
					bucketBytes += len(bucket)
					if bucketCount > UsageReportMaxBuckets || bucketBytes > 1<<20 {
						return nil, ErrUsageAggregateLimit
					}
					item = &UsageAggregateItem{Bucket: bucket}
					groups[group][bucket] = item
				}
				if err := addUsageAggregateTotals(&item.UsageAggregateTotals, value); err != nil {
					return nil, err
				}
			}
			if result.MaxCreatedAt == nil || created.Int64 > *result.MaxCreatedAt {
				v := created.Int64
				result.MaxCreatedAt = &v
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, name := range request.GroupBys {
		group := UsageReportGroup{GroupBy: name, Items: []UsageAggregateItem{}}
		for _, item := range groups[name] {
			group.Items = append(group.Items, *item)
		}
		sort.Slice(group.Items, func(i, j int) bool { return group.Items[i].Bucket < group.Items[j].Bucket })
		result.Groups = append(result.Groups, group)
	}
	result.Complete = true
	return result, nil
}
