package controller

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestAdminSeatTransferHTTP(t *testing.T) {
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	oldDB, oldMaster, oldRedis := model.DB, common.IsMasterNode, common.RedisEnabled
	oldRatios := ratio_setting.GroupRatio2JSONString()
	t.Cleanup(func() {
		model.DB, common.IsMasterNode, common.RedisEnabled = oldDB, oldMaster, oldRedis
		_ = ratio_setting.UpdateGroupRatioByJSONString(oldRatios)
		_ = sqlDB.Close()
	})
	model.DB, common.IsMasterNode, common.RedisEnabled = db, true, false
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"carpool-source":1,"cptm-dest":1}`))
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.Task{}, &model.Midjourney{}, &model.SeatTransferOperation{}))
	require.NoError(t, db.Create(&model.User{Id: 8, Username: "seat", AffCode: "seat", Group: "carpool-source", Quota: 250}).Error)
	require.NoError(t, db.Create(&model.User{Id: 9, Username: "admin", AffCode: "admin", Group: "carpool-source", Role: common.RoleAdminUser}).Error)
	router := gin.New()
	router.POST("/api/user/:id/seat-transfer", func(c *gin.Context) {
		c.Set("id", 5)
		c.Set("role", common.RoleAdminUser)
		AdminSeatTransfer(c)
	})
	do := func(target, payload string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/user/"+target+"/seat-transfer", strings.NewReader(payload))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
	op := strings.Repeat("3", 32)
	prepare := `{"operation_id":"` + op + `","action":"prepare","source_group":"carpool-source","target_group":"cptm-dest","token_ids":[]}`
	missingQuota := `{"operation_id":"` + op + `","action":"commit"}`
	require.Equal(t, http.StatusBadRequest, do("8", missingQuota).Code)
	require.Equal(t, http.StatusBadRequest, do("8", strings.Replace(prepare, `"cptm-dest"`, `"cptm-unknown"`, 1)).Code)
	require.Equal(t, http.StatusConflict, do("9", prepare).Code)

	w := do("8", prepare)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	require.Contains(t, w.Body.String(), `"state":"prepared","tokens":[]`)
	commit := `{"operation_id":"` + op + `","action":"commit","ceiling_quota":0}`
	w = do("8", commit)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), `"state":"committed","tokens":[]`)
	var user model.User
	require.NoError(t, db.First(&user, 8).Error)
	require.Zero(t, user.Quota)
	require.Equal(t, "cptm-dest", user.Group)
}
