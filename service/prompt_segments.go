package service

import (
	"encoding/json"
	"reflect"

	"github.com/QuantumNous/new-api/dto"
)

// VisitPromptSensitiveTexts visits each applicable prompt segment separately.
// It returns false immediately when yield returns false.
func VisitPromptSensitiveTexts(request dto.Request, yield func(string) bool) bool {
	return visitSegments(request, promptTextVisitor{yield: yield})
}

// A synchronous matcher never retains a string after returning from yield.
// Other callers receive independent copies of strings backed by RawMessage.
func visitSegments(request dto.Request, visit promptTextVisitor) bool {
	if request == nil {
		return true
	}
	value := reflect.ValueOf(request)
	if value.Kind() == reflect.Pointer && value.IsNil() {
		return true
	}
	switch request := request.(type) {
	case *dto.GeneralOpenAIRequest:
		return visit.openAIChat(request)
	case *dto.OpenAIResponsesRequest:
		return visit.rawJSON(request.Instructions, visit.responseContent) &&
			visit.rawJSON(request.Prompt, visit.responsePrompt) && visit.rawJSON(request.Input, visit.responseInput)
	case *dto.OpenAIResponsesCompactionRequest:
		return visit.rawJSON(request.Instructions, visit.responseContent) && visit.rawJSON(request.Input, visit.responseInput)
	case *dto.ClaudeRequest:
		return visit.claude(request)
	case *dto.GeminiChatRequest:
		return visit.geminiChat(request)
	case *dto.EmbeddingRequest:
		return visit.textValues(request.Input)
	case *dto.GeminiEmbeddingRequest:
		return visit.geminiParts(request.Content.Parts)
	case *dto.GeminiBatchEmbeddingRequest:
		for _, entry := range request.Requests {
			if entry != nil && !visit.geminiParts(entry.Content.Parts) {
				return false
			}
		}
		return true
	case *dto.AudioRequest:
		return visit.text(request.Input) && visit.text(request.Instructions)
	case *dto.ImageRequest:
		return visit.text(request.Prompt)
	case *dto.RerankRequest:
		return visit.text(request.Query) && visit.textValues(request.Documents)
	case interface{ VisitPromptSensitiveTexts(func(string) bool) bool }:
		return request.VisitPromptSensitiveTexts(visit.yield)
	default:
		meta := request.GetTokenCountMeta()
		return meta == nil || visit.text(meta.CombineText)
	}
}

type promptTextVisitor struct {
	yield  func(string) bool
	borrow bool
}

func (visit promptTextVisitor) text(text string) bool {
	return text == "" || visit.yield(text)
}

func isPromptRole(role string) bool {
	switch role {
	case "", "user", "system", "developer":
		return true
	default:
		return false
	}
}

func (visit promptTextVisitor) openAIChat(request *dto.GeneralOpenAIRequest) bool {
	if !visit.textValues(request.Prompt) || !visit.textValues(request.Input) {
		return false
	}
	for _, message := range request.Messages {
		if isPromptRole(message.Role) && !visit.messageContent(message.Content, true) {
			return false
		}
	}
	return true
}

func (visit promptTextVisitor) claude(request *dto.ClaudeRequest) bool {
	if !visit.messageContent(request.System, false) || !visit.text(request.Prompt) {
		return false
	}
	for _, message := range request.Messages {
		if message.Role == "user" && !visit.messageContent(message.Content, false) {
			return false
		}
	}
	return true
}

// Walk decoded text-bearing values without materializing a second request or
// concatenating documents. Object keys and numeric token IDs do not carry text.
func (visit promptTextVisitor) textValues(value any) bool {
	switch value := value.(type) {
	case string:
		return visit.text(value)
	case []string:
		for _, text := range value {
			if !visit.text(text) {
				return false
			}
		}
	case []any:
		for _, item := range value {
			if !visit.textValues(item) {
				return false
			}
		}
	case map[string]any:
		for _, item := range value {
			if !visit.textValues(item) {
				return false
			}
		}
	case []map[string]any:
		for _, item := range value {
			if !visit.textValues(item) {
				return false
			}
		}
	case json.RawMessage:
		return visit.rawJSON(value, visit.jsonTextValues)
	case dto.RerankDocument:
		return visit.textValues(value.Text)
	}
	return true
}

func (visit promptTextVisitor) messageContent(value any, inputText bool) bool {
	isText := func(kind string) bool { return kind == "text" || (inputText && kind == "input_text") }
	switch value := value.(type) {
	case string:
		return visit.text(value)
	case []any:
		for _, part := range value {
			if !visit.messageContent(part, inputText) {
				return false
			}
		}
	case []map[string]any:
		for _, part := range value {
			if !visit.messageContent(part, inputText) {
				return false
			}
		}
	case map[string]any:
		kind, _ := value["type"].(string)
		if isText(kind) {
			if text, present := value["text"]; present {
				return visit.textValues(text)
			}
		}
		if !ignoredResponsePromptType(kind) {
			// Unknown decoded blocks may still contain user text. Never let a
			// missing block type silently turn an unknown text field into a pass.
			for key, entry := range value {
				if key != "type" && key != "role" && key != "metadata" && !visit.textValues(entry) {
					return false
				}
			}
		}
	case []dto.MediaContent:
		for _, part := range value {
			if isText(part.Type) && !visit.text(part.Text) {
				return false
			}
		}
	case dto.MediaContent:
		return !isText(value.Type) || visit.text(value.Text)
	case []dto.ClaudeMediaMessage:
		for _, part := range value {
			if isText(part.Type) && !visit.text(part.GetText()) {
				return false
			}
		}
	case dto.ClaudeMediaMessage:
		return !isText(value.Type) || visit.text(value.GetText())
	case json.RawMessage:
		return visit.rawJSON(value, visit.responseContent)
	}
	return true
}

func (visit promptTextVisitor) geminiChat(request *dto.GeminiChatRequest) bool {
	if instruction := request.SystemInstructions; instruction != nil && !visit.geminiParts(instruction.Parts) {
		return false
	}
	for _, content := range request.Contents {
		if content.Role != "model" && !visit.geminiParts(content.Parts) {
			return false
		}
	}
	for i := range request.Requests {
		if !visit.geminiChat(&request.Requests[i]) {
			return false
		}
	}
	return true
}

func (visit promptTextVisitor) geminiParts(parts []dto.GeminiPart) bool {
	for _, part := range parts {
		if part.Thought || part.FunctionCall != nil || part.FunctionResponse != nil || part.InlineData != nil ||
			part.FileData != nil || part.ExecutableCode != nil || part.CodeExecutionResult != nil {
			continue
		}
		if !visit.text(part.Text) {
			return false
		}
	}
	return true
}
