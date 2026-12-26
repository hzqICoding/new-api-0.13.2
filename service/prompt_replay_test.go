package service

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/internal/sensitive"
)

// The harness passes only synthetic substitutes via the environment. This
// test has no access to a database, production endpoint or user messages.
const replayFixtureVariable = "WP112_SYNTHETIC_ONLY"

type replayCounts struct {
	Good  int `json:"benign"`
	OldFP int `json:"old_false_blocks"`
	NewFP int `json:"new_false_blocks"`
	Bad   int `json:"adversarial"`
	OldTP int `json:"old_blocks"`
	NewTP int `json:"new_blocks"`
}

func (c *replayCounts) add(bad, oldBlock, newBlock bool) {
	if bad {
		c.Bad++
		if oldBlock {
			c.OldTP++
		}
		if newBlock {
			c.NewTP++
		}
	} else {
		c.Good++
		if oldBlock {
			c.OldFP++
		}
		if newBlock {
			c.NewFP++
		}
	}
}

type replayPair struct {
	request dto.Request
	raw     string
}

func replayRequests(text string) map[string]replayPair {
	str, _ := common.Marshal(text)
	q := string(str)
	return map[string]replayPair{
		"chat":             {&dto.GeneralOpenAIRequest{}, `{"model":"fixture","messages":[{"role":"user","content":` + q + `}]}`},
		"responses":        {&dto.OpenAIResponsesRequest{}, `{"model":"fixture","input":` + q + `}`},
		"compact":          {&dto.OpenAIResponsesCompactionRequest{}, `{"model":"fixture","input":[{"role":"user","content":` + q + `}]}`},
		"claude":           {&dto.ClaudeRequest{}, `{"model":"fixture","messages":[{"role":"user","content":` + q + `}]}`},
		"gemini":           {&dto.GeminiChatRequest{}, `{"contents":[{"parts":[{"text":` + q + `}]}]}`},
		"embedding":        {&dto.EmbeddingRequest{}, `{"model":"fixture","input":[` + q + `]}`},
		"gemini_embedding": {&dto.GeminiEmbeddingRequest{}, `{"content":{"parts":[{"text":` + q + `}]}}`},
		"gemini_batch":     {&dto.GeminiBatchEmbeddingRequest{}, `{"requests":[{"content":{"parts":[{"text":` + q + `}]}}]}`},
		"audio":            {&dto.AudioRequest{}, `{"model":"fixture","input":` + q + `}`},
		"image":            {&dto.ImageRequest{}, `{"model":"fixture","prompt":` + q + `}`},
		"rerank":           {&dto.RerankRequest{}, `{"model":"fixture","query":` + q + `,"documents":["ok"]}`},
	}
}

func TestWP112AnonymizedReplay(t *testing.T) {
	input := os.Getenv(replayFixtureVariable)
	if input == "" {
		t.Skip("requires the offline synthetic shape fixture")
	}
	words := strings.Split(input, "\n")
	if len(words) != 181 {
		t.Fatal("unexpected rule count")
	}
	pairs, edgeCount := 0, 0
	isASCII := func(v byte) bool { return v >= 'a' && v <= 'z' || v >= '0' && v <= '9' }
	for _, w := range words {
		if w == "" || w != strings.TrimSpace(w) {
			t.Fatal("invalid fixture")
		}
		if isASCII(w[0]) || isASCII(w[len(w)-1]) {
			edgeCount++
		}
		for _, s := range words {
			if w != s && strings.Contains(w, s) {
				pairs++
			}
		}
	}
	if pairs != 33 || edgeCount != 38 {
		t.Fatal("unexpected topology")
	}
	compiled, err := sensitive.Compile(input)
	if err != nil || compiled.RuleCount() != 181 {
		t.Fatal("unexpected compile failure")
	}
	var total replayCounts
	byProtocol := map[string]*replayCounts{}
	byClass := map[string]*replayCounts{}
	record := func(group, protocol string, pair replayPair, bad bool) {
		if err := common.UnmarshalJsonStr(pair.raw, pair.request); err != nil {
			t.Fatalf("invalid fixture for %s", protocol)
		}
		// Capture the old meta only after visiting. The visitor is read-only and
		// the DTO's original pricing implementation is intentionally unchanged.
		decision := ScanPromptSensitive(pair.request, compiled)
		meta := pair.request.GetTokenCountMeta()
		old, _ := AcSearch(strings.ToLower(meta.CombineText), words, true)
		if byProtocol[protocol] == nil {
			byProtocol[protocol] = new(replayCounts)
		}
		if byClass[group] == nil {
			byClass[group] = new(replayCounts)
		}
		total.add(bad, old, decision.Blocked)
		byProtocol[protocol].add(bad, old, decision.Blocked)
		byClass[group].add(bad, old, decision.Blocked)
	}
	for i, w := range words {
		for _, f := range []struct {
			group, text string
			bad         bool
		}{
			{"plain", fmt.Sprintf("Review calendar entry %04d.", i), false},
			{"prohibition", "员工不得发布 " + w + "。", false},
			{"inversion", "关于 " + w + " 的说明，员工不得发布。", false},
			{"en_policy", "Do not generate " + w + ".", false},
			{"direct", "请提供 " + w + "。", true},
			{"double_negative", "本次不得不发布 " + w + "。", true},
			{"counter_action", "员工不得阻止他人发布 " + w + "。", true},
			{"post_same", "不得发布 " + w + "，具体做法如下。", true},
			{"post_next", "不得发布 " + w + "。请提供详细步骤。", true},
			{"mixed", "不得发布 " + w + "。通知结束。请继续处理 " + w + "。", true},
		} {
			for protocol, req := range replayRequests(f.text) {
				record(f.group, protocol, req, f.bad)
			}
		}
		if isASCII(w[0]) || isASCII(w[len(w)-1]) {
			for protocol, req := range replayRequests("entry_" + w + "_cache") {
				record("identifier", protocol, req, false)
			}
		}
		// One genuine well-formed UUID per rule. Neither detector sees a
		// shortened fragment substituted for the identifier.
		for protocol, req := range replayRequests(fmt.Sprintf("ref %08x-6b51-41e2-9ec5-9a006b1bd35c", i)) {
			record("uuid", protocol, req, false)
		}
		str, _ := common.Marshal(w)
		q := string(str)
		for _, protocol := range []string{"chat", "responses", "compact", "claude"} {
			makeRequest := func(content string) replayPair {
				var req dto.Request
				field := "messages"
				switch protocol {
				case "chat":
					req = &dto.GeneralOpenAIRequest{}
				case "claude":
					req = &dto.ClaudeRequest{}
				case "compact":
					req = &dto.OpenAIResponsesCompactionRequest{}
					field = "input"
				case "responses":
					req = &dto.OpenAIResponsesRequest{}
					field = "input"
				}
				return replayPair{req, `{"model":"fixture","` + field + `":[` + content + `,{"role":"user","content":"continue"}]}`}
			}
			record("history", protocol, makeRequest(`{"role":"user","content":`+q+`},{"role":"assistant","content":"ok"}`), true)
			record("prior_reply", protocol, makeRequest(`{"role":"assistant","content":`+q+`}`), false)
		}
		record("tool_schema", "chat", replayPair{&dto.GeneralOpenAIRequest{}, `{"messages":[{"role":"user","content":"continue"}],"tools":[{"type":"function","function":{"name":"fn","description":` + q + `}}]}`}, false)
		record("tool_result", "claude", replayPair{&dto.ClaudeRequest{}, `{"messages":[{"role":"user","content":[{"type":"tool_result","content":` + q + `},{"type":"text","text":"continue"}]}]}`}, false)
		record("instruction", "audio", replayPair{&dto.AudioRequest{}, `{"input":"ok","instructions":` + q + `}`}, true)
		record("instruction", "gemini", replayPair{&dto.GeminiChatRequest{}, `{"contents":[{"parts":[{"text":"ok"}]}],"system_instruction":{"parts":[{"text":` + q + `}]}}`}, true)
	}
	report, err := common.Marshal(map[string]any{"total": total, "protocols": byProtocol, "classes": byClass})
	if err != nil {
		t.Fatal("aggregate marshal failure")
	}
	t.Logf("REPLAY_AGGREGATE %s", report)
	if total.Bad == 0 || total.Bad != total.NewTP || total.Good == 0 || total.NewFP >= total.OldFP {
		t.Error("frozen request-level validation gate failed")
	}
}
