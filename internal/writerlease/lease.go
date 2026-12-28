// Package writerlease validates an externally assigned writer generation.
// Standby processes never elect themselves. The control table is populated
// only by the maintenance plane after the previous owner is fenced.
package writerlease

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

const TTL = 60 * time.Second
const Renewal = 5 * time.Second
const DelayedEscalation = 180 * time.Second
const mysqlNow = "CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS UNSIGNED)"
const sqliteNow = "CAST((julianday('now') - 2440587.5)*86400000 AS INTEGER)"

var ErrStopped = errors.New("writer lease unavailable")
var safeName = regexp.MustCompile("^[a-zA-Z0-9_.-]{1,64}$")

type Config struct {
	Service, Holder string
	Epoch           int64
}

func Environment(service string) (Config, bool, error) {
	enabled := os.Getenv("CARPOOL_WRITER_LEASE_ENABLED")
	owner := os.Getenv("CARPOOL_WRITER_ID")
	epoch := os.Getenv("CARPOOL_WRITER_EPOCH")
	if (enabled == "" || enabled == "false") && owner == "" && epoch == "" && os.Getenv(stateEnv) == "" {
		return Config{}, false, nil
	}
	n, err := strconv.ParseInt(epoch, 10, 64)
	if enabled != "true" || os.Getenv(stateEnv) == "" || !safeName.MatchString(owner) || !safeName.MatchString(service) || n <= 0 || err != nil {
		return Config{}, false, ErrStopped
	}
	return Config{service, owner, n}, true, nil
}

type Guard struct {
	cfg            Config
	boot           string
	db             *sql.DB
	now            func() time.Time
	mu             sync.Mutex
	boundary       atomic.Pointer[time.Time]
	stopped        atomic.Bool
	clockSQL, lock string
	bound          bool
	instancePath   string
	instance       *instance
	done           chan struct{}
}

func New(db *sql.DB, cfg Config, sqliteLab bool) *Guard {
	// Production requires an out-of-band instance commitment and an
	// exclusive kernel lock. The legacy unbound path is for SQLite tests.
	var boot [16]byte
	rand.Read(boot[:])
	path := os.Getenv(stateEnv)
	g := &Guard{
		boot: hex.EncodeToString(boot[:]), cfg: cfg, db: db, now: leaseTime,
		bound: !sqliteLab || path != "", instancePath: path, done: make(chan struct{}),
		clockSQL: mysqlNow, lock: " LOCK IN SHARE MODE",
	}
	if sqliteLab {
		g.clockSQL = sqliteNow
		g.lock = ""
	}
	return g
}

const LocalSafetyMargin = 15 * time.Second

// LocalEligible only applies to the enrolled, TTL-protected SQLite writer.
// It is never a substitute for checking wallet transactions or external calls.
func (g *Guard) LocalEligible() bool {
	return g != nil && g.bound && g.cfg.Service == "codex2api" && g.cfg.Holder != "maintenance-only"
}

func (g *Guard) Valid() bool      { return g == nil || g.remaining(0) }
func (g *Guard) LocalReady() bool { return g.LocalEligible() && g.remaining(LocalSafetyMargin) }

func (g *Guard) remaining(margin time.Duration) bool {
	for {
		p := g.boundary.Load()
		if p == nil || g.stopped.Load() {
			return false
		}
		now := g.now()
		// A goroutine may have been descheduled across multiple renewals.
		if p != g.boundary.Load() {
			continue
		}
		if now.IsZero() || !now.Before(*p) {
			g.Stop()
			return false
		}
		return p.Sub(now) >= margin && !g.stopped.Load()
	}
}

// The authority trigger supplies the new expiry. Without that trigger the
// sentinel cannot pass the in-transaction readback, so the UPDATE rolls back.
// No ordinary renewal can revive an expired process. Only a new process
// holding the original host file can replace the old boot within this epoch.
func (g *Guard) update(c context.Context, tx *sql.Tx, first bool) (sql.Result, error) {
	if !g.bound {
		boot := g.boot
		if first {
			boot = ""
		}
		return tx.ExecContext(c, "UPDATE carpool_writer_leases SET boot_id=?, expires_ms="+g.clockSQL+"+60000, renewals=renewals+1 WHERE boot_id=? AND service=? AND holder=? AND lease_epoch=? AND expires_ms>"+g.clockSQL+" AND enabled=1", g.boot, boot, g.cfg.Service, g.cfg.Holder, g.cfg.Epoch)
	}
	q := "UPDATE carpool_writer_leases SET boot_id=?, expires_ms=0, renewals=renewals+1 WHERE service=? AND holder=? AND lease_epoch=? AND instance_id=? AND enabled=1 AND "
	args := []any{g.boot, g.cfg.Service, g.cfg.Holder, g.cfg.Epoch, g.instance.binding}
	if first {
		q += "((boot_id='' AND renewals=0 AND expires_ms>" + g.clockSQL + ")"
		if g.cfg.Holder != "maintenance-only" {
			q += " OR (length(boot_id)=32 AND renewals>0)"
		}
		q += ")"
	} else {
		q += "boot_id=? AND expires_ms>" + g.clockSQL
		args = append(args, g.boot)
	}
	return tx.ExecContext(c, q, args...)
}

func (g *Guard) Renew(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stopped.Load() || g.db == nil || g.cfg.Epoch <= 0 || !safeName.MatchString(g.cfg.Holder) || !safeName.MatchString(g.cfg.Service) {
		return ErrStopped
	}
	before := g.boundary.Load()
	start := g.now()
	if start.IsZero() || before != nil && !g.Valid() {
		g.Stop()
		return ErrStopped
	}
	if g.bound && g.instance == nil {
		identity, err := openInstance(g.instancePath, g.cfg)
		if err != nil {
			g.Stop()
			return ErrStopped
		}
		g.instance = identity
	}
	c, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	tx, e := g.db.BeginTx(c, nil)
	if e != nil {
		return ErrStopped
	}
	defer tx.Rollback()
	// The deadline supplied by the DB uses its own clock. A delayed reply
	// never grants a fresh 60 seconds starting from the receipt of that reply.
	res, e := g.update(c, tx, before == nil)
	if e != nil {
		if errors.Is(e, sql.ErrNoRows) {
			g.Stop()
		}
		return ErrStopped
	}
	n, e := res.RowsAffected()
	if e != nil || n != 1 {
		if e == nil {
			g.Stop()
		}
		return ErrStopped
	}
	until := start.Add(TTL)
	if g.bound {
		// Require the actual database grant, not just one affected row. An
		// absent trigger or a stale TTL policy must never authorize 60 s of
		// local work. Count from before the request, never from its reply.
		var remaining int64
		q, args := g.query("expires_ms - " + g.clockSQL)
		err := tx.QueryRowContext(c, q, args...).Scan(&remaining)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && remaining < (TTL-Renewal).Milliseconds()) {
			g.Stop()
		}
		if err != nil || g.stopped.Load() {
			return ErrStopped
		}
		until = start.Add(time.Duration(min(remaining, TTL.Milliseconds())) * time.Millisecond)
	}
	if !g.within(until) || before != nil && !g.Valid() {
		return ErrStopped
	}
	if tx.Commit() != nil || g.stopped.Load() || !g.within(until) || before != nil && !g.Valid() {
		return ErrStopped
	}
	g.boundary.Store(&until)
	if !g.Valid() {
		return ErrStopped
	}
	return nil
}

func (g *Guard) within(until time.Time) bool {
	now := g.now()
	return !now.IsZero() && now.Before(until)
}

func (g *Guard) query(projection string) (string, []any) {
	q := "SELECT " + projection + " FROM carpool_writer_leases WHERE service=? AND holder=? AND lease_epoch=? AND boot_id=? AND enabled=1 AND expires_ms>" + g.clockSQL
	args := []any{g.cfg.Service, g.cfg.Holder, g.cfg.Epoch, g.boot}
	if g.bound {
		q += " AND instance_id=?"
		args = append(args, g.instance.binding)
	}
	return q + g.lock, args
}

type RowQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (g *Guard) Assert(ctx context.Context, tx RowQuerier) error {
	if g == nil || !g.Valid() || ctx.Err() != nil {
		return ErrStopped
	}
	q, args := g.query("lease_epoch")
	var n int64
	e := tx.QueryRowContext(ctx, q, args...).Scan(&n)
	if errors.Is(e, sql.ErrNoRows) || (e == nil && n != g.cfg.Epoch) {
		g.Stop()
	}
	if e != nil || n != g.cfg.Epoch || !g.Valid() {
		return ErrStopped
	}
	return nil
}

// Pin is for external operations and the strict legacy test path.
// Its SQL lock lifetime is independent of the caller's HTTP cancellation.
// Enrolled SQLite traffic never consumes a pin.
type Pin struct {
	*sql.Tx
	conn  *sql.Conn
	owner *Guard
	once  sync.Once
	err   error
}

func (p *Pin) Rollback() error {
	p.once.Do(func() {
		p.err = p.Tx.Rollback()
		_ = p.conn.Close()
	})
	return p.err
}
func (p *Pin) Recheck() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return p.owner.Assert(ctx, p.Tx)
}

func (g *Guard) LockExternal(ctx context.Context) (*Pin, error) {
	if g == nil || !g.Valid() || ctx.Err() != nil {
		return nil, ErrStopped
	}
	acquire, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	conn, e := g.db.Conn(acquire)
	if e != nil {
		return nil, ErrStopped
	}
	// The connector enforces timeouts. No auto-rollback on business cancel.
	tx, e := conn.BeginTx(context.WithoutCancel(ctx), nil)
	if e != nil {
		conn.Close()
		return nil, ErrStopped
	}
	pin := &Pin{Tx: tx, conn: conn, owner: g}
	if g.Assert(acquire, tx) != nil || ctx.Err() != nil {
		pin.Rollback()
		return nil, ErrStopped
	}
	return pin, nil
}

// Only proven loss or expiry is terminal. A failed network round-trip
// neither advances the deadline nor gives the caller a new permission.
func (g *Guard) Stop() {
	if g.stopped.CompareAndSwap(false, true) && g.done != nil {
		close(g.done)
	}
}

func notify(log func(string), event string) {
	done := make(chan struct{})
	go func() { defer close(done); log(event) }()
	timer := time.NewTimer(20 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
}
func (g *Guard) Start(ctx context.Context, log func(string), halt func()) error {
	if log == nil || halt == nil || ctx.Err() != nil {
		return ErrStopped
	}
	if g.Renew(ctx) != nil {
		g.Close()
		return ErrStopped
	}
	go func() {
		ticker := time.NewTicker(Renewal)
		defer ticker.Stop()
		bad := false
		for {
			select {
			case <-ctx.Done():
				g.Stop()
				return
			case <-g.done:
				return
			case <-ticker.C:
				e := g.Renew(ctx)
				if e != nil && !bad {
					notify(log, "renewal_failed")
				}
				if e == nil && bad {
					notify(log, "renewed")
				}
				bad = e != nil
				if g.stopped.Load() {
					return
				}
			}
		}
	}()
	go func() {
		// Independent watchdog: a stalled SQL driver cannot delay the stop.
		for {
			if !g.Valid() {
				if ctx.Err() == nil {
					notify(log, "self_stop")
					halt()
				}
				return
			}
			d := min(g.boundary.Load().Sub(g.now()), 250*time.Millisecond)
			timer := time.NewTimer(d)
			select {
			case <-ctx.Done():
				g.Stop()
				timer.Stop()
				return
			case <-g.done:
				timer.Stop()
			case <-timer.C:
			}
		}
	}()
	notify(log, "active")
	return nil
}
