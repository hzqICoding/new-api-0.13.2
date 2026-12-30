package service

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/tidwall/gjson"
)

const (
	evidenceTokenHeader   = "X-C2-Usage-Evidence-Token"
	evidenceRequestHeader = "X-New-Api-Request-Id"
	evidenceAttemptHeader = "X-New-Api-Attempt-Id"
	legacyRequestHeader   = "X-Newapi-Request-ID"
)

var (
	usageSecret  = regexp.MustCompile(`^[A-Za-z0-9_-]{32,128}$`)
	usageRequest = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	usageBinding = regexp.MustCompile(`^[0-9a-f]{64}$`)
	usageUUID    = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

type usageSettings struct {
	Mode     string            `json:"mode"`
	BaseURL  string            `json:"base_url"`
	Token    string            `json:"service_token"`
	Channels map[string]int64  `json:"channels"`
	Users    map[string]string `json:"users"`
}

// A single immutable snapshot for the relay hot path. After 250 ms recheck
// file identity, permissions, size and mtime. A full reload also bounds the
// lifetime of a same-size edit whose mtime was restored.
const settingsTTL = 250 * time.Millisecond

type usageSnapshot struct {
	path            string
	cfg             usageSettings
	info            os.FileInfo
	checked, loaded time.Time
}
type usageConfigCache struct {
	mu      sync.Mutex
	current atomic.Pointer[usageSnapshot]
}

var seatSettings usageConfigCache

func readUsageSettings() (usageSettings, bool) {
	return seatSettings.get(os.Getenv("NEWAPI_C2_USAGE_CONFIG_FILE"), time.Now(), false)
}

// A cache hit must never authorize an automatic transaction after revocation.
func checkUsageSettings() (usageSettings, bool) {
	return seatSettings.get(os.Getenv("NEWAPI_C2_USAGE_CONFIG_FILE"), time.Now(), true)
}
func sameSettingsFile(a, b os.FileInfo) bool {
	return a != nil && b != nil && a.Mode() == b.Mode() && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime()) && os.SameFile(a, b)
}
func (c *usageConfigCache) get(path string, now time.Time, force bool) (usageSettings, bool) {
	if path == "" {
		return usageSettings{}, false
	}
	fresh := func(s *usageSnapshot) bool {
		return !force && s != nil && s.path == path && now.Sub(s.checked) >= 0 && now.Sub(s.checked) < settingsTTL
	}
	if s := c.current.Load(); fresh(s) {
		return s.cfg, s.info != nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	old := c.current.Load()
	if fresh(old) {
		return old.cfg, old.info != nil
	}
	next := &usageSnapshot{path: path, checked: now}
	defer c.current.Store(next)
	if !filepath.IsAbs(path) {
		return usageSettings{}, false
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != filepath.Clean(path) {
		return usageSettings{}, false
	}
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() > 65536 || runtime.GOOS != "windows" && st.Mode().Perm()&0077 != 0 {
		return usageSettings{}, false
	}
	if !force && old != nil && old.path == path && now.Sub(old.loaded) < 2*time.Second && sameSettingsFile(st, old.info) {
		next.info, next.cfg, next.loaded = st, old.cfg, old.loaded
		return next.cfg, true
	}
	file, err := os.Open(path)
	if err != nil {
		return usageSettings{}, false
	}
	defer file.Close()
	actual, err := file.Stat()
	if err != nil || !sameSettingsFile(st, actual) {
		return usageSettings{}, false
	}
	raw, err := io.ReadAll(io.LimitReader(file, 65537))
	if err != nil || int64(len(raw)) != actual.Size() {
		return usageSettings{}, false
	}
	end, err := os.Lstat(path)
	if err != nil || !sameSettingsFile(actual, end) {
		return usageSettings{}, false
	}
	cfg, ok := parseUsageSettings(raw)
	if !ok {
		return usageSettings{}, false
	}
	next.info, next.cfg, next.loaded = end, cfg, now
	return cfg, true
}
func parseUsageSettings(raw []byte) (usageSettings, bool) {
	var cfg usageSettings
	if common.Unmarshal(raw, &cfg) != nil {
		return usageSettings{}, false
	}
	if cfg.Mode != "shadow" && cfg.Mode != "automatic" || cfg.BaseURL != "http://codex2api:8080" || !usageSecret.MatchString(cfg.Token) || len(cfg.Users) == 0 || len(cfg.Channels) == 0 {
		return cfg, false
	}
	for k, v := range cfg.Users {
		if id, err := strconv.Atoi(k); err != nil || id <= 0 || !usageBinding.MatchString(v) {
			return cfg, false
		}
	}
	for k, v := range cfg.Channels {
		if id, err := strconv.Atoi(k); err != nil || id <= 0 || v <= 0 {
			return cfg, false
		}
	}
	return cfg, true
}

func usageProtocol(path string) string {
	switch path {
	case "/v1/chat/completions":
		return "chat"
	case "/v1/responses":
		return "responses"
	case "/v1/responses/compact":
		return "compact"
	case "/v1/messages":
		return "messages"
	case "/v1/realtime":
		return "ws"
	default:
		if strings.HasPrefix(path, "/v1beta/models/") {
			return "gemini"
		}
		if strings.HasPrefix(path, "/v1/images/") {
			return "image"
		}
		return "unknown"
	}
}

type frozenUsagePrice struct {
	Version     int
	Price       types.PriceData
	Tier        *billingexpr.BillingSnapshot
	ServiceTier string
	ExtraMeters bool
	WebSearch   *webSearchSnapshot
	Automatic   bool // frozen dispatch policy; shadow observations never authorize later posting
}

// C2 stores the observed tier in lower case. Keep fast and priority
// equivalent only for validation. Never rewrite the frozen expression input.
func usageTierClass(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "default", "auto", "standard":
		return "default"
	case "priority", "fast":
		return "priority"
	case "ultrafast":
		return "ultrafast"
	case "flex":
		return "flex"
	case "scale":
		return "scale"
	}
	return ""
}

// Declaration alone is not a meter. Use pointers to distinguish a known
// zero price/count from an absent legacy field.
type webSearchSnapshot struct {
	Price         *float64
	PerUnit       float64
	StreamPreview bool
}

func freezeTools(tools gjson.Result, info *relaycommon.RelayInfo, snap *frozenUsagePrice) bool {
	if !tools.Exists() {
		return true
	}
	if !tools.IsArray() {
		return false
	}
	ok, web, preview := true, false, false
	tools.ForEach(func(_, item gjson.Result) bool {
		if !item.IsObject() {
			ok = false
			return false
		}
		switch item.Get("type").String() {
		case "web_search":
			web = true
		case dto.BuildInToolWebSearchPreview:
			preview = true
		case "shell":
			// A hosted environment can incur separate fees.
			if env := item.Get("environment"); env.Exists() && env.Get("type").String() != "local" {
				ok = false
			}
		case "function", "custom", "local_shell", "apply_patch":
		// Executed locally by the client. Never retain names, grammars or arguments.
		default:
			ok = false
		}
		return ok
	})
	if web || preview {
		// Responses has one billable search meter in text_quota.go. The
		// web_search price used by Claude is not the OpenAI Responses meter.
		price := operation_setting.GetToolPriceForModel(dto.BuildInToolWebSearchPreview, info.OriginModelName)
		// The stream handler increments only the preview counter for item.done.
		counted := info.IsStream && preview && info.ResponsesUsageInfo != nil && info.ResponsesUsageInfo.BuiltInTools[dto.BuildInToolWebSearchPreview] != nil
		snap.WebSearch = &webSearchSnapshot{Price: &price, PerUnit: common.QuotaPerUnit, StreamPreview: counted}
	}
	return ok
}

func freezeUsagePrice(info *relaycommon.RelayInfo, automatic bool) (string, error) {
	snap := frozenUsagePrice{Automatic: automatic, Version: 1, Price: info.PriceData, Tier: info.TieredBillingSnapshot}
	if req := info.BillingRequestInput; req != nil {
		fields := gjson.GetManyBytes(req.Body, "service_tier", "tools", "modalities", "audio")
		if tier := fields[0]; tier.Exists() {
			// Only known literal enum values may be persisted. Preserve the original
			// spelling because historical billing expressions may test this field.
			if tier.Type != gjson.String || len(tier.String()) > 32 || usageTierClass(tier.String()) == "" {
				snap.ExtraMeters = true
			} else {
				snap.ServiceTier = tier.String()
			}
		}
		if !freezeTools(fields[1], info, &snap) || fields[2].Exists() || fields[3].Exists() {
			snap.ExtraMeters = true
		}
	}
	if strings.Contains(info.OriginModelName, "search-preview") {
		snap.ExtraMeters = true
	}
	raw, err := common.Marshal(snap)
	if err != nil || len(raw) > 60000 {
		return "", model.ErrWalletUnavailable
	}
	return string(raw), nil
}

func stripUsageHeaders(headers http.Header) {
	for name := range headers {
		if strings.EqualFold(name, evidenceTokenHeader) || strings.EqualFold(name, evidenceAttemptHeader) || strings.EqualFold(name, evidenceRequestHeader) || strings.EqualFold(name, legacyRequestHeader) {
			delete(headers, name)
		}
	}
}

// PrepareSeatUsage runs at the last transport boundary after all header
// overrides. Only the fixed private origin can receive the service credential.
func PrepareSeatUsage(req *http.Request, info *relaycommon.RelayInfo) (string, error) {
	stripUsageHeaders(req.Header)
	if info == nil || info.ChannelMeta == nil || DurableWalletID(info) == "" || info.IsChannelTest || req.URL == nil {
		return "", nil
	}
	cfg, enabled := readUsageSettings()
	if !enabled {
		return "", nil
	}
	binding := cfg.Users[strconv.Itoa(info.UserId)]
	key := cfg.Channels[strconv.Itoa(info.ChannelId)]
	if binding == "" || key <= 0 {
		return "", nil
	}
	u := req.URL
	protocol := usageProtocol(u.Path)
	if u.Scheme == "ws" && u.Path == "/v1/responses" {
		protocol = "ws"
	}
	if protocol == "unknown" || (u.Scheme == "http" && req.Method != http.MethodPost) || (u.Scheme == "ws" && (req.Method != http.MethodGet || protocol != "ws")) {
		return "", nil
	}
	if (u.Scheme != "http" && u.Scheme != "ws") || u.Host != "codex2api:8080" || u.User != nil || u.Opaque != "" || u.RawPath != "" ||
		(req.Host != "" && req.Host != u.Host) || info.ChannelSetting.Proxy != "" || !usageRequest.MatchString(info.RequestId) || info.ApiKey == "" || len(req.Header.Values("Authorization")) != 1 ||
		req.Header.Get("Authorization") != "Bearer "+info.ApiKey || info.ChannelIsMultiKey {
		return "", nil
	}
	name := info.UpstreamModelName
	if name == "" {
		name = info.OriginModelName
	}
	automatic := cfg.Mode == "automatic"
	price, err := freezeUsagePrice(info, automatic)
	if err != nil {
		if !automatic {
			return "", nil
		}
		return "", err
	}
	a := model.SeatUsageAttempt{ID: common.GetUUID(), OperationID: DurableWalletID(info), UserID: info.UserId, TokenID: info.TokenId, ChannelID: info.ChannelId, APIKeyID: key, SeatGroup: info.UserGroup, Binding: binding, SubscriptionID: info.SubscriptionId, RequestID: info.RequestId, ModelName: info.OriginModelName, UpstreamModel: name, Protocol: protocol, Price: price}
	if err = model.RegisterSeatUsageAttempt(req.Context(), a); err != nil {
		if !automatic {
			common.SysLog("[seat_wallet] component=usage event=shadow_attempt_skipped")
			return "", nil
		}
		return "", err
	}
	s := durableSession(info)
	s.mu.Lock()
	s.wallet.automaticEvidence = automatic
	s.mu.Unlock()
	req.Header.Del("X-Request-Id")
	req.Header.Set(evidenceRequestHeader, a.RequestID)
	req.Header.Set(evidenceAttemptHeader, a.ID)
	req.Header.Set(evidenceTokenHeader, cfg.Token)
	return a.ID, nil
}

func CaptureSeatUsage(attempt string, response *http.Response) {
	if attempt == "" || response == nil {
		return
	}
	ids := response.Header.Values("X-Codex2API-Request-ID")
	if len(ids) == 0 {
		return
	}
	id := "invalid"
	if len(ids) == 1 && usageUUID.MatchString(ids[0]) {
		id = ids[0]
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := model.CaptureC2RequestID(ctx, attempt, id); err != nil {
		common.SysLog("[seat_wallet] component=usage event=response_identity_pending")
	}
}
