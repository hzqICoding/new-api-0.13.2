package controller

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestHealthProbeProtocolAndPeerTrust(t *testing.T) {
	const bearer = "Bearer internal-fixture-credential"
	t.Setenv(probeCodexEnv, "false")
	t.Setenv(probePeersEnv, "192.0.2.9, 2001:db8::9")
	t.Setenv(probeTokenEnv, "internal-fixture-credential")
	p := NewHealthProbes()
	oldDB := model.DB
	model.DB = nil
	t.Cleanup(func() { model.DB = oldDB })
	for _, test := range []struct {
		name, path, method, remote string
		authorization              []string
		code                       int
		status                     string
		detailed                   bool
	}{
		{"public liveness", "/livez", http.MethodGet, "198.51.100.1:8765", nil, 200, "live", false},
		{"head liveness", "/livez", http.MethodHead, "198.51.100.1:8765", nil, 200, "", false},
		{"wrong method", "/readyz", http.MethodPost, "127.0.0.1:8765", nil, 405, "method_not_allowed", false},
		{"forged headers", "/readyz", http.MethodGet, "198.51.100.1:8765", nil, 403, "forbidden", false},
		{"malformed peer", "/readyz", http.MethodGet, "127.0.0.1", nil, 403, "forbidden", false},
		{"IPv6 loopback", "/readyz", http.MethodGet, "[::1]:8765", nil, 503, "not_ready", true},
		{"mapped allowlisted peer", "/readyz", http.MethodGet, "[::ffff:192.0.2.9]:8765", []string{bearer}, 503, "not_ready", true},
		{"allowlisted IPv6 peer", "/readyz", http.MethodGet, "[2001:db8::9]:8765", []string{bearer}, 503, "not_ready", true},
		{"shared bridge without token", "/readyz", http.MethodGet, "192.0.2.9:8765", nil, 403, "forbidden", false},
		{"shared bridge with wrong token", "/readyz", http.MethodGet, "192.0.2.9:8765", []string{"Bearer invalid"}, 403, "forbidden", false},
		{"duplicate credentials", "/readyz", http.MethodGet, "192.0.2.9:8765", []string{bearer, bearer}, 403, "forbidden", false},
		{"credential from untrusted IP", "/readyz", http.MethodGet, "198.51.100.1:8765", []string{bearer}, 403, "forbidden", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(test.method, test.path, nil)
			request.RemoteAddr = test.remote
			request.Header.Set("X-Forwarded-For", "127.0.0.1")
			request.Header.Set("X-Real-IP", "127.0.0.1")
			request.Header.Set("Forwarded", "for=127.0.0.1")
			request.Header.Set("CF-Connecting-IP", "127.0.0.1")
			for _, value := range test.authorization {
				request.Header.Add("Authorization", value)
			}
			response := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(response)
			c.Request = request
			if test.path == "/livez" {
				p.Live(c)
			} else {
				p.Ready(c)
			}
			if response.Code != test.code || response.Header().Get("Cache-Control") != "no-store" ||
				!strings.HasPrefix(response.Header().Get("Content-Type"), "application/json") {
				t.Fatalf("unexpected HTTP probe metadata, status %d", response.Code)
			}
			if test.method == http.MethodHead {
				if response.Body.Len() != 0 {
					t.Fatal("HEAD probe returned a body")
				}
				return
			}
			if test.code == 405 && response.Header().Get("Allow") != "GET, HEAD" {
				t.Fatal("missing accepted methods")
			}
			var got probeResponse
			if common.Unmarshal(response.Body.Bytes(), &got) != nil || got.Service != "new-api" || got.Version != common.Version ||
				got.Status != test.status || (got.Checks != nil) != test.detailed {
				t.Fatal("invalid probe JSON identity or state")
			}
			if test.detailed && (got.Reason != "database_unavailable" || got.Checks.Codex.Status != "disabled") {
				t.Fatal("detailed probe omitted the primary failure state")
			}
		})
	}
	if peers, ok := parseHealthProbePeers("192.0.2.9, 192.0.2.0/24"); ok || len(peers) != 0 {
		t.Fatal("invalid peer list widened access")
	}
	t.Setenv(probeTokenEnv, "")
	request := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	request.RemoteAddr = "192.0.2.9:8765"
	request.Header.Set("Authorization", bearer)
	if NewHealthProbes().readyAuthorized(request) {
		t.Fatal("allowlisted bridge was trusted by default")
	}
}

func TestHealthProbeReadinessMatrix(t *testing.T) {
	for _, test := range []struct {
		name, database, cache, policy, wantStatus, wantReason string
		wantHTTP                                              int
	}{
		{"valid empty snapshot", checkReady, checkReady, checkReady, "ready", "", 200},
		{"first refresh failed", checkReady, "uninitialized", checkReady, "not_ready", "channel_cache_uninitialized", 503},
		{"old snapshot retained", checkReady, "degraded", checkReady, "degraded", "channel_cache_refresh_failed", 200},
		{"direct table error", checkReady, checkUnavailable, checkReady, "not_ready", "channel_store_unavailable", 503},
		{"policy uninitialized", checkReady, checkReady, "uninitialized", "not_ready", "sensitive_policy_uninitialized", 503},
		{"database down", checkUnavailable, checkReady, checkReady, "not_ready", "database_unavailable", 503},
	} {
		t.Run(test.name, func(t *testing.T) {
			checks := readinessChecks{
				Database:        probeDependency{Status: test.database},
				ChannelCache:    probeDependency{Status: test.cache},
				SensitivePolicy: probeDependency{Status: test.policy},
			}
			p := &HealthProbes{}
			status, response := p.readinessResponse(checks)
			if status != test.wantHTTP || response.Status != test.wantStatus || response.Reason != test.wantReason {
				t.Fatal("unexpected aggregate readiness state")
			}
		})
	}
	p := &HealthProbes{codex: &codexHealthProbe{until: time.Now().Add(time.Minute), last: checkUnavailable}}
	status, response := p.readinessResponse(readinessChecks{
		Database:        probeDependency{Status: checkReady},
		ChannelCache:    probeDependency{Status: checkReady},
		SensitivePolicy: probeDependency{Status: checkReady},
	})
	if status != http.StatusOK || response.Status != "degraded" || response.Reason != "codex_unavailable" || response.Checks.Codex.Status != checkUnavailable {
		t.Fatal("C2 failure blocked independent routes or did not report degradation")
	}
}

func TestHealthProbeDirectStoreAndDatabaseTimeout(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal("fixture database unavailable")
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal("fixture pool unavailable")
	}
	pool.SetMaxOpenConns(1)
	oldDB := model.DB
	model.DB = db
	t.Cleanup(func() { _ = pool.Close(); model.DB = oldDB })

	if got := probePrimaryDatabase(true); got.database != checkReady || got.channels != checkUnavailable {
		t.Fatal("direct readiness ignored missing channel tables")
	}
	if err := db.AutoMigrate(&model.Channel{}, &model.Ability{}); err != nil {
		t.Fatal("fixture migration failed")
	}
	if got := probePrimaryDatabase(true); got.database != checkReady || got.channels != checkReady {
		t.Fatal("direct readiness rejected valid empty route tables")
	}
	hold, err := pool.Conn(context.Background())
	if err != nil {
		t.Fatal("fixture pool could not be occupied")
	}
	defer hold.Close()
	start := time.Now()
	if got := probePrimaryDatabase(false); got.database != checkUnavailable || time.Since(start) > 3*probeDBTimeout {
		t.Fatal("primary DB probe was not bounded")
	}
}

func TestHealthProbeCodexIdentityRedirectAndCoalescing(t *testing.T) {
	var calls atomic.Int32
	var scenario atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/health" || r.Method != http.MethodGet || r.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch scenario.Load() {
		case 0:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","build_version":"fixture"}`))
		case 1:
			http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
		case 2:
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html>fixture</html>`))
		case 3:
			<-r.Context().Done()
		case 4:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		case 5:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","build_version":"fixture"}` + strings.Repeat(" ", codexHealthMaxBody)))
		}
	}))
	t.Cleanup(server.Close)
	probe := newCodexHealthProbe()
	transport := probe.client.Transport.(*http.Transport)
	if transport.Proxy != nil || probe.client.Timeout != codexHealthTimeout {
		t.Fatal("C2 transport is not isolated and bounded")
	}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "codex2api:8080" {
			return nil, context.Canceled
		}
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	t.Cleanup(transport.CloseIdleConnections)

	var wait sync.WaitGroup
	for range 24 {
		wait.Go(func() {
			if probe.status() != checkReady {
				t.Error("coalesced probe missed a healthy upstream")
			}
		})
	}
	wait.Wait()
	if calls.Load() != 1 {
		t.Fatal("concurrent probe scrapes amplified upstream requests")
	}
	for variant := int32(1); variant <= 5; variant++ {
		scenario.Store(variant)
		probe.until = time.Time{}
		if probe.status() != checkUnavailable || calls.Load() != variant+1 || probe.status() != checkUnavailable || calls.Load() != variant+1 {
			t.Fatal("invalid dependency response was accepted, replayed, or redirected")
		}
	}
}
