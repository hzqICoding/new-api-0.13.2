package middleware

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	passkeysvc "github.com/QuantumNous/new-api/service/passkey"
	"github.com/gin-contrib/sessions"
	"github.com/gin-contrib/sessions/cookie"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func authTestEngine(t *testing.T) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	prev, redis := common.TurnstileCheckEnabled, common.RedisEnabled
	api, n, d := common.GlobalApiRateLimitEnable, common.GlobalApiRateLimitNum, common.GlobalApiRateLimitDuration
	critical := common.CriticalRateLimitEnable
	common.TurnstileCheckEnabled, common.RedisEnabled = true, false
	common.GlobalApiRateLimitEnable, common.GlobalApiRateLimitNum, common.GlobalApiRateLimitDuration = true, 1800, 180
	common.CriticalRateLimitEnable = true
	t.Cleanup(func() {
		common.TurnstileCheckEnabled, common.RedisEnabled = prev, redis
		common.GlobalApiRateLimitEnable, common.GlobalApiRateLimitNum, common.GlobalApiRateLimitDuration = api, n, d
		common.CriticalRateLimitEnable = critical
	})
	g := gin.New()
	require.NoError(t, ConfigureTrustedProxies(g, "192.0.2.5"))
	g.Use(sessions.Sessions("session", cookie.NewStore([]byte("unit-test-only-cookie-signature-106b"))))
	return g
}

var authFixtureID atomic.Uint32

func authHTTP(g *gin.Engine, method, path string, session *http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	r.RemoteAddr = "192.0.2.5:8751"
	r.Header.Set("X-Real-IP", fmt.Sprintf("2001:db8:105::%x", authFixtureID.Add(1)))
	r.Header.Set("X-Forwarded-For", "203.0.113.12")
	if session != nil {
		r.AddCookie(session)
	}
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w
}

func TestAuthAdmissionChallengeParser(t *testing.T) {
	for in, want := range map[string]string{
		"": "", "email=somewhere": "", "turnstile": "", "turnstile=": "",
		"turnstile=%20%09+": "", "turnstile=%xx": "", "turnstile=;bad": "",
		"turnstile=&turnstile=second": "", "other=turnstile&turnstile=a%2Bb": "a+b",
		"%74urnstile=first&turnstile=second": "first", "Turnstile=wrong": "",
	} {
		require.Equal(t, want, challengeValue(in))
	}
	for _, raw := range []string{"", "email=someone&more=x", "turnstile="} {
		require.Zero(t, testing.AllocsPerRun(1000, func() {
			if challengeValue(raw) != "" {
				panic("unexpected challenge")
			}
		}))
	}
}

type challengeTestTransport func(*http.Request) (*http.Response, error)

func (f challengeTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAuthAdmissionVerificationAndSession(t *testing.T) {
	g := authTestEngine(t)
	var calls, accepted int
	fake := &http.Client{Transport: challengeTestTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		require.True(t, strings.HasPrefix(r.PostFormValue("remoteip"), "2001:db8:105::"))
		require.Equal(t, "challenges.cloudflare.com", r.URL.Host)
		_, deadline := r.Context().Deadline()
		require.True(t, deadline)
		if r.PostFormValue("response") == "offline" {
			return nil, fmt.Errorf("private-fixture-error")
		}
		body := `{"success":false}`
		if r.PostFormValue("response") == "verified+ok" {
			body = `{"success":true}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	g.GET("/session", func(c *gin.Context) {
		s := sessions.Default(c)
		s.Set("turnstile", false)
		require.NoError(t, s.Save())
		c.Status(204)
	})
	g.POST("/api/user/login", AuthAdmission(), GlobalAPIRateLimit(), CriticalRateLimit(), turnstileCheck(fake),
		func(c *gin.Context) { accepted++; c.Status(204) })
	post := func(query string, cookie *http.Cookie) *httptest.ResponseRecorder {
		return authHTTP(g, "POST", "/api/user/login"+query, cookie)
	}
	noProof := authHTTP(g, "GET", "/session", nil).Result().Cookies()[0]
	for _, cookie := range []*http.Cookie{nil, noProof, {Name: "session", Value: "forged"}} {
		w := post("", cookie)
		require.Equal(t, 200, w.Code)
		require.Equal(t, string(missingChallengeJSON), w.Body.String())
	}
	require.Zero(t, calls)
	require.Contains(t, post("?turnstile=invalid", nil).Body.String(), `"success":false`)
	require.NotContains(t, post("?turnstile=offline", nil).Body.String(), "private-fixture-error")
	require.Zero(t, accepted)
	w := post("?turnstile=verified%2Bok", nil)
	require.Equal(t, 204, w.Code)
	valid := w.Result().Cookies()[0]
	require.Equal(t, 204, post("", valid).Code)
	require.Equal(t, 3, calls)
	common.TurnstileCheckEnabled = false
	require.Equal(t, 204, post("", nil).Code)
	require.Equal(t, 3, accepted)
}

func TestAuthAdmissionProcessBudget(t *testing.T) {
	gate := newAuthGate(60, 4)
	now := time.Now()
	for i := 0; i < 3; i++ {
		require.True(t, gate.allow(now, false))
	}
	require.False(t, gate.allow(now, false))
	require.True(t, gate.allow(now, true))
	require.False(t, gate.allow(now, true))
	require.False(t, gate.allow(now.Add(-time.Hour), true))
	require.False(t, gate.allow(now.Add(time.Second), false))
	require.True(t, gate.allow(now.Add(2*time.Second), false))
	require.Equal(t, authRPMDefault, newAuthGate(-1, 0).rpm)
	require.Equal(t, authBurstDefault, newAuthGate(1, 9999999).burst)
}

func TestAuthAdmissionReserveAndIsolation(t *testing.T) {
	for _, tc := range []struct {
		path, key string
		value     any
	}{
		{"/api/user/login/2fa", "pending_user_id", 10},
		{"/api/user/passkey/login/finish", passkeysvc.LoginSessionKey, "pending"},
		{"/api/user/passkey/verify/finish", passkeysvc.VerifySessionKey, "pending"},
		{"/api/verify", "id", 10},
		{"/api/user/login", "turnstile", true},
	} {
		t.Run(tc.path, func(t *testing.T) {
			g := authTestEngine(t)
			gate := newAuthGate(1, 4)
			g.GET("/session", func(c *gin.Context) {
				s := sessions.Default(c)
				s.Set(tc.key, tc.value)
				require.NoError(t, s.Save())
				c.Status(204)
			})
			for _, path := range []string{tc.path, "/api/user/passkey/login/begin", "/api/user/reset", "/api/user/register", "/api/token", "/v1/responses", "/v1/chat/completions"} {
				g.POST(path, gate.handle, func(c *gin.Context) { c.Status(204) })
			}
			session := authHTTP(g, "GET", "/session", nil).Result().Cookies()[0]
			for _, path := range []string{"/api/user/passkey/login/begin", "/api/user/reset", "/api/user/register?turnstile=x"} {
				require.Equal(t, 204, authHTTP(g, "POST", path, nil).Code)
			}
			limited := authHTTP(g, "POST", tc.path+"?turnstile=x", nil)
			require.Equal(t, 429, limited.Code)
			require.NotEmpty(t, limited.Header().Get("Retry-After"))
			require.Equal(t, 204, authHTTP(g, "POST", tc.path, session).Code)
			require.Equal(t, 429, authHTTP(g, "POST", tc.path, session).Code)
			for _, path := range []string{"/v1/responses", "/v1/chat/completions", "/api/token"} {
				require.Equal(t, 204, authHTTP(g, "POST", path, nil).Code)
			}
		})
	}
}

func TestAuthAdmissionConcurrent(t *testing.T) {
	g := authTestEngine(t)
	gate := newAuthGate(1, 20)
	g.POST("/api/user/login", gate.handle, GlobalAPIRateLimit(), CriticalRateLimit(), func(c *gin.Context) { c.Status(204) })
	var wg sync.WaitGroup
	var passed, denied, missing atomic.Int64
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 64; j++ {
				url := "/api/user/login"
				if j%2 == 0 {
					url += "?turnstile=unverified"
				}
				switch authHTTP(g, "POST", url, nil).Code {
				case 204:
					passed.Add(1)
				case 429:
					denied.Add(1)
				case 200:
					missing.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	require.EqualValues(t, 15, gate.allowed.Load())
	require.EqualValues(t, 1009, gate.limited.Load())
	require.EqualValues(t, 1024, gate.missing.Load())
	require.EqualValues(t, 15, passed.Load())
	require.EqualValues(t, 1009, denied.Load())
	require.EqualValues(t, 1024, missing.Load())
}

func TestAuthAdmissionFloodNoIPKeys(t *testing.T) {
	g := authTestEngine(t)
	gate := newAuthGate(1, 1)
	for _, p := range []string{"/api/user/login", "/api/user/register", "/api/reset_password", "/api/verification"} {
		method := "POST"
		if !strings.HasPrefix(p, "/api/user/") {
			method = "GET"
		}
		limit := CriticalRateLimit()
		if p == "/api/verification" {
			limit = EmailVerificationRateLimit()
		}
		g.Handle(method, p, gate.handle, GlobalAPIRateLimit(), limit, func(c *gin.Context) { t.Fatal("missing challenge reached handler") })
	}
	const count = 100000
	paths := []string{"/api/user/login", "/api/user/register", "/api/reset_password", "/api/verification"}
	pre := inMemoryRateLimiter.Stats()
	runtime.GC()
	var a, b runtime.MemStats
	runtime.ReadMemStats(&a)
	for i := 0; i < count; i++ {
		method := "POST"
		if i%4 >= 2 {
			method = "GET"
		}
		r := httptest.NewRequest(method, paths[i%4], nil)
		r.RemoteAddr = "192.0.2.5:8800"
		addr := fmt.Sprintf("2001:db8::%x:%x", i>>16, i&65535)
		r.Header.Set("X-Real-IP", addr)
		r.Header.Set("X-Forwarded-For", addr)
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), missingChallengeJSON) {
			t.Fatalf("bad rejection at %d", i)
		}
	}
	runtime.GC()
	runtime.ReadMemStats(&b)
	post := inMemoryRateLimiter.Stats()
	require.Equal(t, pre, post)
	require.Zero(t, gate.allowed.Load())
	require.Zero(t, gate.limited.Load())
	require.EqualValues(t, count, gate.missing.Load())
	t.Logf("auth-flood attempts=%d missing=%d keys_delta=%d heap_after_gc_delta_bytes=%d", count, gate.missing.Load(), post.Keys-pre.Keys, int64(b.HeapAlloc)-int64(a.HeapAlloc))
}

func TestAuthAdmissionLogRedaction(t *testing.T) {
	var output bytes.Buffer
	previous := gin.DefaultWriter
	gin.DefaultWriter = &output
	defer func() { gin.DefaultWriter = previous }()
	g := authTestEngine(t)
	SetUpLogger(g)
	g.POST("/api/user/login", AuthAdmission(), func(c *gin.Context) { c.Status(204) })
	authHTTP(g, "POST", "/api/user/login?turnstile=fixture-private-106&email=fixture-private-106", nil)
	require.Contains(t, output.String(), "/api/user/login")
	require.NotContains(t, output.String(), "fixture-private-106")
}
