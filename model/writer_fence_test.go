package model

import (
	"context"
	"database/sql"
	"github.com/QuantumNous/new-api/internal/writerlease"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"testing"
)

func TestWriterEpochCommitAndRollback(t *testing.T) {
	ctx := context.Background()
	raw, e := sql.Open("sqlite", t.TempDir()+"/fence.sqlite3")
	if e != nil {
		t.Fatal(e)
	}
	defer raw.Close()
	raw.SetMaxOpenConns(1)
	for _, q := range []string{"CREATE TABLE carpool_writer_leases(service text primary key,holder text,lease_epoch integer,expires_ms integer,renewals integer,enabled integer,boot_id TEXT NOT NULL)", "INSERT INTO carpool_writer_leases VALUES('new-api','blue',10,9000000000000,0,1,'')", "CREATE TABLE ledger (amount integer)"} {
		if _, e = raw.Exec(q); e != nil {
			t.Fatal(e)
		}
	}
	g := writerlease.New(raw, writerlease.Config{Service: "new-api", Holder: "blue", Epoch: 10}, true)
	if g.Renew(ctx) != nil {
		t.Fatal("boot")
	}
	pool := &fencedPool{raw: raw, g: g}
	db, e := gorm.Open(sqlite.Dialector{Conn: pool}, &gorm.Config{})
	if e != nil {
		t.Fatal(e)
	}
	prev := currentWriter.Swap(&writerFence{valid: g.Valid, check: func(ctx context.Context, p gorm.ConnPool) error { return g.Assert(ctx, p) }})
	defer currentWriter.Store(prev)
	if AssertWriterLease(db) == nil {
		t.Fatal("transaction expected")
	}
	if e = db.Transaction(func(tx *gorm.DB) error {
		if err := AssertWriterLease(tx); err != nil {
			return err
		}
		return tx.Exec("INSERT INTO ledger VALUES(7)").Error
	}); e != nil {
		t.Fatal(e)
	}
	if e = db.Exec("INSERT INTO ledger VALUES(9)").Error; e != nil {
		t.Fatal(e)
	}
	if e = db.Transaction(func(tx *gorm.DB) error {
		if e := tx.Exec("INSERT INTO ledger VALUES(11)").Error; e != nil {
			return e
		}
		return tx.Exec("UPDATE carpool_writer_leases SET lease_epoch=12").Error
	}); e == nil {
		t.Fatal("commit accepted generation mismatch")
	}
	if WriterLeaseReady() || db.Exec("INSERT INTO ledger VALUES(16)").Error == nil {
		t.Fatal("stale writer active")
	}
	var sum int
	if e = raw.QueryRow("SELECT SUM(amount) FROM ledger").Scan(&sum); e != nil || sum != 16 {
		t.Fatal("rollback mismatch", sum, e)
	}
}
