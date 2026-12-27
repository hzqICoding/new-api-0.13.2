package middleware

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	passkeysvc "github.com/QuantumNous/new-api/service/passkey"
	"github.com/gin-contrib/sessions"
	"github.com/gin-gonic/gin"
)

const (
	authGateTag      = "[auth_admission]"
	authRPMDefault   = 120
	authBurstDefault = 20
)

var missingChallengeJSON = []byte(`{"success":false,"message":"Turnstile token 为空"}`)

// Only these methods and registered routes share the process budget.
// In particular, no /v1, administrator or API key endpoint uses this gate.
type loginClass uint8

const (
	notLogin loginClass = iota
	challengeLogin
	otherLogin
	loginContinuation
)

func loginRoute(method, path string) loginClass {
	switch method {
	case http.MethodPost:
		switch path {
		case "/api/user/login", "/api/user/register":
			return challengeLogin
		case "/api/user/login/2fa", "/api/user/passkey/login/finish", "/api/user/passkey/verify/finish", "/api/verify":
			return loginContinuation
		case "/api/user/reset", "/api/user/passkey/login/begin", "/api/user/passkey/verify/begin":
			return otherLogin
		}
	case http.MethodGet:
		switch path {
		case "/api/verification", "/api/reset_password":
			return challengeLogin
		}
	}
	return notLogin
}

// Query presence is checked before per-IP key creation. Only decode the
// relevant parameter, never parse the rest of a login query into a map.
func challengeValue(query string) string {
	for query != "" {
		var pair string
		pair, query, _ = strings.Cut(query, "&")
		key, value, present := strings.Cut(pair, "=")
		if strings.Contains(pair, ";") {
			continue
		}
		if key != "turnstile" {
			if len(key) > 3*len("turnstile") || !strings.Contains(key, "%") {
				continue
			}
			decoded, err := url.QueryUnescape(key)
			if err != nil || decoded != "turnstile" {
				continue
			}
		}
		if !present {
			return ""
		}
		token, err := url.QueryUnescape(value)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(token)
	}
	return ""
}

func authSession(c *gin.Context) sessions.Session {
	if c.Request.Header.Get("Cookie") == "" {
		return nil
	}
	v, _ := c.Get(sessions.DefaultKey)
	session, _ := v.(sessions.Session)
	return session
}

func verifiedChallenge(c *gin.Context) bool {
	session := authSession(c)
	return session != nil && session.Get("turnstile") == true
}

// Only a signed session with matching pending state may spend the reserve.
// The actual proof is still validated by the normal 2FA / Passkey handlers.
func hasContinuation(c *gin.Context) bool {
	session := authSession(c)
	if session == nil {
		return false
	}
	switch c.FullPath() {
	case "/api/user/login/2fa":
		id, _ := session.Get("pending_user_id").(int)
		return id > 0
	case "/api/user/passkey/login/finish":
		return session.Get(passkeysvc.LoginSessionKey) != nil
	case "/api/user/passkey/verify/finish":
		return session.Get(passkeysvc.VerifySessionKey) != nil
	case "/api/verify":
		id, _ := session.Get("id").(int)
		return id > 0
	}
	return false
}

func challengeConfig() (bool, string) {
	common.OptionMapRWMutex.RLock()
	defer common.OptionMapRWMutex.RUnlock()
	return common.TurnstileCheckEnabled, common.TurnstileSecretKey
}

func rejectMissingChallenge(c *gin.Context) {
	c.Abort()
	c.Data(http.StatusOK, "application/json; charset=utf-8", missingChallengeJSON)
}

// One shared token bucket for all auth requests. Ordinary traffic also
// consumes the smaller bucket, reserving capacity for verified sessions and
// multi-step flows. Neither bucket stores an IP, username or session ID.
type authGate struct {
	mu                        sync.Mutex
	last                      time.Time
	rpm, burst                int
	total, ordinary           float64
	missing, limited, allowed atomic.Uint64
	nextReport                atomic.Int64
}

func newAuthGate(rpm, burst int) *authGate {
	if rpm < 1 || rpm > 600000 {
		rpm = authRPMDefault
	}
	if burst < 1 || burst > 60000 {
		burst = authBurstDefault
	}
	return &authGate{rpm: rpm, burst: burst, total: float64(burst), ordinary: float64(max(1, burst*3/4))}
}

func (g *authGate) allow(now time.Time, priority bool) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.last.IsZero() {
		g.last = now
	}
	if now.After(g.last) {
		refill := now.Sub(g.last).Seconds() * float64(g.rpm) / 60
		g.total = min(float64(g.burst), g.total+refill)
		g.ordinary = min(float64(max(1, g.burst*3/4)), g.ordinary+refill*.75)
		g.last = now
	}
	if g.total < 1 || (!priority && g.ordinary < 1) {
		return false
	}
	g.total--
	if !priority {
		g.ordinary--
	}
	return true
}

func (g *authGate) report(now time.Time) {
	next := g.nextReport.Load()
	if next == 0 {
		g.nextReport.CompareAndSwap(0, now.Unix()+60)
		return
	}
	if now.Unix() < next || !g.nextReport.CompareAndSwap(next, now.Unix()+60) {
		return
	}
	missing, limited, allowed := g.missing.Swap(0), g.limited.Swap(0), g.allowed.Swap(0)
	if missing == 0 && limited == 0 {
		return
	}
	stats := inMemoryRateLimiter.Stats()
	logger.LogInfo(context.Background(), fmt.Sprintf("%s event=summary missing_challenge=%d global_limited=%d admitted=%d keys=%d evictions=%d", authGateTag, missing, limited, allowed, stats.Keys, stats.Evictions))
}

func (g *authGate) handle(c *gin.Context) {
	class := loginRoute(c.Request.Method, c.FullPath())
	if class == notLogin {
		c.Next()
		return
	}
	now := time.Now()
	g.report(now)
	priority := class == loginContinuation && hasContinuation(c)
	if class == challengeLogin {
		enabled, _ := challengeConfig()
		if enabled {
			priority = verifiedChallenge(c)
			if !priority && challengeValue(c.Request.URL.RawQuery) == "" {
				g.missing.Add(1)
				rejectMissingChallenge(c)
				return
			}
		}
	}
	if !g.allow(now, priority) {
		g.limited.Add(1)
		c.Header("Retry-After", strconv.Itoa(max(1, (80+g.rpm-1)/g.rpm)))
		c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{"success": false, "message": "认证请求过于频繁，请稍后再试。"})
		return
	}
	g.allowed.Add(1)
	c.Next()
}

// AuthAdmission must run after the session middleware and before the
// API-wide and endpoint-specific rate limiters, including Redis variants.
func AuthAdmission() gin.HandlerFunc {
	g := newAuthGate(common.GetEnvOrDefault("NEWAPI_AUTH_TOTAL_RPM", authRPMDefault), common.GetEnvOrDefault("NEWAPI_AUTH_TOTAL_BURST", authBurstDefault))
	return g.handle
}
