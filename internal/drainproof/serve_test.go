package drainproof

import (
	"net"
	"net/http"
	"testing"
	"time"
)

func TestExcludeOnlyCompleteHTTP(t *testing.T) {
	for _, tt := range []struct {
		name, text string
		length     int64
		upgrade    bool
		want       bool
	}{
		{"body", "GET / HTTP/1.1\r\nHost: local\r\n\r\n", 0, false, true},
		{"posted", "POST / HTTP/1.1\r\nContent-Length: 2\r\n\r\n{}", 2, false, true},
		{"partial", "POST / HTTP/1.1\r\nContent-Length: 2\r\n\r\n{", 2, false, false},
		{"more", "GET / HTTP/1.1\r\nHost: local\r\n\r\nGE", 0, false, false},
		{"upgrade", "GET / HTTP/1.1\r\nConnection: Upgrade\r\n\r\n", 0, true, false},
		{"unknown", "POST / HTTP/1.1\r\nHost: local\r\n\r\n", -1, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			src, dst := net.Pipe()
			defer src.Close()
			defer dst.Close()
			_ = src.SetDeadline(time.Now().Add(time.Second))
			c := &conn{Conn: src}
			go func() { _, _ = dst.Write([]byte(tt.text)) }()
			var buf [3]byte
			for n := 0; n < len(tt.text); {
				i, e := c.Read(buf[:])
				if e != nil {
					t.Fatal(e)
				}
				n += i
			}
			req := &http.Request{Proto: "HTTP/1.1", Header: http.Header{}, ContentLength: tt.length}
			if tt.upgrade {
				req.Header.Set("Upgrade", "websocket")
			}
			c.request(req)
			if c.lastIdle != 0 {
				t.Fatal("idle before completion")
			}
			c.idle(100)
			if (c.lastIdle != 0) != tt.want {
				t.Fatal("incorrect certificate")
			}
		})
	}
}
