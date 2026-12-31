package middleware

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/internal/seatpace"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
)

const pacingTag = "[seat_pacing]"

var relayPacer = seatpace.Default
var pacingSamples [5]atomic.Uint64

func StartSeatPacing(ctx context.Context) {
	path := os.Getenv(seatpace.ConfigEnv)
	if path == "" {
		common.OptionMapRWMutex.RLock()
		saved := common.OptionMap[model.SeatPacingKey]
		common.OptionMapRWMutex.RUnlock()
		if saved != "" && relayPacer.Configure([]byte(saved)) != nil {
			logger.LogWarn(ctx, pacingTag+" event=invalid_saved_policy mode=off")
		}
		return
	}
	go relayPacer.Run(ctx, path, func(mode string, invalid bool) {
		if invalid {
			logger.LogWarn(ctx, pacingTag+" event=config_invalid mode=off")
			return
		}
		logger.LogInfo(ctx, pacingTag+" event=config_loaded mode="+mode)
	})
}

// Exclude reads (including fetch requests implemented as POST) and
// unimplemented routes. Body admission stays scoped to text generation.
func billableRelay(c *gin.Context) bool {
	path := c.FullPath()
	if c.Request.Method == http.MethodGet {
		return path == "/v1/realtime"
	}
	if c.Request.Method != http.MethodPost {
		return false
	}
	switch path {
	case "/v1/files", "/v1/images/variations", "/v1/fine-tunes", "/v1/fine-tunes/:id/cancel", "/suno/fetch":
		return false
	case "/jimeng/":
		return c.Query("Action") != "CVSync2AsyncGetResult"
	}
	return !strings.HasSuffix(path, "/task/list-by-condition")
}

// Task routes historically use TokenAuth directly. Only selected submissions
// join the seat pipeline. Fetches, other groups and disabled pacing keep
// their previous admission and rate policy.
func TaskSeatAdmission() gin.HandlerFunc {
	return func(c *gin.Context) {
		if raw, ok := c.Get(pendingRelayIdentityKey); ok {
			sharedCarpoolLimiter.jointRelayAdmission(c, nil, raw.(*relayIdentity), false)
			return
		}
		c.Next()
	}
}

func SelectedSeatRPM() gin.HandlerFunc {
	rpm := ModelRequestRateLimit()
	return func(c *gin.Context) {
		if d, ok := pacingDecision(c); ok && d.Enforced {
			rpm(c)
			return
		}
		c.Next()
	}
}

func pacingDecision(c *gin.Context) (seatpace.Decision, bool) {
	v, _ := c.Get(seatpace.ContextKey)
	d, ok := v.(seatpace.Decision)
	return d, ok
}

func (id *relayIdentity) pacingGroup() string {
	if id.token != nil {
		return id.usingGroup
	}
	return id.user.Group
}

func beginPacedExecution(c *gin.Context) func() {
	if _, ok := pacingDecision(c); !ok {
		return func() {}
	}
	return relayPacer.Begin(c.GetInt("id"), c.GetString("seat_pacing_group"))
}

func paceRelay(c *gin.Context, id *relayIdentity) bool {
	user, group := id.user.Id, id.pacingGroup()
	if !model.IsCarpoolSeatGroup(group) || !relayPacer.Targets(user, group) {
		return true
	}
	d, err := relayPacer.Wait(c.Request.Context(), user, group)
	event := "decision"
	if errors.Is(err, seatpace.ErrFull) {
		event = "queue_full"
	} else if err != nil {
		event = "cancelled"
	}
	sample := d.Tier
	if event == "queue_full" {
		sample = 3
	} else if event == "cancelled" {
		sample = 4
	}
	if sample > 0 && pacingSamples[sample].Add(1)%32 == 1 {
		msg := fmt.Sprintf("%s event=%s user_id=%d tier=%d enforced=%t streak_m=%d req_1h=%d req_2h=%d busy_2h_m=%d would_sleep_ms=%d actual_sleep_ms=%d capped=%t",
			pacingTag, event, user, d.Tier, d.Enforced, d.Streak, d.Hour, d.TwoHours, d.BusyMinutes, d.WouldMS, d.ActualMS, d.Capped)
		if errors.Is(err, seatpace.ErrFull) {
			logger.LogWarn(c, msg)
		} else {
			logger.LogInfo(c, msg)
		}
	}
	if err != nil || c.Request.Context().Err() != nil {
		if errors.Is(err, seatpace.ErrFull) && c.Request.Context().Err() == nil {
			c.Header("Retry-After", "1")
			abortWithOpenAiMessage(c, http.StatusTooManyRequests, "请求过于频繁，请稍后重试", types.ErrorCode("seat_pacing_busy"))
		} else {
			c.Abort()
		}
		return false
	}
	c.Set("seat_pacing_group", group)
	c.Set(seatpace.ContextKey, d)
	return true
}
