package controller

import (
	"io"
	"mime"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
)

const (
	codexHealthURL      = "http://codex2api:8080/health"
	codexHealthTimeout  = 500 * time.Millisecond
	codexHealthInterval = 5 * time.Second
	codexHealthMaxBody  = 4096
)

type codexHealthProbe struct {
	client *http.Client
	mu     sync.Mutex
	until  time.Time
	last   string
}

func newCodexHealthProbe() *codexHealthProbe {
	transport := &http.Transport{
		DialContext:            (&net.Dialer{Timeout: codexHealthTimeout}).DialContext,
		MaxConnsPerHost:        1,
		MaxIdleConnsPerHost:    1,
		IdleConnTimeout:        15 * time.Second,
		MaxResponseHeaderBytes: codexHealthMaxBody,
		DisableCompression:     true,
	}
	return &codexHealthProbe{client: &http.Client{
		Transport: transport,
		Timeout:   codexHealthTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}
}

func (probe *codexHealthProbe) status() string {
	probe.mu.Lock()
	defer probe.mu.Unlock()
	if time.Now().Before(probe.until) {
		return probe.last
	}
	probe.last = checkUnavailable
	if probe.healthy() {
		probe.last = checkReady
	}
	probe.until = time.Now().Add(codexHealthInterval)
	return probe.last
}

func (probe *codexHealthProbe) healthy() bool {
	// This is a fixed, non-metered internal endpoint. The client does not inherit
	// proxy configuration, credentials or headers from the incoming request.
	response, err := probe.client.Get(codexHealthURL)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	mediaType, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if response.StatusCode != http.StatusOK || err != nil || mediaType != "application/json" {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, codexHealthMaxBody+1))
	if err != nil || len(body) > codexHealthMaxBody {
		return false
	}
	var health struct {
		Status       string `json:"status"`
		BuildVersion string `json:"build_version"`
	}
	return common.Unmarshal(body, &health) == nil && health.Status == "ok" && strings.TrimSpace(health.BuildVersion) != ""
}
