package controller

import (
	"net/http"
	"strconv"

	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
)

func AdminPutSeatAccess(c *gin.Context) {
	if !c.GetBool("use_access_token") || len(c.Request.Header.Values("Authorization")) != 1 || !model.ResetV2Actor(c.GetInt("id")) {
		adminResourceError(c, http.StatusForbidden, "service_auth_required")
		return
	}
	var req struct {
		Sequence       int64  `json:"sequence"`
		SeatID         int64  `json:"seat_id"`
		ExpectedGroup  string `json:"expected_group"`
		Revision       *int64 `json:"revision"`
		EffectiveUntil *int64 `json:"effective_until"`
		Enabled        *bool  `json:"enabled"`
	}
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 || c.ShouldBindJSON(&req) != nil || req.Revision == nil || req.EffectiveUntil == nil || req.Enabled == nil {
		adminResourceError(c, http.StatusBadRequest, "invalid_request")
		return
	}
	in := model.SeatAccessInput{Sequence: req.Sequence, SeatID: req.SeatID, ExpectedGroup: req.ExpectedGroup, Revision: *req.Revision, EffectiveUntil: *req.EffectiveUntil, Enabled: *req.Enabled}
	if !in.Valid() {
		adminResourceError(c, http.StatusBadRequest, "invalid_request")
		return
	}
	out, err := model.PutSeatAccess(c.Request.Context(), id, c.GetInt("id"), c.GetInt("role"), in)
	if err != nil {
		adminResourceDBError(c, err)
		return
	}
	adminResourceResult(c, out)
}
