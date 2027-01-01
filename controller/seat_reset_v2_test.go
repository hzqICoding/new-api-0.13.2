package controller

import (
	"fmt"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSeatResetV2StrictContract(t *testing.T) {
	base := fmt.Sprintf(`{"operation_id":%q,"business_key":%q,"expected_group":"cptm-a","binding":%q,"expires_at":1800000000`, strings.Repeat("1", 32), strings.Repeat("b", 64), strings.Repeat("f", 64))
	lease := fmt.Sprintf(`,"lease_id":%q`, strings.Repeat("c", 32))
	apply := lease + fmt.Sprintf(`,"execution_token":%q,"delta_quota":500,"ceiling_quota":500,"expected_quota":-1,"log_id":4294967299`, strings.Repeat("2", 64))
	for _, tc := range []struct {
		action, extra string
		valid         bool
	}{
		{"rollover", `,"cycle_start":1799395200,"window_seconds":604800,"ceiling_quota":260000000`, true},
		{"rollover", "", false}, {"rollover", apply, false},
		{"rollover", `,"cycle_start":1,"window_seconds":0,"ceiling_quota":260000000`, false},
		{"prepare", "", true}, {"prepare", `,"cycle_start":1`, true}, {"receipt", "", true},
		{"cancel", "", true}, {"release", lease, true}, {"apply", apply, true},
		{"apply", "", false}, {"apply", apply + `,"delta_quota":100`, false},
		{"receipt", lease, false}, {"prepare", `,"cycle_start":null`, false},
		{"apply", strings.Replace(apply, "4294967299", "9223372036854775808", 1), false},
		{"prepare", `,"expires_at":1900000000`, false}, {"prepare", `,"untrusted":0`, false},
		{"release", "", false}, {"cancel", apply, false}, {"other", "", false},
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/", strings.NewReader(base+tc.extra+"}"))
		var in model.SeatResetRequest
		require.Equal(t, tc.valid, parseResetV2(c, tc.action, &in))
		if tc.valid && tc.action == "apply" {
			require.EqualValues(t, 4294967299, in.LogID)
			require.EqualValues(t, -1, in.ExpectedQuota)
		}
	}
}
