package billing_setting

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/internal/cachepolicy"
	"sync"
)

const CacheReadOption = "CarpoolCacheReadPolicyV1"

var cacheRead struct {
	sync.Mutex
	raw    string
	policy cachepolicy.Policy
}

func CacheReadPolicy() cachepolicy.Policy {
	cacheRead.Lock()
	defer cacheRead.Unlock()
	common.OptionMapRWMutex.RLock()
	raw := common.OptionMap[CacheReadOption]
	common.OptionMapRWMutex.RUnlock()
	if raw != cacheRead.raw || cacheRead.policy.Version == 0 {
		if raw == "" {
			cacheRead.policy = cachepolicy.Empty()
		} else {
			var p cachepolicy.Policy
			if common.UnmarshalJsonStr(raw, &p) == nil && p.Validate() == nil {
				cacheRead.policy = p
			}
		}
		cacheRead.raw = raw
	}
	return cacheRead.policy
}
