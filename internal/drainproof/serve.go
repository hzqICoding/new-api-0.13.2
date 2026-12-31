// Package drainproof supports optional, opt-in shutdown evidence.
// Plain HTTP/1.1 only. No URLs, headers, request body, secrets or peer
// addresses are retained. Ambiguous or incomplete requests are never idle.
package drainproof

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type connKey struct{}
type conn struct {
	net.Conn
	mu                            sync.Mutex
	read, header, body, completed uint64
	lastIdle                      int64
	delim                         int
	active, valid, disabled       bool
}

func (c *conn) Read(buf []byte) (int, error) {
	n, err := c.Conn.Read(buf)
	if n == 0 {
		return n, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lastIdle = 0
	if !c.disabled && c.header == 0 {
		const sep = "\r\n\r\n"
		for i, b := range buf[:n] {
			if b == sep[c.delim] {
				c.delim++
			} else if b == '\r' {
				c.delim = 1
			} else {
				c.delim = 0
			}
			if c.delim == len(sep) {
				c.header = c.read + uint64(i+1)
				break
			}
		}
	}
	c.read += uint64(n)
	return n, err
}
func (c *conn) request(r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.active = true
	c.valid = !c.disabled && r.Proto == "HTTP/1.1" && r.TLS == nil &&
		!r.Close && r.ContentLength >= 0 && len(r.TransferEncoding) == 0 &&
		r.Header.Get("Upgrade") == "" && r.Method != http.MethodConnect &&
		r.Header.Get("Expect") == "" && c.header > 0
	if c.valid {
		c.body = uint64(r.ContentLength)
	}
}
func (c *conn) idle(now int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.active || !c.valid || c.header+c.body != c.read {
		// Pipelined input, an unread request, or an unsupported protocol.
		c.disabled = true
		c.lastIdle = 0
		return
	}
	c.completed += c.read
	c.header, c.read, c.body, c.delim = 0, 0, 0, 0
	c.active, c.valid = false, false
	c.lastIdle = now
}

type listener struct{ net.Listener }

func (l listener) Accept() (net.Conn, error) {
	s, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &conn{Conn: s}, nil
}

type observer struct{ conns sync.Map }

func (o *observer) state(s net.Conn, state http.ConnState) {
	c, ok := s.(*conn)
	if !ok {
		return
	}
	switch state {
	case http.StateNew:
		o.conns.Store(c, struct{}{})
	case http.StateIdle:
		c.idle(monotonic())
	case http.StateClosed, http.StateHijacked:
		o.conns.Delete(c)
	}
}
func Serve(path, addr string, handler http.Handler, warn func()) error {
	if path == "" || filepath.Base(path) != "ingress-http-idle.json" || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return errors.New("invalid drain proof location")
	}
	base := filepath.Dir(path)
	if real, err := filepath.EvalSymlinks(base); err != nil || real != base {
		return errors.New("untrusted proof directory")
	}
	st, err := os.Stat(base)
	if err != nil || !st.IsDir() || st.Mode().Perm()&0022 != 0 || !rootOwned(st) {
		return errors.New("untrusted proof directory")
	}
	id, err := identity()
	if err != nil {
		return err
	}
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	defer l.Close()
	var o observer
	s := &http.Server{ConnState: o.state, ConnContext: func(ctx context.Context, c net.Conn) context.Context { return context.WithValue(ctx, connKey{}, c) }, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, ok := r.Context().Value(connKey{}).(*conn); ok {
			c.request(r)
		}
		handler.ServeHTTP(w, r)
	})}
	done := make(chan struct{})
	defer close(done)
	go func() {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		warned := false
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if err := publish(path, id, &o); err != nil {
					if !warned && warn != nil {
						warn()
					}
					warned = true
				} else {
					warned = false
				}
			}
		}
	}()
	return serveSignals(s, listener{l})
}
