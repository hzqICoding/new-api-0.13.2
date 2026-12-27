package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestIngressTrustedProxies(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const (
		peer   = "192.0.2.3:3210"
		client = "198.51.100.88"
		allow  = "192.0.2.3, 2001:db8:1::/64"
	)
	for _, tc := range []struct {
		name, raw, remote, input, want string
		duplicate, invalid             bool
	}{
		{"missing", "", peer, client, "192.0.2.3", false, false},
		{"mixed", "192.0.2.3,broken", peer, client, "192.0.2.3", false, true},
		{"wildcard", "0.0.0.0/0", peer, client, "192.0.2.3", false, true},
		{"wildcard6", "::/0", peer, client, "192.0.2.3", false, true},
		{"mappedNet", "::ffff:0:0/96", peer, client, "192.0.2.3", false, true},
		{"badMask", "192.0.2.3/24", peer, client, "192.0.2.3", false, true},
		{"trailing", allow + ",", peer, client, "192.0.2.3", false, true},
		{"direct", allow, "192.0.2.4:80", client, "192.0.2.4", false, false},
		{"trusted", allow, peer, client, client, false, false},
		{"no-real", allow, peer, "", "192.0.2.3", false, false},
		{"trusted-ipv6", allow, "[2001:db8:1::3]:80", "2001:db8:2::5", "2001:db8:2::5", false, false},
		{"mapped", allow, "[::ffff:192.0.2.3]:443", "::ffff:" + client, client, false, false},
		{"bad-header", allow, peer, "unknown", "192.0.2.3", false, false},
		{"multicast", allow, peer, "ff02::1", "192.0.2.3", false, false},
		{"chain", allow, peer, client + ", 203.0.113.1", "192.0.2.3", false, false},
		{"duplicate", allow, peer, client, "192.0.2.3", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := gin.New()
			g.TrustedPlatform = "CF-Connecting-IP"
			err := ConfigureTrustedProxies(g, tc.raw)
			require.Equal(t, tc.invalid, err != nil)
			g.GET("/", func(c *gin.Context) {
				require.Equal(t, tc.want, c.ClientIP())
				require.Equal(t, tc.remote, c.Request.RemoteAddr)
				for _, key := range []string{"Forwarded", "X-Forwarded-For", "CF-Connecting-IP", "True-Client-IP", "X-Client-IP", "X-Original-Forwarded-For"} {
					require.Empty(t, c.Request.Header.Values(key))
				}
				if tc.want == "192.0.2.3" || tc.want == "192.0.2.4" {
					require.Empty(t, c.GetHeader("X-Real-IP"))
				} else {
					require.Equal(t, tc.want, c.GetHeader("X-Real-IP"))
				}
				require.Equal(t, "websocket", c.GetHeader("Upgrade"))
				require.Equal(t, "https", c.GetHeader("X-Forwarded-Proto"))
				c.Status(204)
			})
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = tc.remote
			for _, key := range []string{"Forwarded", "X-Forwarded-For", "CF-Connecting-IP", "True-Client-IP", "X-Client-IP", "X-Original-Forwarded-For"} {
				r.Header.Set(key, "203.0.113.21, 192.0.2.9")
			}
			r.Header.Set("X-Real-IP", tc.input)
			if tc.duplicate {
				r.Header["x-real-ip"] = []string{client}
			}
			r.Header.Set("Upgrade", "websocket")
			r.Header.Set("X-Forwarded-Proto", "https")
			w := httptest.NewRecorder()
			g.ServeHTTP(w, r)
			require.Equal(t, 204, w.Code)
		})
	}
}
