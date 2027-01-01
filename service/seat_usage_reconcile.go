package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/shopspring/decimal"
)

type usageKey struct {
	APIKeyID  int64  `json:"api_key_id"`
	AttemptID string `json:"attempt_id"`
	RequestID string `json:"newapi_request_id"`
}
type c2Usage struct {
	NoImageUsage       bool   `json:"no_image_usage"`
	NeedsClientSearch  bool   `json:"needs_client_search"`
	WebSearchCalls     *int64 `json:"web_search_calls"`
	WebSearchDoneCalls *int64 `json:"web_search_done_calls"`
	Input              *int64 `json:"input_tokens"`
	Output             *int64 `json:"output_tokens"`
	Total              *int64 `json:"total_tokens"`
	Cached             *int64 `json:"cached_tokens"`
	Write5             *int64 `json:"cache_write_5m_tokens"`
	Write1             *int64 `json:"cache_write_1h_tokens"`
	Reasoning          *int64 `json:"reasoning_tokens"`
	Included           bool   `json:"reasoning_in_output"`
	Tier               string `json:"service_tier"`
	Source             string `json:"source"`
}
type c2Part struct {
	Cancel         *cancelProof `json:"cancel,omitempty"`
	RequestedModel string       `json:"requested_model"`
	EffectiveModel string       `json:"effective_model"`
	ID             string       `json:"c2_request_id"`
	Round          *int         `json:"round"`
	Seq            *int         `json:"upstream_seq"`
	AccountID      *int64       `json:"account_id"`
	Model          string       `json:"model"`
	Protocol       string       `json:"protocol"`
	Forwarded      *bool        `json:"forwarded"`
	Terminal       string       `json:"terminal"`
	Settled        bool         `json:"settled"`
	Complete       bool         `json:"complete"`
	Authoritative  bool         `json:"authoritative"`
	Free           *bool        `json:"explicit_no_charge"`
	At             int64        `json:"completed_at_ms"`
	Usage          *c2Usage     `json:"usage"`
}
type usageRoot struct {
	LegacyNoForward bool   `json:"legacy_no_forward,omitempty"`
	RejectionCode   string `json:"rejection_code,omitempty"`
	usageKey
	ID       string   `json:"c2_request_id"`
	Protocol string   `json:"protocol"`
	Status   string   `json:"status"`
	Parts    []c2Part `json:"attempts"`
	Started  int64    `json:"started_at_ms"`
	Finished int64    `json:"finished_at_ms"`
}
type usageResponse struct {
	Version int         `json:"version"`
	Results []usageRoot `json:"results"`
}

func keyOf(a model.SeatUsageAttempt) usageKey { return usageKey{a.APIKeyID, a.ID, a.RequestID} }

var usageClient = &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 2, IdleConnTimeout: 30 * time.Second}, Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func queryUsage(ctx context.Context, cfg usageSettings, batch []model.SeatUsageBatch) (map[usageKey]usageRoot, error) {
	keys := make([]usageKey, 0, 100)
	required := map[usageKey]bool{}
	for _, b := range batch {
		for _, a := range b.Attempts {
			if cfg.Channels[strconv.Itoa(a.ChannelID)] != a.APIKeyID || cfg.Users[strconv.Itoa(a.UserID)] != a.Binding {
				continue
			}
			k := keyOf(a)
			if required[k] {
				return nil, model.ErrWalletConflict
			}
			required[k] = true
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 || len(keys) > 100 {
		return nil, model.ErrWalletConflict
	}
	body, e := common.Marshal(map[string]any{"version": 1, "keys": keys})
	if e != nil {
		return nil, e
	}
	req, e := http.NewRequestWithContext(ctx, "POST", cfg.BaseURL+"/internal/v1/usage-evidence/query", bytes.NewReader(body))
	if e != nil {
		return nil, e
	}
	req.Header.Set(evidenceTokenHeader, cfg.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, e := usageClient.Do(req)
	if e != nil {
		return nil, model.ErrWalletUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, model.ErrWalletUnavailable
	}
	raw, e := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	var result usageResponse
	if e != nil || len(raw) > 1<<20 || common.Unmarshal(raw, &result) != nil || result.Version != 1 || len(result.Results) != len(keys) {
		return nil, model.ErrWalletUnavailable
	}
	out := make(map[usageKey]usageRoot, len(keys))
	for _, r := range result.Results {
		if !required[r.usageKey] {
			return nil, model.ErrWalletConflict
		}
		delete(required, r.usageKey)
		out[r.usageKey] = r
	}
	return out, nil
}

var nondeterministicPrice = regexp.MustCompile(`(?i)\b(header|param|hour|minute|weekday|month|day)\s*\(`)
var tierPrice = regexp.MustCompile(`\bparam\s*\(\s*["']service_tier["']\s*\)`)

// The billing model is the immutable NewAPI snapshot. Accept an account
// mapping only when C2 attests the exact route pair. A dated release may
// resolve its base name, but unrelated model families are never equivalent.
func usageModelMatches(a model.SeatUsageAttempt, p c2Part) bool {
	if p.Model == "" || a.UpstreamModel == "" {
		return false
	}
	if p.RequestedModel == "" {
		return p.EffectiveModel == "" && p.Model == a.UpstreamModel
	}
	request := a.UpstreamModel
	if a.Protocol == "compact" && strings.HasSuffix(request, "-openai-compact") && !strings.EqualFold(request, p.RequestedModel) {
		request = strings.TrimSuffix(request, "-openai-compact")
	}
	if !strings.EqualFold(request, p.RequestedModel) {
		return false
	}
	sent := p.EffectiveModel
	if sent == "" {
		sent = p.RequestedModel
	}
	if strings.EqualFold(sent, p.Model) {
		return true
	}
	base := strings.TrimSuffix(sent, "-latest")
	if base == "" {
		return false
	}
	if strings.EqualFold(base, p.Model) {
		return true
	}
	if !strings.HasPrefix(p.Model, base+"-") {
		return false
	}
	_, e := time.Parse("2006-01-02", strings.TrimPrefix(p.Model, base+"-"))
	return e == nil
}

func usageSearchFee(a model.SeatUsageAttempt, snap frozenUsagePrice, u *c2Usage, other map[string]any) (decimal.Decimal, bool) {
	calls, done := u.WebSearchCalls, u.WebSearchDoneCalls
	if calls != nil && (*calls < 0 || *calls > 4096) || done != nil && (calls == nil || *done < 0 || *done > *calls) {
		return decimal.Zero, false
	}
	web := snap.WebSearch
	if web == nil {
		return decimal.Zero, calls == nil || *calls == 0
	}
	if calls != nil && *calls == 0 {
		return decimal.Zero, true
	}
	if web.Price == nil || *web.Price < 0 || math.IsNaN(*web.Price) || math.IsInf(*web.Price, 0) {
		return decimal.Zero, false
	}
	if *web.Price == 0 {
		return decimal.Zero, true
	}
	if calls == nil || done == nil || *done != *calls || !web.StreamPreview || a.Protocol != "responses" || web.PerUnit <= 0 {
		return decimal.Zero, false
	}
	other["web_search_call_count"] = *calls
	other["web_search_price"] = *web.Price
	fee := decimal.NewFromFloat(*web.Price).Mul(decimal.NewFromInt(*calls)).Div(decimal.NewFromInt(1000)).
		Mul(decimal.NewFromFloat(snap.Price.GroupRatioInfo.GroupRatio)).Mul(decimal.NewFromFloat(web.PerUnit))
	return fee, !fee.GreaterThan(decimal.NewFromInt(model.MaxSeatWalletOperationQuota))
}

// Never feed a stored customer body to the expression VM. Request-dependent
// rules outside the explicitly captured service_tier stay pending.
func priceUsage(a model.SeatUsageAttempt, u *c2Usage) (model.Log, bool) {
	var log model.Log
	source := "upstream_responses_terminal"
	switch a.Protocol {
	case "compact":
		source = "upstream_compact_terminal"
	case "chat", "responses":
	default:
		return log, false
	}
	if u == nil || !u.Included || u.Source != source || u.Tier == "" {
		return log, false
	}
	for _, v := range []*int64{u.Input, u.Output, u.Total, u.Cached, u.Write5, u.Write1, u.Reasoning} {
		if v == nil || *v < 0 || *v > math.MaxInt32 {
			return log, false
		}
	}
	if *u.Total == 0 || *u.Total != *u.Input+*u.Output || *u.Cached > *u.Input || *u.Reasoning > *u.Output || *u.Write5 != 0 || *u.Write1 != 0 {
		return log, false
	}
	var snap frozenUsagePrice
	if common.UnmarshalJsonStr(a.Price, &snap) != nil || snap.Version != 1 || snap.ExtraMeters || snap.Price.FreeModel || snap.Price.UsePrice || len(snap.Price.OtherRatios) > 0 {
		return log, false
	}
	// A missing proof on pre-upgrade evidence must never look like zero.
	if snap.ImageDeclared && !u.NoImageUsage || u.NeedsClientSearch && !snap.ClientToolSearch || snap.ExtraMeterReason != "" {
		return log, false
	}
	requested := snap.ServiceTier
	if requested == "" {
		requested = "default"
	}
	actual := strings.ToLower(strings.TrimSpace(u.Tier))
	downgrade := usageTierClass(requested) == "priority" && usageTierClass(actual) == "default"
	if actual == "auto" || usageTierClass(actual) == "" || !downgrade && usageTierClass(actual) != usageTierClass(requested) {
		return log, false
	}
	group := snap.Price.GroupRatioInfo
	if group.GroupRatio <= 0 || group.CarpoolPricedAt <= 0 {
		return log, false
	}
	if cp := group.Carpool; cp != nil && (cp.Group != a.SeatGroup || cp.Model != a.ModelName || cp.EffectiveGroupRatio != group.GroupRatio || cp.PricedAt != group.CarpoolPricedAt || cp.Ratio <= 0) {
		return log, false
	}
	cost := 0
	other := map[string]any{"seat_usage_version": 1, "cache_tokens": *u.Cached, "service_tier": actual, "group_ratio": group.GroupRatio, "reasoning_tokens": *u.Reasoning}
	group.AddCarpoolLogFields(other)
	fee, ok := usageSearchFee(a, snap, u, other)
	if !ok {
		return log, false
	}
	if s := snap.Tier; s != nil {
		if s.BillingMode != "tiered_expr" || s.ModelName != a.ModelName || s.ExprHash != billingexpr.ExprHashString(s.ExprString) || s.ExprVersion != 1 || s.GroupRatio != group.GroupRatio || s.QuotaPerUnit <= 0 || nondeterministicPrice.MatchString(tierPrice.ReplaceAllString(s.ExprString, "")) {
			return log, false
		}
		incoming := map[string]string{}
		if snap.ServiceTier != "" {
			incoming["service_tier"] = snap.ServiceTier
			if downgrade {
				incoming["service_tier"] = actual
			}
		}
		body, _ := common.Marshal(incoming)
		usage := &dto.Usage{PromptTokens: int(*u.Input), CompletionTokens: int(*u.Output)}
		usage.PromptTokensDetails.CachedTokens = int(*u.Cached)
		params := BuildTieredTokenParams(usage, false, billingexpr.UsedVars(s.ExprString))
		tiered, e := billingexpr.ComputeTieredQuotaWithRequest(s, params, billingexpr.RequestInput{Body: body})
		if e != nil || math.IsNaN(tiered.ActualQuotaBeforeGroup) || math.IsInf(tiered.ActualQuotaBeforeGroup, 0) {
			return log, false
		}
		cost = tiered.ActualQuotaAfterGroup
		if !fee.IsZero() {
			// composeTieredTextQuota adds the surcharge before the only rounding pass.
			if tiered.ActualQuotaBeforeGroup < 0 || tiered.ActualQuotaBeforeGroup*s.GroupRatio > float64(model.MaxSeatWalletOperationQuota) {
				return log, false
			}
			cost = composeTieredTextQuota(&relaycommon.RelayInfo{TieredBillingSnapshot: s}, textQuotaSummary{ToolCallSurchargeQuota: fee}, cost, &tiered)
		}
		other["billing_mode"], other["matched_tier"], other["billing_expr_hash"] = s.BillingMode, tiered.MatchedTier, s.ExprHash
	} else {
		p := snap.Price
		if p.ModelRatio <= 0 || p.CompletionRatio <= 0 || p.CacheRatio < 0 {
			return log, false
		}
		raw := decimal.NewFromInt(*u.Input - *u.Cached).Add(decimal.NewFromInt(*u.Cached).Mul(decimal.NewFromFloat(p.CacheRatio))).Add(decimal.NewFromInt(*u.Output).Mul(decimal.NewFromFloat(p.CompletionRatio))).Mul(decimal.NewFromFloat(p.ModelRatio)).Mul(decimal.NewFromFloat(group.GroupRatio)).Add(fee).Round(0)
		if raw.GreaterThan(decimal.NewFromInt(model.MaxSeatWalletOperationQuota)) {
			return log, false
		}
		cost = max(1, int(raw.IntPart()))
		other["model_ratio"], other["completion_ratio"], other["cache_ratio"] = p.ModelRatio, p.CompletionRatio, p.CacheRatio
	}
	if cost <= 0 || cost > model.MaxSeatWalletOperationQuota {
		return log, false
	}
	metadata, e := common.Marshal(other)
	if e != nil {
		return log, false
	}
	return model.Log{ChannelId: a.ChannelID, ModelName: a.ModelName, Quota: cost, PromptTokens: int(*u.Input), CompletionTokens: int(*u.Output), Other: string(metadata), Content: "Reconciled authoritative usage v1"}, true
}

func decideUsage(b model.SeatUsageBatch, results map[usageKey]usageRoot) model.SeatUsageDecision {
	roots := make([]usageRoot, 0, len(b.Attempts))
	for _, a := range b.Attempts {
		roots = append(roots, results[keyOf(a)])
	}
	raw, _ := common.Marshal(roots)
	digest := sha256.Sum256(raw)
	pending := model.SeatUsageDecision{Disposition: "pending", Digest: hex.EncodeToString(digest[:])}
	if len(roots) == 0 {
		return pending
	}
	decision := pending
	decision.Disposition = model.WalletRefunded
	seen := map[string]bool{}
	for i, r := range roots {
		a := b.Attempts[i]
		if r.usageKey != keyOf(a) || r.Status != "complete" || r.Started <= 0 || r.Finished < r.Started || len(r.Parts) != 1 || r.Protocol != a.Protocol || !usageUUID.MatchString(r.ID) || seen[r.ID] || (a.C2RequestID != "" && r.ID != a.C2RequestID) {
			return pending
		}
		seen[r.ID] = true
		part := r.Parts[0]
		if part.Protocol != r.Protocol || !part.Authoritative || !part.Complete || !part.Settled || part.At < r.Started || part.At > r.Finished || part.Free == nil || part.Forwarded == nil || part.Seq == nil || part.Round == nil || part.AccountID == nil || part.ID != r.ID || *part.Round != 0 {
			return pending
		}
		if r.LegacyNoForward {
			var snap struct {
				Automatic bool
				Version   int
			}
			if len(roots) != 1 || b.Wallet.State != model.WalletUnknown || r.Started < model.CancelStartMS || r.Finished > time.Now().UnixMilli()-300000 ||
				(r.Protocol != "responses" && r.Protocol != "chat" && r.Protocol != "compact") ||
				!*part.Free || *part.Forwarded || part.Terminal != "not_forwarded" || *part.Seq != 0 || *part.AccountID != 0 || part.Usage != nil || part.Cancel != nil ||
				common.UnmarshalJsonStr(a.Price, &snap) != nil || !snap.Automatic || snap.Version != 1 {
				return pending
			}
		}
		if part.Cancel != nil || part.Terminal == "downstream_cancelled_499" {
			decision.Cancel = cancelDecision(b, r, part, time.Now())
			decision.Disposition = model.CancelAwaitUsage
			if decision.Cancel == nil {
				return pending
			}
			return decision
		}
		if *part.Free && !*part.Forwarded && part.Terminal == "not_forwarded" && *part.Seq == 0 && *part.AccountID == 0 && part.Usage == nil {
			continue
		}
		if *part.Free || !*part.Forwarded || part.Terminal != "completed" || *part.Seq != 1 || *part.AccountID <= 0 || !usageModelMatches(a, part) || (part.Protocol != "chat" && part.Protocol != "responses" && part.Protocol != "compact") || decision.Disposition == model.WalletSettled {
			return pending
		}
		entry, ok := priceUsage(a, part.Usage)
		if !ok {
			return pending
		}
		decision.Disposition, decision.Entry = model.WalletSettled, entry
	}
	return decision
}

func ReconcileSeatUsage(ctx context.Context, userID int) error {
	cfg, ok := readUsageSettings()
	if !ok {
		return nil
	}
	// Keep the foreground reset path scoped to its one user. A failed
	// first-pass query must not consume the historical retry allowance.
	first := reconcileUsagePass(ctx, cfg, userID, false)
	if userID > 0 || ctx.Err() != nil {
		return first
	}
	retry := reconcileUsagePass(ctx, cfg, 0, true)
	var orphan error
	if cfg.Mode == "automatic" {
		if current, ok := checkUsageSettings(); ok && current.Mode == "automatic" && current.Token == cfg.Token {
			orphan = model.ArchiveSeatOrphans(ctx, current.Users, current.Channels)
		}
	}
	return errors.Join(first, retry, orphan)
}
func reconcileUsagePass(ctx context.Context, cfg usageSettings, userID int, retry bool) error {
	var batch []model.SeatUsageBatch
	var err error
	if retry {
		batch, err = model.RetrySeatUsage(ctx)
	} else {
		batch, err = model.DueSeatUsage(ctx, userID)
	}
	if err != nil || len(batch) == 0 {
		return err
	}
	response, err := queryUsage(ctx, cfg, batch)
	if err != nil {
		return err
	}
	var failed bool
	for _, b := range batch {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		d := decideUsage(b, response)
		if d.Disposition == "pending" {
			d.Archive = archiveClass(b, response)
		}
		// Only the owner with the original binding and reviewed channel may act.
		// Normal settlements and shadow comparisons cannot move funds.
		// Bypass the TTL only for an actionable open order.
		canPost := cfg.Mode == "automatic" && (d.Disposition == model.WalletSettled || d.Disposition == model.WalletRefunded || d.Disposition == model.CancelAwaitUsage || d.Archive != "") &&
			(b.Wallet.State == model.WalletUnknown || b.Wallet.State == model.WalletDispatching || b.Wallet.State == model.WalletAccepted)
		current, ok := cfg, true
		if canPost {
			current, ok = checkUsageSettings()
		}
		if !ok || current.Users[strconv.Itoa(b.Wallet.UserID)] != cfg.Users[strconv.Itoa(b.Wallet.UserID)] || current.Token != cfg.Token {
			return model.ErrWalletUnavailable
		}
		automatic := canPost && current.Mode == "automatic"
		for _, a := range b.Attempts {
			if !automatic {
				break
			}
			var policy struct{ Automatic bool }
			if common.UnmarshalJsonStr(a.Price, &policy) != nil || !policy.Automatic || current.Channels[strconv.Itoa(a.ChannelID)] != a.APIKeyID || current.Users[strconv.Itoa(a.UserID)] != a.Binding {
				automatic = false
			}
		}
		if d.Cancel != nil {
			current.Cancel = model.CurrentCancelBudget(current.Cancel)
			if automatic && current.Cancel.Valid() {
				d.Cancel.Budget = current.Cancel
			} else {
				d.Cancel = nil
				d.Disposition = "pending"
			}
		}
		if err = model.CommitSeatUsage(ctx, b, d, automatic); err != nil {
			failed = true
		}
	}
	if failed {
		return model.ErrWalletBusy
	}
	return nil
}

func StartSeatUsage(ctx context.Context) <-chan struct{} {
	done := make(chan struct{})
	if strings.TrimSpace(os.Getenv("NEWAPI_C2_USAGE_CONFIG_FILE")) == "" {
		close(done)
		return done
	}
	go func() {
		defer close(done)
		tick := time.NewTicker(time.Minute)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if err := ReconcileSeatUsage(ctx, 0); err != nil {
					common.SysLog("[seat_wallet] component=usage event=evidence_pending")
				}
			}
		}
	}()
	return done
}

// Only classify a successful evidence query for the exact frozen attempts.
// A transport failure, identity conflict or unverified 499 is never a waiver.
func archiveClass(b model.SeatUsageBatch, results map[usageKey]usageRoot) string {
	reason := model.ArchiveUnsealed
	for _, a := range b.Attempts {
		r, ok := results[keyOf(a)]
		if !ok || r.usageKey != keyOf(a) || r.Status == "conflict" || r.ID != "" && a.C2RequestID != "" && r.ID != a.C2RequestID {
			return ""
		}
		switch r.Status {
		case "pending", "missing", "partial", "complete", "not_found":
		default:
			return ""
		}
		var snap frozenUsagePrice
		if common.UnmarshalJsonStr(a.Price, &snap) != nil || snap.Version != 1 || !snap.Automatic {
			return ""
		}
		if snap.ExtraMeters || snap.ExtraMeterReason != "" || r.RejectionCode == "usage_schema_extra_key" {
			reason = model.ArchiveMeter
		}
		if r.RejectionCode == "image_generation_call" || snap.ImageDeclared {
			reason = model.ArchiveImage
		}
		for _, p := range r.Parts {
			if p.Cancel != nil || p.Terminal == "downstream_cancelled_499" {
				return ""
			}
			if p.Usage != nil && reason == model.ArchiveUnsealed {
				reason = model.ArchiveTier
			}
		}
	}
	return reason
}
