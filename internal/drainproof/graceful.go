package drainproof

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"
)

func GracePeriod() time.Duration {
	n, err := strconv.Atoi(os.Getenv("NEWAPI_SHUTDOWN_SECONDS"))
	if err != nil || n < 1 || n > 120 {
		n = 20
	}
	return time.Duration(n) * time.Second
}

// GracefulServe owns the lifecycle of both the ordinary and proof listeners.
// The server must not exit on ErrServerClosed before Shutdown has returned.
func GracefulServe(addr string, handler http.Handler) error {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	return serveSignals(&http.Server{Handler: handler}, l)
}
func serveSignals(s *http.Server, l net.Listener) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return serveUntil(ctx, s, l, GracePeriod())
}
func serveUntil(ctx context.Context, s *http.Server, l net.Listener, limit time.Duration) error {
	// Also count upgrade handlers: net/http stops tracking hijacked sockets.
	var handlers sync.WaitGroup
	original := s.Handler
	s.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlers.Add(1)
		defer handlers.Done()
		original.ServeHTTP(w, r)
	})
	exited := make(chan error, 1)
	go func() { exited <- s.Serve(l) }()
	select {
	case err := <-exited:
		return err
	case <-ctx.Done():
	}
	drain, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	s.SetKeepAlivesEnabled(false)
	err := s.Shutdown(drain)
	if err != nil {
		_ = s.Close()
		return err
	}
	if err := <-exited; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	done := make(chan struct{})
	go func() { handlers.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-drain.Done():
		return drain.Err()
	}
}
