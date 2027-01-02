package controller

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func midjourneyPollFixture(t *testing.T) (*gorm.DB, *model.Midjourney, string) {
	t.Helper()
	t.Setenv("LOG_SQL_DSN", "")
	t.Setenv("NEWAPI_DURABLE_SEAT_WALLET_ENABLED", "true")
	t.Setenv("NEWAPI_SEAT_RESET_V2_ACTOR", "")
	t.Setenv("NEWAPI_SEAT_CYCLE_146", "false")
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Discard})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	oldDB, oldLog := model.DB, model.LOG_DB
	oldBatch, oldRedis, oldMemory := common.BatchUpdateEnabled, common.RedisEnabled, common.MemoryCacheEnabled
	model.DB, model.LOG_DB = db, db
	common.BatchUpdateEnabled, common.RedisEnabled, common.MemoryCacheEnabled = false, false, false
	t.Cleanup(func() {
		model.DB, model.LOG_DB = oldDB, oldLog
		common.BatchUpdateEnabled, common.RedisEnabled, common.MemoryCacheEnabled = oldBatch, oldRedis, oldMemory
		_ = sqlDB.Close()
	})
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.Channel{}, &model.Log{}, &model.Task{}, &model.Midjourney{}, &model.SeatTransferOperation{}, &model.QuotaData{}))
	require.NoError(t, model.MigrateSeatWallet(db))
	const group = "carpool-mj-test"
	require.NoError(t, db.Create(&model.User{Id: 941, Username: "synthetic", Group: group, Quota: 1000000}).Error)
	require.NoError(t, db.Create(&model.Token{Id: 942, Key: "synthetic-key", UserId: 941, Group: group, UnlimitedQuota: true}).Error)
	require.NoError(t, db.Create(&model.Channel{Id: 943, Name: "synthetic"}).Error)
	op := model.SeatWalletOperation{ID: strings.Repeat("c", 64), Fingerprint: strings.Repeat("d", 64), UserID: 941, TokenID: 942,
		SeatGroup: group, ModelName: "mj_imagine", RequestID: "synthetic-request", ReservedQuota: 100000}
	ctx := t.Context()
	require.NoError(t, model.BeginSeatWallet(ctx, op))
	require.NoError(t, model.DispatchSeatWallet(ctx, op.ID, 943, ""))
	require.NoError(t, model.MarkSeatWallet(ctx, op.ID, model.WalletAccepted, 943))
	task := &model.Midjourney{UserId: 941, ChannelId: 943, Code: 1, MjId: "private-provider-id", Quota: 100000,
		SubmitTime: time.Now().Add(-2 * time.Hour).UnixMilli(), Status: "IN_PROGRESS", Progress: "40%"}
	require.NoError(t, model.FinalizeSeatWalletTask(ctx, op.ID, 100000, &model.Log{ChannelId: 943, Quota: 100000}, task))
	return db, task, op.ID
}

func TestMidjourneyPollRecoversLegacyFalseFailure(t *testing.T) {
	db, task, opID := midjourneyPollFixture(t)
	var captured bytes.Buffer
	common.LogWriterMu.Lock()
	oldOut, oldErr := gin.DefaultWriter, gin.DefaultErrorWriter
	gin.DefaultWriter, gin.DefaultErrorWriter = &captured, &captured
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.LogWriterMu.Lock()
		defer common.LogWriterMu.Unlock()
		gin.DefaultWriter, gin.DefaultErrorWriter = oldOut, oldErr
	})

	var response atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mj/task/list-by-condition" || r.Header.Get("mj-api-secret") != "private-channel-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch response.Load() {
		case 0:
			w.WriteHeader(http.StatusBadGateway)
		case 1:
			_, _ = fmt.Fprint(w, `[{"id":"private-provider-id","status":"FAILURE"}] private-response-body`)
		case 2:
			_, _ = fmt.Fprint(w, `[{"id":"private-provider-id","status":"FAILURE"},{"id":"private-provider-id","status":"SUCCESS"},{"id":"other","status":"FAILURE"}]`)
		case 3:
			_, _ = fmt.Fprint(w, `[{"id":"private-provider-id","status":"FAILURE","failReason":"private-vendor-reason"}]`)
		}
	}))
	defer srv.Close()
	poll := func() { pollMidjourneyTasks(t.Context(), srv.Client(), "") }
	assertPending := func() {
		t.Helper()
		var op model.SeatWalletOperation
		require.NoError(t, db.Take(&op, "id = ?", opID).Error)
		require.Empty(t, op.Adjustment)
		require.Equal(t, 100000, op.ActualQuota)
		var user model.User
		require.NoError(t, db.First(&user, task.UserId).Error)
		require.Equal(t, 900000, user.Quota)
	}

	poll() // channel without a URL
	require.Equal(t, "IN_PROGRESS", model.GetMjByuId(task.Id).Status)
	assertPending()
	require.NoError(t, db.Model(&model.Channel{}).Where("id = ?", task.ChannelId).
		Updates(map[string]any{"base_url": srv.URL, "key": "private-channel-secret"}).Error)
	for stage := range 3 {
		response.Store(int32(stage))
		poll()
		require.Equal(t, "IN_PROGRESS", model.GetMjByuId(task.Id).Status)
		assertPending()
	}
	// Reproduce the historical stored false failure, now outside the active
	// task list. The wallet scan still sends it to the original channel.
	require.NoError(t, model.MjBulkUpdateByTaskIds([]int{task.Id}, map[string]any{
		"status": model.MidjourneyFailure, "progress": "100%", "finish_time": time.Now().UnixMilli(),
		"fail_reason": "获取渠道信息失败，请联系管理员，渠道ID：943",
	}))
	require.Empty(t, model.GetAllUnFinishTasks())
	assertPending()
	response.Store(3)
	poll()
	poll()
	var op model.SeatWalletOperation
	require.NoError(t, db.Take(&op, "id = ?", opID).Error)
	require.Equal(t, "task", op.Adjustment)
	require.Zero(t, op.AdjustedQuota)
	require.True(t, model.GetMjByuId(task.Id).TerminalOutcome())
	var refunds int64
	require.NoError(t, db.Model(&model.Log{}).Where("type = ?", model.LogTypeRefund).Count(&refunds).Error)
	require.EqualValues(t, 1, refunds)
	var user model.User
	require.NoError(t, db.First(&user, task.UserId).Error)
	require.Equal(t, 1000000, user.Quota)
	common.LogWriterMu.Lock()
	log := captured.String()
	common.LogWriterMu.Unlock()
	require.Contains(t, log, "module=midjourney event=task_terminal")
	for _, private := range []string{"private-channel-secret", "private-provider-id", "private-response-body", "private-vendor-reason", srv.URL} {
		require.NotContains(t, log, private)
	}
}

func TestMidjourneyPollReconcilesAlreadyTerminalTask(t *testing.T) {
	db, task, opID := midjourneyPollFixture(t)
	require.NoError(t, db.Model(task).Updates(map[string]any{"status": model.MidjourneySuccess, "progress": "100%"}).Error)
	pollMidjourneyTasks(t.Context(), nil, "") // no upstream client needed
	var op model.SeatWalletOperation
	require.NoError(t, db.Take(&op, "id = ?", opID).Error)
	require.Equal(t, "task", op.Adjustment)
	require.Equal(t, 100000, op.AdjustedQuota)
	require.Zero(t, op.AdjustmentLogID)
}

func TestMidjourneyLegacyRefundUsesOnlyConfirmedUserDebit(t *testing.T) {
	for _, batch := range []bool{false, true} {
		t.Run(fmt.Sprint(batch), func(t *testing.T) {
			db, template, _ := midjourneyPollFixture(t)
			common.BatchUpdateEnabled = batch
			poll := func(task *model.Midjourney) {
				item := dto.MidjourneyDto{MjId: task.MjId, Status: model.MidjourneyFailure}
				applyMidjourneyPollResult(t.Context(), task, item)
				applyMidjourneyPollResult(t.Context(), task, item)
			}
			balance := func(want int) {
				t.Helper()
				var user model.User
				require.NoError(t, db.First(&user, template.UserId).Error)
				require.Equal(t, want, user.Quota)
			}
			unknown := model.Midjourney{UserId: template.UserId, ChannelId: template.ChannelId, MjId: "old-unknown", Action: constant.MjActionSwapFace,
				Status: "IN_PROGRESS", Code: 21, Quota: 100000}
			require.NoError(t, db.Create(&unknown).Error)
			poll(&unknown)
			balance(900000)
			info := &relaycommon.RelayInfo{UserId: template.UserId, UserQuota: 900000000, IsPlayground: true}
			paid, err := service.PostConsumeLegacyMidjourneyQuota(info, 60000)
			require.NoError(t, err)
			require.Equal(t, 60000, paid)
			balance(840000)
			valid := model.Midjourney{UserId: template.UserId, ChannelId: template.ChannelId, MjId: "new-paid", Action: constant.MjActionImagine,
				Status: "IN_PROGRESS", Code: 1, Quota: 100000, LegacyPaidQuota: paid}
			require.NoError(t, db.Create(&valid).Error)
			public, err := common.Marshal(valid)
			require.NoError(t, err)
			require.NotContains(t, string(public), "60000")
			poll(&valid)
			balance(900000)
			var refunds []model.Log
			require.NoError(t, db.Where("type = ?", model.LogTypeRefund).Find(&refunds).Error)
			require.Len(t, refunds, 1)
			require.Equal(t, 60000, refunds[0].Quota)
			require.NotContains(t, refunds[0].Other, valid.MjId)
		})
	}
}
