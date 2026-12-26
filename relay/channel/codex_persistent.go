package channel

import (
	"bytes"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/dto"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/tidwall/gjson"
)

const persistentEffort = "persistent"

func IsLocalCodexBaseURL(baseURL string) bool {
	configured, err := url.Parse(baseURL)
	return err == nil && isLocalCodexURL(configured)
}

func codexPersistentEndpoint(req *http.Request) bool {
	if req == nil || req.Method != http.MethodPost || !isLocalCodexURL(req.URL) {
		return false
	}
	switch req.URL.Path {
	case "/v1/responses", "/v1/responses/compact", "/v1/chat/completions":
		return true
	default:
		return false
	}
}

func isCodexAstraModel(model string) bool {
	const astra = "gpt-6.3-astra"
	model = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(model)), ratio_setting.CompactModelSuffix)
	if model == astra {
		return true
	}
	date, ok := strings.CutPrefix(model, astra+"-")
	if !ok || len(date) != len(time.DateOnly) {
		return false
	}
	_, err := time.Parse(time.DateOnly, date)
	return err == nil
}

// Inspect the converted body after channel overrides. Raw passthrough can use the
// validated DTO to avoid re-reading a potentially disk-backed request body.
func codexPersistentEffort(info *relaycommon.RelayInfo, req *http.Request, body io.Reader) string {
	if info == nil || info.ChannelMeta == nil || !codexPersistentEndpoint(req) {
		return ""
	}
	if !IsLocalCodexBaseURL(info.ChannelBaseUrl) {
		return ""
	}

	const updatesPath = `input.#(type=="configuration_update")#.reasoning`
	var model, effort string
	var experimental gjson.Result
	var updates []gjson.Result
	if converted, ok := body.(*bytes.Buffer); ok {
		payload := converted.Bytes()
		model = gjson.GetBytes(payload, "model").String()
		if !isCodexAstraModel(model) {
			return ""
		}
		reasoning := gjson.GetBytes(payload, "reasoning")
		effort = reasoning.Get("effort").String()
		experimental = reasoning.Get("experimental.persistent")
		if req.URL.Path == "/v1/chat/completions" {
			if effort == "" {
				effort = gjson.GetBytes(payload, "reasoning_effort").String()
			}
		} else {
			updates = gjson.GetBytes(payload, updatesPath).Array()
		}
	} else {
		var reasoning *dto.Reasoning
		var input []byte
		switch request := info.Request.(type) {
		case *dto.OpenAIResponsesRequest:
			model, reasoning, input = request.Model, request.Reasoning, request.Input
		case *dto.OpenAIResponsesCompactionRequest:
			model, reasoning, input = request.Model, request.Reasoning, request.Input
		case *dto.GeneralOpenAIRequest:
			model, effort = request.Model, request.ReasoningEffort
			if nested := gjson.GetBytes(request.Reasoning, "effort"); nested.Type == gjson.String {
				effort = nested.String()
			}
			experimental = gjson.GetBytes(request.Reasoning, "experimental.persistent")
		}
		if !isCodexAstraModel(model) {
			return ""
		}
		if reasoning != nil {
			effort = reasoning.Effort
			experimental = gjson.GetBytes(reasoning.Experimental, "persistent")
		}
		updates = gjson.GetBytes(input, strings.TrimPrefix(updatesPath, "input.")).Array()
	}

	mode, invalid := codexReasoningMode(effort, experimental)
	if invalid {
		return ""
	}
	sawPersistent := mode == persistentEffort
	for _, update := range updates {
		if next, invalid := codexReasoningMode(update.Get("effort").String(), update.Get("experimental.persistent")); next != "" || invalid {
			mode = next
			sawPersistent = sawPersistent || mode == persistentEffort
		}
	}
	if sawPersistent {
		return mode
	}
	return ""
}

func codexReasoningMode(effort string, experimental gjson.Result) (mode string, invalid bool) {
	normalized := strings.ToLower(strings.TrimSpace(effort))
	if experimental.IsObject() {
		deadline := experimental.Get("deadline")
		if normalized != "" || (deadline.Exists() && (deadline.Type != gjson.String || deadline.String() != "24h")) {
			return "", true
		}
		return persistentEffort, false
	}
	switch normalized {
	case "disabled", persistentEffort:
		return persistentEffort, false
	case "low", "medium", "high", "xhigh", "max":
		return normalized, false
	case "none":
		return "medium", false
	case "minimal", "ultra":
		return "", true
	}
	return "", false
}

// ApplyCodexChatReasoning preserves a native Astra control when the selected
// local channel converts Chat to Responses. Other providers are unaffected.
func ApplyCodexChatReasoning(info *relaycommon.RelayInfo, chat *dto.GeneralOpenAIRequest, out *dto.OpenAIResponsesRequest) {
	if info == nil || info.ChannelMeta == nil || !IsLocalCodexBaseURL(info.ChannelBaseUrl) || chat == nil || out == nil || !isCodexAstraModel(out.Model) || len(chat.Reasoning) == 0 {
		return
	}
	nested := gjson.GetBytes(chat.Reasoning, "effort")
	experimental := gjson.GetBytes(chat.Reasoning, "experimental")
	if !nested.Exists() && !experimental.Get("persistent").IsObject() {
		return
	}
	if out.Reasoning == nil {
		out.Reasoning = &dto.Reasoning{}
	}
	if nested.Type == gjson.String {
		out.Reasoning.Effort = nested.String()
	}
	if experimental.Get("persistent").IsObject() {
		out.Reasoning.Experimental = []byte(experimental.Raw)
	}
}
