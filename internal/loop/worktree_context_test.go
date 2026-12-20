package loop_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestRunShellCwdTracksWorktreeContext(t *testing.T) {
	t.Parallel()

	eng := &fakeEngine{
		chatHandler: func(_ context.Context, callNum int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			if callNum == 1 {
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0,
						ID:    "call_wt",
						Type:  "function",
						Function: engine.ToolCallFunction{
							Name:      "run_shell",
							Arguments: `{"command":"echo hi","cwd":"out/worktrees/wt-branch"}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			}
			return onChunk(engine.ChatChunk{TextDelta: "done", FinishReason: "stop"})
		},
	}
	h := newTestHarness(t, eng, config.ModeSandboxAuto)

	// Set up a git repo with a linked worktree inside the workspace.
	wtDir := filepath.Join(h.wsDir, "out", "worktrees", "wt-branch")
	if err := os.MkdirAll(filepath.Dir(wtDir), 0o700); err != nil {
		t.Fatalf("mkdir worktrees parent: %v", err)
	}
	runGit(t, h.wsDir, "init")
	runGit(t, h.wsDir, "config", "user.email", "test@qwegn.dev")
	runGit(t, h.wsDir, "config", "user.name", "Qwegn Test")
	if err := os.WriteFile(filepath.Join(h.wsDir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGit(t, h.wsDir, "add", ".")
	runGit(t, h.wsDir, "commit", "-m", "init")
	runGit(t, h.wsDir, "worktree", "add", "-b", "wt-branch", wtDir, "HEAD")

	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "work in worktree"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	// The session snapshot must expose the tracked worktree.
	snap, err := h.mgr.SessionSnapshot(t.Context(), h.sess.ID)
	if err != nil {
		t.Fatalf("SessionSnapshot: %v", err)
	}
	wantPath := filepath.Join(h.wsDir, "out", "worktrees", "wt-branch")
	if snap.ActiveWorktreePath != wantPath {
		t.Fatalf("ActiveWorktreePath = %q, want %q", snap.ActiveWorktreePath, wantPath)
	}

	// The session.context SSE event must carry the worktree branch.
	var zero uint64
	ch, _, _, unsub := h.mgr.Subscribe(t.Context(), h.sess.ID, &zero)
	defer unsub()
	found := false
	for {
		select {
		case ev := <-ch:
			if ev.Type != "session.context" {
				continue
			}
			var payload struct {
				GitBranch   string `json:"git_branch"`
				GitWorktree string `json:"git_worktree"`
			}
			if err := json.Unmarshal(ev.Payload, &payload); err != nil {
				t.Fatalf("session.context payload: %v", err)
			}
			if payload.GitBranch == "wt-branch" && payload.GitWorktree == "wt-branch" {
				found = true
			}
		default:
			if !found {
				t.Fatal("session.context event with worktree branch not found in ring")
			}
			return
		}
	}
}

func TestRunShellCwdRootClearsWorktreeContext(t *testing.T) {
	t.Parallel()

	eng := &fakeEngine{
		chatHandler: func(_ context.Context, callNum int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			if callNum == 1 {
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0,
						ID:    "call_wt2",
						Type:  "function",
						Function: engine.ToolCallFunction{
							Name:      "run_shell",
							Arguments: `{"command":"echo hi","cwd":"out/worktrees/wt-clear"}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			}
			if callNum == 2 {
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0,
						ID:    "call_root",
						Type:  "function",
						Function: engine.ToolCallFunction{
							Name:      "run_shell",
							Arguments: `{"command":"echo root","cwd":"."}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			}
			return onChunk(engine.ChatChunk{TextDelta: "done", FinishReason: "stop"})
		},
	}
	h := newTestHarness(t, eng, config.ModeSandboxAuto)

	wtDir := filepath.Join(h.wsDir, "out", "worktrees", "wt-clear")
	if err := os.MkdirAll(filepath.Dir(wtDir), 0o700); err != nil {
		t.Fatalf("mkdir worktrees parent: %v", err)
	}
	runGit(t, h.wsDir, "init")
	runGit(t, h.wsDir, "config", "user.email", "test@qwegn.dev")
	runGit(t, h.wsDir, "config", "user.name", "Qwegn Test")
	if err := os.WriteFile(filepath.Join(h.wsDir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGit(t, h.wsDir, "add", ".")
	runGit(t, h.wsDir, "commit", "-m", "init")
	runGit(t, h.wsDir, "worktree", "add", "-b", "wt-clear", wtDir, "HEAD")

	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "worktree then root"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	snap, err := h.mgr.SessionSnapshot(t.Context(), h.sess.ID)
	if err != nil {
		t.Fatalf("SessionSnapshot: %v", err)
	}
	if snap.ActiveWorktreePath != "" {
		t.Fatalf("ActiveWorktreePath = %q, want empty after cwd=\".\" at workspace root", snap.ActiveWorktreePath)
	}

	// The clearing event must report the workspace root (git_worktree empty).
	var zero uint64
	ch, _, _, unsub := h.mgr.Subscribe(t.Context(), h.sess.ID, &zero)
	defer unsub()
	var lastContext *struct {
		GitBranch   string `json:"git_branch"`
		GitWorktree string `json:"git_worktree"`
	}
	for {
		select {
		case ev := <-ch:
			if ev.Type != "session.context" {
				continue
			}
			var payload struct {
				GitBranch   string `json:"git_branch"`
				GitWorktree string `json:"git_worktree"`
			}
			if err := json.Unmarshal(ev.Payload, &payload); err != nil {
				t.Fatalf("session.context payload: %v", err)
			}
			p := payload
			lastContext = &p
		default:
			if lastContext == nil || lastContext.GitWorktree != "" {
				t.Fatalf("last session.context = %+v, want git_worktree empty (cleared)", lastContext)
			}
			return
		}
	}
}
