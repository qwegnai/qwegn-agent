package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

func TestBuildSessionSummaryDTO_ActiveWorktreeOverride(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	ws := filepath.Join(tmp, "ws")
	wt := filepath.Join(ws, "out", "worktrees", "wt-branch")

	// Fake git structure: main checkout HEAD + linked worktree pointer.
	if err := os.MkdirAll(filepath.Join(ws, ".git", "worktrees", "wt-branch"), 0o700); err != nil {
		t.Fatalf("mkdir gitdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatalf("write main HEAD: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ws, ".git", "worktrees", "wt-branch", "HEAD"), []byte("ref: refs/heads/wt-branch\n"), 0o600); err != nil {
		t.Fatalf("write worktree HEAD: %v", err)
	}
	if err := os.MkdirAll(wt, 0o700); err != nil {
		t.Fatalf("mkdir worktree: %v", err)
	}
	gitdir := filepath.Join(ws, ".git", "worktrees", "wt-branch")
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+gitdir+"\n"), 0o600); err != nil {
		t.Fatalf("write gitdir pointer: %v", err)
	}

	sess := store.Session{ID: "s1", WorkspacePath: ws}
	settings := config.DefaultSettings(t.TempDir())

	// Without an active worktree: the workspace root's branch.
	dto := buildSessionSummaryDTO(sess, settings, 0, 0, false, "")
	if dto["git_branch"] != "main" {
		t.Fatalf("git_branch = %v, want main", dto["git_branch"])
	}
	if dto["git_worktree"] != "" {
		t.Fatalf("git_worktree = %v, want empty", dto["git_worktree"])
	}

	// With an active worktree: the worktree's branch/name override.
	dto = buildSessionSummaryDTO(sess, settings, 0, 0, false, wt)
	if dto["git_branch"] != "wt-branch" {
		t.Fatalf("git_branch = %v, want wt-branch", dto["git_branch"])
	}
	if dto["git_worktree"] != "wt-branch" {
		t.Fatalf("git_worktree = %v, want wt-branch", dto["git_worktree"])
	}

	// With a stale (removed) worktree path: falls back to the workspace root.
	stale := filepath.Join(ws, "out", "worktrees", "gone")
	dto = buildSessionSummaryDTO(sess, settings, 0, 0, false, stale)
	if dto["git_branch"] != "main" {
		t.Fatalf("stale worktree git_branch = %v, want main (fallback)", dto["git_branch"])
	}
}
