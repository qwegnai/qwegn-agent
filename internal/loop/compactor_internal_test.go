package loop

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

func TestRenderGroupPreviewToolCallStub(t *testing.T) {
	t.Parallel()

	prose := "Let me check the actual current state before answering."
	args := `{"command":"echo hi","cwd":"/tmp"}`
	raw, err := json.Marshal(engine.ToolCall{
		ID:       "call_0_ab12cd34",
		Type:     "function",
		Function: engine.ToolCallFunction{Name: "run_shell", Arguments: args},
	})
	if err != nil {
		t.Fatalf("marshal tool call: %v", err)
	}
	payload := string(raw)

	msg := store.Message{ID: "m1", Seq: 1, Role: store.RoleAssistant}
	partsByMsg := map[string][]store.MessagePart{
		"m1": {
			{Kind: store.PartText, TextBody: &prose},
			{Kind: store.PartToolCall, PayloadJSON: &payload},
		},
	}
	g := atomicGroup{firstSeq: 1, lastSeq: 1, primaryRole: store.RoleAssistant, messages: []store.Message{msg}}

	preview := renderGroupPreview(g, partsByMsg, 4096)
	if !strings.Contains(preview, "[tool_call: run_shell(") {
		t.Fatalf("expected compact tool-call stub in preview, got %q", preview)
	}
	if strings.Contains(preview, `"type":"function"`) || strings.Contains(preview, `"id":"call_0_ab12cd34"`) {
		t.Fatalf("raw tool-call payload leaked into preview: %q", preview)
	}
	if !strings.Contains(preview, prose) {
		t.Fatalf("expected assistant prose in preview, got %q", preview)
	}
}

func TestRenderToolCallPreviewBoundsAndFallback(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("x", 400)
	payload := `{"id":"call_1","type":"function","function":{"name":"run_shell","arguments":"` + long + `"}}`
	stub := renderToolCallPreview(payload)
	if len(stub) > 220 {
		t.Fatalf("expected bounded stub, got %d bytes: %q", len(stub), stub)
	}
	if !strings.Contains(stub, "[tool_call: run_shell(") {
		t.Fatalf("unexpected stub: %q", stub)
	}
	if got := renderToolCallPreview("not json"); got != "[tool_call]" {
		t.Fatalf("expected [tool_call] fallback for malformed payload, got %q", got)
	}
}
