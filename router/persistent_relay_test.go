package router

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestResponsesReasoningEffortRelayAndConsumptionLog(t *testing.T) {
	const astra = "gpt-6.3-astra"
	const alias = "relay-test-persistent"
	const tokenKey = "persistentrelayfixture"

	oldDB, oldLogDB := model.DB, model.LOG_DB
	oldRedis, oldMemory := common.RedisEnabled, common.MemoryCacheEnabled
	oldLog, oldExport, oldCount := common.LogConsumeEnabled, common.DataExportEnabled, constant.CountToken
	oldPath, oldMaster, oldSQLite := common.SQLitePath, common.IsMasterNode, common.UsingSQLite
	oldGinMode := gin.Mode()
	t.Cleanup(func() {
		model.DB, model.LOG_DB = oldDB, oldLogDB
		common.RedisEnabled, common.MemoryCacheEnabled = oldRedis, oldMemory
		common.LogConsumeEnabled, common.DataExportEnabled, constant.CountToken = oldLog, oldExport, oldCount
		common.SQLitePath, common.IsMasterNode, common.UsingSQLite = oldPath, oldMaster, oldSQLite
		gin.SetMode(oldGinMode)
	})
	gin.SetMode(gin.TestMode)
	require.NoError(t, i18n.Init())
	t.Setenv("SQL_DSN", "local")
	t.Setenv("LOG_SQL_DSN", "")
	common.SQLitePath, common.IsMasterNode = filepath.Join(t.TempDir(), "relay.db"), false
	require.NoError(t, model.InitDB())
	require.NoError(t, model.InitLogDB())
	db := model.DB
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlDB.Close()) })
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.Channel{}, &model.Ability{}, &model.Log{}, &model.Option{}))
	model.SyncOptionsOnce()
	common.RedisEnabled, common.MemoryCacheEnabled = false, false
	common.LogConsumeEnabled, common.DataExportEnabled, constant.CountToken = true, false, false

	global := model_setting.GetGlobalSettings()
	oldGlobal := *global
	t.Cleanup(func() { *global = oldGlobal })
	priceJSON := ratio_setting.ModelPrice2JSONString()
	t.Cleanup(func() { require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(priceJSON)) })
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"gpt-6.3-astra":0,"gpt-6.3-astra-openai-compact":0,"relay-test-persistent":0}`))

	type upstreamRequest struct {
		path string
		body []byte
	}
	received := make(chan upstreamRequest, 16)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		received <- upstreamRequest{path: r.URL.Path, body: body}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/chat/completions" {
			fmt.Fprint(w, `{"id":"chatcmpl_fixture","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`)
			return
		}
		fmt.Fprint(w, `{"id":"resp_fixture","status":"completed","output":[],"usage":{"input_tokens":3,"output_tokens":1,"total_tokens":4}}`)
	}))
	t.Cleanup(upstream.Close)
	service.InitHttpClient()
	client := service.GetHttpClient()
	transport := client.Transport.(*http.Transport)
	transport.Proxy = nil
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, upstream.Listener.Addr().String())
	}
	t.Cleanup(client.CloseIdleConnections)

	user := model.User{Username: "persistent-relay", AffCode: "persist-relay", Status: common.UserStatusEnabled, Group: "default", Quota: 1000000}
	user.SetSetting(dto.UserSetting{BillingPreference: "wallet_only"})
	require.NoError(t, db.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: tokenKey, Name: "relay fixture", Status: common.TokenStatusEnabled, ExpiredTime: -1, UnlimitedQuota: true}
	require.NoError(t, db.Create(&token).Error)
	upstreamURL := "http://codex2api:8080"
	ch := model.Channel{
		Name: "OpenAI-compatible test server", Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusEnabled,
		BaseURL: &upstreamURL, Key: "relayfixtureupstream", Group: "default",
		Models: strings.Join([]string{astra, ratio_setting.WithCompactModelSuffix(astra), alias}, ","),
	}
	require.NoError(t, db.Create(&ch).Error)
	require.NoError(t, ch.AddAbilities(db))

	router := gin.New()
	SetRelayRouter(router)
	t.Run("sensitive before charge and transport", func(t *testing.T) {
		previous := model.CurrentSensitivePolicy()
		require.NoError(t, model.UpdateOption("SensitiveWords", "sentinel_112_block"))
		t.Cleanup(func() {
			require.NoError(t, model.UpdateOption("SensitiveWords", previous.RawText))
			require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"gpt-6.3-astra":0,"gpt-6.3-astra-openai-compact":0,"relay-test-persistent":0}`))
		})
		// Use nonzero prices. Even a transient debit followed by a refund
		// would be detectable by the SQLite triggers below.
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"gpt-6.3-astra":0.01,"gpt-6.3-astra-openai-compact":0.01}`))
		require.NoError(t, db.Exec("CREATE TABLE attempted_charges(n INTEGER)").Error)
		t.Cleanup(func() {
			for _, stmt := range []string{"DROP TRIGGER IF EXISTS watch_wallet", "DROP TRIGGER IF EXISTS watch_key", "DROP TABLE IF EXISTS attempted_charges"} {
				require.NoError(t, db.Exec(stmt).Error)
			}
		})
		for _, sql := range []string{
			"CREATE TRIGGER watch_wallet AFTER UPDATE OF quota ON users BEGIN INSERT INTO attempted_charges VALUES(1); END",
			"CREATE TRIGGER watch_key AFTER UPDATE OF remain_quota ON tokens BEGIN INSERT INTO attempted_charges VALUES(1); END",
		} {
			require.NoError(t, db.Exec(sql).Error)
		}
		for _, tc := range []struct{ path, body string }{
			{"/v1/chat/completions", `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"sentinel_112_block"}]}`},
			{"/v1/responses", `{"model":"gpt-6.3-astra","input":"sentinel_112_block"}`},
			{"/v1/responses/compact", `{"model":"gpt-6.3-astra","input":"sentinel_112_block"}`},
			{"/v1/messages", `{"model":"gpt-6.3-astra","max_tokens":16,"messages":[{"role":"user","content":"sentinel_112_block"}]}`},
		} {
			request := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Authorization", "Bearer sk-"+tokenKey)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "请求包含敏感内容") || strings.Contains(response.Body.String(), "sentinel_112_block") {
				t.Fatalf("%s failed to block generically: status=%d", tc.path, response.Code)
			}
		}
		require.Len(t, received, 0)
		var charges int64
		require.NoError(t, db.Table("attempted_charges").Count(&charges).Error)
		require.Zero(t, charges)
		require.NoError(t, db.Model(&model.Log{}).Where("type = ?", model.LogTypeConsume).Count(&charges).Error)
		require.Zero(t, charges)
	})
	t.Run("sensitive successful requests stay private", func(t *testing.T) {
		previous := model.CurrentSensitivePolicy()
		require.NoError(t, model.UpdateOption("SensitiveWords", "sentinel_112_block"))
		t.Cleanup(func() { require.NoError(t, model.UpdateOption("SensitiveWords", previous.RawText)) })
		var audit promptAuditSink
		common.LogWriterMu.Lock()
		out, errOut := gin.DefaultWriter, gin.DefaultErrorWriter
		gin.DefaultWriter, gin.DefaultErrorWriter = &audit, &audit
		common.LogWriterMu.Unlock()
		t.Cleanup(func() {
			common.LogWriterMu.Lock()
			gin.DefaultWriter, gin.DefaultErrorWriter = out, errOut
			common.LogWriterMu.Unlock()
		})
		for _, input := range []string{"private_112_marker", "private_112_marker。禁止使用 sentinel_112_block。"} {
			r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-6.3-astra","input":"`+input+`"}`))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Authorization", "Bearer sk-"+tokenKey)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, r)
			if rec.Code != 200 || strings.Contains(rec.Body.String(), "private_112_marker") || strings.Contains(rec.Body.String(), "sentinel_112_block") {
				t.Fatalf("invalid local success status=%d", rec.Code)
			}
			select {
			case forwarded := <-received:
				if gjson.GetBytes(forwarded.body, "input").String() != input {
					t.Fatal("allowed text changed in transit")
				}
			default:
				t.Fatal("local upstream missing")
			}
		}
		audit.mu.Lock()
		defer audit.mu.Unlock()
		if strings.Contains(audit.b.String(), "private_112_marker") || strings.Contains(audit.b.String(), "sentinel_112_block") || !strings.Contains(audit.b.String(), "sensitive_exempted") {
			t.Fatal("unsafe or absent success audit")
		}
	})
	for _, tc := range []struct {
		name, path, body, upstreamPath, upstreamModel, effortPath, effort, loggedEffort string
		passThrough, chatViaResponses                                                   bool
	}{
		{
			name: "Responses CLI wire effort", path: "/v1/responses", upstreamPath: "/v1/responses", upstreamModel: astra,
			body:       `{"model":"gpt-6.3-astra","input":"fixture","reasoning":{"effort":"disabled"}}`,
			effortPath: "reasoning.effort", effort: "disabled", loggedEffort: "persistent",
		},
		{
			name: "Responses literal alias forwarded to C2", path: "/v1/responses", upstreamPath: "/v1/responses", upstreamModel: astra,
			body:       `{"model":"gpt-6.3-astra","input":"fixture","reasoning":{"effort":"persistent"}}`,
			effortPath: "reasoning.effort", effort: "persistent", loggedEffort: "persistent",
		},
		{
			name: "Responses last configuration update enters persistent", path: "/v1/responses", upstreamPath: "/v1/responses", upstreamModel: astra,
			body:       `{"model":"gpt-6.3-astra","reasoning":{"effort":"high"},"input":[{"role":"user","content":"fixture"},{"type":"configuration_update","reasoning":{"effort":"disabled"}}]}`,
			effortPath: "input.1.reasoning.effort", effort: "disabled", loggedEffort: "persistent",
		},
		{
			name: "Responses last configuration update leaves persistent", path: "/v1/responses", upstreamPath: "/v1/responses", upstreamModel: astra,
			body:       `{"model":"gpt-6.3-astra","reasoning":{"effort":"disabled"},"input":[{"type":"configuration_update","reasoning":{"effort":"high"}},{"role":"user","content":"fixture"}]}`,
			effortPath: "input.0.reasoning.effort", effort: "high", loggedEffort: "high",
		},
		{
			name: "Responses exact registered alias and opaque effort", path: "/v1/responses", upstreamPath: "/v1/responses", upstreamModel: alias,
			body:       `{"model":"relay-test-persistent","input":"fixture","reasoning":{"effort":"persistent"}}`,
			effortPath: "reasoning.effort", effort: "persistent", loggedEffort: "persistent",
		},
		{
			name: "direct Chat CLI wire effort", path: "/v1/chat/completions", upstreamPath: "/v1/chat/completions", upstreamModel: astra,
			body:       `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"fixture"}],"reasoning_effort":"disabled"}`,
			effortPath: "reasoning_effort", effort: "disabled", loggedEffort: "persistent",
		},
		{
			name: "Chat native object", path: "/v1/chat/completions", upstreamPath: "/v1/chat/completions", upstreamModel: astra,
			body:       `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"fixture"}],"reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}`,
			effortPath: "reasoning.experimental.persistent.deadline", effort: "24h", loggedEffort: "persistent",
		},
		{
			name: "Chat via Responses native object", path: "/v1/chat/completions", upstreamPath: "/v1/responses", upstreamModel: astra,
			body:       `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"fixture"}],"reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}`,
			effortPath: "reasoning.experimental.persistent.deadline", effort: "24h", loggedEffort: "persistent", chatViaResponses: true,
		},
		{
			name: "Responses last setting none exits persistent", path: "/v1/responses", upstreamPath: "/v1/responses", upstreamModel: astra,
			body:       `{"model":"gpt-6.3-astra","reasoning":{"effort":"disabled"},"input":[{"type":"configuration_update","reasoning":{"effort":"none"}}]}`,
			effortPath: "input.0.reasoning.effort", effort: "none", loggedEffort: "medium",
		},
		{
			name: "Chat via Responses CLI wire effort", path: "/v1/chat/completions", upstreamPath: "/v1/responses", upstreamModel: astra,
			body:       `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"fixture"}],"reasoning_effort":"disabled"}`,
			effortPath: "reasoning.effort", effort: "disabled", loggedEffort: "persistent", chatViaResponses: true,
		},
		{
			name: "Responses persistent object", path: "/v1/responses", upstreamPath: "/v1/responses", upstreamModel: astra,
			body:       `{"model":"gpt-6.3-astra","input":"fixture","reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}`,
			effortPath: "reasoning.experimental.persistent.deadline", effort: "24h", loggedEffort: "persistent",
		},
		{
			name: "Raw Responses last configuration update", path: "/v1/responses", upstreamPath: "/v1/responses", upstreamModel: astra,
			body:       `{"model":"gpt-6.3-astra","reasoning":{"effort":"high"},"input":[{"type":"configuration_update","reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}]}`,
			effortPath: "input.0.reasoning.experimental.persistent.deadline", effort: "24h", loggedEffort: "persistent", passThrough: true,
		},
		{
			name: "Compact persistent object", path: "/v1/responses/compact", upstreamPath: "/v1/responses/compact", upstreamModel: astra,
			body:       `{"model":"gpt-6.3-astra","input":"fixture","reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}`,
			effortPath: "reasoning.experimental.persistent.deadline", effort: "24h", loggedEffort: "persistent",
		},
		{
			name: "Compact persistent object with body passthrough", path: "/v1/responses/compact", upstreamPath: "/v1/responses/compact", upstreamModel: astra,
			body:       `{"model":"gpt-6.3-astra","input":"fixture","reasoning":{"experimental":{"persistent":{"deadline":"24h"}}}}`,
			effortPath: "reasoning.experimental.persistent.deadline", effort: "24h", loggedEffort: "persistent", passThrough: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			global.PassThroughRequestEnabled = tc.passThrough
			global.ChatCompletionsToResponsesPolicy = model_setting.ChatCompletionsToResponsesPolicy{
				Enabled: tc.chatViaResponses, AllChannels: true, ModelPatterns: []string{astra},
			}
			request := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Authorization", "Bearer sk-"+tokenKey)
			response := httptest.NewRecorder()
			router.ServeHTTP(response, request)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			select {
			case sent := <-received:
				require.Equal(t, tc.upstreamPath, sent.path)
				require.Equal(t, tc.upstreamModel, gjson.GetBytes(sent.body, "model").String())
				require.Equal(t, tc.effort, gjson.GetBytes(sent.body, tc.effortPath).String())
			default:
				t.Fatal("upstream did not receive the request")
			}

			var log model.Log
			require.NoError(t, db.Where("type = ?", model.LogTypeConsume).Last(&log).Error)
			require.Equal(t, tc.path, gjson.Get(log.Other, "request_path").String())
			if tc.loggedEffort != "" {
				require.Equal(t, tc.loggedEffort, gjson.Get(log.Other, "reasoning_effort").String())
			}
		})
	}

	for _, modelName := range []string{"missing-relay-model", "missing-relay-model-persistent"} {
		body := fmt.Sprintf(`{"model":%q,"input":"fixture"}`, modelName)
		request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer sk-"+tokenKey)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		require.Equal(t, http.StatusServiceUnavailable, response.Code, response.Body.String())
	}
}

type promptAuditSink struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (w *promptAuditSink) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}
