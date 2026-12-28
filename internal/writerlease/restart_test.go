package writerlease

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func keyFixture(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	if runtime.GOOS == "linux" {
		if err := os.Chmod(base, 0700); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(base, "instance.key")
	var b [32]byte
	rand.Read(b[:])
	if err := os.WriteFile(path, b[:], 0600); err != nil {
		t.Fatal(err)
	}
	return path
}
func testBoundGuard(db *sql.DB, cfg Config, path string) *Guard {
	g := New(db, cfg, false)
	// Run the production ownership check, only substituting SQL dialect.
	g.clockSQL, g.lock, g.instancePath = sqliteNow, "", path
	return g
}

func enrolled(t *testing.T, holder string) (*sql.DB, Config, string, string) {
	t.Helper()
	cfg := Config{"codex2api", holder, 31}
	key := keyFixture(t)
	instance, err := openInstance(key, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err = instance.file.Close(); err != nil {
		t.Fatal(err)
	}
	database := filepath.Join(t.TempDir(), "writer.sqlite")
	db, err := sql.Open("sqlite", database)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, q := range []string{
		"CREATE TABLE carpool_writer_leases(service TEXT PRIMARY KEY,holder TEXT,lease_epoch INTEGER,expires_ms INTEGER,renewals INTEGER,enabled INTEGER,boot_id TEXT NOT NULL,instance_id TEXT NOT NULL)",
		"CREATE TRIGGER issue_ttl AFTER UPDATE OF renewals ON carpool_writer_leases WHEN NEW.expires_ms=0 BEGIN UPDATE carpool_writer_leases SET expires_ms=" + sqliteNow + "+60000 WHERE service=NEW.service; END;",
	} {
		if _, err = db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = db.Exec("INSERT INTO carpool_writer_leases VALUES (?,?,?,"+sqliteNow+"+60000,0,1,'',?)", cfg.Service, cfg.Holder, cfg.Epoch, instance.binding); err != nil {
		t.Fatal(err)
	}
	return db, cfg, key, database
}
func assertDenied(t *testing.T, g *Guard) {
	t.Helper()
	defer g.Close()
	if err := g.Renew(t.Context()); !errors.Is(err, ErrStopped) || g.Valid() {
		t.Fatal("unauthorized writer accepted", err)
	}
}
func TestEnrolledSameGenerationOnly(t *testing.T) {
	db, cfg, key, _ := enrolled(t, "primary")
	// Even a fresh grant is already bound to one physical instance.
	assertDenied(t, testBoundGuard(db, cfg, keyFixture(t)))
	// A byte-for-byte copy made before startup is a different instance.
	b, err := os.ReadFile(key)
	if err != nil {
		t.Fatal(err)
	}
	copyPath := keyFixture(t)
	if err = os.WriteFile(copyPath, b, 0600); err != nil {
		t.Fatal(err)
	}
	g := testBoundGuard(db, cfg, key)
	defer g.Close()
	if err := g.Renew(t.Context()); err != nil || !g.LocalReady() {
		t.Fatal("claim", err)
	}
	assertDenied(t, testBoundGuard(db, cfg, key))
	assertDenied(t, testBoundGuard(db, cfg, copyPath))
	g.Stop()
	assertDenied(t, testBoundGuard(db, cfg, key)) // Stop does not release the process lock.
	g.Close()
	h := testBoundGuard(db, cfg, key)
	defer h.Close()
	if err = h.Renew(t.Context()); err != nil || !h.Valid() || h.boot == g.boot {
		t.Fatal("graceful restart", err)
	}
	if g.Renew(t.Context()) == nil || g.Valid() {
		t.Fatal("stopped process revived")
	}
	if _, err = db.Exec("UPDATE carpool_writer_leases SET enabled=0"); err != nil {
		t.Fatal(err)
	}
	if h.Assert(t.Context(), db) == nil || h.Valid() || h.LocalReady() {
		t.Fatal("revocation not terminal")
	}
	h.Close()
	assertDenied(t, testBoundGuard(db, cfg, key))
}
func TestAuthorityMustFenceAndGrant(t *testing.T) {
	for _, tc := range []string{"expired_unclaimed", "wrong_holder", "old_epoch", "disabled", "no_guard", "short_guard", "no_identity", "wrong_service", "wrong_boot"} {
		t.Run(tc, func(t *testing.T) {
			db, cfg, key, _ := enrolled(t, "source")
			q := "UPDATE carpool_writer_leases SET "
			switch tc {
			case "no_guard":
				q = "DROP TRIGGER issue_ttl"
			case "short_guard":
				if _, err := db.Exec("DROP TRIGGER issue_ttl"); err != nil {
					t.Fatal(err)
				}
				q = "CREATE TRIGGER bad_ttl AFTER UPDATE OF renewals ON carpool_writer_leases BEGIN UPDATE carpool_writer_leases SET expires_ms=" + sqliteNow + "+10000; END;"
			case "expired_unclaimed":
				q += "expires_ms=1"
			case "wrong_holder":
				q += "holder='other'"
			case "old_epoch":
				q += "lease_epoch=lease_epoch+1"
			case "wrong_service":
				q += "service='new-api'"
			case "disabled":
				q += "enabled=0"
			case "no_identity":
				q += "instance_id=''"
			case "wrong_boot":
				q += "boot_id='short', renewals=8"
			}
			if _, err := db.Exec(q); err != nil {
				t.Fatal(err)
			}
			assertDenied(t, testBoundGuard(db, cfg, key))
			if tc == "no_guard" || tc == "short_guard" {
				var n int
				if err := db.QueryRow("SELECT renewals FROM carpool_writer_leases").Scan(&n); err != nil || n != 0 {
					t.Fatal("unprotected update committed")
				}
			}
		})
	}
	db, cfg, key, _ := enrolled(t, "maintenance-only")
	g := testBoundGuard(db, cfg, key)
	if err := g.Renew(t.Context()); err != nil || g.LocalReady() {
		t.Fatal("maintenance grant", err)
	}
	g.Close()
	assertDenied(t, testBoundGuard(db, cfg, key))
}
func TestLeaseSafetyMarginAndTransientFailure(t *testing.T) {
	db, cfg, key, _ := enrolled(t, "primary")
	g := testBoundGuard(db, cfg, key)
	defer g.Close()
	now := time.Now()
	g.now = func() time.Time { return now }
	if err := g.Renew(t.Context()); err != nil {
		t.Fatal(err)
	}
	deadline := g.boundary.Load()
	now = now.Add(2 * time.Second)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if g.Renew(cancelled) == nil || g.Assert(cancelled, db) == nil || !g.LocalReady() || g.boundary.Load() != deadline {
		t.Fatal("transient failure mutated lease")
	}
	now = deadline.Add(-15 * time.Second)
	if !g.LocalReady() {
		t.Fatal("15s reserve denied")
	}
	now = now.Add(time.Nanosecond)
	if g.LocalReady() || !g.Valid() {
		t.Fatal("reserve not enforced")
	}
	if g.Renew(t.Context()) != nil || !g.LocalReady() {
		t.Fatal("renew after short failure")
	}
	now = *g.boundary.Load()
	if g.LocalReady() || g.Valid() || g.Renew(t.Context()) == nil {
		t.Fatal("expired self renewed")
	}
	g.Close()
	if _, err := db.Exec("UPDATE carpool_writer_leases SET expires_ms=1"); err != nil {
		t.Fatal(err)
	}
	assertDenied(t, testBoundGuard(db, cfg, keyFixture(t)))
	recovered := testBoundGuard(db, cfg, key)
	defer recovered.Close()
	if recovered.Renew(t.Context()) != nil || !recovered.LocalReady() {
		t.Fatal("enrolled restart after expiry")
	}
	if _, err := db.Exec("UPDATE carpool_writer_leases SET lease_epoch=32"); err != nil {
		t.Fatal(err)
	}
	if recovered.Renew(t.Context()) == nil || recovered.Valid() {
		t.Fatal("old generation renewed")
	}
	recovered.Close()
	assertDenied(t, testBoundGuard(db, cfg, key))
}
func TestWriterInstancePathChecks(t *testing.T) {
	cfg := Config{"codex2api", "primary", 4}
	key := keyFixture(t)
	zeros := keyFixture(t)
	if err := os.WriteFile(zeros, make([]byte, 32), 0600); err != nil {
		t.Fatal(err)
	}
	bad := []string{"", "relative", key + ".missing", filepath.Dir(key), zeros}
	link := key + "-sym"
	if os.Symlink(key, link) == nil {
		bad = append(bad, link)
	}
	hard := key + "-hard"
	if os.Link(key, hard) == nil {
		bad = append(bad, key, hard)
	}
	if runtime.GOOS == "linux" {
		mode := keyFixture(t)
		if err := os.Chmod(mode, 0644); err != nil {
			t.Fatal(err)
		}
		parent := keyFixture(t)
		if err := os.Chmod(filepath.Dir(parent), 0755); err != nil {
			t.Fatal(err)
		}
		bad = append(bad, mode, parent)
	}
	for i, p := range bad {
		if v, err := openInstance(p, cfg); err == nil {
			_ = v.file.Close()
			t.Errorf("unsafe path %d", i)
		}
	}
}

func TestCrashRestartWithRealProcessLock(t *testing.T) {
	if os.Getenv("WRITER_FIXTURE_CHILD") == "yes" {
		db, err := sql.Open("sqlite", os.Getenv("WRITER_FIXTURE_CONTROL"))
		if err != nil {
			os.Exit(70)
		}
		guard := testBoundGuard(db, Config{"codex2api", "primary", 31}, os.Getenv("WRITER_FIXTURE_KEY"))
		if err = guard.Start(context.Background(), func(string) {}, func() { os.Exit(75) }); err != nil {
			os.Exit(71)
		}
		if err = os.WriteFile(os.Getenv("WRITER_FIXTURE_READY"), []byte("ok"), 0600); err != nil {
			os.Exit(72)
		}
		time.Sleep(35 * time.Second)
		os.Exit(74)
	}
	db, cfg, key, control := enrolled(t, "primary")
	ready := filepath.Join(t.TempDir(), "ready")
	c := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCrashRestartWithRealProcessLock$")
	c.Env = append(os.Environ(), "WRITER_FIXTURE_CHILD=yes", "WRITER_FIXTURE_KEY="+key, "WRITER_FIXTURE_CONTROL="+control, "WRITER_FIXTURE_READY="+ready)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if c.ProcessState == nil {
			_ = c.Process.Kill()
			_ = c.Wait()
		}
	}()
	end := time.Now().Add(12 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatal("child startup")
		}
		time.Sleep(15 * time.Millisecond)
	}
	assertDenied(t, testBoundGuard(db, cfg, key))
	var boot string
	if err := db.QueryRow("SELECT boot_id FROM carpool_writer_leases").Scan(&boot); err != nil || len(boot) != 32 {
		t.Fatal("missing boot claim")
	}
	if err := c.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if c.Wait() == nil {
		t.Fatal("expected kill")
	}
	assertDenied(t, testBoundGuard(db, cfg, keyFixture(t)))
	g := testBoundGuard(db, cfg, key)
	defer g.Close()
	if g.Renew(t.Context()) != nil || !g.LocalReady() || boot == g.boot {
		t.Fatal("hard-kill recovery")
	}
	if os.Getenv("LEASE_REALTIME_LAB") == "1" {
		g.Close()
		time.Sleep(TTL + 250*time.Millisecond)
		var expired int
		if err := db.QueryRow("SELECT expires_ms<=" + sqliteNow + " FROM carpool_writer_leases").Scan(&expired); err != nil || expired != 1 {
			t.Fatal("no wall-clock expiry")
		}
		assertDenied(t, testBoundGuard(db, cfg, keyFixture(t)))
		h := testBoundGuard(db, cfg, key)
		defer h.Close()
		if h.Renew(t.Context()) != nil || !h.Valid() || h.boot == g.boot {
			t.Fatal("post ttl restart")
		}
		t.Log("expired node renewed with a new boot, foreign state denied")
	}
}

func TestOutOfBandEnrollmentContract(t *testing.T) {
	b := make([]byte, 32)
	for i := range b {
		b[i] = byte(i)
	}
	cfg := Config{Service: "codex2api", Holder: "test-owner", Epoch: 27}
	id := instanceBinding(cfg, "abababababababababababababababab", 987654321, b)
	// Shared, entirely synthetic fixture with the offline enrollment tool.
	if id != "a485977c16db6b5ef1ef663c9954211912a02878067e9ea19a5ba8cf23435098" {
		t.Fatal("enrollment contract drift")
	}
}

func TestGracefulStopReleasesOnlyLocalLock(t *testing.T) {
	db, cfg, path, _ := enrolled(t, "primary")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	g := testBoundGuard(db, cfg, path)
	halted := make(chan struct{})
	if err := g.Start(ctx, func(string) {}, func() { close(halted) }); err != nil {
		t.Fatal(err)
	}
	var until int64
	if err := db.QueryRow("SELECT expires_ms FROM carpool_writer_leases").Scan(&until); err != nil {
		t.Fatal(err)
	}
	cancel()
	g.Close()
	if g.Valid() {
		t.Fatal("shutdown writer still live")
	}
	var after int64
	if err := db.QueryRow("SELECT expires_ms FROM carpool_writer_leases WHERE boot_id=?", g.boot).Scan(&after); err != nil || after != until {
		t.Fatal("shutdown weakened database fence", err)
	}
	same := testBoundGuard(db, cfg, path)
	defer same.Close()
	if err := same.Renew(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-halted:
		t.Fatal("graceful release invoked fatal path")
	case <-time.After(50 * time.Millisecond):
	}
}
