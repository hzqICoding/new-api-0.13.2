package drainproof

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Local-only endpoint used by the isolated edge replay. No database,
// deployment environment, upstream or credentials are needed.
func TestDrain142Process(t *testing.T) {
	dir := os.Getenv("DRAIN142_FIXTURE")
	if dir == "" {
		t.Skip("isolated edge replay only")
	}
	port := os.Getenv("DRAIN142_PORT")
	if port == "" {
		port = "0"
	}
	l, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Generation", os.Getenv("DRAIN142_GENERATION"))
		w.Header().Set("X-Connection", r.RemoteAddr)
		if r.URL.Path == "/stream" {
			_, _ = io.WriteString(w, "first\n")
			w.(http.Flusher).Flush()
			time.Sleep(500 * time.Millisecond)
		}
		_, _ = io.WriteString(w, "end\n")
	})
	if err = os.WriteFile(dir+"/addr", []byte(l.Addr().String()), 0600); err != nil {
		t.Fatal(err)
	}
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(dir + "/stop"); err == nil {
				stop()
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	if err = serveUntil(ctx, &http.Server{Handler: h}, l, 3*time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestDrain142Graceful(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	end := make(chan error, 1)
	wait := make(chan struct{})
	var conns atomic.Int64
	s := &http.Server{ConnState: func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			conns.Add(1)
		}
	}, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/s" {
			_, _ = io.WriteString(w, "first\n")
			w.(http.Flusher).Flush()
			<-wait
		}
		_, _ = io.WriteString(w, "last\n")
	})}
	go func() { end <- serveUntil(ctx, s, l, 3*time.Second) }()
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	url := "http://" + l.Addr().String()
	for range 12 {
		r, e := client.Get(url)
		if e != nil {
			t.Fatal(e)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		r.Body.Close()
	}
	if conns.Load() != 1 {
		t.Fatal("pool not reused")
	}
	r, e := client.Get(url + "/s")
	if e != nil {
		t.Fatal(e)
	}
	defer r.Body.Close()
	f := bufio.NewReader(r.Body)
	if first, _ := f.ReadString('\n'); first != "first\n" {
		t.Fatal("no initial frame")
	}
	idle, e := client.Get(url)
	if e != nil {
		t.Fatal(e)
	}
	_, _ = io.Copy(io.Discard, idle.Body)
	idle.Body.Close()
	cancel()
	deadline := time.Now().Add(time.Second)
	for {
		conn, e := net.DialTimeout("tcp", l.Addr().String(), 100*time.Millisecond)
		if e != nil {
			break
		}
		_ = conn.Close()
		if time.Now().After(deadline) {
			t.Fatal("still listening")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case <-end:
		t.Fatal("exited before final frame")
	default:
	}
	close(wait)
	tail, e := io.ReadAll(f)
	if e != nil || string(tail) != "last\n" {
		t.Fatal("incomplete body")
	}
	if err = <-end; err != nil {
		t.Fatal(err)
	}
}

func TestDrain142Timeout(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var wg sync.WaitGroup
	wg.Go(func() {
		r, e := (&http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{}}).Get("http://" + l.Addr().String())
		if e == nil {
			r.Body.Close()
		}
	})
	err = serveUntil(ctx, &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { cancel(); <-r.Context().Done() })}, l, 100*time.Millisecond)
	if err != context.DeadlineExceeded {
		t.Fatalf("expected deadline, got %v", err)
	}
	wg.Wait()
}
