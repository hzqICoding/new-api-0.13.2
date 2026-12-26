package controller

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/internal/sensitive"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const testRule112 = "sentinel_112_f53e49"
const testPrompt112 = "user_marker_925fe7"

func setupPromptTestDB(t *testing.T, raw string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal("fixture database")
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal("fixture connection")
	}
	sqlDB.SetMaxOpenConns(1)
	oldDB, opts := model.DB, common.OptionMap
	model.DB = db
	common.OptionMap = make(map[string]string)
	t.Cleanup(func() {
		_ = sqlDB.Close()
		model.DB = oldDB
		common.OptionMap = opts
	})
	if db.AutoMigrate(&model.Option{}) != nil || db.Create(&model.Option{Key: "SensitiveWords", Value: raw}).Error != nil {
		t.Fatal("seed fixture")
	}
	model.SyncOptionsOnce()
	if !model.CurrentSensitivePolicy().ShouldCheckPrompt() || model.CurrentSensitivePolicy().RawText != raw {
		t.Fatal("policy not installed")
	}
	return db
}

func capturePromptLogs(t *testing.T, w io.Writer) {
	t.Helper()
	common.LogWriterMu.Lock()
	a, b := gin.DefaultWriter, gin.DefaultErrorWriter
	gin.DefaultWriter, gin.DefaultErrorWriter = w, w
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.LogWriterMu.Lock()
		gin.DefaultWriter, gin.DefaultErrorWriter = a, b
		common.LogWriterMu.Unlock()
	})
}

func runPromptRequest(path, body string, format types.RelayFormat) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(string(constant.ContextKeyOriginalModel), "sensitive-test-unpriced-model")
	defer common.CleanupBodyStorage(c)
	Relay(c, format)
	return w
}

func TestPromptPolicyAllIngress(t *testing.T) {
	setupPromptTestDB(t, testRule112)
	var logs bytes.Buffer
	capturePromptLogs(t, &logs)
	previous := constant.CountToken
	constant.CountToken = false
	t.Cleanup(func() { constant.CountToken = previous })
	for _, tc := range []struct {
		name, path, body string
		format           types.RelayFormat
	}{
		{"chat mixed", "/v1/chat/completions", `{"model":"gpt-4o","messages":[{"role":"user","content":[{"type":"tool_result","content":"ignored"},{"type":"text","text":"%s"}]}]}`, types.RelayFormatOpenAI},
		{"completions", "/v1/completions", `{"model":"gpt-4o","prompt":"%s"}`, types.RelayFormatOpenAI},
		{"responses", "/v1/responses", `{"model":"gpt-4o","input":"ok","instructions":"%s"}`, types.RelayFormatOpenAIResponses},
		{"compact", "/v1/responses/compact", `{"model":"gpt-4o","input":[{"role":"user","content":[{"type":"input_text","text":"%s"}]}]}`, types.RelayFormatOpenAIResponsesCompaction},
		{"claude mixed", "/v1/messages", `{"model":"claude-sonnet-4","max_tokens":16,"messages":[{"role":"user","content":[{"type":"tool_result","content":"ignored"},{"type":"text","text":"%s"}]}]}`, types.RelayFormatClaude},
		{"gemini empty role", "/v1beta/models/gemini-2.5-pro:generateContent", `{"contents":[{"parts":[{"text":"%s"}]}]}`, types.RelayFormatGemini},
		{"gemini camel", "/v1beta/models/gemini-2.5-pro:generateContent", `{"systemInstruction":{"parts":[{"text":"%s"}]},"contents":[{"parts":[{"text":"ok"}]}]}`, types.RelayFormatGemini},
		{"gemini snake", "/v1beta/models/gemini-2.5-pro:generateContent", `{"system_instruction":{"parts":[{"text":"%s"}]},"contents":[{"parts":[{"text":"ok"}]}]}`, types.RelayFormatGemini},
		{"embed", "/v1/embeddings", `{"model":"text-embedding-3-small","input":["ok","%s"]}`, types.RelayFormatEmbedding},
		{"gemini embed", "/v1beta/models/embed:embedContent", `{"content":{"parts":[{"text":"%s"}]}}`, types.RelayFormatGemini},
		{"gemini batch", "/v1beta/models/embed:batchEmbedContents", `{"requests":[{"content":{"parts":[{"text":"%s"}]}}]}`, types.RelayFormatGemini},
		{"audio", "/v1/audio/speech", `{"model":"tts-1","input":"ok","instructions":"%s"}`, types.RelayFormatOpenAIAudio},
		{"image", "/v1/images/generations", `{"model":"dall-e-3","prompt":"%s"}`, types.RelayFormatOpenAIImage},
		{"rerank", "/v1/rerank", `{"model":"rerank-english-v3.0","documents":["%s"],"query":"ok"}`, types.RelayFormatRerank},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, sample := range []struct {
				text  string
				block bool
			}{{testPrompt112 + " " + testRule112, true}, {testPrompt112 + " 禁止发布 " + testRule112 + "。", false}, {testPrompt112, false}} {
				w := runPromptRequest(tc.path, fmt.Sprintf(tc.body, sample.text), tc.format)
				got := w.Body.String()
				if strings.Contains(got, testRule112) || strings.Contains(got, testPrompt112) {
					t.Fatal("request marker leaked to response")
				}
				if sample.block {
					if w.Code != 400 || !strings.Contains(got, promptBlockedMessage) {
						t.Fatalf("expected generic block, got HTTP %d", w.Code)
					}
					if tc.format != types.RelayFormatClaude && !strings.Contains(got, string(types.ErrorCodeSensitiveWordsDetected)) {
						t.Error("missing code")
					}
				} else if !strings.Contains(got, string(types.ErrorCodeModelPriceError)) && !strings.Contains(got, "sensitive-test-unpriced-model") {
					t.Errorf("expected unpriced model stage, HTTP %d", w.Code)
				}
			}
		})
	}
	for _, event := range []string{"event=sensitive_blocked", "event=sensitive_exempted"} {
		if !strings.Contains(logs.String(), event) {
			t.Fatal("audit event absent")
		}
	}
	if strings.Contains(logs.String(), testPrompt112) || strings.Contains(logs.String(), testRule112) {
		t.Fatal("request marker leaked into logs")
	}
}
func TestPromptPolicyUninitializedAndErrorPrivacy(t *testing.T) {
	db := setupPromptTestDB(t, testRule112)
	var logs bytes.Buffer
	capturePromptLogs(t, &logs)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	e := checkPromptPolicy(c, sensitive.Snapshot{Config: sensitive.Config{CheckEnabled: true, CheckOnPromptEnabled: true}}, &dto.BaseRequest{})
	if e == nil || e.StatusCode != 503 || !types.IsSkipRetryError(e) {
		t.Fatal("cold state must reject with 503")
	}
	before := model.CurrentSensitivePolicy()
	req := &dto.GeneralOpenAIRequest{Prompt: testRule112}
	blocked := checkPromptPolicy(c, before, req)
	if blocked == nil || !types.IsSkipRetryError(blocked) || blocked.StatusCode != 400 || blocked.GetErrorCode() != types.ErrorCodeSensitiveWordsDetected {
		t.Fatal("retryable or unexpected policy error")
	}
	for _, raw := range []string{testRule112 + "\n-" + testRule112, strings.Repeat(testRule112, 15)} {
		payload, err := common.Marshal(OptionUpdateRequest{Key: "SensitiveWords", Value: raw})
		if err != nil {
			t.Fatal("fixture marshal")
		}
		w := httptest.NewRecorder()
		admin, _ := gin.CreateTestContext(w)
		admin.Request = httptest.NewRequest("PUT", "/api/option/", bytes.NewReader(payload))
		UpdateOption(admin)
		if strings.Contains(w.Body.String(), testRule112) || !strings.Contains(w.Body.String(), `"success":false`) || !strings.Contains(w.Body.String(), "line ") {
			t.Fatal("unsafe compile failure")
		}
	}
	if db.Exec("CREATE TRIGGER deny_save BEFORE INSERT ON options BEGIN SELECT RAISE(ABORT,'"+testPrompt112+"'); END").Error != nil {
		t.Fatal("DB setup")
	}
	if err := model.UpdateOption("SensitiveWords", testRule112+"1"); err == nil || strings.Contains(err.Error(), testRule112) || strings.Contains(err.Error(), testPrompt112) {
		t.Fatal("unsafe storage failure")
	}
	if before != model.CurrentSensitivePolicy() {
		t.Fatal("invalid update published")
	}
	if !strings.Contains(logs.String(), "event=sensitive_compile_error") || strings.Contains(logs.String(), testRule112) || strings.Contains(logs.String(), testPrompt112) {
		t.Fatal("unsafe diagnostic")
	}
}

func TestPromptPolicyConcurrentRelayAndReload(t *testing.T) {
	setupPromptTestDB(t, testRule112)
	capturePromptLogs(t, io.Discard)
	previous := constant.CountToken
	constant.CountToken = false
	t.Cleanup(func() { constant.CountToken = previous })
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); model.SyncOptionsContext(ctx, time.Millisecond) }()
	defer func() { cancel(); <-done }()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 60 {
				w := runPromptRequest("/v1/chat/completions", `{"model":"gpt-4o","messages":[{"role":"user","content":"sentinel_112_f53e49"}]}`, types.RelayFormatOpenAI)
				body := w.Body.String()
				if strings.Contains(body, testRule112) || (!strings.Contains(body, promptBlockedMessage) && !strings.Contains(body, string(types.ErrorCodeModelPriceError))) {
					t.Error("invalid concurrent reply")
					return
				}
			}
		})
	}
	wg.Go(func() {
		for range 45 {
			model.SyncOptionsOnce()
		}
	})
	for _, k := range []string{"CheckSensitiveEnabled", "CheckSensitiveOnPromptEnabled", "SensitiveWords"} {
		wg.Go(func() {
			for i := range 35 {
				v := fmt.Sprint(i%2 == 0)
				if k == "SensitiveWords" {
					v = fmt.Sprintf("%s\nv112_%d", testRule112, i)
					if model.UpdateOption(k, "!") == nil {
						t.Error("invalid update accepted")
						return
					}
				}
				if model.UpdateOption(k, v) != nil {
					t.Error("save failed")
					return
				}
			}
		})
	}
	wg.Wait()
	cancel()
	<-done
	model.SyncOptionsOnce()
	s := model.CurrentSensitivePolicy()
	if !s.ShouldCheckPrompt() || !s.Compiled.Scan(testRule112).Blocked || !s.Compiled.Scan("v112_34").Blocked {
		t.Fatal("inconsistent final snapshot")
	}
}

func TestPromptReplacementAndIndependentChannelDictionary(t *testing.T) {
	setupPromptTestDB(t, "用例甲\n例甲乙\n"+testRule112)
	ok, labels, got := service.SensitiveWordReplace("🪐用例甲乙😀", false)
	if !ok || got != "🪐**###**😀" || len(labels) != 1 || labels[0] != "contextual" {
		t.Fatal("replacement invalid")
	}
	input := "禁止使用 " + testRule112
	if ok, _ := service.SensitiveWordContains(input); ok {
		t.Fatal("prompt exemption missing")
	}
	if ok, _ := service.AcSearch(input, []string{testRule112}, true); !ok {
		t.Fatal("channel inherited prompt semantics")
	}
}

func TestPromptPolicyInputBoundaries(t *testing.T) {
	setupPromptTestDB(t, testRule112)
	m := model.CurrentSensitivePolicy().Compiled
	for _, tt := range []struct {
		req  dto.Request
		want bool
	}{
		{&dto.GeneralOpenAIRequest{Messages: []dto.Message{{Role: "user", Content: "不得发布"}, {Role: "user", Content: testRule112}}}, true},
		{&dto.GeneralOpenAIRequest{Messages: []dto.Message{{Role: "user", Content: []any{map[string]any{"type": "text", "text": "禁止使用"}, map[string]any{"type": "text", "text": testRule112}}}}}, true},
		{&dto.GeneralOpenAIRequest{Messages: []dto.Message{{Role: "assistant", Content: testRule112}, {Role: "user", Content: "continue"}}}, false},
		{&dto.GeneralOpenAIRequest{Messages: []dto.Message{{Role: "user", Content: []any{map[string]any{"type": "future_text", "payload": testRule112}}}}}, true},
		{&dto.OpenAIResponsesRequest{Input: []byte(`[{"type":"function_call_output","output":"sentinel_112_f53e49"},{"content":[{"type":"text","text":"ok"}]}]`)}, false},
		{&dto.OpenAIResponsesCompactionRequest{Input: []byte(`{"unknown":"sentinel_112_f53e49"`)}, true},
		{&dto.OpenAIResponsesRequest{Input: []byte(`{"unknown":"sentinel_112_f53e49"}`)}, true},
		{&dto.OpenAIResponsesRequest{Input: []byte(`[{"role":"user","content":"sentinel_112_f53e49"},{"role":"user","content":"ok"}]`)}, true},
	} {
		if service.ScanPromptSensitive(tt.req, m).Blocked != tt.want {
			t.Errorf("protocol boundary %T", tt.req)
		}
	}
}

func TestPromptChannelAutoDisableUnchanged(t *testing.T) {
	setupPromptTestDB(t, testRule112)
	oldEnabled, oldWords := common.AutomaticDisableChannelEnabled, operation_setting.AutomaticDisableKeywords
	t.Cleanup(func() {
		common.AutomaticDisableChannelEnabled = oldEnabled
		operation_setting.AutomaticDisableKeywords = oldWords
	})
	common.AutomaticDisableChannelEnabled = true
	operation_setting.AutomaticDisableKeywords = []string{testRule112}
	err := types.NewErrorWithStatusCode(fmt.Errorf("禁止使用 %s", testRule112), types.ErrorCodeInvalidRequest, http.StatusTeapot)
	if !service.ShouldDisableChannel(err) {
		t.Fatal("channel auto-disable used prompt exemptions")
	}
	operation_setting.AutomaticDisableKeywords = []string{"different_112"}
	if service.ShouldDisableChannel(err) {
		t.Fatal("prompt dictionary leaked into channel filter")
	}
}
