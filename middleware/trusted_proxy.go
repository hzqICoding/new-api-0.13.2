package middleware

import (
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strings"

	"github.com/gin-gonic/gin"
)

const TrustedProxiesEnv = "NEWAPI_TRUSTED_PROXIES"

var errInvalidTrustedProxy = errors.New("invalid trusted proxy configuration")

// ConfigureTrustedProxies is called once, before registering routes. Only
// immediate peers that overwrite X-Real-IP may be configured. A bad entry
// invalidates the whole list, never silently enabling Gin's trust-all default.
func ConfigureTrustedProxies(engine *gin.Engine, raw string) error {
	engine.TrustedPlatform = ""
	engine.AppEngine = false
	engine.ForwardedByClientIP = false
	engine.RemoteIPHeaders = []string{"X-Real-IP"}
	if err := engine.SetTrustedProxies(nil); err != nil {
		return errInvalidTrustedProxy
	}
	peers, err := parseTrustedPeers(raw)
	if err != nil {
		peers = nil
	}
	if len(peers) > 0 {
		cidrs := make([]string, len(peers))
		for i, p := range peers {
			cidrs[i] = p.String()
		}
		if engine.SetTrustedProxies(cidrs) != nil {
			_ = engine.SetTrustedProxies(nil)
			peers = nil
			err = errInvalidTrustedProxy
		} else {
			engine.ForwardedByClientIP = true
		}
	}
	engine.Use(func(c *gin.Context) {
		cleanProxyHeaders(c.Request, peers)
		c.Next()
	})
	return err
}

func parseTrustedPeers(raw string) ([]netip.Prefix, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var prefixes []netip.Prefix
	for item := range strings.SplitSeq(raw, ",") {
		item = strings.TrimSpace(item)
		p, err := netip.ParsePrefix(item)
		if err != nil {
			a, e := netip.ParseAddr(item)
			if e != nil || a.Zone() != "" {
				return nil, errInvalidTrustedProxy
			}
			a = a.Unmap()
			p = netip.PrefixFrom(a, a.BitLen())
		}
		if !p.IsValid() || p.Bits() == 0 || p.Addr().Is4In6() || p.Masked() != p || p.Addr().IsUnspecified() || p.Addr().IsMulticast() {
			return nil, errInvalidTrustedProxy
		}
		prefixes = append(prefixes, p)
	}
	return prefixes, nil
}

// Do not trust the first address of an XFF chain. Even the trusted
// ingress may have appended to a client-provided value. Keep RemoteAddr
// intact so readiness can independently check the actual TCP peer.
func cleanProxyHeaders(r *http.Request, trusted []netip.Prefix) {
	var candidate string
	n := 0
	for name, values := range r.Header {
		switch {
		case strings.EqualFold(name, "X-Real-IP"):
			n += len(values)
			if len(values) == 1 {
				candidate = strings.TrimSpace(values[0])
			}
		case strings.EqualFold(name, "X-Forwarded-For"), strings.EqualFold(name, "Forwarded"),
			strings.EqualFold(name, "CF-Connecting-IP"), strings.EqualFold(name, "True-Client-IP"),
			strings.EqualFold(name, "X-Client-IP"), strings.EqualFold(name, "X-Original-Forwarded-For"):
		default:
			continue
		}
		delete(r.Header, name)
	}
	if len(trusted) == 0 || n != 1 || candidate == "" {
		return
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return
	}
	peer, err := netip.ParseAddr(host)
	if err != nil || peer.Zone() != "" {
		return
	}
	for _, p := range trusted {
		if !p.Contains(peer.Unmap()) {
			continue
		}
		a, err := netip.ParseAddr(candidate)
		if err == nil && a.Zone() == "" && !a.Unmap().IsUnspecified() && !a.Unmap().IsMulticast() {
			r.Header.Set("X-Real-IP", a.Unmap().String())
		}
		return
	}
}
