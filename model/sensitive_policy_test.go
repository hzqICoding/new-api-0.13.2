package model

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"weak"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/internal/sensitive"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func policyDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal("open fixture")
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal("database fixture")
	}
	sqlDB.SetMaxOpenConns(1)
	oldDB, oldOptions, oldPolicy := DB, common.OptionMap, activeSensitivePolicy.Load()
	t.Cleanup(func() {
		DB, common.OptionMap = oldDB, oldOptions
		activeSensitivePolicy.Store(oldPolicy)
		_ = sqlDB.Close()
	})
	DB, common.OptionMap = db, make(map[string]string)
	activeSensitivePolicy.Store(nil)
	return db
}

func TestSensitivePolicyFaultsAndRecovery(t *testing.T) {
	db := policyDB(t)
	SyncOptionsOnce() // table not yet created
	if s := CurrentSensitivePolicy(); s.State != sensitive.Uninitialized || !s.ShouldCheckPrompt() || s.Version != 0 {
		t.Fatal("cold load must stay unavailable")
	}
	if err := db.AutoMigrate(&Option{}); err != nil {
		t.Fatal("fixture migration")
	}
	if db.Create(&[]Option{{Key: sensitiveWordsKey, Value: "!"}, {Key: sensitivePromptKey, Value: "false"}}).Error != nil {
		t.Fatal("seed failed")
	}
	SyncOptionsOnce()
	if CurrentSensitivePolicy().State != sensitive.Uninitialized {
		t.Fatal("invalid cold policy installed")
	}
	const raw = "# test fixture\r\n\nzk93sentinel\nzk93SENTINEL\n"
	if err := UpdateOption(sensitiveWordsKey, raw); err != nil {
		t.Fatal("repair failed")
	}
	s := CurrentSensitivePolicy()
	if s.State != sensitive.Ready || s.Version != 1 || s.ShouldCheckPrompt() || s.RawText != raw || s.Compiled.RuleCount() != 1 || common.OptionMap[sensitiveWordsKey] != raw {
		t.Fatal("cold repair failed to retain prompt switch and raw data")
	}
	if err := UpdateOption(sensitivePromptKey, "true"); err != nil {
		t.Fatal("switch save")
	}
	current := CurrentSensitivePolicy()
	if !current.ShouldCheckPrompt() || current.Version != 2 || current.Compiled != s.Compiled {
		t.Fatal("switch changed compiled dictionary")
	}
	SyncOptionsOnce()
	if err := UpdateOption(sensitiveWordsKey, raw); err != nil || CurrentSensitivePolicy() != current {
		t.Fatal("identical policy not reused")
	}
	for _, bad := range []string{"!", "-", "!!", "\\", strings.Repeat("z", 129), "zk93sentinel\n-ＺK93sentinel"} {
		err := UpdateOption(sensitiveWordsKey, bad)
		var ce *sensitive.CompileError
		if !errors.As(err, &ce) || ce.Line < 1 || strings.Contains(err.Error(), "zk93sentinel") {
			t.Fatal("missing safe compile error")
		}
		var persisted Option
		if db.Where(&Option{Key: sensitiveWordsKey}).First(&persisted).Error != nil || persisted.Value != raw || CurrentSensitivePolicy() != current || common.OptionMap[sensitiveWordsKey] != raw {
			t.Fatal("failed compile changed policy or storage")
		}
	}
	if err := UpdateOption(sensitiveEnabledKey, "invalid"); err == nil || CurrentSensitivePolicy() != current {
		t.Fatal("malformed switch applied")
	}
	if err := db.Exec("CREATE TRIGGER reject_update BEFORE UPDATE ON options BEGIN SELECT RAISE(ABORT, 'db_sentinel_suppressed'); END").Error; err != nil {
		t.Fatal("trigger fixture")
	}
	if err := UpdateOption(sensitiveWordsKey, "different"); !errors.Is(err, errSensitiveSave) || strings.Contains(err.Error(), "db_sentinel_suppressed") || CurrentSensitivePolicy() != current || common.OptionMap[sensitiveWordsKey] != raw {
		t.Fatal("failed storage changed policy or leaked driver data")
	}
	if err := db.Exec("DROP TRIGGER reject_update").Error; err != nil {
		t.Fatal("clear trigger")
	}
	if err := db.Save(&Option{Key: sensitiveWordsKey, Value: "-"}).Error; err != nil {
		t.Fatal("seed malformed")
	}
	SyncOptionsOnce()
	if CurrentSensitivePolicy() != current || common.OptionMap[sensitiveWordsKey] != raw {
		t.Fatal("invalid reload discarded last good policy")
	}
	for _, clear := range []string{"", "# comments only\n\n"} {
		if err := UpdateOption(sensitiveWordsKey, clear); err != nil {
			t.Fatal("clear denied")
		}
		next := CurrentSensitivePolicy()
		if next.State != sensitive.Ready || next.Compiled.RuleCount() != 0 || next.RawText != clear || next.Compiled.Scan("zk93sentinel").Blocked {
			t.Fatal("legitimate empty policy rejected")
		}
	}
	old := CurrentSensitivePolicy()
	if err := db.Migrator().DropTable(&Option{}); err != nil {
		t.Fatal("drop fixture")
	}
	SyncOptionsOnce()
	if old != CurrentSensitivePolicy() {
		t.Fatal("read error changed published policy")
	}
	if !current.Compiled.Scan("zk93sentinel").Blocked {
		t.Fatal("earlier request lost frozen rule")
	}
}

func TestSensitivePolicySyncCannotOverwriteSave(t *testing.T) {
	db := policyDB(t)
	if db.AutoMigrate(&Option{}) != nil {
		t.Fatal("schema")
	}
	if err := UpdateOption(sensitiveWordsKey, "first_905"); err != nil {
		t.Fatal("bootstrap")
	}
	read, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	if err := db.Callback().Query().After("gorm:query").Register("hold_read_result", func(tx *gorm.DB) {
		if tx.Statement.Table == "options" {
			once.Do(func() { close(read); <-release })
		}
	}); err != nil {
		t.Fatal("register barrier")
	}
	done := make(chan struct{})
	go func() { defer close(done); SyncOptionsOnce() }()
	select {
	case <-read:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("sync did not read")
	}
	result := make(chan error, 1)
	go func() { result <- UpdateOption(sensitiveWordsKey, "second_905") }()
	close(release)
	<-done
	if <-result != nil {
		t.Fatal("concurrent save")
	}
	next := CurrentSensitivePolicy()
	if !next.Compiled.Scan("second_905").Blocked || next.Compiled.Scan("first_905").Blocked {
		t.Fatal("late refresh replaced newer policy")
	}
}

func TestSensitivePolicySerialSwitches(t *testing.T) {
	db := policyDB(t)
	if db.AutoMigrate(&Option{}) != nil {
		t.Fatal("schema")
	}
	InitOptionMap()
	if CurrentSensitivePolicy().State != sensitive.Ready {
		t.Fatal("no defaults after successful read")
	}
	var wg sync.WaitGroup
	for _, key := range []string{sensitivePromptKey, sensitiveEnabledKey, sensitiveWordsKey} {
		wg.Go(func() {
			for i := range 30 {
				value := fmt.Sprint(i%2 == 0)
				if key == sensitiveWordsKey {
					value = fmt.Sprintf("vfixture_%03d", i)
				}
				if UpdateOption(key, value) != nil {
					t.Error("save failed")
					return
				}
			}
		})
	}
	wg.Go(func() {
		for range 20 {
			SyncOptionsOnce()
		}
	})
	wg.Wait()
	s := CurrentSensitivePolicy()
	if s.CheckEnabled || s.CheckOnPromptEnabled || !s.Compiled.Scan("vfixture_029").Blocked {
		t.Fatal("lost update")
	}
	SyncOptionsOnce()
	if CurrentSensitivePolicy() != s {
		t.Fatal("durable and active policies diverged")
	}
}

// Check reachability rather than process-wide HeapAlloc noise. A live request
// may pin its own revision, but the policy registry must not pin retired ones.
func TestSensitivePolicyRetiresOldVersions(t *testing.T) {
	db := policyDB(t)
	if db.AutoMigrate(&Option{}) != nil {
		t.Fatal("schema")
	}
	if UpdateOption(sensitiveWordsKey, "frozen_112_0") != nil {
		t.Fatal("bootstrap")
	}
	held := CurrentSensitivePolicy()
	var retired []weak.Pointer[sensitive.Matcher]
	for i := 1; i <= 256; i++ {
		if UpdateOption(sensitiveWordsKey, fmt.Sprintf("revision_112_%d", i)) != nil {
			t.Fatal("save failed")
		}
		retired = append(retired, weak.Make(CurrentSensitivePolicy().Compiled))
	}
	runtime.GC()
	runtime.GC()
	live := 0
	for _, ptr := range retired {
		if ptr.Value() != nil {
			live++
		}
	}
	if live != 1 || retired[len(retired)-1].Value() != CurrentSensitivePolicy().Compiled || !held.Compiled.Scan("frozen_112_0").Blocked {
		t.Fatalf("unexpected live revisions=%d", live)
	}
	t.Logf("published=%d collectible=%d current=%d inflight=%d", len(retired)+1, len(retired)-live, live, 1)
}
