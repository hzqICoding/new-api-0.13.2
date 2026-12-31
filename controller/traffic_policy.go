package controller

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/internal/seatpace"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"io"
	"net/http"
)

func CarpoolTrafficPolicy(c *gin.Context) {
	var r struct {
		Pace  *seatpace.Config   `json:"seat_pacing"`
		RPM   *model.PersonalRPM `json:"personal_rpm"`
		Guard *struct {
			Single int64 `json:"max_single_tokens"`
			Hour   int   `json:"max_hourly_count"`
			Day    int   `json:"max_daily_count"`
			HT     int64 `json:"max_hourly_tokens"`
			DT     int64 `json:"max_daily_tokens"`
		} `json:"cancel_guard"`
	}
	data, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20))
	if err != nil || common.UnmarshalStrict(data, &r) != nil || r.Pace == nil && r.RPM == nil && r.Guard == nil || r.RPM != nil && !r.RPM.Valid() {
		c.AbortWithStatus(400)
		return
	}
	var b *model.CancelBudget
	if g := r.Guard; g != nil {
		b = &model.CancelBudget{Enabled: true, MaxTokens: g.Single, HourCount: g.Hour, DayCount: g.Day, HourTokens: g.HT, DayTokens: g.DT}
		if !b.Valid() {
			c.AbortWithStatus(400)
			return
		}
	}
	var pacing []byte
	if r.Pace != nil {
		pacing, err = seatpace.Encoded(*r.Pace)
		if err != nil {
			c.AbortWithStatus(400)
			return
		}
	}
	ctx := c.Request.Context()
	if err = seatpace.Apply(pacing, func() error { return model.ApplyTraffic(ctx, r.RPM, b, pacing) }); err != nil {
		logger.LogError(ctx, "[traffic_policy] event=write_failed")
		c.AbortWithStatus(500)
		return
	}
	logger.LogInfo(ctx, "[traffic_policy] event=applied")
	c.JSON(200, gin.H{"success": true, "data": gin.H{"applied": true}})
}
