package model

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/internal/writerlease"
	mysqldriver "github.com/go-sql-driver/mysql"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

// Fenced mode requires a provisioned MySQL schema, a single transactional log
// database, and an explicitly assigned lease. No in-band CREATE/ALTER, no
// leader election and no unrestricted prepared statements on the raw pool.
func openWriterDB(dsn string, cfg writerlease.Config) (*gorm.DB, error) {
	return openWriterDBWithHalt(dsn, cfg, func() { os.Exit(75) })
}

func openWriterDBWithHalt(dsn string, cfg writerlease.Config, halt func()) (*gorm.DB, error) {
	if os.Getenv("LOG_SQL_DSN") != "" || strings.TrimSpace(dsn) == "" || !DurableSeatWalletEnabled() {
		return nil, ErrWriterUnavailable
	}
	parsed, err := mysqldriver.ParseDSN(dsn)
	if err != nil || parsed.DBName == "" || parsed.MultiStatements {
		return nil, ErrWriterUnavailable
	}
	parsed.ParseTime = true
	control := parsed.Clone()
	control.Timeout, control.ReadTimeout, control.WriteTimeout = 2*time.Second, 2*time.Second, 2*time.Second
	ctl, err := sql.Open("mysql", control.FormatDSN())
	if err != nil {
		return nil, ErrWriterUnavailable
	}
	ctl.SetMaxOpenConns(2)
	ctl.SetMaxIdleConns(1)
	success := false
	ctx, stop := context.WithCancel(context.Background())
	lease := writerlease.New(ctl, cfg, false)
	defer func() {
		if !success {
			stop()
			lease.Close()
			_ = ctl.Close()
		}
	}()
	if lease.Start(ctx, func(event string) { common.SysLog("[writer_lease] event=" + event) }, halt) != nil {
		return nil, ErrWriterUnavailable
	}
	raw, err := sql.Open("mysql", parsed.FormatDSN())
	if err != nil {
		return nil, ErrWriterUnavailable
	}
	defer func() {
		if !success {
			_ = raw.Close()
		}
	}()
	pool := &fencedPool{raw: raw, g: lease}
	db, err := gorm.Open(mysql.New(mysql.Config{Conn: pool}), &gorm.Config{PrepareStmt: false})
	if err != nil {
		return nil, ErrWriterUnavailable
	}
	if !db.Migrator().HasTable(&SeatWalletOperation{}) || !db.Migrator().HasTable(&SeatWalletEvent{}) || !db.Migrator().HasColumn(&SeatWalletOperation{}, "token_identity") || !SeatIsolationReady(db) {
		return nil, ErrWriterUnavailable
	}
	if !db.Migrator().HasTable(&SeatAccessPolicy{}) || !MidjourneyLegacyPaymentReady(db) {
		return nil, ErrWriterUnavailable
	}
	if cycleLedgerEnabled() && (!db.Migrator().HasTable(&SeatCycleWindowBalance{}) || !SeatCreditSchemaReady(db)) {
		return nil, ErrWriterUnavailable
	}
	currentWriter.Store(&writerFence{epoch: cfg.Epoch, valid: lease.Valid, check: func(ctx context.Context, tx gorm.ConnPool) error { return lease.Assert(ctx, tx) }})
	stopWriter = func() { stop(); lease.Close(); _ = ctl.Close() }
	success = true
	return db, nil
}

var stopWriter func()

type fencedPool struct {
	raw *sql.DB
	g   *writerlease.Guard
}

func (p *fencedPool) GetDBConn() (*sql.DB, error) { return p.raw, nil }
func (p *fencedPool) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	if !p.g.Valid() {
		return nil, ErrWriterUnavailable
	}
	tx, err := p.raw.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	if p.g.Assert(ctx, tx) != nil {
		_ = tx.Rollback()
		return nil, ErrWriterUnavailable
	}
	return &fencedTx{Tx: tx, g: p.g, ctx: ctx}, nil
}
func (p *fencedPool) PrepareContext(context.Context, string) (*sql.Stmt, error) {
	return nil, ErrWriterUnavailable
}
func sqlVerb(q string) string {
	q = strings.TrimSpace(q)
	if k := strings.IndexAny(q, " \n\r\t"); k > 0 {
		q = q[:k]
	}
	return strings.ToUpper(q)
}
func readOnlyStatement(q string) bool {
	switch sqlVerb(q) {
	case "SELECT", "SHOW", "DESCRIBE", "EXPLAIN":
		return true
	}
	return false
}
func moneyOrDataStatement(q string) bool {
	switch sqlVerb(q) {
	case "INSERT", "UPDATE", "DELETE", "REPLACE", "SAVEPOINT", "RELEASE", "ROLLBACK":
		return true
	}
	return false
}
func (p *fencedPool) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	if !p.g.Valid() || !readOnlyStatement(q) {
		return nil, ErrWriterUnavailable
	}
	return p.raw.QueryContext(ctx, q, args...)
}
func (p *fencedPool) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	if !p.g.Valid() || !readOnlyStatement(q) {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		return p.raw.QueryRowContext(cancelled, "SELECT 1")
	}
	return p.raw.QueryRowContext(ctx, q, args...)
}
func (p *fencedPool) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	if !moneyOrDataStatement(q) {
		return nil, ErrWriterUnavailable
	}
	conn, err := p.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	t := conn.(*fencedTx)
	defer t.Rollback()
	result, err := t.ExecContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	if err = t.Commit(); err != nil {
		return nil, err
	}
	return result, nil
}

type fencedTx struct {
	*sql.Tx
	g   *writerlease.Guard
	ctx context.Context
}

func (t *fencedTx) PrepareContext(context.Context, string) (*sql.Stmt, error) {
	return nil, ErrWriterUnavailable
}
func (t *fencedTx) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	if !t.g.Valid() || !moneyOrDataStatement(q) {
		return nil, ErrWriterUnavailable
	}
	return t.Tx.ExecContext(ctx, q, args...)
}
func (t *fencedTx) Commit() error {
	if t.g.Assert(t.ctx, t.Tx) != nil {
		_ = t.Rollback()
		return ErrWriterUnavailable
	}
	return t.Tx.Commit()
}

// OpenWalletMaintenance requires its own short-lived generation. It never
// inherits an active server's boot_id, and cannot create or renew a live
// service generation. Reconciliation is explicitly offline.
func OpenWalletMaintenance(dsn string) (func(), error) {
	cfg, on, err := writerlease.Environment("new-api")
	if err != nil || !on || cfg.Holder != "maintenance-only" || !DurableSeatWalletEnabled() || os.Getenv("LOG_SQL_DSN") != "" {
		return nil, ErrWriterUnavailable
	}
	common.UsingMySQL = true
	initCol()
	db, err := openWriterDB(dsn, cfg)
	if err != nil {
		return nil, err
	}
	DB, LOG_DB = db, db
	return func() { _ = CloseDB() }, nil
}
