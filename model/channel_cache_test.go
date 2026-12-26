package model

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func cacheTestOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func setupChannelCache(t *testing.T) *gorm.DB {
	t.Helper()
	// WAL lets a writer commit between the two selects on a different connection.
	db, err := gorm.Open(sqlite.Open("file:"+t.TempDir()+"/channels.db"), &gorm.Config{Logger: logger.Discard})
	cacheTestOK(t, err)
	sqlDB, err := db.DB()
	cacheTestOK(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	cacheTestOK(t, db.Exec("PRAGMA journal_mode=WAL").Error)
	cacheTestOK(t, db.AutoMigrate(&Channel{}, &Ability{}))
	oldDB, oldEnabled := DB, common.MemoryCacheEnabled
	oldCache, version, pending := channelCache, channelCacheVersion, channelStatusPending
	t.Cleanup(func() {
		DB, common.MemoryCacheEnabled = oldDB, oldEnabled
		channelCache, channelCacheVersion, channelStatusPending = oldCache, version, pending
	})
	DB, common.MemoryCacheEnabled = db, true
	channelCache, channelCacheVersion, channelStatusPending = channelCacheSnapshot{}, 0, false
	return db
}

func seedCacheChannel(t *testing.T) *Channel {
	t.Helper()
	tag := "cache-test"
	ch := &Channel{Id: 11, Status: common.ChannelStatusEnabled, Name: "old", Key: "test-a", Group: "g,h", Models: "a,b", Tag: &tag}
	cacheTestOK(t, ch.Insert())
	cacheTestOK(t, InitChannelCache())
	return ch
}

func checkCacheRoute(t *testing.T, group string, enabled bool) {
	t.Helper()
	got, err := GetRandomSatisfiedChannel(group, "a", 0)
	cacheTestOK(t, err)
	if (got != nil) != enabled || (got != nil && (got.Id != 11 || got.Status != common.ChannelStatusEnabled)) ||
		IsChannelEnabledForGroupModel(group, "a", 11) != enabled {
		t.Fatalf("route for %q should be enabled=%v", group, enabled)
	}
}

func TestChannelCacheColdStartAndDisabled(t *testing.T) {
	db := setupChannelCache(t)
	ch := Channel{Id: 11, Status: common.ChannelStatusEnabled, Group: "g,h", Models: "a"}
	cacheTestOK(t, db.Create(&ch).Error)
	if err := InitChannelCache(); err == nil || channelCache.byID != nil || channelCache.routes != nil {
		t.Fatal("cold start accepted channels without abilities")
	}
	cacheTestOK(t, db.Model(&ch).Update("status", common.ChannelStatusManuallyDisabled).Error)
	cacheTestOK(t, InitChannelCache())
	checkCacheRoute(t, "g", false)
	if len(channelCache.byID) != 1 || len(channelCache.routes) != 0 {
		t.Fatal("all disabled is a valid snapshot")
	}
	cacheTestOK(t, db.Delete(&ch).Error)
	cacheTestOK(t, InitChannelCache())
	if channelCache.byID == nil || len(channelCache.byID) != 0 {
		t.Fatal("legitimate empty database rejected")
	}
	common.MemoryCacheEnabled = false
	DB = nil
	cacheTestOK(t, InitChannelCache())
}

func TestChannelCacheQueryFailuresAndRecovery(t *testing.T) {
	db := setupChannelCache(t)
	var logs bytes.Buffer
	common.LogWriterMu.Lock()
	oldWriter := gin.DefaultErrorWriter
	gin.DefaultErrorWriter = &logs
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.LogWriterMu.Lock()
		gin.DefaultErrorWriter = oldWriter
		common.LogWriterMu.Unlock()
	})
	stage := "channels"
	cacheTestOK(t, db.Callback().Query().After("gorm:query").Register("cache_test_query", func(tx *gorm.DB) {
		switch {
		case stage == "channels" && tx.Statement.Table == "channels":
			tx.AddError(context.DeadlineExceeded)
		case stage == "abilities" && tx.Statement.Table == "abilities":
			tx.AddError(errors.New("private-driver-data"))
		case stage == "panic" && tx.Statement.Table == "abilities":
			panic("private-panic-data")
		}
	}))
	if err := InitChannelCache(); err == nil || channelCache.byID != nil {
		t.Fatal("cold start query error was ignored")
	}
	stage = ""
	ch := seedCacheChannel(t)
	cacheTestOK(t, db.Model(ch).Update("name", "new").Error)
	old := channelCache.byID[ch.Id]
	for _, s := range []string{"channels", "abilities", "panic"} {
		stage = s
		if err := InitChannelCache(); err == nil || strings.Contains(err.Error(), "private-") {
			t.Fatalf("%s failure was ignored or exposed raw data", s)
		}
		if channelCache.byID[ch.Id] != old {
			t.Fatalf("%s replaced old snapshot", s)
		}
		checkCacheRoute(t, "g", true)
	}
	round := 0
	syncChannelCache(func() bool {
		round++
		switch round {
		case 1:
			stage = "panic"
		case 2:
			stage = "abilities"
		case 3:
			stage = ""
		default:
			return false
		}
		if channelCache.byID[ch.Id] != old {
			t.Fatal("failed round replaced old snapshot")
		}
		return true
	})
	if round != 4 || channelCache.byID[ch.Id].Name != "new" {
		t.Fatal("loop did not heal after a panic and a query error")
	}
	text := logs.String()
	if strings.Contains(text, "private-") || !strings.Contains(text, "[channel_cache] event=refresh_failed") ||
		!strings.Contains(text, "stage=channels code=timeout") || !strings.Contains(text, "stage=abilities code=database_error") ||
		!strings.Contains(text, "stage=abilities code=panic") {
		t.Fatal("missing structured failure code or unsafe log")
	}
}

func TestChannelCacheMappingIntegrity(t *testing.T) {
	db := setupChannelCache(t)
	ch := seedCacheChannel(t)
	old := channelCache.byID[ch.Id]
	// A complete group on another channel must not hide a missing tuple here.
	other := Channel{Id: 12, Group: "h", Models: "a,b", Status: common.ChannelStatusEnabled}
	cacheTestOK(t, other.Insert())
	cacheTestOK(t, db.Where("channel_id=? AND model=?", 11, "b").Delete(&Ability{}).Error)
	for _, test := range []struct {
		name   string
		change func() error
	}{
		{"partial", func() error { return nil }},
		{"empty", func() error { return db.Where("channel_id = ?", 11).Delete(&Ability{}).Error }},
		{"orphan", func() error {
			cacheTestOK(t, ch.AddAbilities(nil))
			return db.Create(&Ability{ChannelId: 999, Group: "g", Model: "a", Enabled: true}).Error
		}},
		{"extra", func() error {
			cacheTestOK(t, db.Where("channel_id = ?", 999).Delete(&Ability{}).Error)
			return db.Create(&Ability{ChannelId: 11, Group: "g", Model: "c", Enabled: true}).Error
		}},
	} {
		cacheTestOK(t, test.change())
		if err := InitChannelCache(); err == nil || channelCache.byID[ch.Id] != old || len(channelCache.byID) != 1 {
			t.Fatalf("%s accepted inconsistent data", test.name)
		}
		checkCacheRoute(t, "g", true)
	}
	cacheTestOK(t, db.Where("model = ?", "c").Delete(&Ability{}).Error)
	cacheTestOK(t, InitChannelCache())
	if len(channelCache.byID) != 2 {
		t.Fatal("repaired mapping did not publish")
	}
}

func TestChannelCacheConsistentRead(t *testing.T) {
	db := setupChannelCache(t)
	ch := seedCacheChannel(t)
	changed := false
	cacheTestOK(t, db.Callback().Query().After("gorm:query").Register("cache_test_between_reads", func(tx *gorm.DB) {
		if tx.Statement.Table != "channels" || changed {
			return
		}
		changed = true
		ch.Group = "new"
		cacheTestOK(t, db.Transaction(func(write *gorm.DB) error {
			if err := write.Model(ch).Update("group", ch.Group).Error; err != nil {
				return err
			}
			return ch.UpdateAbilities(write)
		}))
	}))
	cacheTestOK(t, InitChannelCache())
	if !changed {
		t.Fatal("writer did not execute")
	}
	checkCacheRoute(t, "g", true)
	checkCacheRoute(t, "new", false)
	cacheTestOK(t, InitChannelCache())
	checkCacheRoute(t, "g", false)
	checkCacheRoute(t, "new", true)
}

func TestChannelCacheOldRefreshCannotUndoDisable(t *testing.T) {
	for _, action := range []string{"immediate", "automatic", "manual", "tag", "panic_after_tag", "delete", "batch_delete", "newer_refresh"} {
		t.Run(action, func(t *testing.T) {
			db := setupChannelCache(t)
			ch := seedCacheChannel(t)
			old := channelCache.byID[ch.Id]
			// Hold the first read transaction after both selects. Commit the
			// write or the newer refresh before letting its old result publish.
			fired := false
			cacheTestOK(t, db.Callback().Query().After("gorm:query").Register("cache_test_after_read", func(tx *gorm.DB) {
				if tx.Statement.Table != "abilities" || fired {
					return
				}
				fired = true
				switch action {
				case "immediate":
					CacheUpdateChannelStatus(ch.Id, common.ChannelStatusManuallyDisabled)
				case "automatic":
					if !UpdateChannelStatus(ch.Id, "", common.ChannelStatusAutoDisabled, "test") {
						t.Fatal("disable failed")
					}
				case "manual":
					ch.Status = common.ChannelStatusManuallyDisabled
					cacheTestOK(t, ch.Update())
				case "tag", "panic_after_tag":
					cacheTestOK(t, DisableChannelByTag(ch.GetTag()))
					if action == "panic_after_tag" {
						panic("after disable")
					}
				case "delete":
					cacheTestOK(t, ch.Delete())
				case "batch_delete":
					cacheTestOK(t, BatchDeleteChannels([]int{ch.Id}))
				case "newer_refresh":
					cacheTestOK(t, db.Model(ch).Update("name", "new").Error)
					cacheTestOK(t, InitChannelCache())
				}
			}))
			err := InitChannelCache()
			if !fired || err == nil {
				t.Fatal("stale publication was accepted")
			}
			if action == "newer_refresh" {
				if channelCache.byID[ch.Id].Name != "new" {
					t.Fatal("newer snapshot lost")
				}
				return
			}
			checkCacheRoute(t, "g", false)
			checkCacheRoute(t, "h", false)
			if old.Status != common.ChannelStatusEnabled {
				t.Fatal("in-flight channel mutated")
			}
			if action == "immediate" {
				return
			}
			cacheTestOK(t, InitChannelCache())
			checkCacheRoute(t, "g", false)
		})
	}
}

func TestChannelCacheRefreshDuringUncommittedStatusWrite(t *testing.T) {
	db := setupChannelCache(t)
	ch := seedCacheChannel(t)
	var during error
	cacheTestOK(t, db.Callback().Update().Before("gorm:update").Register("cache_test_before_commit", func(tx *gorm.DB) {
		if tx.Statement.Table != "channels" {
			return
		}
		checkCacheRoute(t, "g", false)
		during = InitChannelCache()
		checkCacheRoute(t, "g", false)
	}))
	if !UpdateChannelStatus(ch.Id, "", common.ChannelStatusAutoDisabled, "test") {
		t.Fatal("change failed")
	}
	if during == nil || during.Error() != "superseded" {
		t.Fatalf("old database read during status write: %v", during)
	}
	cacheTestOK(t, InitChannelCache())
	checkCacheRoute(t, "g", false)
}

func TestChannelCacheReadStartedBeforeCommitFinishesAfterCommit(t *testing.T) {
	db := setupChannelCache(t)
	ch := seedCacheChannel(t)
	read, release := make(chan struct{}), make(chan struct{})
	finished := make(chan error, 1)
	cacheTestOK(t, db.Callback().Query().After("gorm:query").Register("cache_hold_read", func(tx *gorm.DB) {
		if tx.Statement.Table == "abilities" {
			close(read)
			<-release
		}
	}))
	cacheTestOK(t, db.Callback().Update().Before("gorm:update").Register("cache_read_during_write", func(tx *gorm.DB) {
		if tx.Statement.Table != "channels" {
			return
		}
		go func() { finished <- InitChannelCache() }()
		select {
		case <-read:
		case err := <-finished:
			t.Fatalf("read failed before reaching the barrier: %v", err)
		}
	}))
	changed := UpdateChannelStatus(ch.Id, "", common.ChannelStatusAutoDisabled, "test")
	close(release)
	if !changed {
		t.Fatal("status change did not commit")
	}
	if err := <-finished; err == nil || err.Error() != "superseded" {
		t.Fatalf("pre-commit snapshot was not rejected: %v", err)
	}
	checkCacheRoute(t, "g", false)
}

func TestChannelCacheMultiKeyAndPanicUnlock(t *testing.T) {
	setupChannelCache(t)
	ch := seedCacheChannel(t)
	ch.ChannelInfo = ChannelInfo{IsMultiKey: true, MultiKeySize: 2, MultiKeyMode: constant.MultiKeyModePolling}
	ch.Key = "test-a\ntest-b"
	cacheTestOK(t, ch.Update())
	cacheTestOK(t, InitChannelCache())
	old := channelCache.byID[ch.Id]
	if len(old.Keys) != 2 {
		t.Fatal("missing parsed keys")
	}
	if _, idx, e := old.GetNextEnabledKey(); e != nil || idx != 0 {
		t.Fatal("wrong initial key")
	}
	// A real admin handler holds this lock when refreshing.
	func() {
		polling := GetChannelPollingLock(ch.Id)
		polling.Lock()
		defer polling.Unlock()
		cacheTestOK(t, InitChannelCache())
	}()
	current := channelCache.byID[ch.Id]
	if current.ChannelInfo.MultiKeyPollingIndex != 1 {
		t.Fatal("lost polling cursor")
	}
	if _, idx, e := old.GetNextEnabledKey(); e != nil || idx != 1 || current.ChannelInfo.MultiKeyPollingIndex != 0 {
		t.Fatal("in-flight poll failed to advance the refreshed cursor")
	}
	// Force an exception while publishing. No partial switch and no leaked lock.
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected invalid candidate to panic")
			}
		}()
		_ = publishChannelCache(channelCacheVersion, channelCacheSnapshot{byID: map[int]*Channel{ch.Id: nil}})
	}()
	if !channelSyncLock.TryLock() {
		t.Fatal("publication leaked the write lock")
	}
	channelSyncLock.Unlock()
	if channelCache.byID[ch.Id] != current {
		t.Fatal("publication changed old snapshot on panic")
	}
	checkCacheRoute(t, "g", true)
	if !UpdateChannelStatus(ch.Id, "test-a", common.ChannelStatusAutoDisabled, "test") {
		t.Fatal("failed to disable first key")
	}
	if len(current.ChannelInfo.MultiKeyStatusList) != 0 {
		t.Fatal("in-flight key maps mutated")
	}
	if _, idx, e := channelCache.byID[ch.Id].GetNextEnabledKey(); e != nil || idx != 1 {
		t.Fatal("disabled key still selected")
	}
	if !UpdateChannelStatus(ch.Id, "test-b", common.ChannelStatusAutoDisabled, "test") {
		t.Fatal("failed to disable last key")
	}
	checkCacheRoute(t, "g", false)
	cacheTestOK(t, InitChannelCache())
	checkCacheRoute(t, "g", false)
}
