package common

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"

	"github.com/QuantumNous/new-api/internal/admission"
	"github.com/gin-gonic/gin"
)

// A single logical input reservation backs either an in-memory body or a
// spool and its sole materialized view. Disk rereads must not allocate a
// new full-sized slice every time distributor, billing and relay consult it.
type admittedStorage struct {
	BodyStorage
	mu     sync.Mutex
	cached []byte
	closed bool
}

func (s *admittedStorage) Bytes() ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrStorageClosed
	}
	if s.cached != nil {
		return s.cached, nil
	}
	b, err := s.BodyStorage.Bytes()
	if err == nil {
		s.cached = b
	}
	return b, err
}
func (s *admittedStorage) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	s.cached = nil
	return s.BodyStorage.Close()
}

// decoderBudget reads at most one fixed-size scratch block ahead. No byte
// is retained in a cache or exposed to the parser before Resize succeeds.
type decoderBudget struct {
	ctx           context.Context
	src           io.Reader
	t             *admission.Ticket
	actual, limit int64
}

const bodyBlock = 32 << 10

func (r *decoderBudget) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.src.Read(p[:min(int64(len(p)), bodyBlock, r.limit-r.actual+1)])
	if n != 0 {
		r.actual += int64(n)
		if r.actual > r.limit {
			return 0, ErrRequestBodyTooLarge
		}
		if e := r.t.Resize(r.actual); e != nil {
			return 0, e
		}
	}
	return n, err
}

func readAdmittedBody(ctx context.Context, src io.Reader, declared, maxBytes int64) (BodyStorage, error) {
	t := admission.FromContext(ctx)
	limit := min(maxBytes, t.BodyLimit())
	if t.BodyLimit() == admission.CompactBodyLimit {
		limit = admission.CompactBodyLimit
	}
	if declared > limit {
		return nil, ErrRequestBodyTooLarge
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if declared > 0 {
		if err := t.Resize(declared); err != nil {
			return nil, err
		}
		if IsDiskCacheEnabled() && declared >= GetDiskCacheThresholdBytes() && IsDiskCacheAvailable(declared) {
			disk, err := newDiskStorageFromReader(io.LimitReader(src, declared), limit, GetDiskCachePath())
			if err != nil {
				return nil, err
			}
			if disk.Size() != declared {
				_ = disk.Close()
				return nil, io.ErrUnexpectedEOF
			}
			if err := expectEnd(src, declared == limit); err != nil {
				_ = disk.Close()
				return nil, err
			}
			IncrementDiskCacheHits()
			return &admittedStorage{BodyStorage: disk}, nil
		}
		data := make([]byte, declared)
		if _, err := io.ReadFull(src, data); err != nil {
			return nil, err
		}
		// net/http normally enforces Content-Length. Check custom readers too.
		if err := expectEnd(src, declared == limit); err != nil {
			return nil, err
		}
		return newMemoryStorage(data), nil
	}
	r := &decoderBudget{ctx: ctx, src: src, t: t, limit: limit}
	if IsDiskCacheEnabled() && IsDiskCacheAvailable(limit) {
		disk, err := newDiskStorageFromReader(r, limit, GetDiskCachePath())
		if err != nil {
			return nil, err
		}
		IncrementDiskCacheHits()
		return &admittedStorage{BodyStorage: disk}, nil
	}
	// Keep chunks until EOF. Geometric ReadAll growth can make two full
	// backing arrays live before quota is checked. Charge the consolidation
	// workspace before allocating the contiguous view.
	var chunks [][]byte
	var emptyReads, used int
	var scratch [bodyBlock]byte
	for {
		n, err := r.Read(scratch[used:])
		if n == 0 && err == nil {
			emptyReads++
			if emptyReads > 100 {
				return nil, io.ErrNoProgress
			}
		} else {
			emptyReads = 0
		}
		if err != nil && err != io.EOF {
			return nil, err
		}
		used += n
		if used == len(scratch) || (err == io.EOF && used > 0) {
			block := make([]byte, used)
			copy(block, scratch[:used])
			chunks = append(chunks, block)
			used = 0
		}
		if err != nil {
			break
		}
	}
	if len(chunks) == 1 {
		return newMemoryStorage(chunks[0]), nil
	}
	release, err := t.ReserveCopy(r.actual)
	if err != nil {
		return nil, err
	}
	defer release()
	out := make([]byte, 0, r.actual)
	for _, chunk := range chunks {
		out = append(out, chunk...)
	}
	return newMemoryStorage(out), nil
}

func expectEnd(r io.Reader, atLimit bool) error {
	var one [1]byte
	n, e := io.ReadFull(r, one[:])
	if n != 0 {
		if atLimit {
			return ErrRequestBodyTooLarge
		}
		return errors.New("request size differs from declared length")
	}
	if e == io.EOF {
		return nil
	}
	return e
}

// A reference is acquired before handing a body to net/http. The
// transport may close it asynchronously even after Client.Do returns.
type bodyLifetime struct {
	mu       sync.Mutex
	pending  int
	finished bool
	release  func()
}

func (l *bodyLifetime) hold() func() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pending++
	return sync.OnceFunc(func() { l.done(false) })
}
func (l *bodyLifetime) done(last bool) {
	l.mu.Lock()
	if last {
		l.finished = true
	} else {
		l.pending--
	}
	var release func()
	if l.finished && l.pending == 0 {
		release = l.release
		l.release = nil
	}
	l.mu.Unlock()
	if release != nil {
		release()
	}
}

const inputLifeKey = "relay_input_lifetime"

func inboundLife(c *gin.Context, t *admission.Ticket) *bodyLifetime {
	if v, ok := c.Get(inputLifeKey); ok {
		return v.(*bodyLifetime)
	}
	storage, _ := c.Get(KeyBodyStorage)
	l := &bodyLifetime{release: func() {
		defer t.Close()
		if bs, ok := storage.(BodyStorage); ok {
			_ = bs.Close()
		}
	}}
	c.Set(inputLifeKey, l)
	return l
}

func FinishRelayBody(c *gin.Context) {
	t := admission.FromContext(c.Request.Context())
	if t == nil {
		CleanupBodyStorage(c)
		return
	}
	l := inboundLife(c, t)
	defer l.done(true)
	EndRelayAttempt(c)
	c.Set(KeyBodyStorage, nil)
	c.Set(KeyRequestBody, nil)
	c.Request.Body = http.NoBody
}
