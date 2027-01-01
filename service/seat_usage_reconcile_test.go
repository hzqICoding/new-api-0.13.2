package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/types"
	"github.com/stretchr/testify/require"
)

const v1Proof = `{"version":1,"results":[{"api_key_id":123,"attempt_id":"0123456789abcdef0123456789abcdef","newapi_request_id":"gateway-a","status":"complete","c2_request_id":"01990000-0000-7000-8000-000000000001","protocol":"responses","started_at_ms":1234,"finished_at_ms":2345,"attempts":[{"c2_request_id":"01990000-0000-7000-8000-000000000001","round":0,"upstream_seq":1,"account_id":7,"model":"gpt-6.2-sol","protocol":"responses","forwarded":true,"terminal":"completed","settled":true,"authoritative":true,"complete":true,"explicit_no_charge":false,"completed_at_ms":2000,"usage":{"input_tokens":10,"output_tokens":5,"total_tokens":15,"cached_tokens":2,"cache_write_5m_tokens":0,"cache_write_1h_tokens":0,"reasoning_tokens":3,"reasoning_in_output":true,"service_tier":"default","source":"upstream_responses_terminal"}}]}]}`

func usageV1(t *testing.T) (model.SeatUsageBatch, usageRoot) {
	var resp usageResponse
	require.NoError(t, common.UnmarshalJsonStr(v1Proof, &resp))
	root := resp.Results[0]
	price := frozenUsagePrice{Version: 1, Price: types.PriceData{ModelRatio: 3, CompletionRatio: 2, CacheRatio: 0.5, GroupRatioInfo: types.GroupRatioInfo{GroupRatio: 2, CarpoolPricedAt: 55}}}
	raw, e := common.Marshal(price)
	require.NoError(t, e)
	a := model.SeatUsageAttempt{ChannelID: 1, APIKeyID: root.APIKeyID, ID: root.AttemptID, UserID: 701, RequestID: root.RequestID, Protocol: "responses", UpstreamModel: "gpt-6.2-sol", ModelName: "original", SeatGroup: "cptm-a", Binding: strings.Repeat("a", 64), Price: string(raw)}
	return model.SeatUsageBatch{Attempts: []model.SeatUsageAttempt{a}}, root
}
func evaluateV1(b model.SeatUsageBatch, r usageRoot) model.SeatUsageDecision {
	return decideUsage(b, map[usageKey]usageRoot{r.usageKey: r})
}
func TestSeatUsageAuthoritative(t *testing.T) {
	b, r := usageV1(t)
	accepted := evaluateV1(b, r)
	require.Equal(t, model.WalletSettled, accepted.Disposition)
	require.Equal(t, 114, accepted.Entry.Quota)
	require.Equal(t, 10, accepted.Entry.PromptTokens)
	require.Equal(t, 5, accepted.Entry.CompletionTokens)
	// Offline C2 fixture for explicit, committed no-forward evidence.
	require.NoError(t, common.UnmarshalJsonStr(`[{"c2_request_id":"01990000-0000-7000-8000-000000000001","round":0,"upstream_seq":0,"account_id":0,"model":"","protocol":"responses","forwarded":false,"terminal":"not_forwarded","settled":true,"authoritative":true,"complete":true,"explicit_no_charge":true,"completed_at_ms":2345}]`, &r.Parts))
	r.Parts[0].Usage = nil
	require.Equal(t, model.WalletRefunded, evaluateV1(b, r).Disposition)
	r.Parts[0].Free = nil
	require.Equal(t, "pending", evaluateV1(b, r).Disposition)
}
func TestSeatUsageUntrustedOrIncomplete(t *testing.T) {
	for _, edit := range []func(*usageRoot){
		func(r *usageRoot) { r.Status = "partial" },
		func(r *usageRoot) { r.Status = "pending" },
		func(r *usageRoot) { r.Status = "not_found" },
		func(r *usageRoot) { r.Status = "conflict" },
		func(r *usageRoot) { r.Parts = append(r.Parts, r.Parts[0]) },
		func(r *usageRoot) { r.ID = "wrong" },
		func(r *usageRoot) { r.APIKeyID++ },
		func(r *usageRoot) { r.Parts[0].Authoritative = false },
		func(r *usageRoot) { r.Parts[0].Model = "wrong" },
		func(r *usageRoot) { r.Parts[0].Usage.Included = false },
		func(r *usageRoot) { r.Parts[0].Usage.Cached = nil },
		func(r *usageRoot) { r.Parts[0].Usage.Source = "estimated" },
		func(r *usageRoot) { r.Parts[0].Usage.Tier = "" },
		func(r *usageRoot) { r.Parts[0].Usage.Total = new(int64) },
		func(r *usageRoot) { r.Parts[0].Settled = false },
		func(r *usageRoot) { r.Parts[0].Free = nil },
		func(r *usageRoot) { r.Parts[0].Terminal = "unknown" },
		func(r *usageRoot) { r.Parts[0].Protocol = "ws" },
	} {
		b, r := usageV1(t)
		edit(&r)
		require.Equal(t, "pending", evaluateV1(b, r).Disposition)
	}
	b, r := usageV1(t)
	b.Attempts[0].C2RequestID = "mismatch"
	require.Equal(t, "pending", evaluateV1(b, r).Disposition)
}
func TestSeatUsageOriginalExpression(t *testing.T) {
	b, r := usageV1(t)
	var price frozenUsagePrice
	require.NoError(t, common.UnmarshalJsonStr(b.Attempts[0].Price, &price))
	expr := `len > 9 ? tier("long", p*8+cr*0.5+c*2) : tier("tiny", p)`
	price.Tier = &billingexpr.BillingSnapshot{BillingMode: "tiered_expr", ModelName: "original", ExprString: expr, ExprHash: billingexpr.ExprHashString(expr), GroupRatio: 2, QuotaPerUnit: 500000, ExprVersion: 1}
	data, _ := common.Marshal(price)
	b.Attempts[0].Price = string(data)
	price.Tier.GroupRatio = 300
	require.Equal(t, 75, evaluateV1(b, r).Entry.Quota)
	price.Tier.GroupRatio = 2
	expr = `tier("bad", hour("UTC")+p)`
	price.Tier.ExprString, price.Tier.ExprHash = expr, billingexpr.ExprHashString(expr)
	data, _ = common.Marshal(price)
	b.Attempts[0].Price = string(data)
	require.Equal(t, "pending", evaluateV1(b, r).Disposition)
}

type evidenceRoundTrip func(*http.Request) (*http.Response, error)

func (f evidenceRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestSeatUsageQueryV1(t *testing.T) {
	b, r := usageV1(t)
	cfg := usageSettings{BaseURL: "http://codex2api:8080", Token: strings.Repeat("f", 40), Channels: map[string]int64{"1": 123}, Users: map[string]string{"701": b.Attempts[0].Binding}}
	client := usageClient
	t.Cleanup(func() { usageClient = client })
	payload := v1Proof
	usageClient = &http.Client{Transport: evidenceRoundTrip(func(req *http.Request) (*http.Response, error) {
		require.Equal(t, cfg.Token, req.Header.Get(evidenceTokenHeader))
		require.Empty(t, req.Header.Get("Authorization"))
		require.Equal(t, "/internal/v1/usage-evidence/query", req.URL.Path)
		data, _ := io.ReadAll(req.Body)
		require.JSONEq(t, `{"version":1,"keys":[{"api_key_id":123,"attempt_id":"0123456789abcdef0123456789abcdef","newapi_request_id":"gateway-a"}]}`, string(data))
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(payload))}, nil
	})}
	out, err := queryUsage(context.Background(), cfg, []model.SeatUsageBatch{b})
	require.NoError(t, err)
	require.Equal(t, r, out[r.usageKey])
	for _, body := range []string{strings.Replace(v1Proof, `"version":1`, `"version":2`, 1), strings.Replace(v1Proof, "gateway-a", "gateway-b", 1), `{"version":1,"results":[]}`} {
		payload = body
		_, err = queryUsage(context.Background(), cfg, []model.SeatUsageBatch{b})
		require.Error(t, err)
	}
}
func TestSeatUsageDispatchAndResponseBoundary(t *testing.T) {
	c, info := durableBillingFixture(t, 3000000)
	require.NoError(t, model.MigrateSeatResetV2(model.DB))
	file := filepath.Join(t.TempDir(), "settings.json")
	cfg := usageSettings{Mode: "automatic", BaseURL: "http://codex2api:8080", Token: strings.Repeat("t", 40), Channels: map[string]int64{"203": 123}, Users: map[string]string{"201": strings.Repeat("a", 64)}}
	data, _ := common.Marshal(cfg)
	require.NoError(t, os.WriteFile(file, data, 0600))
	t.Setenv("NEWAPI_C2_USAGE_CONFIG_FILE", file)
	info.RequestId = "gateway-a"
	info.ApiKey = "synthetic-key"
	info.BillingRequestInput.Body = []byte(`{"secret":"never-store","service_tier":"default"}`)
	require.Nil(t, PreConsumeBilling(c, 100000, info))
	require.NoError(t, WalletDispatch(info, 203))
	req, _ := http.NewRequest("POST", "http://codex2api:8080/v1/responses", nil)
	req.Header.Set("Authorization", "Bearer synthetic-key")
	for _, k := range []string{legacyRequestHeader, evidenceRequestHeader, evidenceAttemptHeader, evidenceTokenHeader} {
		req.Header[k] = []string{"fake", "fake"}
	}
	id, err := PrepareSeatUsage(req, info)
	require.NoError(t, err)
	require.Len(t, id, 32)
	require.Equal(t, cfg.Token, req.Header.Get(evidenceTokenHeader))
	require.Equal(t, info.RequestId, req.Header.Get(evidenceRequestHeader))
	require.Empty(t, req.Header.Values(legacyRequestHeader))
	var a model.SeatUsageAttempt
	require.NoError(t, model.DB.Where("id = ?", id).Take(&a).Error)
	require.NotContains(t, a.Price, "never-store")
	require.NotContains(t, a.Price, info.ApiKey)
	require.NoError(t, WalletResponse(info, 499))
	require.True(t, WalletRetryUnsafe(info))
	FinishSeatWallet(c, info)
	var op model.SeatWalletOperation
	require.NoError(t, model.DB.Take(&op, "id = ?", a.OperationID).Error)
	require.Equal(t, model.WalletUnknown, op.State)
	req.URL.Host = "codex2api.evil:8080"
	id, err = PrepareSeatUsage(req, info)
	require.NoError(t, err)
	require.Empty(t, id)
	require.Empty(t, req.Header.Values(evidenceTokenHeader))
}

func TestSeatUsageTerminalSourceByProtocol(t *testing.T) {
	for _, p := range []string{"chat", "responses", "compact"} {
		for _, source := range []string{"upstream_responses_terminal", "upstream_compact_terminal"} {
			b, r := usageV1(t)
			r.Protocol, r.Parts[0].Protocol, b.Attempts[0].Protocol = p, p, p
			r.Parts[0].Usage.Source = source
			want := "pending"
			if (p == "compact") == (source == "upstream_compact_terminal") {
				want = model.WalletSettled
			}
			require.Equal(t, want, evaluateV1(b, r).Disposition)
		}
	}
}

func TestSeatUsageShadowRejectedRefund(t *testing.T) {
	for _, status := range []int{400, 401, 403, 404, 422, 429, 408, 409} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			c, info := durableBillingFixture(t, 3000000)
			require.NoError(t, model.MigrateSeatResetV2(model.DB))
			path := filepath.Join(t.TempDir(), "usage.json")
			cfg := usageSettings{Mode: "shadow", BaseURL: "http://codex2api:8080", Token: strings.Repeat("t", 40), Channels: map[string]int64{"203": 123}, Users: map[string]string{"201": strings.Repeat("a", 64)}}
			data, _ := common.Marshal(cfg)
			require.NoError(t, os.WriteFile(path, data, 0600))
			t.Setenv("NEWAPI_C2_USAGE_CONFIG_FILE", path)
			info.RequestId = common.GetUUID()
			info.ApiKey = "fixture"
			require.Nil(t, PreConsumeBilling(c, 100000, info))
			require.Equal(t, 2900000, getUserQuota(t, 201))
			require.NoError(t, WalletDispatch(info, 203))
			req, _ := http.NewRequest("POST", cfg.BaseURL+"/v1/responses", nil)
			req.Header.Set("Authorization", "Bearer "+info.ApiKey)
			id, e := PrepareSeatUsage(req, info)
			require.NoError(t, e)
			require.Len(t, id, 32)
			var a model.SeatUsageAttempt
			require.NoError(t, model.DB.Where("id = ?", id).Take(&a).Error)
			var policy frozenUsagePrice
			require.NoError(t, common.UnmarshalJsonStr(a.Price, &policy))
			require.False(t, policy.Automatic)
			require.NoError(t, WalletResponse(info, status))
			ambiguous := status == 408 || status == 409
			require.Equal(t, ambiguous, WalletRetryUnsafe(info))
			FinishSeatWallet(c, info)
			FinishSeatWallet(c, info)
			var op model.SeatWalletOperation
			require.NoError(t, model.DB.Where("id = ?", a.OperationID).Take(&op).Error)
			if ambiguous {
				require.Equal(t, model.WalletUnknown, op.State)
				require.Equal(t, 2900000, getUserQuota(t, 201))
				return
			}
			require.Equal(t, model.WalletRefunded, op.State)
			require.Equal(t, 3000000, getUserQuota(t, 201))
		})
	}
}

func TestSeatUsageCodexCLIPriceAndTools(t *testing.T) {
	for _, tc := range []struct {
		tools   string
		allowed bool
	}{
		{`[{"type":"function","name":"exec_command"},{"type":"custom","name":"apply_patch","format":{"type":"grammar","syntax":"lark","definition":"sensitive-text"}},{"type":"local_shell"}]`, true},
		{`[{"type":"web_search"}]`, false}, {`[{"type":"file_search"}]`, false},
		{`[{"type":"custom","name":"apply_patch"},{"type":"image_generation"}]`, false},
		{`[{"name":"no-type"}]`, false}, {`[{"type":"unknown"}]`, false}, {`{}`, false},
	} {
		b, r := usageV1(t)
		var snap frozenUsagePrice
		require.NoError(t, common.UnmarshalJsonStr(b.Attempts[0].Price, &snap))
		body := []byte(`{"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"not-saved"}]}],"stream":true,"tools":` + tc.tools + `}`)
		info := &relaycommon.RelayInfo{PriceData: snap.Price, BillingRequestInput: &billingexpr.RequestInput{Body: body}}
		price, e := freezeUsagePrice(info, false)
		require.NoError(t, e)
		require.NotContains(t, price, "sensitive-text")
		require.NotContains(t, price, "not-saved")
		b.Attempts[0].Price = price
		d := evaluateV1(b, r)
		if tc.allowed {
			require.Equal(t, model.WalletSettled, d.Disposition)
			require.Equal(t, 114, d.Entry.Quota)
		} else {
			require.Equal(t, "pending", d.Disposition)
		}
	}
}

func TestSeatUsageTierContract(t *testing.T) {
	for _, tc := range []struct {
		request, actual string
		allow           bool
	}{
		{"", "standard", true}, {"auto", " STANDARD ", true}, {"standard", "default", true}, {"default", "auto", false},
		{"fast", "priority", true}, {"priority", "fast", true}, {"ultrafast", "ULTRAFAST", true}, {"scale", "scale", true}, {"flex", "flex", true},
		{"", "ultrafast", false}, {"priority", "ultrafast", false}, {"ultrafast", "priority", false}, {"", "priority", false}, {"", "unrecognized", false}, {"unknown", "unknown", false}, {"", "", false},
	} {
		b, r := usageV1(t)
		var snap frozenUsagePrice
		require.NoError(t, common.UnmarshalJsonStr(b.Attempts[0].Price, &snap))
		body := []byte("{}")
		if tc.request != "" {
			body, _ = common.Marshal(map[string]string{"service_tier": tc.request})
		}
		info := &relaycommon.RelayInfo{PriceData: snap.Price, BillingRequestInput: &billingexpr.RequestInput{Body: body}}
		price, e := freezeUsagePrice(info, true)
		require.NoError(t, e)
		b.Attempts[0].Price = price
		r.Parts[0].Usage.Tier = tc.actual
		require.Equal(t, tc.allow, evaluateV1(b, r).Disposition == model.WalletSettled, "%q => %q", tc.request, tc.actual)
	}
}

func Test144BActualTierAndClassification(t *testing.T) {
	b, r := usageV1(t)
	var p frozenUsagePrice
	require.NoError(t, common.UnmarshalJsonStr(b.Attempts[0].Price, &p))
	p.ServiceTier = "priority"
	p.Automatic = true
	expr := `param("service_tier") == "priority" ? tier("premium", p*10) : tier("standard", p*2)`
	p.Tier = &billingexpr.BillingSnapshot{BillingMode: "tiered_expr", ModelName: "original", ExprString: expr, ExprHash: billingexpr.ExprHashString(expr), GroupRatio: 2, QuotaPerUnit: 500000, ExprVersion: 1}
	raw, _ := common.Marshal(p)
	b.Attempts[0].Price = string(raw)
	actual := evaluateV1(b, r)
	require.Equal(t, model.WalletSettled, actual.Disposition)
	r.Parts[0].Usage.Tier = "priority"
	higher := evaluateV1(b, r)
	require.Greater(t, higher.Entry.Quota, actual.Entry.Quota)
	for code, want := range map[string]string{"usage_schema_extra_key": model.ArchiveMeter, "image_generation_call": model.ArchiveImage, "": model.ArchiveUnsealed} {
		r.Status = "partial"
		r.RejectionCode = code
		r.Parts = nil
		require.Equal(t, want, archiveClass(b, map[usageKey]usageRoot{r.usageKey: r}))
	}
}
