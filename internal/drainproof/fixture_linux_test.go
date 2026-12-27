//go:build linux

package drainproof

import (
	"net/http"
	"os"
	"testing"
	"time"
)

func TestProofLinuxFixture(t *testing.T) {
	if os.Getenv("PHASE106_PROOF_FIXTURE") != "1" {
		t.Skip("requires private Linux namespace")
	}
	host, _ := os.Hostname()
	if host != "arm-106-lab" {
		t.Fatal("wrong host")
	}
	m := http.NewServeMux()
	m.HandleFunc("/done", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok")) })
	m.HandleFunc("/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: first\n\n"))
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(30 * time.Second):
		}
	})
	m.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(30 * time.Second):
		}
	})
	m.HandleFunc("/socket", func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = rw.Flush()
		_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
		_, _ = rw.ReadByte()
	})
	if e := Serve("/run/lab/ingress-http-idle.json", "127.0.0.1:3000", m, nil); e != nil {
		t.Fatal(e)
	}
}
