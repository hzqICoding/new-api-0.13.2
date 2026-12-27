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
	if (enabled == "" || enabled == "false") && owner == "" && epoch == "" {
		return Config{}, false, nil
	}
	n, err := strconv.ParseInt(epoch, 10, 64)
	if enabled != "true" || !safeName.MatchString(owner) || !safeName.MatchString(service) || n <= 0 || err != nil {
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
}

func New(db *sql.DB, cfg Config, sqliteLab bool) *Guard {
	// A second live process with a copied node identity must not share
	// this generation. Only the takeover transaction may clear boot_id.
	var boot [16]byte
	rand.Read(boot[:])
	g := &Guard{boot: hex.EncodeToString(boot[:]), cfg: cfg, db: db, now: time.Now, clockSQL: mysqlNow, lock: " LOCK IN SHARE MODE"}
	if sqliteLab {
		g.clockSQL = sqliteNow
		g.lock = ""
	}
	return g
}
func (g *Guard) Valid() bool {
	if g == nil {
		return true
	}
	p := g.boundary.Load()
	if p == nil || g.stopped.Load() {
		return false
	}
	if !g.now().Before(*p) {
		g.stopped.Store(true)
		return false
	}
	return true
}
func (g *Guard) Renew(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stopped.Load() || g.db == nil || g.cfg.Epoch <= 0 || !safeName.MatchString(g.cfg.Holder) || !safeName.MatchString(g.cfg.Service) {
		return ErrStopped
	}
	before := g.boundary.Load()
	start := g.now()
	if before != nil && !g.Valid() {
		return ErrStopped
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
	owner := g.boot
	if before == nil {
		owner = ""
	}
	stmt := "UPDATE carpool_writer_leases SET boot_id=?, expires_ms=" + g.clockSQL + "+60000, renewals=renewals+1 WHERE boot_id=? AND service=? AND holder=? AND lease_epoch=? AND expires_ms>" + g.clockSQL + " AND enabled=1"
	res, e := tx.ExecContext(c, stmt, g.boot, owner, g.cfg.Service, g.cfg.Holder, g.cfg.Epoch)
	if e != nil {
		return ErrStopped
	}
	n, e := res.RowsAffected()
	if e != nil || n != 1 {
		if e == nil {
			g.stopped.Store(true)
		}
		return ErrStopped
	}
	until := start.Add(TTL)
	if !g.now().Before(until) || before != nil && !g.Valid() {
		return ErrStopped
	}
	if tx.Commit() != nil || g.stopped.Load() || !g.now().Before(until) || before != nil && !g.Valid() {
		return ErrStopped
	}
	g.boundary.Store(&until)
	return nil
}

func (g *Guard) Query() (string, []any) {
	return "SELECT lease_epoch FROM carpool_writer_leases WHERE service=? AND holder=? AND lease_epoch=? AND boot_id=? AND enabled=1 AND expires_ms>" + g.clockSQL + g.lock, []any{g.cfg.Service, g.cfg.Holder, g.cfg.Epoch, g.boot}
}

type RowQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (g *Guard) Assert(ctx context.Context, tx RowQuerier) error {
	if !g.Valid() {
		return ErrStopped
	}
	q, args := g.Query()
	var n int64
	e := tx.QueryRowContext(ctx, q, args...).Scan(&n)
	if errors.Is(e, sql.ErrNoRows) {
		g.stopped.Store(true)
	}
	if e != nil || n != g.cfg.Epoch || !g.Valid() {
		return ErrStopped
	}
	return nil
}

// Pin is owned by the SQLite operation, not by the caller's HTTP
// context. Context cancellation must not release the MySQL lock before
// the synchronous operation has returned and the final check has run.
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
	if !g.Valid() || ctx.Err() != nil {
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

// A control-plane failure *after* a local write is ambiguous. Fence this
// process and require reconciliation instead of attempting the write again.
func (g *Guard) Stop() { g.stopped.Store(true) }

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
	if g.Renew(ctx) != nil {
		return ErrStopped
	}
	go func() {
		ticker := time.NewTicker(Renewal)
		defer ticker.Stop()
		bad := false
		for {
			select {
			case <-ctx.Done():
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
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
	notify(log, "active")
	return nil
}
