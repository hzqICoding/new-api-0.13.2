package writerlease

import (
	"context"
	"database/sql"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mysql "github.com/go-sql-driver/mysql"
)

// The harness creates an empty, loopback-only authority with the same v2
// triggers as the reviewed migration. It never takes a service DSN.
func TestWriterMySQLV2(t *testing.T) {
	path := os.Getenv("WRITER_LAB_MYSQL_FILE")
	if path == "" {
		t.Skip("requires disposable MySQL authority")
	}
	b, err := os.ReadFile(path)
	if err != nil || !filepath.IsAbs(path) {
		t.Fatal("fixture configuration")
	}
	cfg, err := mysql.ParseDSN(strings.TrimSpace(string(b)))
	if err != nil || cfg.Net != "tcp" || !strings.HasPrefix(cfg.DBName, "writer_fixture_") || cfg.User != "fixture" || cfg.MultiStatements {
		t.Fatal("not a fixture")
	}
	if host, _, e := net.SplitHostPort(cfg.Addr); e != nil || host != "127.0.0.1" {
		t.Fatal("non-local fixture rejected")
	}
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal("mysql open")
	}
	defer db.Close()
	var count int
	if e := db.QueryRow("SELECT COUNT(*) FROM carpool_writer_leases").Scan(&count); e != nil || count != 0 {
		t.Fatal("expected fresh authority")
	}
	ctx := t.Context()
	var old, newIDs [2]string
	var inputs [2]Config
	var paths [2]string
	for i, service := range []string{"new-api", "codex2api"} {
		inputs[i] = Config{Service: service, Holder: "node1", Epoch: 7}
		paths[i] = keyFixture(t)
		old[i], err = InstanceID(paths[i], inputs[i])
		if err != nil {
			t.Fatal(err)
		}
		newIDs[i], err = InstanceID(paths[i], Config{Service: service, Holder: "node2", Epoch: 8})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec("INSERT INTO carpool_writer_leases (service,holder,lease_epoch,expires_ms,enabled,instance_id) VALUES(?,'node1',7,0,1,?)", service, old[i]); err != nil {
			t.Fatal(err)
		}
	}
	makeOwner := func(c Config, path string) *Guard {
		g := New(db, c, false)
		g.instancePath = path
		t.Cleanup(g.Close)
		return g
	}
	handoff := func() error {
		_, err := db.Exec("CALL advance_writer_pair(?,?,?,?,?)", "node1", 7, "node2", newIDs[0], newIDs[1])
		return err
	}
	assertOld := func() {
		if err := db.QueryRow("SELECT COUNT(*) FROM carpool_writer_leases WHERE holder='node1' AND lease_epoch=7").Scan(&count); err != nil || count != 2 {
			t.Fatal("partial promotion")
		}
	}
	for i, c := range inputs {
		assertDenied(t, makeOwner(c, keyFixture(t)))
		g := makeOwner(c, paths[i])
		if e := g.Renew(ctx); e != nil {
			t.Fatal("first claim", e)
		}
		assertDenied(t, makeOwner(c, paths[i]))
		if g.Renew(ctx) != nil || g.Assert(ctx, db) != nil {
			t.Fatal("renewal")
		}
		g.Close()
		again := makeOwner(c, paths[i])
		if again.Renew(ctx) != nil || again.boot == g.boot || again.Assert(ctx, db) != nil {
			t.Fatal("same node restart")
		}
		// Use a real row lock to force the 2s renewal to time out.
		blocker, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		var n int64
		if e := blocker.QueryRow("SELECT lease_epoch FROM carpool_writer_leases WHERE service=? FOR UPDATE", c.Service).Scan(&n); e != nil {
			_ = blocker.Rollback()
			t.Fatal(e)
		}
		start := time.Now()
		failed := again.Renew(ctx)
		if err = blocker.Rollback(); err != nil {
			t.Fatal("blocker release")
		}
		elapsed := time.Since(start)
		if failed == nil || elapsed < 1800*time.Millisecond || !again.Valid() || again.Renew(ctx) != nil {
			t.Fatal("transient authority failure", elapsed)
		}
		t.Logf("service %s, blocked renewal %v, survived and renewed", c.Service, elapsed.Round(time.Millisecond))
		again.Close()
	}
	if handoff() == nil {
		t.Fatal("early promotion accepted")
	}
	assertOld()
	for _, q := range []string{
		"UPDATE carpool_writer_leases SET expires_ms=1",
		"UPDATE carpool_writer_leases SET holder='other'",
		"UPDATE carpool_writer_leases SET instance_id=REPEAT('b',64)",
		"UPDATE carpool_writer_leases SET lease_epoch=8,boot_id='',renewals=0,instance_id=REPEAT('c',64)",
		"DELETE FROM carpool_writer_leases",
	} {
		if _, e := db.Exec(q); e == nil {
			t.Fatal("unsafe authority edit succeeded")
		}
	}
	// Freeze issuance on one role. An immediate re-enable or new generation
	// must not shorten the outstanding time.
	if _, err = db.Exec("UPDATE carpool_writer_leases SET enabled=0 WHERE service='new-api'"); err != nil {
		t.Fatal(err)
	}
	assertDenied(t, makeOwner(inputs[0], paths[0]))
	if _, err = db.Exec("UPDATE carpool_writer_leases SET enabled=1 WHERE service='new-api'"); err == nil || handoff() == nil {
		t.Fatal("revocation accelerated takeover")
	}
	assertOld()
	if os.Getenv("LEASE_REALTIME_LAB") != "1" {
		t.Skip("long handoff test disabled")
	}
	// Leave both roles idle. Let one win its same-generation restart, forcing
	// the paired operation to roll back the other row.
	waitExpired := func() {
		var ms int64
		if e := db.QueryRow("SELECT GREATEST(0,MAX(expires_ms)-CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS SIGNED)) FROM carpool_writer_leases").Scan(&ms); e != nil || ms < 0 || ms > 61000 {
			t.Fatal("bad ttl", e)
		}
		time.Sleep(time.Duration(ms)*time.Millisecond + 150*time.Millisecond)
	}
	waitExpired()
	assertDenied(t, makeOwner(inputs[0], paths[0]))
	assertDenied(t, makeOwner(inputs[1], keyFixture(t)))
	restarted := makeOwner(inputs[1], paths[1])
	if restarted.Renew(ctx) != nil || !restarted.LocalReady() {
		t.Fatal("post-expiry legitimate recovery")
	}
	if handoff() == nil {
		t.Fatal("one role still active")
	}
	assertOld()
	restarted.Close()
	waitExpired()
	// Release the same locked row under a legitimate restart and a paired
	// transfer at the same time. Exactly one authority may be granted.
	lock, e := db.BeginTx(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	defer lock.Rollback()
	if e = lock.QueryRow("SELECT lease_epoch FROM carpool_writer_leases WHERE service='codex2api' FOR UPDATE").Scan(&count); e != nil {
		t.Fatal(e)
	}
	restarting := makeOwner(inputs[1], paths[1])
	restartResult, advanceResult := make(chan error, 1), make(chan error, 1)
	go func() { advanceResult <- handoff() }()
	go func() { restartResult <- restarting.Renew(ctx) }()
	limit := time.Now().Add(time.Second)
	for db.Stats().InUse < 3 && time.Now().Before(limit) {
		time.Sleep(time.Millisecond)
	}
	if db.Stats().InUse < 3 {
		t.Fatal("expected two contenders")
	}
	if e = lock.Rollback(); e != nil {
		t.Fatal(e)
	}
	restartedOK, advancedOK := <-restartResult == nil, <-advanceResult == nil
	if restartedOK == advancedOK {
		t.Fatalf("restart=%t, transfer=%t", restartedOK, advancedOK)
	}
	if restartedOK {
		assertOld()
		if restarting.Assert(ctx, db) != nil {
			t.Fatal("won restart cannot assert")
		}
		restarting.Close()
		waitExpired()
		if e = handoff(); e != nil {
			t.Fatal("paired handoff", e)
		}
	} else {
		if restarting.Valid() {
			t.Fatal("lost contender still valid")
		}
		restarting.Close()
	}
	t.Logf("concurrent restart=%t transfer=%t, one winner", restartedOK, advancedOK)
	for i, c := range inputs {
		assertDenied(t, makeOwner(c, paths[i]))
		c.Holder = "node2"
		c.Epoch = 8
		h := makeOwner(c, paths[i])
		if h.Renew(context.Background()) != nil || h.Assert(ctx, db) != nil {
			t.Fatal("new epoch unavailable")
		}
		if _, e := db.Exec("UPDATE carpool_writer_leases SET enabled=0 WHERE service=?", c.Service); e != nil {
			t.Fatal(e)
		}
		if h.Assert(ctx, db) == nil || h.Valid() {
			t.Fatal("explicit revocation not terminal")
		}
	}
	t.Log("active TTL, partial expiry, same-generation recovery, duplicate/revoked boot and paired transfer verified")
}
