package setting

import (
	"sync"
	"testing"
)

func TestTrafficRatePublication(t *testing.T) {
	old := ModelRequestRateLimitGroup2JSONString()
	defer UpdateModelRequestRateLimitGroupByJSONString(old)
	const policy = `{"default":[1,1],"GPT-fix":[0,5],"cptm-seat":[3,3]}`
	if err := UpdateModelRequestRateLimitGroupByJSONString(policy); err != nil {
		t.Fatal(err)
	}
	if err := UpdateModelRequestRateLimitGroupByJSONString("{"); err == nil {
		t.Fatal("invalid JSON")
	}
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Go(func() {
			for j := 0; j < 200; j++ {
				if err := UpdateModelRequestRateLimitGroupByJSONString(policy); err != nil {
					t.Error(err)
				}
				if a, b, ok := GetGroupRateLimit("GPT-fix"); !ok || a != 0 || b != 5 {
					t.Error("lost unrelated group")
					return
				}
			}
		})
	}
	wg.Wait()
}
