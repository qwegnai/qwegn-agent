package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadGitBranch(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()

	// Empty / non-git directory -> ""
	if got := ReadGitBranch(""); got != "" {
		t.Fatalf("ReadGitBranch(\"\") = %q, want empty", got)
	}
	nonGit := filepath.Join(tmp, "plain")
	if err := os.MkdirAll(nonGit, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := ReadGitBranch(nonGit); got != "" {
		t.Fatalf("ReadGitBranch(plain) = %q, want empty", got)
	}

	// Normal repo .git/HEAD ref
	repo := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".git", "HEAD"), []byte("ref: refs/heads/feat/agent-projects\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ReadGitBranch(repo); got != "feat/agent-projects" {
		t.Fatalf("ReadGitBranch(repo) = %q, want feat/agent-projects", got)
	}

	// Detached HEAD SHA -> 7 chars
	if err := os.WriteFile(filepath.Join(repo, ".git", "HEAD"), []byte("23d22a73deadbeef1234567890abcdef12345678\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ReadGitBranch(repo); got != "23d22a7" {
		t.Fatalf("ReadGitBranch(detached) = %q, want 23d22a7", got)
	}

	// Git worktree .git file pointing to relative gitdir
	wt := filepath.Join(tmp, "wt")
	wtGitDir := filepath.Join(tmp, "wt-meta")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtGitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: ../wt-meta\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtGitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ReadGitBranch(wt); got != "main" {
		t.Fatalf("ReadGitBranch(worktree) = %q, want main", got)
	}
}

func TestReadGitWorktreeName(t *testing.T) {
	t.Parallel()

	// Main checkout (.git directory) -> "".
	main := t.TempDir()
	if err := os.MkdirAll(filepath.Join(main, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := ReadGitWorktreeName(main); got != "" {
		t.Fatalf("ReadGitWorktreeName(main checkout) = %q, want empty", got)
	}

	// Non-git path -> "".
	plain := t.TempDir()
	if got := ReadGitWorktreeName(plain); got != "" {
		t.Fatalf("ReadGitWorktreeName(non-git) = %q, want empty", got)
	}

	// Linked worktree (.git pointer file) -> worktree name from the gitdir path.
	wt := t.TempDir()
	repo := t.TempDir()
	gitdir := filepath.Join(repo, ".git", "worktrees", "feature-x")
	if err := os.MkdirAll(gitdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+gitdir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ReadGitWorktreeName(wt); got != "feature-x" {
		t.Fatalf("ReadGitWorktreeName(worktree) = %q, want feature-x", got)
	}

	// Pointer without a worktrees segment -> basename fallback.
	wt2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(wt2, ".git"), []byte("gitdir: /elsewhere/wt-main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ReadGitWorktreeName(wt2); got != "wt-main" {
		t.Fatalf("ReadGitWorktreeName(fallback) = %q, want wt-main", got)
	}
}
