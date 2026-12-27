package common

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"sync"

	"github.com/QuantumNous/new-api/internal/admission"
	"github.com/gin-gonic/gin"
)

// Only the handler goroutine touches these keys. Asynchronous body readers
// own a reference to a lifetime and never access a reused gin.Context.
const attemptKey = "relay_attempt_budget"

type relayAttempt struct {
	ticket   *admission.Ticket
	buffer   *admission.Buffer
	lifetime *bodyLifetime
	err      error
}

func currentAttempt(c *gin.Context) *relayAttempt {
	v, _ := c.Get(attemptKey)
	a, _ := v.(*relayAttempt)
	return a
}

func PrepareRelayAttempt(c *gin.Context, reencode bool) error {
	t := admission.FromContext(c.Request.Context())
	if t == nil {
		return nil
	}
	EndRelayAttempt(c)
	if err := t.Retry(); err != nil {
		return err
	}
	storage, err := GetBodyStorage(c)
	if err != nil {
		return err
	}
	var size int64
	if reencode {
		size = storage.Size()
	}
	b, err := t.NewBuffer(size)
	if err != nil {
		return err
	}
	a := &relayAttempt{ticket: t, buffer: b, lifetime: &bodyLifetime{release: b.Close}}
	c.Set(attemptKey, a)
	return nil
}

func EndRelayAttempt(c *gin.Context) {
	if a := currentAttempt(c); a != nil {
		c.Set(attemptKey, nil)
		a.lifetime.done(true)
	}
}
func RelayBudgetError(c *gin.Context) error {
	if a := currentAttempt(c); a != nil {
		return a.err
	}
	return nil
}

func (a *relayAttempt) resize(n int64) error {
	if err := a.buffer.Resize(n); err != nil {
		a.err = err
		return err
	}
	return nil
}

// Reserve the final output slice before retaining the JSON encoder's bytes.
// Encoder scratch, parsed DTOs and transport internals are not body buffers.
func MarshalRelay(c *gin.Context, v any) ([]byte, error) {
	a := currentAttempt(c)
	if a == nil {
		return Marshal(v)
	}
	var out []byte
	err := encodeRelayJSON(v, func(p []byte) (int, error) {
		body := bytes.TrimSuffix(p, []byte{'\n'})
		if err := a.resize(int64(len(body))); err != nil {
			return 0, err
		}
		out = make([]byte, len(body))
		copy(out, body)
		return len(p), nil
	})
	return out, err
}

// During a full rewrite both old and new JSON buffers may be live. Reserve
// a second view before invoking the converter and reconcile its actual size.
func RewriteRelay(c *gin.Context, in []byte, convert func([]byte) ([]byte, error)) ([]byte, error) {
	a := currentAttempt(c)
	if a == nil {
		return convert(in)
	}
	release, err := a.ticket.ReserveCopy(int64(len(in)))
	if err != nil {
		a.err = err
		return nil, err
	}
	defer release()
	out, err := convert(in)
	if err != nil {
		return nil, err
	}
	if err = a.resize(int64(len(out))); err != nil {
		return nil, err
	}
	return out, nil
}

type heldTransportBody struct {
	mu     sync.Mutex
	reads  int
	closed bool
	body   io.ReadCloser
	once   sync.Once
	done   func()
	err    error
}

func (r *heldTransportBody) Read(p []byte) (int, error) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return 0, http.ErrBodyReadAfterClose
	}
	r.reads++
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.reads--
		last := r.closed && r.reads == 0
		r.mu.Unlock()
		if last {
			r.done()
		}
	}()
	return r.body.Read(p)
}
func (r *heldTransportBody) Close() error {
	r.once.Do(func() {
		defer func() {
			r.mu.Lock()
			r.closed = true
			last := r.reads == 0
			r.mu.Unlock()
			if last {
				r.done()
			}
		}()
		r.err = r.body.Close()
	})
	return r.err
}

// Attach before Client.Do. RoundTripper must close the request body even
// on failure, and may do so after returning a response. Don't close it early.
func TrackRelayTransport(c *gin.Context, req *http.Request) error {
	a := currentAttempt(c)
	if a == nil || req.Body == nil || req.Body == http.NoBody {
		return nil
	}
	if err := a.ticket.Retry(); err != nil {
		a.err = err
		return err
	}
	if _, raw := req.Body.(rawRelayBody); !raw && req.ContentLength > 0 {
		if err := a.resize(req.ContentLength); err != nil {
			return err
		}
	}
	l := a.lifetime
	if _, raw := req.Body.(rawRelayBody); raw {
		// Raw pass-through borrows the input. Use an independent reader so
		// rewinding a retry cannot mutate an earlier transport's cursor.
		s, err := GetBodyStorage(c)
		if err != nil {
			return err
		}
		buf, err := s.Bytes()
		if err != nil {
			return err
		}
		req.Body = io.NopCloser(bytes.NewReader(buf))
		l = inboundLife(c, a.ticket)
	}
	wrap := func(b io.ReadCloser) io.ReadCloser {
		return &heldTransportBody{body: b, done: l.hold()}
	}
	req.Body = wrap(req.Body)
	if previous := req.GetBody; previous != nil {
		req.GetBody = func() (io.ReadCloser, error) {
			b, err := previous()
			if err != nil {
				return nil, err
			}
			return wrap(b), nil
		}
	}
	return nil
}

type rawRelayBody struct{ io.Reader }

func (rawRelayBody) Close() error { return nil }

func RelayAdmissionStatus(err error) int {
	switch {
	case errors.Is(err, admission.ErrTooLarge), IsRequestBodyTooLargeError(err):
		return http.StatusRequestEntityTooLarge
	case errors.Is(err, admission.ErrUser):
		return http.StatusTooManyRequests
	case errors.Is(err, admission.ErrCapacity):
		return http.StatusServiceUnavailable
	}
	return 0
}

func RelayReader(c *gin.Context, s BodyStorage) io.Reader {
	if currentAttempt(c) != nil {
		return rawRelayBody{s}
	}
	return ReaderOnly(s)
}

func RelayHeaders(c *gin.Context, code int) {
	if code >= 200 {
		if t := admission.FromContext(c.Request.Context()); t != nil {
			t.Headers()
		}
	}
}
