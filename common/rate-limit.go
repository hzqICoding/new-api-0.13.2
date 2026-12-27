package common

import (
	"container/heap"
	"math"
	"os"
	"strconv"
	"sync"
	"time"
)

const (
	DefaultRateLimitMaxKeys = 32768
	maxRateLimitKeys        = 1 << 20
)

// RateLimitStats is a point-in-time aggregate; it never exposes keys or timestamps.
type RateLimitStats struct {
	Keys, MaxKeys, PeakKeys                        int
	Evictions, Expired, CapacityRejected, Rebuilds uint64
}

type InMemoryRateLimiter struct {
	mutex               sync.Mutex
	store               map[string]*rateLimitEntry
	cold, hot           rateLimitHeap
	stats               RateLimitStats
	sequence, rebuiltAt uint64
	expirationDuration  time.Duration
	timer               *time.Timer
	initialized, closed bool
}

// Init is idempotent. The zero value also accepts requests before Init
// (e.g. a Redis fallback); a later Init installs the cleanup policy.
func (l *InMemoryRateLimiter) Init(expirationDuration time.Duration) {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	if l.initialized || l.closed {
		return
	}
	l.prepare()
	l.initialized = true
	l.expirationDuration = expirationDuration
	if len(l.store) > 0 {
		l.schedule()
	}
}

func (l *InMemoryRateLimiter) prepare() {
	if l.store != nil {
		return
	}
	limit, err := strconv.Atoi(os.Getenv("NEWAPI_RATE_LIMIT_MAX_KEYS"))
	if err != nil || limit < 1 || limit > maxRateLimitKeys {
		limit = DefaultRateLimitMaxKeys
	}
	l.stats.MaxKeys = limit
	l.store = make(map[string]*rateLimitEntry)
}

func (l *InMemoryRateLimiter) Stats() RateLimitStats {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	s := l.stats
	s.Keys = len(l.store)
	return s
}

func (l *InMemoryRateLimiter) Len() int { return l.Stats().Keys }

// Close permanently stops cleanup and releases all keys. Calls are safe
// concurrently with Init and Request. New requests after Close are denied.
func (l *InMemoryRateLimiter) Close() {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	l.closed = true
	if l.timer != nil {
		l.timer.Stop()
		l.timer = nil
	}
	l.store, l.cold, l.hot = nil, nil, nil
}

// Schedule a single one-shot cleanup only while there are keys to expire.
// All timer ownership changes, including rearming, are under mutex.
func (l *InMemoryRateLimiter) schedule() {
	if l.expirationDuration > 0 && l.timer == nil {
		l.timer = time.AfterFunc(max(time.Second, l.expirationDuration), l.cleanup)
	}
}

func (l *InMemoryRateLimiter) cleanup() {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	l.timer = nil
	if l.closed {
		return
	}
	l.sweep(time.Now().Unix())
	if len(l.store) > 0 {
		l.schedule()
	}
}

// Periodic maintenance only. Rebuild after expiry or a full table turnover
// to release map buckets and compact both indexes. Hold mutex throughout.
func (l *InMemoryRateLimiter) sweep(now int64) {
	if l.expirationDuration <= 0 {
		return
	}
	ttl := int64(l.expirationDuration / time.Second)
	for k, e := range l.store {
		if now-e.latest.second > ttl && e.until <= now {
			delete(l.store, k)
			l.stats.Expired++
		}
	}
	if len(l.store) == len(l.cold)+len(l.hot) && l.stats.Evictions-l.rebuiltAt < uint64(l.stats.MaxKeys) {
		return
	}
	live := make(map[string]*rateLimitEntry, len(l.store))
	l.cold, l.hot = nil, nil
	for key, e := range l.store {
		live[key] = e
		q := l.index(e)
		e.index = len(*q)
		*q = append(*q, e)
	}
	l.store = live
	heap.Init(&l.cold)
	heap.Init(&l.hot)
	l.stats.Rebuilds++
	l.rebuiltAt = l.stats.Evictions
}

// Request uses the same Unix-second sliding window as the original limiter.
// Rejected attempts never append to the history or extend the idle TTL.
func (l *InMemoryRateLimiter) Request(key string, maxRequestNum int, duration int64) bool {
	l.mutex.Lock()
	defer l.mutex.Unlock()
	return l.request(key, maxRequestNum, duration, time.Now().Unix())
}

// request is called with mutex held. Its explicit time also allows exact
// tests at the opening second of a rolling window.
func (l *InMemoryRateLimiter) request(key string, limit int, duration, now int64) bool {
	if l.closed || limit <= 0 || duration <= 0 || now > math.MaxInt64-duration {
		return false
	}
	l.prepare()
	e := l.store[key]
	if e == nil {
		if len(l.store) >= l.stats.MaxKeys && !l.makeRoom(now) {
			l.stats.CapacityRejected++
			return false
		}
		e = &rateLimitEntry{key: key, index: -1}
		l.store[key] = e
		l.stats.PeakKeys = max(l.stats.PeakKeys, len(l.store))
		if len(l.store) == 1 {
			l.schedule()
		}
	}
	previous := l.index(e)
	e.trim(now, duration)
	if e.total >= limit {
		return false
	}
	e.record(now)
	e.until = now + duration
	// Even a single hit is valuable on low-budget routes (e.g. email).
	e.protected = e.total > 1 || limit <= 2
	if !e.protected {
		l.sequence++
		e.order = l.sequence
	}
	q := l.index(e)
	if e.index >= 0 && q != previous {
		heap.Remove(previous, e.index)
	}
	if e.index < 0 {
		heap.Push(q, e)
	} else {
		heap.Fix(q, e.index)
	}
	return true
}

func (l *InMemoryRateLimiter) index(e *rateLimitEntry) *rateLimitHeap {
	if e.protected {
		return &l.hot
	}
	return &l.cold
}

// At capacity, prefer a finished protected window, otherwise evict the
// oldest one-off key.
// A stream of new keys cannot reset an active repeat visitor's budget.
// If all windows are protected, deny new keys until one window ends.
func (l *InMemoryRateLimiter) makeRoom(now int64) bool {
	q := &l.cold
	if len(l.hot) > 0 && l.hot[0].until <= now {
		q = &l.hot
	}
	if len(*q) == 0 {
		return false
	}
	e := heap.Pop(q).(*rateLimitEntry)
	delete(l.store, e.key)
	l.stats.Evictions++
	return true
}

// Group accepted timestamps by second. The first second is inline, so a
// lone request never allocates a queue proportional to its route limit.
type rateLimitBucket struct {
	second int64
	count  int
}

type rateLimitEntry struct {
	key       string
	latest    rateLimitBucket
	older     []rateLimitBucket
	total     int
	until     int64
	index     int
	order     uint64
	protected bool
}

func (e *rateLimitEntry) trim(now, duration int64) {
	if now-e.latest.second >= duration {
		e.older = nil
		e.latest = rateLimitBucket{}
		e.total = 0
		return
	}
	for len(e.older) > 0 && now-e.older[0].second >= duration {
		e.total -= e.older[0].count
		e.older = e.older[1:]
	}
}

func (e *rateLimitEntry) record(now int64) {
	if e.latest.second != now {
		if e.latest.count > 0 {
			e.older = append(e.older, e.latest)
		}
		e.latest = rateLimitBucket{second: now}
	}
	e.latest.count++
	e.total++
}

// Each entry belongs to exactly one heap. Admission and index updates
// are O(log maxKeys), with no key scans on the request path.
type rateLimitHeap []*rateLimitEntry

func (h rateLimitHeap) Len() int { return len(h) }
func (h rateLimitHeap) Less(i, j int) bool {
	if h[i].protected {
		return h[i].until < h[j].until
	}
	// FIFO across routes. A shorter window must not make every new
	// global key the first victim of the paired critical-route key.
	return h[i].order < h[j].order
}
func (h rateLimitHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index, h[j].index = i, j
}
func (h *rateLimitHeap) Push(v any) {
	e := v.(*rateLimitEntry)
	e.index = len(*h)
	*h = append(*h, e)
}
func (h *rateLimitHeap) Pop() any {
	i := len(*h) - 1
	e := (*h)[i]
	(*h)[i] = nil
	*h = (*h)[:i]
	e.index = -1
	return e
}
