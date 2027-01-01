package controller

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
)

func AdminSeatCredit(c *gin.Context) { seatCredit(c, false, false) }

func AdminApplySeatCredit(c *gin.Context) { seatCredit(c, true, false) }

func AdminCancelSeatCredit(c *gin.Context) { seatCredit(c, true, true) }

func seatCredit(c *gin.Context, windowAware, cancel bool) {
	if windowAware && !model.ResetV2Actor(c.GetInt("id")) || !c.GetBool("use_access_token") || len(c.Request.Header.Values("Authorization")) != 1 {
		adminResourceError(c, http.StatusForbidden, "service_auth_required")
		return
	}
	var in model.SeatCreditInput
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 || c.ShouldBindJSON(&in) != nil || !adminOperationPattern.MatchString(in.OperationID) || !in.Valid() || (in.ValidUntil > 0) != windowAware {
		adminResourceError(c, http.StatusBadRequest, "invalid_request")
		return
	}
	result, err := model.ApplySeatCredit(c.Request.Context(), id, c.GetInt("id"), c.GetInt("role"), in, cancel)
	if errors.Is(err, model.ErrAdminResourceConflict) {
		adminResourceError(c, http.StatusConflict, "credit_conflict")
		return
	}
	if err != nil {
		adminResourceError(c, http.StatusServiceUnavailable, "credit_unavailable")
		return
	}
	result.OperationID = in.OperationID
	adminResourceResult(c, result)
}

func AdminCreditGeneration(c *gin.Context) {
	if !model.ResetV2Actor(c.GetInt("id")) || !c.GetBool("use_access_token") || len(c.Request.Header.Values("Authorization")) != 1 {
		adminResourceError(c, http.StatusForbidden, "service_auth_required")
		return
	}
	user, ok := adminTarget(c)
	if !ok {
		return
	}
	if !model.IsCarpoolSeatGroup(user.Group) {
		adminResourceError(c, 409, "credit_conflict")
		return
	}
	version, err := model.SeatCreditGeneration(c.Request.Context(), user.Id)
	if err != nil {
		adminResourceError(c, 503, "credit_unavailable")
		return
	}
	adminResourceResult(c, gin.H{"generation": version})
}
