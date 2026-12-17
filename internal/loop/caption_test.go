package loop_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

func TestIsDefaultSessionTitle(t *testing.T) {
	t.Parallel()

	for _, title := range []string{"", "   ", "New Agent Session", "new session", "Untitled", "Untitled Session", "New Chat", "new conversation"} {
		if !loop.IsDefaultSessionTitle(title) {
			t.Fatalf("expected %q to be treated as default session title", title)
		}
	}
	for _, title := range []string{"Fix SQLite WAL lock", "Custom Session", "Session 2"} {
		if loop.IsDefaultSessionTitle(title) {
			t.Fatalf("did not expect custom title %q to be treated as default", title)
		}
	}
}

func TestDeriveSessionTitle(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		content     string
		refs        []loop.ContextRef
		attachments []loop.AttachmentInput
		want        string
		maxRunes    int
	}{
		{
			name:    "plain question capitalized",
			content: "when was the last change to Makefile?",
			want:    "When was the last change to Makefile?",
		},
		{
			name:    "multi sentence stops at first period",
			content: "Fix the race condition in store.go. Also add a regression test for WAL mode and inspect logs.",
			want:    "Fix the race condition in store.go",
		},
		{
			name:    "strips /plan and /goal prefixes",
			content: "/plan   Design session auto-captioning across loop and UI",
			want:    "Design session auto-captioning across loop and UI",
		},
		{
			name:    "strips multiline /goal prefix",
			content: "/goal\n# Fix flaky WebUI test suite\nDetails follow below.",
			want:    "Fix flaky WebUI test suite",
		},
		{
			name:    "strips /skill:name prefix when prose follows",
			content: "/skill:find-bugs inspect internal/loop/manager.go for leaks",
			want:    "Inspect internal/loop/manager.go for leaks",
		},
		{
			name:    "preserves leading identifier or path casing",
			content: "internal/loop/caption.go unit tests",
			want:    "internal/loop/caption.go unit tests",
		},
		{
			name:    "code-only fenced block falls back to code snippet or first line",
			content: "```go\npackage main\n```",
			want:    "package main",
		},
		{
			name:    "empty fenced block reports language snippet",
			content: "```python\n\n```",
			want:    "Code snippet (python)",
		},
		{
			name:     "word boundary truncation respects rune cap including utf8",
			content:  "Implement comprehensive telemetry streaming across all Apple Silicon GPU counters and memory pools now",
			maxRunes: 56,
		},
		{
			name:     "cjk prompt truncates safely by runes",
			content:  strings.Repeat("日本語テスト", 20),
			maxRunes: 56,
		},
		{
			name:    "context ref fallback when text empty",
			content: "   ",
			refs:    []loop.ContextRef{{Kind: "file", Label: "routes_actions.go"}},
			want:    "routes_actions.go",
		},
		{
			name:        "attachment fallback when text and refs empty",
			content:     "",
			attachments: []loop.AttachmentInput{{MIME: "image/png"}},
			want:        "Image attachment",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := loop.DeriveSessionTitle(tc.content, tc.refs, tc.attachments)
			if tc.want != "" && got != tc.want {
				t.Fatalf("DeriveSessionTitle() = %q, want %q", got, tc.want)
			}
			if tc.maxRunes > 0 {
				if n := utf8.RuneCountInString(got); n == 0 || n > tc.maxRunes {
					t.Fatalf("expected non-empty rune count <= %d, got %d (%q)", tc.maxRunes, n, got)
				}
				if !strings.HasSuffix(got, "…") {
					t.Fatalf("expected ellipsis suffix on truncated caption, got %q", got)
				}
			}
		})
	}
}

func TestStartTurnAutoCaptionsDefaultSessionOnce(t *testing.T) {
	t.Parallel()

	eng := &fakeEngine{
		chatHandler: func(_ context.Context, _ int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			return onChunk(engine.ChatChunk{TextDelta: "Done.", FinishReason: "stop"})
		},
	}
	h := newAutopilotHarness(t, eng, config.ModeSandboxAuto, "{}")

	// Case 1: Default untitled session created via Store gets auto-captioned on 1st turn.
	defaultSess, err := h.st.CreateSession(t.Context(), store.Session{
		WorkspacePath: h.wsDir,
		ApprovalMode:  config.ModeSandboxAuto,
	})
	if err != nil {
		t.Fatalf("CreateSession default: %v", err)
	}
	if defaultSess.Title != "New Agent Session" {
		t.Fatalf("expected default title %q, got %q", "New Agent Session", defaultSess.Title)
	}

	evCh, _, _, unsub := h.mgr.Subscribe(t.Context(), defaultSess.ID, nil)
	defer unsub()

	info1, err := h.mgr.StartTurn(t.Context(), defaultSess.ID, loop.TurnRequest{
		Content: "/plan   add automated session captions right after first prompt",
	})
	if err != nil {
		t.Fatalf("StartTurn 1: %v", err)
	}
	wantTitle := "Add automated session captions right after first prompt"
	if info1.SessionTitle != wantTitle {
		t.Fatalf("TurnInfo.SessionTitle = %q, want %q", info1.SessionTitle, wantTitle)
	}
	_ = waitForSessionStatus(t, h.st, defaultSess.ID, store.SessionIdle)

	updated, err := h.st.GetSession(t.Context(), defaultSess.ID)
	if err != nil {
		t.Fatalf("GetSession updated: %v", err)
	}
	if updated.Title != wantTitle {
		t.Fatalf("stored Title = %q, want %q", updated.Title, wantTitle)
	}

	var sawTurnStartedTitle string
	dl := time.NewTimer(2 * time.Second)
	defer dl.Stop()
	for sawTurnStartedTitle == "" {
		select {
		case ev := <-evCh:
			if ev.Type == "turn.started" {
				var p struct {
					Title string `json:"title"`
				}
				_ = json.Unmarshal(ev.Payload, &p)
				sawTurnStartedTitle = p.Title
			}
		case <-dl.C:
			t.Fatalf("timed out waiting for turn.started SSE event")
		}
	}
	if sawTurnStartedTitle != wantTitle {
		t.Fatalf("turn.started payload title = %q, want %q", sawTurnStartedTitle, wantTitle)
	}

	// Case 2: Second prompt must NOT overwrite the existing session title.
	info2, err := h.mgr.StartTurn(t.Context(), defaultSess.ID, loop.TurnRequest{
		Content: "Second unrelated follow-up prompt",
	})
	if err != nil {
		t.Fatalf("StartTurn 2: %v", err)
	}
	if info2.SessionTitle != "" {
		t.Fatalf("expected empty SessionTitle on 2nd turn, got %q", info2.SessionTitle)
	}
	_ = waitForSessionStatus(t, h.st, defaultSess.ID, store.SessionIdle)

	afterSecond, err := h.st.GetSession(t.Context(), defaultSess.ID)
	if err != nil {
		t.Fatalf("GetSession after 2nd turn: %v", err)
	}
	if afterSecond.Title != wantTitle {
		t.Fatalf("2nd turn overwrote Title to %q, want %q", afterSecond.Title, wantTitle)
	}

	// Case 3: Session created with a custom user-provided title keeps it on 1st turn.
	infoCustom, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{
		Content: "Should not overwrite pre-named session",
	})
	if err != nil {
		t.Fatalf("StartTurn custom: %v", err)
	}
	if infoCustom.SessionTitle != "" {
		t.Fatalf("expected empty SessionTitle for custom-named session, got %q", infoCustom.SessionTitle)
	}
	_ = waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	customAfter, err := h.st.GetSession(t.Context(), h.sess.ID)
	if err != nil {
		t.Fatalf("GetSession custom: %v", err)
	}
	if customAfter.Title != "Autopilot Test" {
		t.Fatalf("custom title overwritten to %q", customAfter.Title)
	}
}
