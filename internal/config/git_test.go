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
