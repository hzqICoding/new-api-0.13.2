package controller

import (
	"bytes"
	"encoding/json"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/internal/cachepolicy"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func TestCarpoolCachePolicyRouteCASAndScopes(t *testing.T) {
	oldDB := model.DB
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "options.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	model.DB = db
	t.Cleanup(func() { model.DB = oldDB; sqlDB, _ := db.DB(); sqlDB.Close() })
	if err := db.AutoMigrate(&model.Option{}); err != nil {
		t.Fatal(err)
	}
	common.OptionMapRWMutex.Lock()
	if common.OptionMap == nil {
		common.OptionMap = map[string]string{}
	}
	old, existed := common.OptionMap[billing_setting.CacheReadOption]
	delete(common.OptionMap, billing_setting.CacheReadOption)
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		common.OptionMapRWMutex.Lock()
		defer common.OptionMapRWMutex.Unlock()
		if existed {
			common.OptionMap[billing_setting.CacheReadOption] = old
		} else {
			delete(common.OptionMap, billing_setting.CacheReadOption)
		}
	})
	engine := gin.New()
	engine.PUT("/policy", CarpoolCacheReadPolicy)
	engine.GET("/policy", CarpoolCacheReadPolicy)
	p := cachepolicy.Empty()
	p.Revision = 1
	p.Scope = []string{"cptm-a4"}
	p.Factors["gpt-6.2-astra"] = 2
	expected := int64(0)
	call := func(method string) int {
		raw, _ := json.Marshal(cachepolicy.Change{Expected: &expected, Policy: p})
		req := httptest.NewRequest(method, "/policy", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		return w.Code
	}
	if call("PUT") != 200 || call("GET") != 200 || call("PUT") != 409 {
		t.Fatal("publish/read/stale revision")
	}
	if billing_setting.CacheReadPolicy().Factor("default", "gpt-6.2-astra") != 1 || billing_setting.CacheReadPolicy().Factor("cptm-a4", "gpt-6.2-astra") != 2 {
		t.Fatal("scope mismatch")
	}
	var saved model.Option
	if db.Where(&model.Option{Key: billing_setting.CacheReadOption}).First(&saved).Error != nil {
		t.Fatal("policy not persisted")
	}
	expected = 1
	p.Revision = 3
	p.Factors = map[string]float64{}
	if call("PUT") != 200 {
		t.Fatal("compensation revision failed")
	}
}
