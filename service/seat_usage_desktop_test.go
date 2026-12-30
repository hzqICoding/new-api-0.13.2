package service

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/stretchr/testify/require"
)

const desktopTools = `[{"type":"namespace","name":"PRIVATE_NS","tools":[{"type":"function","name":"PRIVATE_FUNC","parameters":{"type":"object","properties":{"PRIVATE_ARG":{"type":"string"}}}},{"type":"namespace","name":"multi_agent","tools":[{"type":"tool_search","execution":"client"},{"type":"custom","name":"apply_patch"},{"type":"shell","environment":{"type":"local"}},{"type":"web_search"}]}]},{"type":"namespace","name":"image_gen"},{"type":"image_generation"}]`

func desktopPrice(t *testing.T, body string) (frozenUsagePrice, string) {
	t.Helper()
	b, _ := usageV1(t)
	var base, p frozenUsagePrice
	require.NoError(t, common.UnmarshalJsonStr(b.Attempts[0].Price, &base))
	info := &relaycommon.RelayInfo{IsStream: true, OriginModelName: "original", PriceData: base.Price, BillingRequestInput: &billingexpr.RequestInput{Body: []byte(body)}}
	raw, e := freezeUsagePrice(info, false)
	require.NoError(t, e)
	require.NoError(t, common.UnmarshalJsonStr(raw, &p))
	require.NotContains(t, raw, "PRIVATE_")
	return p, raw
}

func TestSeatUsageDesktopDeclarationAndZeroImage(t *testing.T) {
	for _, tools := range []string{desktopTools, `[{"type":"namespace","name":"image_gen"}]`, `[{"type":"namespace","name":"image_gen","tools":[]}]`, `[{"type":"image_generation"}]`, `[{"type":"namespace","name":"multi_agent","tools":[{"type":"image_generation"}]}]`} {
		p, price := desktopPrice(t, `{"tools":`+tools+`,"input":"PRIVATE_MESSAGE"}`)
		require.False(t, p.ExtraMeters)
		require.Empty(t, p.ExtraMeterReason)
		require.True(t, p.ImageDeclared)
		b, r := usageV1(t)
		b.Attempts[0].Price = price
		u := r.Parts[0].Usage
		u.WebSearchCalls = new(int64)
		require.Equal(t, "pending", evaluateV1(b, r).Disposition, "missing proof")
		u.NoImageUsage = true
		d := evaluateV1(b, r)
		require.Equal(t, model.WalletSettled, d.Disposition)
		require.Equal(t, 114, d.Entry.Quota)
		r.Parts[0].Authoritative = false
		require.Equal(t, "pending", evaluateV1(b, r).Disposition)
		if tools == desktopTools {
			require.True(t, p.HasNamespace)
			require.True(t, p.ClientToolSearch)
			require.NotNil(t, p.WebSearch)
			r.Parts[0].Authoritative = true
			u.NeedsClientSearch = true
			require.Equal(t, 114, evaluateV1(b, r).Entry.Quota)
			*u.WebSearchCalls = 1
			require.Equal(t, "pending", evaluateV1(b, r).Disposition)
		}
	}
}
func TestSeatUsageDesktopClientSearch(t *testing.T) {
	for _, tools := range []string{`[{"type":"tool_search","execution":"client"}]`, `[{"type":"namespace","name":"agent","tools":[{"type":"tool_search","execution":"client"}]}]`} {
		p, raw := desktopPrice(t, `{"tools":`+tools+`}`)
		require.True(t, p.ClientToolSearch)
		require.False(t, p.ExtraMeters)
		b, r := usageV1(t)
		r.Parts[0].Usage.NeedsClientSearch = true
		require.Equal(t, "pending", evaluateV1(b, r).Disposition)
		b.Attempts[0].Price = raw
		require.Equal(t, 114, evaluateV1(b, r).Entry.Quota)
	}
}
func TestSeatUsageDesktopDenyAndRedact(t *testing.T) {
	for _, tc := range []struct{ body, why string }{
		{`{"tools":[{"type":"namespace","name":"PRIVATE_NS"}]}`, "tool_namespace"},
		{`{"tools":[{"type":"namespace","name":"image_gen","tools":[{"type":"PRIVATE_UNSUPPORTED"}]}]}`, "tool_other"},
		{`{"tools":[{"type":"namespace","name":"PRIVATE_NS","tools":null}]}`, "tool_namespace"},
		{`{"tools":[{"type":"namespace","name":"PRIVATE_NS","tools":[{"type":"shell","environment":{"type":"container_auto"}}]}]}`, "tool_hosted_env"},
		{`{"tools":[{"type":"tool_search","execution":"server"}]}`, "tool_search_execution"},
		{`{"tools":[{"type":"tool_search"}]}`, "tool_search_execution"},
		{`{"tools":[{"type":"tool_search","execution":"client","execution":"server"}]}`, "tool_ambiguous"},
		{`{"tools":[{"type":"namespace","name":"X","tools":[{"type":"function"},{"type":"file_search"}]}]}`, "tool_other"},
		{`{"tools":[{"type":"image_generation"},{"type":"file_search"}]}`, "tool_other"},
		{`{"service_tier":"PRIVATE_TIER"}`, "tier_unknown"},
		{`{"modalities":["audio"]}`, "modalities"}, {`{"audio":{"voice":"PRIVATE_VOICE"}}`, "audio"},
	} {
		p, raw := desktopPrice(t, tc.body)
		require.True(t, p.ExtraMeters)
		require.Equal(t, tc.why, p.ExtraMeterReason)
		b, r := usageV1(t)
		b.Attempts[0].Price = raw
		r.Parts[0].Usage.NoImageUsage = true
		require.Equal(t, "pending", evaluateV1(b, r).Disposition)
	}
	var decl = `{"type":"function"}`
	for range maxToolDepth + 1 {
		decl = `{"type":"namespace","name":"a","tools":[` + decl + `]}`
	}
	p, _ := desktopPrice(t, `{"tools":[`+decl+`]}`)
	require.Equal(t, "tool_depth", p.ExtraMeterReason)
	p, _ = desktopPrice(t, `{"tools":[`+strings.Repeat(`{"type":"function"},`, maxToolDeclarations)+`{"type":"function"}]}`)
	require.Equal(t, "tool_limit", p.ExtraMeterReason)
}

func TestSeatUsageDesktopNewFirstEvenOnQueryFailure(t *testing.T) {
	_, info := durableBillingFixture(t, 3000000)
	require.NoError(t, model.MigrateSeatResetV2(model.DB))
	path := filepath.Join(t.TempDir(), "usage.json")
	binding := strings.Repeat("c", 64)
	cfg := usageSettings{Mode: "shadow", BaseURL: "http://codex2api:8080", Token: strings.Repeat("t", 40), Channels: map[string]int64{"203": 123}, Users: map[string]string{"201": binding}}
	data, _ := common.Marshal(cfg)
	require.NoError(t, os.WriteFile(path, data, 0600))
	t.Setenv("NEWAPI_C2_USAGE_CONFIG_FILE", path)
	for i, kind := range []string{"a", "b"} {
		op := model.SeatWalletOperation{ID: strings.Repeat(kind, 64), UserID: info.UserId, State: model.WalletSettled, CreatedAt: time.Now().Unix() - 5}
		require.NoError(t, model.DB.Create(&op).Error)
		a := model.SeatUsageAttempt{ID: strings.Repeat(kind, 32), OperationID: op.ID, UserID: info.UserId, Binding: binding, ChannelID: 203, APIKeyID: 123, RequestID: "fixture-" + kind, CheckCount: i, DueAt: time.Now().Unix() - 10 - int64(i*300)}
		require.NoError(t, model.DB.Create(&a).Error)
		t.Cleanup(func() { model.DB.Where("id=?", a.ID).Delete(&model.SeatUsageAttempt{}) })
	}
	previous := usageClient
	t.Cleanup(func() { usageClient = previous })
	var calls []string
	usageClient = &http.Client{Transport: evidenceRoundTrip(func(req *http.Request) (*http.Response, error) {
		data, _ := io.ReadAll(req.Body)
		var payload struct {
			Keys []usageKey `json:"keys"`
		}
		require.NoError(t, common.Unmarshal(data, &payload))
		require.Len(t, payload.Keys, 1)
		calls = append(calls, payload.Keys[0].RequestID)
		return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	require.Error(t, ReconcileSeatUsage(t.Context(), 0))
	require.Equal(t, []string{"fixture-a", "fixture-b"}, calls)
}

func TestSeatUsageDesktopLite(t *testing.T) {
	p, _ := desktopPrice(t, `{"tools":[{"type":"function"}],"input":[{"type":"message","content":"PRIVATE_INPUT"},{"type":"additional_tools","tools":[{"type":"namespace","name":"image_gen"},{"type":"tool_search","execution":"client"}]}]}`)
	if p.ExtraMeters || !p.ImageDeclared || !p.ClientToolSearch || !p.HasNamespace {
		t.Fatal("lite tools ignored")
	}
	p, _ = desktopPrice(t, `{"input":[{"type":"additional_tools","tools":[{"type":"tool_search","execution":"server"}]}]}`)
	if !p.ExtraMeters || p.ExtraMeterReason != "tool_search_execution" {
		t.Fatal("hosted declaration lost")
	}
}
