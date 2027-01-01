package middleware

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/internal/admission"
	"github.com/andybalholm/brotli"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type syntheticBody struct{ count int }

func (r *syntheticBody) Read(b []byte) (int, error) { r.count++; clear(b); return len(b), nil }

func budgetRouter(t *testing.T, s *admission.Scheduler, allow bool, panicAfter bool) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	old := constant.MaxRequestBodyMB
	constant.MaxRequestBodyMB = 128
	t.Cleanup(func() { constant.MaxRequestBodyMB = old })
	r := gin.New()
	r.Use(DecompressRequestMiddleware(), BodyStorageCleanup())
	r.POST("/v1/chat/completions", func(c *gin.Context) {
		if !allow {
			c.AbortWithStatus(401)
			return
		}
		ticket, err := s.Acquire(c.Request.Context(), 77, c.Request.ContentLength, time.Now().Add(time.Second))
		if err != nil {
			require.True(t, abortBodyAdmission(c, err))
			return
		}
		c.Request = c.Request.WithContext(admission.WithTicket(c.Request.Context(), ticket))
		storage, err := common.GetBodyStorage(c)
		if err != nil {
			if !abortBodyAdmission(c, err) {
				c.AbortWithStatus(400)
			}
			return
		}
		if panicAfter {
			panic("injected after read")
		}
		c.JSON(200, gin.H{"size": storage.Size()})
	})
	return r
}

func bodyCheck(t *testing.T, r http.Handler, body io.Reader, encoding string, declared int64) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", body)
	req.ContentLength = declared
	if declared < 0 {
		req.TransferEncoding = []string{"chunked"}
	}
	if encoding != "" {
		req.Header.Set("Content-Encoding", encoding)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestBodyAdmissionBeforeAuth(t *testing.T) {
	s := admission.New()
	r := budgetRouter(t, s, false, false)
	for _, enc := range []string{"gzip", "br", "identity", ""} {
		src := new(syntheticBody)
		require.Equal(t, 401, bodyCheck(t, r, src, enc, -1).Code)
		require.Zero(t, src.count)
		require.Equal(t, 413, bodyCheck(t, r, src, enc, 64*admission.MiB+1).Code)
		require.Zero(t, src.count)
	}
	require.Zero(t, s.Snapshot().Live.Admitted)
}

func TestBodyAdmissionDecodedLimit(t *testing.T) {
	s := admission.New()
	r := budgetRouter(t, s, true, false)
	for _, encoding := range []string{"gzip", "br"} {
		var out bytes.Buffer
		var dst io.WriteCloser
		if encoding == "gzip" {
			dst, _ = gzip.NewWriterLevel(&out, gzip.BestSpeed)
		} else {
			dst = brotli.NewWriterLevel(&out, 1)
		}
		n, err := io.CopyN(dst, new(syntheticBody), 64*admission.MiB+1)
		require.NoError(t, err)
		require.Equal(t, 64*admission.MiB+1, n)
		require.NoError(t, dst.Close())
		w := bodyCheck(t, r, bytes.NewReader(out.Bytes()), encoding, int64(out.Len()))
		require.Equal(t, 413, w.Code)
		require.Zero(t, s.Snapshot().Live.TotalBytes)
	}
	require.Equal(t, 413, bodyCheck(t, r, io.LimitReader(new(syntheticBody), 64*admission.MiB+1), "", -1).Code)
	require.Equal(t, 200, bodyCheck(t, r, io.LimitReader(new(syntheticBody), 64*admission.MiB), "", 64*admission.MiB).Code)
	require.Equal(t, 400, bodyCheck(t, r, strings.NewReader("invalid"), "gzip", 7).Code)
	require.Equal(t, 415, bodyCheck(t, r, strings.NewReader("unsupported"), "gzip, br", -1).Code)
	require.Zero(t, s.Snapshot().Live.TotalBytes)
}

func TestBodyAdmissionMidstreamUpgrade(t *testing.T) {
	s := admission.New()
	require.NoError(t, s.Configure(admission.Config{Mode: admission.Enforce, ThresholdMiB: 8, Wait: 3 * time.Second}))
	r := budgetRouter(t, s, true, false)
	for _, tc := range []struct{ user, size, want int }{{51, 60, 503}, {77, 9, 429}} {
		slot, err := s.Acquire(context.Background(), tc.user, int64(tc.size)*admission.MiB, time.Time{})
		require.NoError(t, err)
		source := new(syntheticBody)
		start := time.Now()
		w := bodyCheck(t, r, io.LimitReader(source, 20*admission.MiB), "", -1)
		require.Equal(t, tc.want, w.Code)
		require.NotEmpty(t, w.Header().Get("Retry-After"))
		require.Less(t, time.Since(start), 2*time.Second)
		require.Less(t, source.count, 300)
		require.Equal(t, int64(tc.size)*admission.MiB, s.Snapshot().Live.TotalBytes)
		slot.Close()
		require.Zero(t, s.Snapshot().Live.TotalBytes)
	}
}

func TestBodyAdmissionPanicCleanup(t *testing.T) {
	s := admission.New()
	r := budgetRouter(t, s, true, true)
	require.Panics(t, func() { bodyCheck(t, r, io.LimitReader(new(syntheticBody), 9*admission.MiB), "", 9*admission.MiB) })
	stats := s.Snapshot().Live
	require.Zero(t, stats.TotalBytes)
	require.Zero(t, stats.LargeUsers)
	require.Zero(t, stats.Parsing)
}
