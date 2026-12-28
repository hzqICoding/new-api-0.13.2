package writerlease

import (
	"context"
	"database/sql"
	_ "github.com/glebarez/go-sqlite"
	"testing"
	"time"
)

func testLease(t *testing.T) (*sql.DB, *Guard) {
	t.Helper()
	db, err := sql.Open("sqlite", t.TempDir()+"/control.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err = db.Exec("CREATE TABLE carpool_writer_leases(service text primary key,holder text,lease_epoch integer,expires_ms integer,renewals integer,enabled integer,boot_id TEXT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO carpool_writer_leases VALUES('service','source',42," + sqliteNow + "+60000,0,1,'')"); err != nil {
		t.Fatal(err)
	}
	g := New(db, Config{"service", "source", 42}, true)
	return db, g
}
func TestLeaseDoesNotResurrectAfterExpiry(t *testing.T) {
	db, g := testLease(t)
	clock := time.Now()
	g.now = func() time.Time { return clock }
	if g.Valid() || g.Renew(context.Background()) != nil {
		t.Fatal("startup")
	}
	clock = clock.Add(59 * time.Second)
	if !g.Valid() {
		t.Fatal("too early")
	}
	clock = clock.Add(time.Second)
	if g.Valid() || g.Renew(context.Background()) == nil {
		t.Fatal("resurrected")
	}
	_, _ = db.Exec("UPDATE carpool_writer_leases SET expires_ms=" + sqliteNow + "-1")
	if New(db, g.cfg, true).Renew(context.Background()) == nil {
		t.Fatal("expired owner resumed on restart")
	}
}
func TestLeaseTakeoverAndDisconnection(t *testing.T) {
	db, g := testLease(t)
	ctx := context.Background()
	if g.Renew(ctx) != nil {
		t.Fatal("boot")
	}
	tx, err := g.LockExternal(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("UPDATE carpool_writer_leases SET lease_epoch=43,holder='second',boot_id=''")
	if err != nil {
		t.Fatal(err)
	}
	if g.Assert(ctx, db) == nil || g.Valid() || g.Renew(ctx) == nil {
		t.Fatal("old epoch authorized")
	}
	next := New(db, Config{"service", "second", 43}, true)
	if next.Renew(ctx) != nil {
		t.Fatal("current generation")
	}
	db.Close()
	if next.Renew(ctx) == nil {
		t.Fatal("disconnected successful renewal")
	}
	if _, err = next.LockExternal(ctx); err == nil {
		t.Fatal("offline write authorized")
	}
}
func TestLeaseRejectIncompleteConfiguration(t *testing.T) {
	for _, k := range []string{"CARPOOL_WRITER_LEASE_ENABLED", "CARPOOL_WRITER_ID", "CARPOOL_WRITER_EPOCH", stateEnv} {
		t.Setenv(k, "")
	}
	if _, enabled, e := Environment("local"); e != nil || enabled {
		t.Fatal("legacy configuration")
	}
	t.Setenv("CARPOOL_WRITER_ID", "test")
	if _, _, e := Environment("local"); e == nil {
		t.Fatal("partial configuration")
	}
	t.Setenv("CARPOOL_WRITER_LEASE_ENABLED", "true")
	t.Setenv("CARPOOL_WRITER_EPOCH", "1")
	if _, _, e := Environment("local"); e == nil {
		t.Fatal("unbound writer enabled")
	}
	t.Setenv(stateEnv, "/run/writer/instance.key")
	if _, enabled, e := Environment("local"); e != nil || !enabled {
		t.Fatal("valid config rejected")
	}
}

func TestLeaseCannotShareBootGeneration(t *testing.T) {
	db, first := testLease(t)
	ctx := context.Background()
	if err := first.Renew(ctx); err != nil {
		t.Fatal(err)
	}
	duplicate := New(db, first.cfg, true)
	if duplicate.Renew(ctx) == nil || duplicate.Valid() {
		t.Fatal("two processes acquired the same role")
	}
	if first.Renew(ctx) != nil || first.Assert(ctx, db) != nil {
		t.Fatal("owner displaced")
	}
}

func TestLeaseBlockedLogDoesNotDelayExit(t *testing.T) {
	_, g := testLease(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	block := make(chan struct{})
	defer close(block)
	exited := make(chan struct{})
	if err := g.Start(ctx, func(s string) {
		if s == "self_stop" {
			<-block
		}
	}, func() { close(exited) }); err != nil {
		t.Fatal(err)
	}
	g.Stop()
	select {
	case <-exited:
	case <-time.After(time.Second):
		t.Fatal("stalled logging delayed halt")
	}
}
