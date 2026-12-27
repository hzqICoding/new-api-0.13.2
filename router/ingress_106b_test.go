package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

var ingressFixtureSequence atomic.Uint32

func ingressRouter(t *testing.T, burst string) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	t.Setenv("NEWAPI_HEALTH_CHECK_CODEX", "false")
	t.Setenv("NEWAPI_HEALTH_TRUSTED_PEERS", "")
	t.Setenv("NEWAPI_HEALTH_PROBE_TOKEN", "")
	t.Setenv("NEWAPI_AUTH_TOTAL_RPM", "1")
	t.Setenv("NEWAPI_AUTH_TOTAL_BURST", burst)
	on, num, duration := common.GlobalApiRateLimitEnable, common.GlobalApiRateLimitNum, common.GlobalApiRateLimitDuration
	ts, ct, rd, pwd := common.TurnstileCheckEnabled, common.CriticalRateLimitEnable, common.RedisEnabled, common.PasswordLoginEnabled
	t.Cleanup(func() {
		common.GlobalApiRateLimitEnable, common.GlobalApiRateLimitNum, common.GlobalApiRateLimitDuration = on, num, duration
		common.TurnstileCheckEnabled, common.CriticalRateLimitEnable, common.RedisEnabled, common.PasswordLoginEnabled = ts, ct, rd, pwd
	})
	common.GlobalApiRateLimitEnable, common.GlobalApiRateLimitNum, common.GlobalApiRateLimitDuration = true, 1, 180
	common.TurnstileCheckEnabled, common.CriticalRateLimitEnable, common.RedisEnabled, common.PasswordLoginEnabled = true, true, false, true
	g := gin.New()
	require.NoError(t, middleware.ConfigureTrustedProxies(g, "192.0.2.5"))
	g.Use(sessions.Sessions("session", cookie.NewStore([]byte("ingress-router-isolated-fixture-106"))))
	g.GET("/fixture", func(c *gin.Context) {
		s := sessions.Default(c)
		s.Set("turnstile", true)
		require.NoError(t, s.Save())
		c.Status(204)
	})
	SetHealthRouter(g)
	SetApiRouter(g)
	SetRelayRouter(g)
	g.NoRoute(func(c *gin.Context) { c.Data(200, "text/html", []byte("fixture-spa")) })
	return g
}

func ingressRequest(g *gin.Engine, peer, method, path, body string, verified *http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.RemoteAddr = peer
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Real-IP", "127.0.0.1")
	r.Header.Set("X-Forwarded-For", "127.0.0.1")
	if verified != nil {
		r.AddCookie(verified)
	}
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w
}

func nextIngressFixture() string {
	return fmt.Sprintf("[2001:db8:106::%x]:5252", ingressFixtureSequence.Add(1))
}

func TestIngressOrderBeforeGlobalAndCritical(t *testing.T) {
	g := ingressRouter(t, "1")
	peer := nextIngressFixture()
	for _, route := range []struct{ method, path string }{
		{"POST", "/api/user/login"}, {"POST", "/api/user/register"}, {"GET", "/api/verification"}, {"GET", "/api/reset_password"},
	} {
		for _, q := range []string{"", "?turnstile=", "?turnstile=+%20", "?turnstile=&turnstile=present"} {
			w := ingressRequest(g, peer, route.method, route.path+q, "{}", nil)
			require.Equal(t, 200, w.Code)
			require.JSONEq(t, `{"success":false,"message":"Turnstile token 为空"}`, w.Body.String())
		}
	}
	// With a one-request global IP budget the first normal call must still pass.
	require.Equal(t, 200, ingressRequest(g, peer, "GET", "/api/notice", "", nil).Code)
	require.Equal(t, 429, ingressRequest(g, peer, "GET", "/api/notice", "", nil).Code)
	w := ingressRequest(g, nextIngressFixture(), "POST", "/api/user/login/2fa", "{}", nil)
	require.Equal(t, 200, w.Code)
	for _, p := range []string{"/api/user/passkey/login/begin", "/api/user/passkey/login/finish", "/api/user/login/2fa", "/api/user/register?turnstile=x"} {
		w = ingressRequest(g, nextIngressFixture(), "POST", p, "{}", nil)
		require.Equal(t, 429, w.Code)
		require.NotEmpty(t, w.Header().Get("Retry-After"))
	}
	// No key is supplied, so /v1 must reach the regular auth failure, never relay.
	require.Equal(t, 401, ingressRequest(g, peer, "POST", "/v1/responses", "{}", nil).Code)
}

func TestIngressNormalLoginAndTwoFA(t *testing.T) {
	require.NoError(t, i18n.Init())
	g := ingressRouter(t, "20")
	db, err := gorm.Open(sqlite.Open("file:"+t.TempDir()+"/auth.db"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	prev := model.DB
	model.DB = db
	t.Cleanup(func() { model.DB = prev; _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.TwoFA{}))
	password, err := common.Password2Hash("fixture-only")
	require.NoError(t, err)
	u := model.User{Username: "local-fixture", Password: password, Status: common.UserStatusEnabled, Group: "default", AffCode: "fixture"}
	require.NoError(t, db.Create(&u).Error)
	session := ingressRequest(g, nextIngressFixture(), "GET", "/fixture", "", nil).Result().Cookies()[0]
	login := func() *httptest.ResponseRecorder {
		return ingressRequest(g, nextIngressFixture(), "POST", "/api/user/login", `{"username":"local-fixture","password":"fixture-only"}`, session)
	}
	w := login()
	require.Equal(t, 200, w.Code)
	require.Contains(t, w.Body.String(), `"success":true`)
	require.NotEmpty(t, w.Result().Cookies())
	require.NotContains(t, w.Body.String(), "fixture-only")
	require.NoError(t, db.Create(&model.TwoFA{UserId: u.Id, IsEnabled: true}).Error)
	w = login()
	require.Equal(t, 200, w.Code)
	require.Contains(t, w.Body.String(), `"require_2fa":true`)
	require.NotEmpty(t, w.Result().Cookies())
}

func TestHealthRouterBypassesSPAAndAuth(t *testing.T) {
	g := ingressRouter(t, "1")
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/livez", 200}, {"HEAD", "/livez", 200}, {"POST", "/readyz", 405}, {"HEAD", "/readyz", 403}, {"GET", "/readyz", 403},
	} {
		w := ingressRequest(g, "192.0.2.5:5252", tc.method, tc.path, "", nil)
		require.Equal(t, tc.want, w.Code)
		require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		require.Contains(t, w.Header().Get("Content-Type"), "application/json")
		if tc.method == "HEAD" {
			require.Zero(t, w.Body.Len())
		} else {
			require.Contains(t, w.Body.String(), `"service":"new-api"`)
		}
	}
}
