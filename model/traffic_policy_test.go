package model

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestTrafficIsolation(t *testing.T) {
	resetFixture(t)
	require.NoError(t, DB.AutoMigrate(&Option{}))
	old := common.OptionMap
	common.OptionMap = map[string]string{}
	saved := setting.ModelRequestRateLimitGroup2JSONString()
	enabled := setting.ModelRequestRateLimitEnabled
	setting.ModelRequestRateLimitEnabled = true
	prev := personalLimits.Load()
	defer func() {
		personalLimits.Store(prev)
		common.OptionMap = old
		setting.ModelRequestRateLimitEnabled = enabled
		setting.UpdateModelRequestRateLimitGroupByJSONString(saved)
	}()
	original := map[string][2]int{"GPT-fix": {5, 2}, "GPT-plus/team": {0, 8}, "Claude Code-max": {4, 3}, "default": {1, 1}}
	raw, _ := common.Marshal(original)
	require.NoError(t, DB.Create(&Option{Key: rateGroupsKey, Value: string(raw)}).Error)
	for _, on := range []bool{true, false} {
		p := PersonalRPM{&on, 12, map[string][]int{"cptm-x": {6, 6}, "carpool-a": {8, 8}}, map[int]int{42: 9}}
		b := CancelBudget{true, 560, 5, 12, 4000, 5000}
		require.NoError(t, ApplyTraffic(t.Context(), &p, &b, nil))
		require.Equal(t, b, CurrentCancelBudget(CancelBudget{Enabled: true}))
		require.True(t, setting.ModelRequestRateLimitEnabled)
		require.False(t, CurrentCancelBudget(CancelBudget{}).Enabled)
		personalLimits.Store(nil)
		require.NoError(t, updateOptionMap(rpmKey, common.OptionMap[rpmKey]))
		var row Option
		require.NoError(t, DB.Where(&Option{Key: rateGroupsKey}).First(&row).Error)
		require.Equal(t, row.Value, common.OptionMap[rateGroupsKey])
		var got map[string][2]int
		require.NoError(t, common.UnmarshalJsonStr(row.Value, &got))
		require.Equal(t, on, got["cptm-x"] == [2]int{6, 6})
		delete(got, "cptm-x")
		delete(got, "carpool-a")
		require.Equal(t, original, got)
		a, _, ok := ManagedRPM("carpool-a", 42)
		require.True(t, ok)
		require.Equal(t, on, a == 9)
	}
}
