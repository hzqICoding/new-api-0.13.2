package controller

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/internal/admission"
	"github.com/QuantumNous/new-api/internal/sensitive"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"golang.org/x/sync/singleflight"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

const (
	healthProbeTag   = "[health_probe]"
	probeDBTimeout   = time.Second
	probePeersEnv    = "NEWAPI_HEALTH_TRUSTED_PEERS"
	probeTokenEnv    = "NEWAPI_HEALTH_PROBE_TOKEN"
	probeCodexEnv    = "NEWAPI_HEALTH_CHECK_CODEX"
	checkReady       = "ready"
	checkUnavailable = "unavailable"
	checkSkipped     = "skipped"
)

type probeDependency struct {
	Status      string     `json:"status"`
	Mode        string     `json:"mode,omitempty"`
	Initialized *bool      `json:"initialized,omitempty"`
	LastSuccess *time.Time `json:"last_success,omitempty"`
}

type readinessChecks struct {
	Database        probeDependency `json:"database"`
	ChannelCache    probeDependency `json:"channel_cache"`
	SensitivePolicy probeDependency `json:"sensitive_policy"`
	Codex           probeDependency `json:"codex"`
}

type probeResponse struct {
	Service   string              `json:"service"`
	Version   string              `json:"version"`
	Status    string              `json:"status"`
	Reason    string              `json:"reason,omitempty"`
	Checks    *readinessChecks    `json:"checks,omitempty"`
	Admission *admission.Snapshot `json:"body_admission,omitempty"`
}

type HealthProbes struct {
	peers map[netip.Addr]struct{}
	token *[sha256.Size]byte
	codex *codexHealthProbe
	db    singleflight.Group

	logMu      sync.Mutex
	lastStatus string
}

// NewHealthProbes reads startup configuration once. Trusted peers are the
// immediate connection endpoints, independent of Gin's forwarded-IP settings.
func NewHealthProbes() *HealthProbes {
	peers, ok := parseHealthProbePeers(os.Getenv(probePeersEnv))
	if !ok {
		logger.LogWarn(context.Background(), healthProbeTag+" event=invalid_config code=trusted_peers_invalid")
	}
	p := &HealthProbes{peers: peers}
	if token := strings.TrimSpace(os.Getenv(probeTokenEnv)); token != "" {
		digest := sha256.Sum256([]byte(token))
		p.token = &digest
	}
	checkCodex := true
	if raw := strings.TrimSpace(os.Getenv(probeCodexEnv)); raw != "" {
		var err error
		checkCodex, err = strconv.ParseBool(raw)
		if err != nil {
			logger.LogWarn(context.Background(), healthProbeTag+" event=invalid_config code=codex_check_invalid")
		}
	}
	if checkCodex {
		p.codex = newCodexHealthProbe()
	}
	return p
}

func parseHealthProbePeers(raw string) (map[netip.Addr]struct{}, bool) {
	if strings.TrimSpace(raw) == "" {
		return nil, true
	}
	peers := make(map[netip.Addr]struct{})
	for _, value := range strings.Split(raw, ",") {
		addr, err := netip.ParseAddr(strings.TrimSpace(value))
		peer := addr.Unmap()
		if err != nil || addr.Zone() != "" || peer.IsUnspecified() || peer.IsMulticast() {
			return nil, false
		}
		peers[peer] = struct{}{}
	}
	return peers, true
}

func (p *HealthProbes) readyAuthorized(request *http.Request) bool {
	peer, err := netip.ParseAddrPort(request.RemoteAddr)
	if err != nil || peer.Addr().Zone() != "" {
		return false
	}
	addr := peer.Addr().Unmap()
	if addr.IsLoopback() {
		return true
	}
	_, allowed := p.peers[addr]
	if !allowed || p.token == nil {
		return false
	}
	// Docker's host-port NAT can present multiple callers as the same bridge
	// address. Non-loopback access requires a distinct operator credential.
	values := request.Header.Values("Authorization")
	if len(values) != 1 {
		return false
	}
	scheme, bearer, ok := strings.Cut(values[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || bearer == "" {
		return false
	}
	digest := sha256.Sum256([]byte(bearer))
	return subtle.ConstantTimeCompare(digest[:], p.token[:]) == 1
}

func newProbeResponse(status string) probeResponse {
	return probeResponse{Service: "new-api", Version: common.Version, Status: status}
}

func writeProbeResponse(c *gin.Context, status int, response probeResponse) {
	c.Header("Cache-Control", "no-store")
	if c.Request.Method == http.MethodHead {
		c.Header("Content-Type", "application/json; charset=utf-8")
		c.Status(status)
		return
	}
	c.JSON(status, response)
}

func probeMethodAllowed(c *gin.Context) bool {
	if c.Request.Method == http.MethodGet || c.Request.Method == http.MethodHead {
		return true
	}
	c.Header("Allow", "GET, HEAD")
	writeProbeResponse(c, http.StatusMethodNotAllowed, newProbeResponse("method_not_allowed"))
	return false
}

func (p *HealthProbes) Live(c *gin.Context) {
	if probeMethodAllowed(c) {
		writeProbeResponse(c, http.StatusOK, newProbeResponse("live"))
	}
}

func (p *HealthProbes) Ready(c *gin.Context) {
	if !probeMethodAllowed(c) {
		return
	}
	if !p.readyAuthorized(c.Request) {
		writeProbeResponse(c, http.StatusForbidden, newProbeResponse("forbidden"))
		return
	}
	checks := readinessChecks{Codex: probeDependency{Status: checkSkipped}}
	if p.codex == nil {
		checks.Codex.Status = "disabled"
	}
	memory := common.MemoryCacheEnabled
	if memory {
		cache := model.GetChannelCacheReadiness()
		checks.ChannelCache = probeDependency{Status: "uninitialized", Mode: "memory", Initialized: &cache.Initialized}
		if cache.Initialized {
			checks.ChannelCache.Status = checkReady
			checks.ChannelCache.LastSuccess = &cache.LastSuccess
			if cache.RefreshFailed {
				checks.ChannelCache.Status = "degraded"
			}
		}
	} else {
		checks.ChannelCache = probeDependency{Status: checkSkipped, Mode: "direct"}
	}
	checks.SensitivePolicy.Status = "uninitialized"
	if policy := model.CurrentSensitivePolicy(); policy.State == sensitive.Ready && policy.Compiled != nil {
		checks.SensitivePolicy.Status = checkReady
	}
	// Coalesce concurrent scrapes, without caching successful database pings.
	result, _, _ := p.db.Do("readiness", func() (any, error) {
		return probePrimaryDatabase(!memory), nil
	})
	db := result.(databaseProbeResult)
	checks.Database.Status = db.database
	if !memory {
		checks.ChannelCache.Status = db.channels
	}

	status, response := p.readinessResponse(checks)
	snapshot := admission.Default.Snapshot()
	response.Admission = &snapshot
	p.logTransition(c, response)
	writeProbeResponse(c, status, response)
}

func (p *HealthProbes) readinessResponse(checks readinessChecks) (int, probeResponse) {
	response := newProbeResponse("not_ready")
	response.Checks = &checks
	status := http.StatusServiceUnavailable
	switch {
	case checks.Database.Status != checkReady:
		response.Reason = "database_unavailable"
	case checks.ChannelCache.Status == "uninitialized":
		response.Reason = "channel_cache_uninitialized"
	case checks.ChannelCache.Status == checkUnavailable:
		response.Reason = "channel_store_unavailable"
	case checks.SensitivePolicy.Status != checkReady:
		response.Reason = "sensitive_policy_uninitialized"
	default:
		response.Status, status = checkReady, http.StatusOK
		if p.codex != nil {
			checks.Codex.Status = p.codex.status()
		}
		if checks.ChannelCache.Status == "degraded" {
			response.Status, response.Reason = "degraded", "channel_cache_refresh_failed"
		} else if checks.Codex.Status == checkUnavailable {
			response.Status, response.Reason = "degraded", "codex_unavailable"
		}
	}
	return status, response
}

func (p *HealthProbes) logTransition(ctx context.Context, response probeResponse) {
	state := response.Status + " reason=" + response.Reason + " codex=" + response.Checks.Codex.Status
	p.logMu.Lock()
	defer p.logMu.Unlock()
	if state == p.lastStatus {
		return
	}
	p.lastStatus = state
	message := healthProbeTag + " event=readiness_changed status=" + state
	if response.Status == checkReady {
		logger.LogInfo(ctx, message)
	} else {
		logger.LogWarn(ctx, message)
	}
}

type databaseProbeResult struct {
	database string
	channels string
}

func probePrimaryDatabase(direct bool) databaseProbeResult {
	result := databaseProbeResult{database: checkUnavailable, channels: checkSkipped}
	db := model.DB
	if db == nil {
		return result
	}
	pool, err := db.DB()
	if err != nil || pool == nil {
		return result
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeDBTimeout)
	defer cancel()
	if pool.PingContext(ctx) != nil {
		return result
	}
	result.database = checkReady
	if direct {
		result.channels = checkUnavailable
		// With no memory cache the relay reads channels and abilities directly.
		// A bounded query on each table accepts empty data and detects missing schema.
		probe := db.WithContext(ctx).Session(&gorm.Session{Logger: gormlogger.Discard})
		var channels []model.Channel
		var abilities []model.Ability
		if probe.Select("id", "status", "group", "models").Limit(1).Find(&channels).Error == nil &&
			probe.Select("channel_id", "group", "model", "enabled", "priority", "weight").Limit(1).Find(&abilities).Error == nil {
			result.channels = checkReady
		}
	}
	return result
}
