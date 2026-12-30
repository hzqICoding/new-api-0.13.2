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
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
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

func readUsageSettings() (usageSettings, bool) {
	var cfg usageSettings
	path := os.Getenv("NEWAPI_C2_USAGE_CONFIG_FILE")
	if !filepath.IsAbs(path) {
		return cfg, false
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != filepath.Clean(path) {
		return cfg, false
	}
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() > 65536 || runtime.GOOS != "windows" && st.Mode().Perm()&0077 != 0 {
		return cfg, false
	}
	file, err := os.Open(path)
	if err != nil {
		return cfg, false
	}
	defer file.Close()
	actual, err := file.Stat()
	if err != nil || !os.SameFile(st, actual) {
		return cfg, false
	}
	raw, err := io.ReadAll(io.LimitReader(file, 65537))
	if err != nil || len(raw) > 65536 || common.Unmarshal(raw, &cfg) != nil {
		return cfg, false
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
}

func freezeUsagePrice(info *relaycommon.RelayInfo) (string, error) {
	snap := frozenUsagePrice{Version: 1, Price: info.PriceData, Tier: info.TieredBillingSnapshot}
	if req := info.BillingRequestInput; req != nil {
		tier := gjson.GetBytes(req.Body, "service_tier").String()
		switch tier {
		case "", "default", "auto", "priority", "flex", "scale":
			snap.ServiceTier = tier
		default:
			snap.ExtraMeters = true
		}
		for _, key := range []string{"tools.#.type", "modalities", "audio"} {
			field := gjson.GetBytes(req.Body, key)
			if key == "tools.#.type" {
				for _, item := range field.Array() {
					if item.String() != "function" {
						snap.ExtraMeters = true
					}
				}
			} else if field.Exists() {
				snap.ExtraMeters = true
			}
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
	price, err := freezeUsagePrice(info)
	if err != nil {
		return "", err
	}
	a := model.SeatUsageAttempt{ID: common.GetUUID(), OperationID: DurableWalletID(info), UserID: info.UserId, TokenID: info.TokenId, ChannelID: info.ChannelId, APIKeyID: key, SeatGroup: info.UserGroup, Binding: binding, SubscriptionID: info.SubscriptionId, RequestID: info.RequestId, ModelName: info.OriginModelName, UpstreamModel: name, Protocol: protocol, Price: price}
	if err = model.RegisterSeatUsageAttempt(req.Context(), a); err != nil {
		return "", err
	}
	s := durableSession(info)
	s.mu.Lock()
	s.wallet.correlated = true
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
