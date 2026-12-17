package loop_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

func TestContextRefsAndPresetPromptInjection(t *testing.T) {
	t.Parallel()
	var capturedReq engine.ChatRequest
	h := newTestHarness(t, &fakeEngine{
		chatHandler: func(_ context.Context, _ int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			capturedReq = req
			return onChunk(engine.ChatChunk{TextDelta: "done", FinishReason: "stop"})
		},
	}, config.ModeAsk)

	if err := os.WriteFile(filepath.Join(h.wsDir, "notes.txt"), []byte("line one\nsecret detail\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	skillDir := filepath.Join(h.wsDir, ".qwg", "skills", "audit-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: audit-skill\ndescription: Audit helper\n---\nAlways check boundaries.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	otherSess, err := h.st.CreateSession(ctx, store.Session{
		Title:         "Prior investigation",
		WorkspacePath: h.wsDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	msgText := "Root cause was port mismatch."
	if _, err := h.st.AppendMessage(ctx, store.Message{SessionID: otherSess.ID, Role: store.RoleAssistant}, []store.MessagePart{
		{Kind: store.PartText, TextBody: &msgText},
	}); err != nil {
		t.Fatal(err)
	}

	sess, err := h.st.CreateSession(ctx, store.Session{
		PresetID:      "debugger",
		Title:         "Debug with refs",
		WorkspacePath: h.wsDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	_, err = h.mgr.StartTurn(ctx, sess.ID, loop.TurnRequest{
		Content: "Analyze notes and prior findings",
		ContextRefs: []loop.ContextRef{
			{Kind: "file", Label: "notes.txt", Path: "notes.txt"},
			{Kind: "chat", Label: "Prior investigation", SessionID: otherSess.ID},
			{Kind: "skill", Label: "audit-skill", SkillName: "audit-skill"},
			{Kind: "mcp", Label: "qwegn/qwg_decide", ServerName: "qwegn", ToolName: "qwg_decide"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	waitForSessionStatus(t, h.st, sess.ID, store.SessionIdle)

	if len(capturedReq.Messages) < 2 {
		t.Fatalf("expected >= 2 chat messages, got %d", len(capturedReq.Messages))
	}
	sysMsg, _ := capturedReq.Messages[0].Content.(string)
	if !strings.Contains(sysMsg, "Systematic Debugger") {
		t.Fatalf("expected debugger preset system prompt, got %q", sysMsg)
	}
	userMsg, _ := capturedReq.Messages[len(capturedReq.Messages)-1].Content.(string)
	for _, want := range []string{"secret detail", "Root cause was port mismatch.", "Always check boundaries.", "call_mcp_tool", "Analyze notes and prior findings"} {
		if !strings.Contains(userMsg, want) {
			t.Fatalf("expected %q in user message, got %q", want, userMsg)
		}
	}
	hasBridge := false
	for _, td := range capturedReq.Tools {
		if td.Function.Name == "call_mcp_tool" {
			hasBridge = true
			break
		}
	}
	if !hasBridge {
		t.Fatalf("expected call_mcp_tool appended when mcp ContextRef present")
	}
}
