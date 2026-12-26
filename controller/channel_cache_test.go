package controller

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestChannelCacheAdminRefresh(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.Ability{}))
	oldDB, oldMemory := model.DB, common.MemoryCacheEnabled
	model.DB, common.MemoryCacheEnabled = db, true
	failRefresh := false
	t.Cleanup(func() {
		failRefresh = false
		_ = model.BatchDeleteChannels([]int{11})
		model.DB, common.MemoryCacheEnabled = oldDB, oldMemory
	})
	tag := "cache-test"
	ch := model.Channel{Id: 11, Status: common.ChannelStatusEnabled, Group: "g", Models: "a", Tag: &tag,
		Key: "test-a\ntest-b", ChannelInfo: model.ChannelInfo{IsMultiKey: true, MultiKeySize: 2, MultiKeyMode: constant.MultiKeyModePolling}}
	require.NoError(t, ch.Insert())
	require.NoError(t, model.InitChannelCache())
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("admin_cache_failure", func(tx *gorm.DB) {
		if failRefresh && tx.Statement.Table == "abilities" {
			panic("private-panic-data")
		}
	}))
	post := func(handler gin.HandlerFunc, body string) string {
		t.Helper()
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		ctx.Request.Header.Set("Content-Type", "application/json")
		handler(ctx)
		require.Equal(t, http.StatusOK, recorder.Code)
		var result struct {
			Success bool
			Message string
		}
		require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &result))
		require.True(t, result.Success, "committed mutation must retain its success status")
		require.NotContains(t, recorder.Body.String(), "private-")
		return result.Message
	}
	failRefresh = true
	require.Contains(t, post(ManageMultiKeys, `{"channel_id":11,"action":"disable_key","key_index":0}`), "缓存刷新失败")
	selected, err := model.CacheGetChannel(11)
	require.NoError(t, err)
	_, idx, keyErr := selected.GetNextEnabledKey()
	require.Nil(t, keyErr)
	require.Equal(t, 1, idx)
	require.Contains(t, post(DisableTagChannels, `{"tag":"cache-test"}`), "缓存刷新失败")
	require.False(t, model.IsChannelEnabledForGroupModel("g", "a", 11))
	failRefresh = false
	require.NoError(t, model.InitChannelCache())
	require.False(t, model.IsChannelEnabledForGroupModel("g", "a", 11))
	require.Empty(t, post(EnableTagChannels, `{"tag":"cache-test"}`))
	require.True(t, model.IsChannelEnabledForGroupModel("g", "a", 11))
	require.Contains(t, post(ManageMultiKeys, `{"channel_id":11,"action":"enable_key","key_index":0}`), "已启用")
}
