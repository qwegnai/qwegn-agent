package loop

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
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

func TestAppendPlanSnapshotDedupesAndBounds(t *testing.T) {
	t.Parallel()

	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	sess, err := st.CreateSession(t.Context(), store.Session{Title: "snap", ApprovalMode: config.ModeAsk})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := st.UpsertSessionPlan(t.Context(), store.SessionPlan{
		SessionID: sess.ID,
		Title:     "Hardening",
		Items: []store.PlanItem{
			{ID: "1", Title: "Fix Seatbelt", Status: store.PlanItemDone},
			{ID: "2", Title: "Add tests", Status: store.PlanItemInProgress, Note: "race clean"},
		},
	}); err != nil {
		t.Fatalf("UpsertSessionPlan: %v", err)
	}

	mgr := &Manager{store: st}
	first := mgr.appendPlanSnapshot(context.Background(), sess.ID, "Prior summary.")
	if !strings.Contains(first, "[Active Plan Snapshot]") || !strings.Contains(first, "[done] 1: Fix Seatbelt") || !strings.Contains(first, "(race clean)") {
		t.Fatalf("unexpected plan snapshot:\n%s", first)
	}
	second := mgr.appendPlanSnapshot(context.Background(), sess.ID, first)
	if strings.Count(second, "[Active Plan Snapshot]") != 1 {
		t.Fatalf("expected deduplicated snapshot header on re-compaction:\n%s", second)
	}
}

func TestGroupTokenBudgetZeroRemainingAndDefectPacketValidJSON(t *testing.T) {
	t.Parallel()

	// Parent already spent 100/100 input tokens -> remaining is 0 (must NOT become unbounded).
	parent := &activeRun{tokenCapIn: 100}
	parent.tokenUsedIn.Store(100)
	b := newGroupTokenBudget(parent)
	if b == nil {
		t.Fatal("expected non-nil groupTokenBudget")
	}
	if code, _ := b.charge(1, 0); code != "TOKEN_BUDGET_EXCEEDED" {
		t.Fatalf("expected TOKEN_BUDGET_EXCEEDED on 0 remaining budget, got %q", code)
	}
	if got := parent.tokenUsedIn.Load(); got != 101 {
		t.Fatalf("expected charge propagated back to parentRun.tokenUsedIn=101, got %d", got)
	}

	// Oversized multi-defect packet must remain valid JSON <= 4096 bytes.
	longOut := strings.Repeat("FAIL line\n", 600)
	summary := `{"command":"go test","output":"` + strings.ReplaceAll(longOut, "\n", `\n`) + `"}`
	d1 := buildDefectEntry(store.AgentRun{NodeKey: "t1", Role: store.AgentRoleCode, FailureClass: store.FailureClassVerification, OutputSummary: &summary})
	d2 := buildDefectEntry(store.AgentRun{NodeKey: "t2", Role: store.AgentRoleCode, FailureClass: store.FailureClassVerification, OutputSummary: &summary})
	raw := formatDefectPacket("coder_a", 2, 3, []defectEntry{d1, d2})
	_, body, ok := strings.Cut(raw, "[DefectPacket]\n")
	if !ok || !json.Valid([]byte(body)) || len(body) > maxDefectPacketBytes {
		t.Fatalf("expected valid DefectPacket JSON <= %d bytes (len=%d, valid=%v)", maxDefectPacketBytes, len(body), json.Valid([]byte(body)))
	}

	// formatUpstreamSummary must include read_file(blob_id=...) pointer when truncated.
	blobID := "abc123def456"
	outText := "truncated preview"
	formatted := formatUpstreamSummary(store.AgentRun{OutputSummary: &outText, OutputBlobID: &blobID})
	if !strings.Contains(formatted, `read_file(blob_id="abc123def456")`) {
		t.Fatalf("expected blob read pointer in formatUpstreamSummary, got %q", formatted)
	}
}
