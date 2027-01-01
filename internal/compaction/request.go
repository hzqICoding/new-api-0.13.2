// Package compaction classifies Responses requests at the HTTP body limit.
package compaction

import (
	"strings"
	"unsafe"

	"github.com/tidwall/gjson"
)

const TurnMetadataHeader = "X-Codex-Turn-Metadata"

func Candidate(method, path string) bool {
	return method == "POST" && (path == "/v1/responses" || path == "/v1/responses/compact")
}

// Inline matches direct protocol triggers or a checkpoint message accompanied
// by structured turn metadata. A previous compaction result is ordinary history.
func Inline(body []byte, header string) bool {
	if !gjson.ValidBytes(body) {
		return false
	}
	// The JSON view is read-only and never leaves this call. Avoid copying
	// an entire oversized body while the ingress buffer is still retained.
	root := gjson.Parse(unsafe.String(unsafe.SliceData(body), len(body)))
	input := field(root, "input")
	if trigger(input) {
		return true
	}
	if !input.IsArray() {
		return false
	}
	var last gjson.Result
	var triggered bool
	input.ForEach(func(_, item gjson.Result) bool {
		last = item
		triggered = trigger(item)
		return !triggered
	})
	if triggered {
		return true
	}
	if field(last, "type").Str != "message" {
		return false
	}
	content := field(last, "content")
	if !content.IsArray() || content.Get("#").Int() != 1 {
		return false
	}
	part := content.Get("0")
	text := field(part, "text")
	if field(part, "type").Str != "input_text" || text.Type != gjson.String || !checkpoint(text.Str) {
		return false
	}
	return metadata(gjson.Result{Type: gjson.String, Str: header}) ||
		metadata(field(field(root, "client_metadata"), "x-codex-turn-metadata"))
}

func trigger(item gjson.Result) bool {
	return field(item, "type").Str == "compaction_trigger"
}

func metadata(value gjson.Result) bool {
	if value.Type == gjson.String {
		if len(value.Str) > 16<<10 || !gjson.Valid(value.Str) {
			return false
		}
		value = gjson.Parse(value.Str)
	}
	implementation := field(field(value, "compaction"), "implementation")
	return field(value, "request_kind").Str == "compaction" &&
		implementation.Type == gjson.String && strings.TrimSpace(implementation.Str) != ""
}

// Ambiguous objects cannot grant access through differing duplicate-key semantics.
func field(object gjson.Result, name string) gjson.Result {
	var found gjson.Result
	if !object.IsObject() {
		return found
	}
	object.ForEach(func(key, value gjson.Result) bool {
		if !strings.EqualFold(key.Str, name) {
			return true
		}
		if key.Str != name || found.Exists() {
			found = gjson.Result{}
			return false
		}
		found = value
		return true
	})
	return found
}

func checkpoint(text string) bool {
	return strings.TrimSpace(text) == "You are performing a CONTEXT CHECKPOINT COMPACTION. Create a handoff summary for another LLM that will resume the task.\n\nInclude:\n- Current progress and key decisions made\n- Important context, constraints, or user preferences\n- What remains to be done (clear next steps)\n- Any critical data, examples, or references needed to continue\n\nBe concise, structured, and focused on helping the next LLM seamlessly continue the work."
}
