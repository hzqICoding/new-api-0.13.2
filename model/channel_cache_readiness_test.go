package model

import (
	"errors"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
)

func TestChannelCacheReadinessTracksPublishedSnapshot(t *testing.T) {
	db := setupChannelCache(t)
	if got := GetChannelCacheReadiness(); got.Initialized || !got.LastSuccess.IsZero() || got.RefreshFailed {
		t.Fatal("probe reports a snapshot before initialization")
	}
	cacheTestOK(t, db.Migrator().DropTable(&Ability{}))
	if err := InitChannelCache(); err == nil {
		t.Fatal("cold refresh unexpectedly succeeded")
	}
	if got := GetChannelCacheReadiness(); got.Initialized || !got.LastSuccess.IsZero() || !got.RefreshFailed {
		t.Fatal("failed first round was treated as a successful publish")
	}

	cacheTestOK(t, db.AutoMigrate(&Ability{}))
	cacheTestOK(t, InitChannelCache())
	if got := GetChannelCacheReadiness(); !got.Initialized || got.LastSuccess.IsZero() || got.RefreshFailed || len(channelCache.routes) != 0 {
		t.Fatal("a valid empty cache did not become ready")
	}
	ch := seedCacheChannel(t)
	before := GetChannelCacheReadiness()
	cacheTestOK(t, db.Migrator().DropTable(&Ability{}))
	if err := InitChannelCache(); err == nil {
		t.Fatal("refresh with missing schema unexpectedly succeeded")
	}
	if got := GetChannelCacheReadiness(); !got.Initialized || !got.LastSuccess.Equal(before.LastSuccess) || !got.RefreshFailed {
		t.Fatal("refresh failure changed the last valid snapshot")
	}
	checkCacheRoute(t, "g", true)

	cacheTestOK(t, db.AutoMigrate(&Ability{}))
	cacheTestOK(t, ch.AddAbilities(db))
	cacheTestOK(t, InitChannelCache())
	after := GetChannelCacheReadiness()
	if !after.Initialized || after.LastSuccess.Before(before.LastSuccess) || after.LastSuccess.After(time.Now()) || after.RefreshFailed {
		t.Fatal("cache health did not recover with the next successful publish")
	}
	setChannelStatusPending(true)
	err := InitChannelCache()
	setChannelStatusPending(false)
	if !errors.Is(err, errChannelCacheSuperseded) || GetChannelCacheReadiness() != after {
		t.Fatal("an obsolete refresh changed the published snapshot readiness")
	}
	common.MemoryCacheEnabled = false
	cacheTestOK(t, InitChannelCache())
	if GetChannelCacheReadiness() != after {
		t.Fatal("direct mode unexpectedly changed cached readiness metadata")
	}
}
