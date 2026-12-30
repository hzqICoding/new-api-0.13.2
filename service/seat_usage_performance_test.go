package service

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
)

func TestSeatUsageRelayConnectionReuse(t *testing.T) {
	var connects, hits, redirects atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/unexpected", http.StatusTemporaryRedirect)
			return
		}
		if r.URL.Path == "/unexpected" {
			redirects.Add(1)
		}
		hits.Add(1)
		w.WriteHeader(200)
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connects.Add(1)
		}
	}
	server.Start()
	defer server.Close()
	base := &http.Transport{MaxIdleConns: 70, MaxIdleConnsPerHost: 23, Proxy: func(*http.Request) (*url.URL, error) { t.Error("private request used proxy"); return nil, nil }}
	client := newUsageRelayClient(base, time.Second*3)
	defer client.CloseIdleConnections()
	transport := client.Transport.(*http.Transport)
	require.Nil(t, transport.Proxy)
	require.False(t, transport.DisableKeepAlives)
	require.NotNil(t, base.Proxy)
	require.Equal(t, 23, transport.MaxIdleConnsPerHost)
	for i := 0; i < 11; i++ {
		path := "/"
		expected := 200
		if i == 10 {
			path = "/redirect"
			expected = 307
		}
		resp, err := client.Post(server.URL+path, "application/json", strings.NewReader("{}"))
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		require.NoError(t, err)
		require.Equal(t, expected, resp.StatusCode)
	}
	require.EqualValues(t, 10, hits.Load())
	require.Zero(t, redirects.Load())
	require.EqualValues(t, 1, connects.Load())
}

func TestSeatUsageSnapshotCache(t *testing.T) {
	var cache usageConfigCache
	dir := t.TempDir()
	file := filepath.Join(dir, "settings")
	cfg := usageSettings{Mode: "automatic", BaseURL: "http://codex2api:8080", Token: strings.Repeat("t", 40), Channels: map[string]int64{"203": 123}, Users: map[string]string{"201": strings.Repeat("a", 64)}}
	write := func(path string) {
		raw, e := common.Marshal(cfg)
		require.NoError(t, e)
		require.NoError(t, os.WriteFile(path, raw, 0600))
	}
	write(file)
	now := time.Now()
	v, ok := cache.get(file, now, false)
	require.True(t, ok)
	require.Equal(t, "automatic", v.Mode)
	first := cache.current.Load()
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 200 {
				v, ok := cache.get(file, now.Add(10*time.Millisecond), false)
				if !ok || v.Mode != "automatic" {
					t.Error("inconsistent cached snapshot")
					return
				}
			}
		})
	}
	wg.Wait()
	require.Same(t, first, cache.current.Load())
	now = now.Add(settingsTTL)
	_, ok = cache.get(file, now, false)
	require.True(t, ok)
	require.Equal(t, first.loaded, cache.current.Load().loaded)
	cfg.Mode = "shadow"
	write(file)
	now = now.Add(settingsTTL)
	v, ok = cache.get(file, now, false)
	require.True(t, ok)
	require.Equal(t, "shadow", v.Mode)
	// Equal length, new mtime.
	cfg.Channels["203"] = 321
	write(file)
	require.NoError(t, os.Chtimes(file, now, now.Add(5*time.Second)))
	now = now.Add(settingsTTL)
	v, ok = cache.get(file, now, false)
	require.True(t, ok)
	require.EqualValues(t, 321, v.Channels["203"])
	cfg.Mode = "automatic"
	write(file)
	v, ok = cache.get(file, now, true)
	require.True(t, ok)
	require.Equal(t, "automatic", v.Mode)
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Chmod(file, 0644))
		_, ok = cache.get(file, now, true)
		require.False(t, ok)
		require.NoError(t, os.Chmod(file, 0600))
	}
	require.NoError(t, os.WriteFile(file, []byte("{"), 0600))
	_, ok = cache.get(file, now, true)
	require.False(t, ok)
	_, ok = cache.get(file, now, false)
	require.False(t, ok)
	write(file)
	_, ok = cache.get(file, now, true)
	require.True(t, ok)
	require.NoError(t, os.Remove(file))
	_, ok = cache.get(file, now.Add(settingsTTL), false)
	require.False(t, ok)
	alt := filepath.Join(dir, "other")
	write(alt)
	if os.Symlink(alt, file) == nil {
		_, ok = cache.get(file, now, true)
		require.False(t, ok)
	}
}
