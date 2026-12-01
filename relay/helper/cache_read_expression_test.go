package helper

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/internal/cachepolicy"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/gin-gonic/gin"
	"net/http/httptest"
	"testing"
)

func TestCacheReadPriceFrozenExpression(t *testing.T) {
	base := `len <= 272000 ? tier("s",p*8+cr*0.4+cc*10+c*40) : tier("l",p*16+cr*0.8+cc*20+c*60)`
	for _, v := range []struct {
		length float64
		want   float64
	}{{272000, 8 + 0.8*100 + 10 + 40}, {272001, 16 + 1.6*100 + 20 + 60}} {
		expr, err := cachepolicy.AdjustExpression(base, 2)
		if err != nil {
			t.Fatal(err)
		}
		cost, _, err := billingexpr.RunExpr(expr, billingexpr.TokenParams{P: 1, C: 1, CC: 1, CR: 100, Len: v.length})
		if err != nil || cost != v.want {
			t.Fatalf("%s %v %v", expr, cost, err)
		}
	}
	if _, err := cachepolicy.AdjustExpression("cr * cr", 2); err == nil {
		t.Fatal("unsafe nonlinear form accepted")
	}
}

func TestCacheReadScopeChangeRestoresFrozenBase(t *testing.T) {
	const m = "gpt-6.2-astra"
	const base = `len <= 272000 ? tier("s", p*8+cr*0.4+c*40) : tier("l", p*16+cr*0.8+c*60)`
	helperCarpoolPolicy(t, []string{"carpool-A"}, map[string]float64{m: 1.35})
	common.OptionMapRWMutex.Lock()
	old, exists := common.OptionMap[billing_setting.CacheReadOption]
	common.OptionMap[billing_setting.CacheReadOption] = `{"version":1,"revision":1,"scope":["carpool-A"],"factors":{"gpt-6.2-astra":2}}`
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		common.OptionMapRWMutex.Lock()
		if exists {
			common.OptionMap[billing_setting.CacheReadOption] = old
		} else {
			delete(common.OptionMap, billing_setting.CacheReadOption)
		}
		common.OptionMapRWMutex.Unlock()
		helperCarpoolPolicy(t, []string{}, map[string]float64{})
	})
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	info := &relaycommon.RelayInfo{UsingGroup: "carpool-A", UserGroup: "regular", OriginModelName: m}
	g := HandleGroupRatio(ctx, info)
	if g.Carpool == nil || g.Carpool.CacheReadMultiplier != 2 {
		t.Fatal("missing frozen factor")
	}
	adjusted, err := cachepolicy.AdjustExpression(base, 2)
	if err != nil {
		t.Fatal(err)
	}
	info.TieredBillingSnapshot = &billingexpr.BillingSnapshot{CacheReadBaseExpr: base, ExprString: adjusted}
	common.OptionMapRWMutex.Lock()
	common.OptionMap[billing_setting.CacheReadOption] = `{"version":1,"revision":2,"scope":["carpool-A"],"factors":{"gpt-6.2-astra":3}}`
	common.OptionMapRWMutex.Unlock()
	if got := HandleGroupRatio(ctx, info); got.Carpool.CacheReadMultiplier != 2 {
		t.Fatal("inflight request repriced")
	}
	ctx.Set("auto_group", "regular")
	g = HandleGroupRatio(ctx, info)
	if g.Carpool != nil || info.TieredBillingSnapshot.ExprString != base {
		t.Fatal("cached group price leaked to regular user")
	}
}
