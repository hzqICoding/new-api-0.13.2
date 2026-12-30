package service

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"net/http/httptest"
	"testing"
)

func searchFixture(t *testing.T, tool string) (model.SeatUsageBatch, usageRoot, *relaycommon.RelayInfo, frozenUsagePrice) {
	t.Helper()
	b, r := usageV1(t)
	var base, snap frozenUsagePrice
	require.NoError(t, common.UnmarshalJsonStr(b.Attempts[0].Price, &base))
	body := []byte(`{"model":"original","stream":true,"tools":[{"type":"` + tool + `"},{"type":"custom","name":"apply_patch"},{"type":"shell","environment":{"type":"local"}},{"type":"apply_patch"},{"type":"function","name":"never-store"}]}`)
	info := &relaycommon.RelayInfo{OriginModelName: "original", PriceData: base.Price, IsStream: true, BillingRequestInput: &billingexpr.RequestInput{Body: body}, ResponsesUsageInfo: &relaycommon.ResponsesUsageInfo{BuiltInTools: map[string]*relaycommon.BuildInToolInfo{tool: {ToolName: tool}}}}
	price, err := freezeUsagePrice(info, true)
	require.NoError(t, err)
	require.NotContains(t, price, "never-store")
	require.NoError(t, common.UnmarshalJsonStr(price, &snap))
	b.Attempts[0].Price = price
	return b, r, info, snap
}
func TestSeatUsageSearchDeclarationAndHistoricalPrice(t *testing.T) {
	for _, typ := range []string{"web_search", "web_search_preview"} {
		t.Run(typ, func(t *testing.T) {
			b, r, _, snap := searchFixture(t, typ)
			require.False(t, snap.ExtraMeters)
			require.NotNil(t, snap.WebSearch)
			require.NotNil(t, snap.WebSearch.Price)
			require.Equal(t, operation_setting.GetToolPriceForModel(dto.BuildInToolWebSearchPreview, "original"), *snap.WebSearch.Price)
			require.Equal(t, "pending", evaluateV1(b, r).Disposition, "legacy receipt did not attest zero calls")
			calls, done := int64(0), int64(0)
			u := r.Parts[0].Usage
			u.WebSearchCalls, u.WebSearchDoneCalls = &calls, &done
			d := evaluateV1(b, r)
			require.Equal(t, model.WalletSettled, d.Disposition)
			require.Equal(t, 114, d.Entry.Quota)
			calls = 1
			require.Equal(t, "pending", evaluateV1(b, r).Disposition, "no priced done event")
			done = 1
			if typ == "web_search" {
				require.Equal(t, "pending", evaluateV1(b, r).Disposition, "no confirmed preview meter")
			}
			free := 0.0
			snap.WebSearch.Price = &free
			raw, e := common.Marshal(snap)
			require.NoError(t, e)
			b.Attempts[0].Price = string(raw)
			d = evaluateV1(b, r)
			require.Equal(t, model.WalletSettled, d.Disposition)
			require.Equal(t, 114, d.Entry.Quota)
			u.WebSearchCalls, u.WebSearchDoneCalls = nil, nil
			require.Equal(t, 114, evaluateV1(b, r).Entry.Quota)
			u.WebSearchCalls = &calls
			for _, v := range []int64{-1, 4097} {
				calls = v
				require.Equal(t, "pending", evaluateV1(b, r).Disposition)
			}
		})
	}
}
func TestSeatUsageSearchSurchargeMatchesOrdinarySettlement(t *testing.T) {
	b, r, info, snap := searchFixture(t, dto.BuildInToolWebSearchPreview)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	tokenUsage := &dto.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}
	tokenUsage.PromptTokensDetails.CachedTokens = 2
	calls := int64(2)
	u := r.Parts[0].Usage
	u.WebSearchCalls = &calls
	u.WebSearchDoneCalls = &calls
	info.BuiltInTools[dto.BuildInToolWebSearchPreview].CallCount = 2
	actual := calculateTextQuotaSummary(c, info, tokenUsage)
	decision := evaluateV1(b, r)
	require.Equal(t, model.WalletSettled, decision.Disposition)
	require.Equal(t, actual.Quota, decision.Entry.Quota)
	require.NotZero(t, actual.WebSearchCallCount)
	require.Contains(t, decision.Entry.Other, "web_search_call_count")
	expr := `tier("one", p*8+cr*0.5+c*2)`
	tier := &billingexpr.BillingSnapshot{BillingMode: "tiered_expr", ModelName: "original", ExprString: expr, ExprHash: billingexpr.ExprHashString(expr), GroupRatio: 2, QuotaPerUnit: 500000, ExprVersion: 1}
	snap.Tier = tier
	info.TieredBillingSnapshot = tier
	data, err := common.Marshal(snap)
	require.NoError(t, err)
	b.Attempts[0].Price = string(data)
	params := BuildTieredTokenParams(tokenUsage, false, billingexpr.UsedVars(expr))
	tiered, err := billingexpr.ComputeTieredQuotaWithRequest(tier, params, *info.BillingRequestInput)
	require.NoError(t, err)
	want := composeTieredTextQuota(info, actual, tiered.ActualQuotaAfterGroup, &tiered)
	decision = evaluateV1(b, r)
	require.Equal(t, model.WalletSettled, decision.Disposition)
	require.Equal(t, want, decision.Entry.Quota)
	// A nonstream tools array cannot prove chargeable call count.
	snap.WebSearch.StreamPreview = false
	data, err = common.Marshal(snap)
	require.NoError(t, err)
	b.Attempts[0].Price = string(data)
	require.Equal(t, "pending", evaluateV1(b, r).Disposition)
}
func TestSeatUsageConfirmedAliases(t *testing.T) {
	for _, x := range []struct {
		route, requested, effective, returned string
		ok                                    bool
	}{
		{"alias", "alias", "gpt-6.2-sol", "gpt-6.2-sol", true},
		{"alias", "alias", "gpt-6.2-sol", "gpt-6.2-sol-2026-12-01", true},
		{"alias", "alias", "gpt-6.2-sol", "gpt-6.3-astra", false},
		{"model", "alias", "gpt-6.2-sol", "gpt-6.2-sol", false},
		{"alias", "alias", "", "gpt-6.2-sol", false},
		{"gpt-6.2-sol-latest", "gpt-6.2-sol-latest", "", "gpt-6.2-sol", true},
		{"model", "model", "", "model-2026-13-12", false},
		{"model", "model", "", "model-pro", false},
		{"model", "", "", "model", true},
	} {
		b, r := usageV1(t)
		b.Attempts[0].UpstreamModel = x.route
		p := &r.Parts[0]
		p.RequestedModel = x.requested
		p.EffectiveModel = x.effective
		p.Model = x.returned
		result := evaluateV1(b, r)
		require.Equal(t, x.ok, result.Disposition == model.WalletSettled)
		if x.ok {
			require.Equal(t, "original", result.Entry.ModelName)
			require.Equal(t, 114, result.Entry.Quota)
		}
	}
	b, r := usageV1(t)
	b.Attempts[0].Protocol = "compact"
	b.Attempts[0].UpstreamModel = "model-openai-compact"
	require.True(t, usageModelMatches(b.Attempts[0], c2Part{RequestedModel: "model", Model: "model"}))
	r.Parts[0].Usage.WebSearchCalls = new(int64)
	*r.Parts[0].Usage.WebSearchCalls = 1
	b, _ = usageV1(t)
	require.Equal(t, "pending", evaluateV1(b, r).Disposition)
}
