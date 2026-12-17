package sandbox_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/sandbox"
)

func TestIsolatedWorkspaceCreateDiffMergeAndDiscard(t *testing.T) {
	t.Parallel()

	parentDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(parentDir, "pkg"), 0o755); err != nil {
		t.Fatalf("mkdir parent pkg: %v", err)
	}
	if err := os.WriteFile(filepath.Join(parentDir, "README.md"), []byte("hello\nworld\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	if err := os.WriteFile(filepath.Join(parentDir, "pkg", "obsolete.txt"), []byte("remove me\n"), 0o644); err != nil {
		t.Fatalf("write obsolete: %v", err)
	}

	sessID := t.Name() + "_" + filepath.Base(t.TempDir())
	t.Cleanup(func() { _ = sandbox.RemoveSessionWorktrees(sessID) })

	wtDir, err := sandbox.CreateIsolatedWorkspace(t.Context(), parentDir, sessID, "run_1")
	if err != nil {
		t.Fatalf("CreateIsolatedWorkspace: %v", err)
	}

	// Mutate isolated worktree only; parent must stay untouched.
	if err := os.WriteFile(filepath.Join(wtDir, "README.md"), []byte("hello\nqwegn\n"), 0o644); err != nil {
		t.Fatalf("edit worktree README: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, "pkg", "new_file.txt"), []byte("added\n"), 0o644); err != nil {
		t.Fatalf("create new_file: %v", err)
	}
	if err := os.Remove(filepath.Join(wtDir, "pkg", "obsolete.txt")); err != nil {
		t.Fatalf("delete obsolete: %v", err)
	}

	parentData, err := os.ReadFile(filepath.Join(parentDir, "README.md"))
	if err != nil || string(parentData) != "hello\nworld\n" {
		t.Fatalf("parent workspace was mutated prematurely: %q, err=%v", string(parentData), err)
	}

	diff, err := sandbox.DiffIsolatedWorkspace(wtDir)
	if err != nil {
		t.Fatalf("DiffIsolatedWorkspace: %v", err)
	}
	if !slices.Equal(diff.Created, []string{"pkg/new_file.txt"}) {
		t.Fatalf("unexpected Created: %#v", diff.Created)
	}
	if !slices.Equal(diff.Modified, []string{"README.md"}) {
		t.Fatalf("unexpected Modified: %#v", diff.Modified)
	}
	if !slices.Equal(diff.Deleted, []string{"pkg/obsolete.txt"}) {
		t.Fatalf("unexpected Deleted: %#v", diff.Deleted)
	}

	res, err := sandbox.MergeIsolatedWorkspace(parentDir, wtDir, false)
	if err != nil {
		t.Fatalf("MergeIsolatedWorkspace: %v", err)
	}
	if len(res.Created) != 1 || len(res.Modified) != 1 || len(res.Deleted) != 1 {
		t.Fatalf("unexpected merge result: %+v", res)
	}

	if got, err := os.ReadFile(filepath.Join(parentDir, "README.md")); err != nil || string(got) != "hello\nqwegn\n" {
		t.Fatalf("merged README = %q, err=%v", string(got), err)
	}
	if got, err := os.ReadFile(filepath.Join(parentDir, "pkg", "new_file.txt")); err != nil || string(got) != "added\n" {
		t.Fatalf("merged new_file = %q, err=%v", string(got), err)
	}
	if _, err := os.Stat(filepath.Join(parentDir, "pkg", "obsolete.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected obsolete.txt deleted from parent, stat err=%v", err)
	}
	if _, err := os.Stat(wtDir); !os.IsNotExist(err) {
		t.Fatalf("expected worktree cleaned up after merge, stat err=%v", err)
	}
}

func TestIsolatedWorkspaceConflictAndForceMergeAndEscapeGuard(t *testing.T) {
	t.Parallel()

	parentDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(parentDir, "main.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatalf("write main.txt: %v", err)
	}
	sessID := t.Name() + "_" + filepath.Base(t.TempDir())
	t.Cleanup(func() { _ = sandbox.RemoveSessionWorktrees(sessID) })

	wt1, err := sandbox.CreateIsolatedWorkspace(t.Context(), parentDir, sessID, "run_conflict")
	if err != nil {
		t.Fatalf("CreateIsolatedWorkspace(run_conflict): %v", err)
	}
	if err := os.WriteFile(filepath.Join(wt1, "main.txt"), []byte("v2_child\n"), 0o644); err != nil {
		t.Fatalf("write child main.txt: %v", err)
	}
	// Concurrent edit in parent creates conflict.
	if err := os.WriteFile(filepath.Join(parentDir, "main.txt"), []byte("v2_parent\n"), 0o644); err != nil {
		t.Fatalf("write parent main.txt: %v", err)
	}

	if _, err := sandbox.MergeIsolatedWorkspace(parentDir, wt1, false); !errors.Is(err, sandbox.ErrWorktreeConflict) {
		t.Fatalf("expected ErrWorktreeConflict, got %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(parentDir, "main.txt")); string(got) != "v2_parent\n" {
		t.Fatalf("parent modified despite conflict rejection: %q", string(got))
	}

	// Force merge overwrites conflict cleanly.
	if _, err := sandbox.MergeIsolatedWorkspace(parentDir, wt1, true); err != nil {
		t.Fatalf("force MergeIsolatedWorkspace: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(parentDir, "main.txt")); string(got) != "v2_child\n" {
		t.Fatalf("expected force-merged content v2_child, got %q", string(got))
	}

	// Escape guard rejects removing outside WorktreeBaseDir.
	outsideDir := t.TempDir()
	if err := sandbox.RemoveIsolatedWorkspace(outsideDir); !errors.Is(err, sandbox.ErrPathEscaped) {
		t.Fatalf("expected ErrPathEscaped for outside dir, got %v", err)
	}
}
