package controller

import (
	"encoding/json"
	"io"
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
)

func AdminSeatTransfer(c *gin.Context) {
	const maxBody = 32 * 1024
	target, err := strconv.Atoi(c.Param("id"))
	if err != nil || target <= 0 {
		adminResourceError(c, 400, "invalid_target")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(c.Request.Body, maxBody+1))
	var fields map[string]json.RawMessage
	var in model.SeatTransferInput
	if err != nil || len(raw) > maxBody || common.Unmarshal(raw, &fields) != nil ||
		common.Unmarshal(raw, &in) != nil || !adminOperationPattern.MatchString(in.OperationID) || !in.Valid() {
		adminResourceError(c, 400, "invalid_request")
		return
	}
	expected := 3
	if in.Action == "prepare" {
		expected = 5
		if in.CeilingQuota != nil {
			expected++
		}
		if !ratio_setting.ContainsGroupRatio(in.TargetGroup) {
			adminResourceError(c, 400, "invalid_group")
			return
		}
	}
	if len(fields) != expected {
		adminResourceError(c, 400, "invalid_request")
		return
	}
	result, err := model.AdminSeatTransfer(target, c.GetInt("id"), c.GetInt("role"), in)
	if err != nil {
		adminResourceDBError(c, err)
		return
	}
	adminResourceResult(c, result)
}
