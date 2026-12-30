package service

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"testing"
)

func TestSeatUsageStaticDeclarations(t *testing.T) {
	for _, tc := range []struct {
		name, tools string
		extra       bool
	}{
		{"web_search", `[{"type":"web_search"}]`, false},
		{"preview", `[{"type":"web_search_preview"}]`, false},
		{"shell", `[{"type":"shell"}]`, false},
		{"patch", `[{"type":"apply_patch"}]`, false},
		{"cli", `[{"type":"web_search"},{"type":"shell","environment":{"type":"local"}},{"type":"apply_patch"},{"type":"function"},{"type":"custom"},{"type":"local_shell"}]`, false},
		{"hosted", `[{"type":"shell","environment":{"type":"container_auto"}}]`, true},
		{"other", `[{"type":"file_search"}]`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := &relaycommon.RelayInfo{OriginModelName: "gpt-6.2-sol", BillingRequestInput: &billingexpr.RequestInput{Body: []byte(`{"tools":` + tc.tools + `}`)}}
			raw, err := freezeUsagePrice(info, false)
			if err != nil {
				t.Fatal(err)
			}
			var price frozenUsagePrice
			if err = common.UnmarshalJsonStr(raw, &price); err != nil {
				t.Fatal(err)
			}
			if price.ExtraMeters != tc.extra {
				t.Fatalf("ExtraMeters=%t", price.ExtraMeters)
			}
		})
	}
}
