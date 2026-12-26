package service

import (
	"bytes"
	"strings"
	"unsafe"

	"github.com/tidwall/gjson"
)

// Raw DTO fields are normally validated by the request decoder. Walk an array
// before checking its full syntax so a rejected segment need not scan its tail.
// The read-only view is local to the parser. Public visitor callbacks own the returned text.
func (visit promptTextVisitor) rawJSON(raw []byte, walk func(gjson.Result) bool) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return true
	}
	value := gjson.Parse(unsafe.String(unsafe.SliceData(trimmed), len(trimmed)))
	if !value.IsArray() || trimmed[len(trimmed)-1] != ']' {
		if !gjson.ValidBytes(raw) {
			return visit.text(string(raw))
		}
		return walk(value)
	}
	if !walk(value) {
		return false
	}
	return gjson.ValidBytes(raw) || visit.text(string(raw))
}

func (visit promptTextVisitor) jsonString(value gjson.Result) bool {
	// Unescaped gjson strings refer to the raw request buffer. Escapes always
	// shorten a JSON string and gjson already owns the decoded value in that case.
	if !visit.borrow && len(value.Raw) == len(value.Str)+2 {
		return visit.text(strings.Clone(value.Str))
	}
	return visit.text(value.Str)
}

func (visit promptTextVisitor) jsonFallback(value gjson.Result) bool {
	if visit.borrow {
		return visit.text(value.Raw)
	}
	return visit.text(strings.Clone(value.Raw))
}

func visitJSONItems(value gjson.Result, visit func(gjson.Result) bool) bool {
	completed := true
	value.ForEach(func(_, child gjson.Result) bool {
		completed = visit(child)
		return completed
	})
	return completed
}

func (visit promptTextVisitor) jsonTextValues(value gjson.Result) bool {
	if value.Type == gjson.String {
		return visit.jsonString(value)
	}
	if value.Type == gjson.JSON {
		return visitJSONItems(value, visit.jsonTextValues)
	}
	return true
}

type responsePromptFields struct {
	kind, role, content, text         gjson.Result
	variables                         gjson.Result
	template, duplicateContent, extra bool
}

func getResponsePromptFields(value gjson.Result) responsePromptFields {
	var fields responsePromptFields
	value.ForEach(func(key, value gjson.Result) bool {
		var target *gjson.Result
		switch strings.ToLower(key.Str) {
		case "type":
			target = &fields.kind
		case "role":
			target = &fields.role
		case "content":
			target = &fields.content
		case "text":
			target = &fields.text
		case "variables":
			target = &fields.variables
		case "id", "version":
			fields.template = true
		default:
			fields.extra = true
		}
		if target != nil {
			if target.Exists() {
				fields.duplicateContent = true
			}
			*target = value
		}
		return !fields.duplicateContent
	})
	return fields
}

func (fields responsePromptFields) ambiguous() bool {
	return fields.duplicateContent ||
		(fields.kind.Exists() && fields.kind.Type != gjson.String) ||
		(fields.role.Exists() && fields.role.Type != gjson.String)
}

func ignoredResponsePromptType(kind string) bool {
	switch kind {
	case "input_image", "input_file", "input_audio", "input_video", "image", "image_url", "file", "document",
		"output_text", "output_audio", "refusal", "reasoning", "thinking", "redacted_thinking", "compaction", "configuration_update",
		"tool_use", "tool_result", "function_call", "function_call_output", "custom_tool_call", "custom_tool_call_output",
		"computer_call", "computer_call_output", "code_interpreter_call", "web_search_call", "file_search_call",
		"image_generation_call", "local_shell_call", "local_shell_call_output", "shell_call", "shell_call_output",
		"apply_patch_call", "apply_patch_call_output", "mcp_call", "mcp_list_tools", "mcp_approval_request", "mcp_approval_response", "item_reference":
		return true
	default:
		return false
	}
}

func (visit promptTextVisitor) responseInput(value gjson.Result) bool {
	if value.IsArray() {
		return visitJSONItems(value, visit.responseInputItem)
	}
	if value.Type == gjson.String {
		return visit.jsonString(value)
	}
	return value.Type == gjson.Null || visit.jsonFallback(value)
}

func (visit promptTextVisitor) responseInputItem(value gjson.Result) bool {
	if !value.IsObject() {
		return visit.responseContent(value)
	}
	fields := getResponsePromptFields(value)
	if fields.ambiguous() {
		return visit.jsonFallback(value)
	}
	kind, role := fields.kind.Str, fields.role.Str
	if ignoredResponsePromptType(kind) || role == "assistant" || role == "tool" || role == "function" {
		return true
	}
	if !isPromptRole(role) {
		return visit.jsonFallback(value)
	}
	if kind == "text" || kind == "input_text" {
		return visit.responseTextField(value, fields.text)
	}
	if (kind == "" || kind == "message") && fields.content.Exists() {
		return visit.responseContent(fields.content)
	}
	return visit.jsonFallback(value)
}

func (visit promptTextVisitor) responseContent(value gjson.Result) bool {
	switch {
	case value.Type == gjson.Null:
		return true
	case value.Type == gjson.String:
		return visit.jsonString(value)
	case value.IsArray():
		return visitJSONItems(value, visit.responseContent)
	case value.IsObject():
		fields := getResponsePromptFields(value)
		if !fields.ambiguous() {
			if ignoredResponsePromptType(fields.kind.Str) {
				return true
			}
			if fields.kind.Str == "text" || fields.kind.Str == "input_text" || (fields.kind.Str == "" && fields.text.Exists()) {
				return visit.responseTextField(value, fields.text)
			}
		}
	}
	return visit.jsonFallback(value)
}

func (visit promptTextVisitor) responseTextField(container, text gjson.Result) bool {
	if text.Type == gjson.String {
		return visit.jsonString(text)
	}
	return visit.jsonFallback(container)
}

func (visit promptTextVisitor) responsePrompt(value gjson.Result) bool {
	if !value.IsObject() {
		return visit.responseContent(value)
	}
	fields := getResponsePromptFields(value)
	if fields.duplicateContent {
		return visit.jsonFallback(value)
	}
	if fields.variables.IsObject() {
		return visitJSONItems(fields.variables, visit.responseContent)
	}
	if fields.variables.Exists() {
		// Scan an invalid variables container without including template metadata.
		return fields.variables.Type == gjson.Null || visit.jsonFallback(fields.variables)
	}
	if fields.template && !fields.extra && !fields.content.Exists() && !fields.text.Exists() {
		return true
	}
	return visit.responseContent(value)
}
