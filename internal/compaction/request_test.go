package compaction

import (
	"strconv"
	"testing"
)

func TestInlineCompactionStructure(t *testing.T) {
	const checkpoint = "You are performing a CONTEXT CHECKPOINT COMPACTION. Create a handoff summary for another LLM that will resume the task.\n\nInclude:\n- Current progress and key decisions made\n- Important context, constraints, or user preferences\n- What remains to be done (clear next steps)\n- Any critical data, examples, or references needed to continue\n\nBe concise, structured, and focused on helping the next LLM seamlessly continue the work."
	const metadata = `{"request_kind":"compaction","compaction":{"implementation":"responses_compaction_v2"}}`
	message := `{"type":"message","role":"user","content":[{"type":"input_text","text":` + strconv.Quote(checkpoint) + `}]}`
	for _, tc := range []struct {
		name, body, header string
		want               bool
	}{
		{"terminal checkpoint", `{"input":[` + message + `]}`, metadata, true},
		{"serialized body metadata", `{"input":[` + message + `],"client_metadata":{"x-codex-turn-metadata":` + strconv.Quote(metadata) + `}}`, "", true},
		{"explicit trigger object", `{"input":{"type":"compaction_trigger"}}`, "", true},
		{"checkpoint followed by chat", `{"input":[` + message + `,{"role":"user","content":"continue"}]}`, metadata, false},
		{"uppercase and canonical input collide", `{"input":[` + message + `],"Input":"continue"}`, metadata, false},
		{"duplicate input", `{"input":[` + message + `],"input":"continue"}`, metadata, false},
		{"nested type", `{"input":[{"type":"function_call_output","output":{"type":"compaction_trigger"}}]}`, "", false},
		{"duplicate type", `{"input":[{"type":"compaction_trigger","type":"message"}]}`, "", false},
		{"compaction result", `{"input":[{"type":"compaction","encrypted_content":"previous"}]}`, "", false},
		{"empty implementation", `{"input":[` + message + `]}`, `{"request_kind":"compaction","compaction":{"implementation":" "}}`, false},
		{"invalid JSON", `{"input":[` + message + `]} {}`, metadata, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Inline([]byte(tc.body), tc.header); got != tc.want {
				t.Fatalf("Inline = %t, want %t", got, tc.want)
			}
		})
	}
}
