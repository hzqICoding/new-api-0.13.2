package router

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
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
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.Channel{}, &model.Ability{}, &model.Log{}))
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
