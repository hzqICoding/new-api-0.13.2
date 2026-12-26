package service

import (
	"reflect"
	"slices"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/types"
)

func TestPromptSegmentsProtocolsAndBillingMetadata(t *testing.T) {
	for _, fixture := range []struct {
		name    string
		request dto.Request
		body    string
		want    []string
	}{
		{
			name: "OpenAI chat", request: &dto.GeneralOpenAIRequest{},
			body: `{"prompt":["segment-01","segment-02"],"input":["segment-03",[42]],"max_tokens":10,"max_completion_tokens":21,
				"instruction":"excluded-field","messages":[
				{"role":"system","content":"segment-04"},{"role":"developer","content":"segment-05"},{"content":"segment-06"},
				{"role":"user","name":"excluded-name","content":[{"type":"text","text":"segment-07"},{"type":"tool_result","text":"excluded-result","content":"excluded-result"},{"type":"image_url","image_url":{"url":"https://example.test/excluded-image","detail":"low"}},{"type":"text","text":"segment-08"}]},
				{"role":"assistant","content":"excluded-assistant"},{"role":"tool","content":"excluded-tool"},{"role":"function","content":"excluded-function"}],
				"tools":[{"type":"function","function":{"name":"excluded-schema","description":"excluded-description","parameters":{"type":"object"}}}],
				"functions":[{"name":"excluded-functions"}],"tool_choice":"excluded-choice"}`,
			want: []string{"segment-01", "segment-02", "segment-03", "segment-04", "segment-05", "segment-06", "segment-07", "segment-08"},
		},
		{
			name: "OpenAI Responses", request: &dto.OpenAIResponsesRequest{},
			body: `{"instructions":"segment-01","max_output_tokens":19,
				"prompt":{"id":"excluded-template","version":"excluded-version","variables":{"excluded-key-1":"segment-02","excluded-key-2":{"type":"input_text","text":"segment-03"},"excluded-key-3":{"type":"input_image","image_url":"https://example.test/excluded-image"}}},
				"input":[{"role":"developer","type":"message","content":"segment-04"},{"role":"system","content":[{"type":"text","text":"segment-05"}]},
				{"role":"user","content":[{"type":"input_text","text":"segment-06"},{"type":"input_image","image_url":"https://example.test/excluded-image"},{"type":"tool_result","text":"excluded-tool"},{"type":"input_text","text":"segment-07"}]},
				{"type":"input_text","text":"segment-08"},{"type":"text","text":"segment-09"},
				{"role":"assistant","content":[{"type":"input_text","text":"excluded-assistant"}]},
				{"type":"function_call","arguments":"excluded-call"},{"type":"function_call_output","output":"excluded-output"},
				{"type":"reasoning","summary":[{"text":"excluded-reasoning"}]},{"type":"compaction","encrypted_content":"excluded-compaction"}],
				"metadata":{"note":"excluded-metadata"},"text":{"format":{"name":"excluded-schema"}},"tool_choice":"excluded-choice","tools":[{"name":"excluded-tool"}]}`,
			want: []string{"segment-01", "segment-02", "segment-03", "segment-04", "segment-05", "segment-06", "segment-07", "segment-08", "segment-09"},
		},
		{
			name: "OpenAI Responses Compact", request: &dto.OpenAIResponsesCompactionRequest{},
			body: `{"instructions":"segment-01","input":[{"role":"user","content":[{"type":"input_text","text":"segment-02"}]},
				{"role":"system","content":"segment-03"},{"role":"assistant","content":"excluded-output"},
				{"type":"function_call_output","output":"excluded-tool"}],"previous_response_id":"excluded-id"}`,
			want: []string{"segment-01", "segment-02", "segment-03"},
		},
		{
			name: "Claude", request: &dto.ClaudeRequest{},
			body: `{"system":[{"type":"text","text":"segment-01"},{"type":"text","text":"segment-02"}],"prompt":"segment-03","max_tokens":31,
				"messages":[{"role":"user","content":"segment-04"},{"role":"user","content":[{"type":"tool_result","tool_use_id":"fixture","content":[{"type":"text","text":"excluded-result"}]},
				{"type":"text","text":"segment-05"},{"type":"thinking","thinking":"excluded-thinking"},{"type":"tool_use","name":"excluded-call","input":{"text":"excluded-input"}},
				{"type":"text","text":"segment-06"}]},{"role":"assistant","content":"excluded-assistant"}],"tools":[{"name":"excluded-tool","description":"excluded-description","input_schema":{"type":"object"}}]}`,
			want: []string{"segment-01", "segment-02", "segment-03", "segment-04", "segment-05", "segment-06"},
		},
		{
			name: "Gemini chat", request: &dto.GeminiChatRequest{},
			body: `{"systemInstruction":{"parts":[{"text":"segment-01"}]},"generationConfig":{"maxOutputTokens":33},
				"contents":[{"role":"user","parts":[{"text":"segment-02"},{"functionCall":{"name":"excluded-call","args":{"text":"excluded-input"}}},{"text":"segment-03"}]},
				{"parts":[{"text":"segment-04"},{"functionResponse":{"name":"excluded-call","response":{"text":"excluded-output"}}},{"inlineData":{"mimeType":"image/png","data":"YWJj"}}]},
				{"role":"model","parts":[{"text":"excluded-model"}]}],"requests":[{"system_instruction":{"parts":[{"text":"segment-05"}]},"contents":[{"parts":[{"text":"segment-06"}]}]}],
				"tools":[{"functionDeclarations":[{"name":"excluded-tool"}]}]}`,
			want: []string{"segment-01", "segment-02", "segment-03", "segment-04", "segment-05", "segment-06"},
		},
		{
			name: "Embedding", request: &dto.EmbeddingRequest{},
			body: `{"input":["segment-01",[381,975],"segment-02",825],"encoding_format":"excluded-format","user":"excluded-user"}`,
			want: []string{"segment-01", "segment-02"},
		},
		{
			name: "Gemini Embedding", request: &dto.GeminiEmbeddingRequest{},
			body: `{"title":"excluded-title","content":{"parts":[{"text":"segment-01"},{"text":"segment-02"},{"inline_data":{"mimeType":"text/plain","data":"YWJj"}}]}}`,
			want: []string{"segment-01", "segment-02"},
		},
		{
			name: "Gemini Batch Embedding", request: &dto.GeminiBatchEmbeddingRequest{},
			body: `{"requests":[{"content":{"parts":[{"text":"segment-01"},{"text":"segment-02"}]}},{"content":{"parts":[{"text":"segment-03"}]}}]}`,
			want: []string{"segment-01", "segment-02", "segment-03"},
		},
		{
			name: "Audio", request: &dto.AudioRequest{},
			body: `{"model":"gpt-fixture","input":"segment-01","instructions":"segment-02","voice":"excluded-voice","ref_audio":"excluded-file","metadata":{"note":"excluded-metadata"}}`,
			want: []string{"segment-01", "segment-02"},
		},
		{
			name: "Image", request: &dto.ImageRequest{},
			body: `{"model":"gpt-image-1","prompt":"segment-01","n":2,"size":"1024x1024","images":["excluded-image"],"extra_fields":{"note":"excluded-metadata"}}`,
			want: []string{"segment-01"},
		},
		{
			name: "Rerank", request: &dto.RerankRequest{},
			body: `{"query":"segment-01","documents":["segment-02",{"text":"segment-03","score":1}],"top_n":42}`,
			want: []string{"segment-01", "segment-02", "segment-03"},
		},
		{
			name: "Base Realtime handshake", request: &dto.BaseRequest{}, body: `{}`,
		},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			request := fixture.request
			control := reflect.New(reflect.TypeOf(request).Elem()).Interface().(dto.Request)
			if common.UnmarshalJsonStr(fixture.body, request) != nil || common.UnmarshalJsonStr(fixture.body, control) != nil {
				t.Fatal("fixture decode failed")
			}
			before := request.GetTokenCountMeta()
			if !reflect.DeepEqual(before, control.GetTokenCountMeta()) {
				t.Fatal("billing control differs before the visit")
			}
			for range 2 {
				checkPromptSegments(t, request, fixture.want)
				if !reflect.DeepEqual(request, control) {
					t.Fatal("segment visitor changed the request")
				}
				if !reflect.DeepEqual(before, request.GetTokenCountMeta()) || !reflect.DeepEqual(before, control.GetTokenCountMeta()) {
					t.Fatal("billing metadata changed after the visit")
				}
			}
		})
	}
}

func checkPromptSegments(t *testing.T, request dto.Request, want []string) {
	t.Helper()
	var got []string
	if !VisitPromptSensitiveTexts(request, func(text string) bool {
		got = append(got, text)
		return true
	}) {
		t.Fatal("visit did not complete")
	}
	if !slices.Equal(got, want) {
		t.Fatalf("segment order or contents differ (%d received, %d expected)", len(got), len(want))
	}
}

type promptSegmentFallbackRequest struct {
	dto.BaseRequest
	meta *types.TokenCountMeta
}

func (r *promptSegmentFallbackRequest) GetTokenCountMeta() *types.TokenCountMeta {
	return r.meta
}

func TestPromptSegmentsFallbackAndShortCircuit(t *testing.T) {
	checkPromptSegments(t, nil, nil)
	checkPromptSegments(t, (*dto.GeneralOpenAIRequest)(nil), nil)
	checkPromptSegments(t, (*promptSegmentFallbackRequest)(nil), nil)
	checkPromptSegments(t, &promptSegmentFallbackRequest{}, nil)
	checkPromptSegments(t, &promptSegmentFallbackRequest{meta: &types.TokenCountMeta{CombineText: "segment-01\nsegment-02"}}, []string{"segment-01\nsegment-02"})
	checkPromptSegments(t, &dto.EmbeddingRequest{Input: "segment-01"}, []string{"segment-01"})
	checkPromptSegments(t, &dto.GeminiBatchEmbeddingRequest{Requests: []*dto.GeminiEmbeddingRequest{nil}}, nil)

	for _, request := range []dto.Request{
		&dto.GeneralOpenAIRequest{Prompt: []string{"segment-01", "segment-02"}, Input: "segment-03"},
		&dto.OpenAIResponsesRequest{Input: []byte(`[{"type":"input_text","text":"segment-01"},{"type":"input_text","text":"segment-02"}]`)},
		&dto.GeminiChatRequest{Requests: []dto.GeminiChatRequest{
			{Contents: []dto.GeminiChatContent{{Parts: []dto.GeminiPart{{Text: "segment-01"}, {Text: "segment-02"}}}}},
			{Contents: []dto.GeminiChatContent{{Parts: []dto.GeminiPart{{Text: "segment-03"}}}}},
		}},
	} {
		called := 0
		completed := VisitPromptSensitiveTexts(request, func(text string) bool {
			called++
			return false
		})
		if completed || called != 1 {
			t.Fatal("visitor did not stop at the first callback")
		}
	}
}

func TestPromptSegmentsResponsesRawJSON(t *testing.T) {
	const unrecognized = `{"id":"x","custom":{"text":"segment-04"}}`
	checkPromptSegments(t, &dto.OpenAIResponsesRequest{Prompt: []byte(unrecognized)}, []string{unrecognized})

	const malformedInstructions = `  {"fixture":"segment-01"  `
	const malformedCompactInput = `[] trailing-data`
	const unknownInput = `{"fixture":{"text":"segment-02"}}`
	const unknownItem = `{"type":"future_container","payload":"segment-03"}`
	const duplicateRole = `{"role":"assistant","role":"user","content":"segment-04"}`
	checkPromptSegments(t, &dto.OpenAIResponsesRequest{Instructions: []byte(malformedInstructions), Input: []byte(unknownInput)}, []string{malformedInstructions, unknownInput})
	checkPromptSegments(t, &dto.OpenAIResponsesCompactionRequest{Input: []byte(malformedCompactInput)}, []string{malformedCompactInput})
	checkPromptSegments(t, &dto.OpenAIResponsesRequest{Input: []byte(`[` + unknownItem + `,` + duplicateRole + `]`)}, []string{unknownItem, duplicateRole})
	checkPromptSegments(t, &dto.OpenAIResponsesRequest{Input: []byte(`"segment-01\u4e2d\u6587"`)}, []string{"segment-01中文"})
	checkPromptSegments(t, &dto.OpenAIResponsesRequest{Prompt: []byte(`{"id":"excluded-template","version":"excluded-version","variables":null}`)}, nil)
	checkPromptSegments(t, &dto.OpenAIResponsesRequest{Prompt: []byte(`{"id":"excluded-template","variables":{"excluded-key":{"type":"input_file","file_url":"https://example.test/excluded-file"}}}`)}, nil)

	raw := []byte(`"segment-01"`)
	request := &dto.OpenAIResponsesRequest{Input: raw}
	var retained string
	VisitPromptSensitiveTexts(request, func(text string) bool {
		retained = text
		return true
	})
	clear(raw)
	if retained != "segment-01" {
		t.Fatal("retained segment changed with request storage")
	}
}
