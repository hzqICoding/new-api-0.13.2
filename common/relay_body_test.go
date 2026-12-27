package common

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/internal/admission"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const testMiB = admission.MiB

func ticketTestContext(t *testing.T, size int64, mode admission.Mode) (*gin.Context, *admission.Scheduler) {
	t.Helper()
	s := admission.New()
	require.NoError(t, s.Configure(admission.Config{Mode: mode, ThresholdMiB: 8, Wait: 3 * time.Second}))
	ctx := context.Background()
	ticket, err := s.Acquire(ctx, 17, size, time.Now().Add(3*time.Second))
	require.NoError(t, err)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/responses", bytes.NewReader(make([]byte, max(size, 0)))).WithContext(admission.WithTicket(ctx, ticket))
	t.Cleanup(func() {
		FinishRelayBody(c)
		v := s.Snapshot().Live
		require.Zero(t, v.TotalBytes)
		require.Zero(t, v.Parsing)
		require.Zero(t, v.LargeUsers)
	})
	return c, s
}

func TestRelayBodyStorageSharedView(t *testing.T) {
	old := GetDiskCacheConfig()
	t.Cleanup(func() { SetDiskCacheConfig(old) })
	for _, disk := range []bool{false, true} {
		SetDiskCacheConfig(DiskCacheConfig{Enabled: disk, ThresholdMB: 1, MaxSizeMB: 200, Path: t.TempDir()})
		c, s := ticketTestContext(t, 10*testMiB, admission.Enforce)
		bs, err := GetBodyStorage(c)
		require.NoError(t, err)
		require.Equal(t, disk, bs.IsDisk())
		first, err := bs.Bytes()
		require.NoError(t, err)
		next, err := bs.Bytes()
		require.NoError(t, err)
		require.Same(t, &first[0], &next[0])
		require.Equal(t, 10*testMiB, s.Snapshot().Live.TotalBytes)
		FinishRelayBody(c)
		FinishRelayBody(c)
		_, err = bs.Bytes()
		require.ErrorIs(t, err, ErrStorageClosed)
	}
}

func TestRelayBodyRawBorrowOutlivesHandler(t *testing.T) {
	c, s := ticketTestContext(t, 10*testMiB, admission.Enforce)
	require.NoError(t, PrepareRelayAttempt(c, false))
	bs, err := GetBodyStorage(c)
	require.NoError(t, err)
	req, err := http.NewRequest("POST", "http://local.invalid", RelayReader(c, bs))
	require.NoError(t, err)
	require.NoError(t, TrackRelayTransport(c, req))
	RelayHeaders(c, 103)
	require.Equal(t, 1, s.Snapshot().Live.Parsing)
	RelayHeaders(c, 200)
	require.Zero(t, s.Snapshot().Live.Parsing)
	require.Equal(t, 1, s.Snapshot().Live.LargeUsers)
	FinishRelayBody(c)
	require.Equal(t, 10*testMiB, s.Snapshot().Live.TotalBytes)
	n, err := io.Copy(io.Discard, req.Body)
	require.NoError(t, err)
	require.Equal(t, 10*testMiB, n)
	require.NoError(t, req.Body.Close())
	require.Zero(t, s.Snapshot().Live.TotalBytes)
}

func TestRelayBodyReencodedAsyncAndRetry(t *testing.T) {
	c, s := ticketTestContext(t, 10*testMiB, admission.Enforce)
	require.NoError(t, PrepareRelayAttempt(c, true))
	require.Equal(t, 20*testMiB, s.Snapshot().Live.TotalBytes)
	payload := map[string]string{"label": "<hello>&\n北京"}
	b, err := MarshalRelay(c, payload)
	require.NoError(t, err)
	plain, err := Marshal(payload)
	require.NoError(t, err)
	require.Equal(t, plain, b)
	n := int64(len(b))
	require.Equal(t, 10*testMiB+n, s.Snapshot().Live.TotalBytes)
	req, err := http.NewRequest("POST", "http://local.invalid", bytes.NewBuffer(b))
	require.NoError(t, err)
	require.NoError(t, TrackRelayTransport(c, req))
	replay, err := req.GetBody()
	require.NoError(t, err)
	RelayHeaders(c, 503)
	EndRelayAttempt(c)
	require.Equal(t, 10*testMiB+n, s.Snapshot().Live.TotalBytes)
	require.Zero(t, s.Snapshot().Live.Parsing)
	require.NoError(t, PrepareRelayAttempt(c, true))
	require.Equal(t, 1, s.Snapshot().Live.Parsing)
	require.Equal(t, 20*testMiB+n, s.Snapshot().Live.TotalBytes)
	FinishRelayBody(c)
	require.Equal(t, n, s.Snapshot().Live.TotalBytes)
	require.NoError(t, req.Body.Close())
	require.Equal(t, n, s.Snapshot().Live.TotalBytes)
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() { defer wg.Done(); _ = replay.Close() }()
	}
	wg.Wait()
	require.Zero(t, s.Snapshot().Live.TotalBytes)
}

func TestRelayBodyCopyExceededBeforeConverter(t *testing.T) {
	c, s := ticketTestContext(t, 24*testMiB, admission.Enforce)
	require.NoError(t, PrepareRelayAttempt(c, true))
	_, err := RewriteRelay(c, make([]byte, 24*testMiB), func(in []byte) ([]byte, error) {
		t.Fatal("over-budget rewrite ran")
		return nil, nil
	})
	require.ErrorIs(t, err, admission.ErrCapacity)
	require.ErrorIs(t, RelayBudgetError(c), admission.ErrCapacity)
	require.Equal(t, 48*testMiB, s.Snapshot().Live.TotalBytes)
	c2, s2 := ticketTestContext(t, 40*testMiB, admission.Enforce)
	require.ErrorIs(t, PrepareRelayAttempt(c2, true), admission.ErrCapacity)
	require.Equal(t, 40*testMiB, s2.Snapshot().Live.TotalBytes)
}

func TestRelayBodyUnknownBoundariesAndCancel(t *testing.T) {
	c, s := ticketTestContext(t, -1, admission.Enforce)
	ctx := c.Request.Context()
	_, err := readAdmittedBody(ctx, bytes.NewReader([]byte("truncated")), 20, 32)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = readAdmittedBody(cancelled, bytes.NewReader([]byte("x")), -1, 32)
	require.ErrorIs(t, err, context.Canceled)
	_, err = readAdmittedBody(ctx, bytes.NewReader([]byte("12345")), -1, 4)
	require.ErrorIs(t, err, ErrRequestBodyTooLarge)
	data := bytes.Repeat([]byte("t"), 9<<20)
	b, err := readAdmittedBody(ctx, bytes.NewReader(data), -1, 16*testMiB)
	require.NoError(t, err)
	defer b.Close()
	actual, err := b.Bytes()
	require.NoError(t, err)
	require.Equal(t, data, actual)
	require.Equal(t, 9*testMiB, s.Snapshot().Live.TotalBytes)
	require.Equal(t, 18*testMiB, s.Snapshot().Live.PeakBytes)
}

type activeBodyReader struct {
	started, closed, unblock chan struct{}
}

func (r *activeBodyReader) Read([]byte) (int, error) {
	close(r.started)
	<-r.unblock
	return 0, io.ErrUnexpectedEOF
}
func (r *activeBodyReader) Close() error { close(r.closed); return nil }

func TestRelayBodyCloseWhileRead(t *testing.T) {
	c, s := ticketTestContext(t, 9*testMiB, admission.Enforce)
	require.NoError(t, PrepareRelayAttempt(c, true))
	src := &activeBodyReader{make(chan struct{}), make(chan struct{}), make(chan struct{})}
	req, _ := http.NewRequest("POST", "http://local.invalid", src)
	req.ContentLength = 9 * testMiB
	require.NoError(t, TrackRelayTransport(c, req))
	done := make(chan struct{})
	go func() { _, _ = req.Body.Read(make([]byte, 16)); close(done) }()
	<-src.started
	require.NoError(t, req.Body.Close())
	<-src.closed
	FinishRelayBody(c)
	require.Equal(t, 9*testMiB, s.Snapshot().Live.TotalBytes)
	close(src.unblock)
	<-done
	require.Zero(t, s.Snapshot().Live.TotalBytes)
}

func TestRelayBodyPassthroughAndRetryBudget(t *testing.T) {
	c, s := ticketTestContext(t, 24*testMiB, admission.Enforce)
	require.NoError(t, PrepareRelayAttempt(c, true))
	req, _ := http.NewRequest("POST", "http://local.invalid", bytes.NewReader(make([]byte, 24*testMiB)))
	require.NoError(t, TrackRelayTransport(c, req))
	RelayHeaders(c, 503)
	EndRelayAttempt(c)
	require.ErrorIs(t, PrepareRelayAttempt(c, true), admission.ErrCapacity)
	require.NoError(t, req.Body.Close())
	require.NoError(t, PrepareRelayAttempt(c, false))
	require.Equal(t, 24*testMiB, s.Snapshot().Live.TotalBytes)
}
