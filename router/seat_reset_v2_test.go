package router

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestSeatResetV2AdminRoute(t *testing.T) {
	t.Setenv("NEWAPI_SEAT_RESET_V2_ACTOR", "2")
	t.Setenv("NEWAPI_SEAT_RESET_V2_USERS", "")
	t.Setenv("LOG_SQL_DSN", "")
	db, e := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, e)
	pool, e := db.DB()
	require.NoError(t, e)
	pool.SetMaxOpenConns(1)
	prior, logs, redis := model.DB, model.LOG_DB, common.RedisEnabled
	model.DB, model.LOG_DB, common.RedisEnabled = db, db, false
	t.Cleanup(func() { model.DB, model.LOG_DB, common.RedisEnabled = prior, logs, redis; _ = pool.Close() })
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.AdminQuotaResetOperation{}))
	require.NoError(t, model.MigrateSeatResetV2(db))
	key := "fixture-admin"
	actor := model.User{Id: 2, Username: "fixture", Role: common.RoleAdminUser, AccessToken: &key, Status: common.UserStatusEnabled, AffCode: "a"}
	require.NoError(t, db.Create(&actor).Error)
	seat := model.User{Id: 8, Username: "seat", Quota: 456, Role: common.RoleCommonUser, Status: common.UserStatusDisabled, Group: "cptm-new", AffCode: "b"}
	require.NoError(t, db.Create(&seat).Error)
	r := gin.New()
	r.Use(sessions.Sessions("seat-reset-v2-test", cookie.NewStore([]byte("01234567890123456789012345678901"))))
	SetApiRouter(r)
	in := model.SeatResetIntent{ID: strings.Repeat("a", 32), BusinessKey: strings.Repeat("b", 64), Binding: strings.Repeat("c", 64), ExpectedGroup: "cptm-prior", ActorID: 2, TargetID: 8, ExpiresAt: time.Now().Unix() - 300, State: "applied", BeforeQuota: -1, Quota: 499, DeltaQuota: 500, CeilingQuota: 500, LogID: 4294967300, BoundaryLogID: 4294967299}
	body := fmt.Sprintf(`{"operation_id":%q,"business_key":%q,"binding":%q,"expected_group":%q,"expires_at":%d}`, in.ID, in.BusinessKey, in.Binding, in.ExpectedGroup, in.ExpiresAt)
	call := func(action string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/api/user/8/quota/reset-v2/"+action, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("New-Api-User", "2")
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	require.Equal(t, 503, call("prepare").Code)
	require.Contains(t, call("receipt").Body.String(), `"state":"missing"`)
	in.ActiveBusinessKey = &in.BusinessKey
	require.NoError(t, db.Create(&in).Error)
	w := call("receipt")
	require.Equal(t, 200, w.Code)
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	var out struct {
		Success bool
		Data    model.SeatResetResult
	}
	require.NoError(t, common.Unmarshal(w.Body.Bytes(), &out))
	require.True(t, out.Success)
	require.Equal(t, "applied", out.Data.State)
	require.EqualValues(t, 456, out.Data.CurrentQuota)
	require.EqualValues(t, 499, out.Data.Quota)
	require.Equal(t, in.BoundaryLogID, out.Data.BoundaryLogID)
	require.Empty(t, out.Data.ExecutionToken)
}
