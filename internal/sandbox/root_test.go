package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenWorkspaceJail_EmptyAndNonEmpty(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	scratchDir := filepath.Join(tmp, "scratch", smokeUUIDv7)
	blobsDir := filepath.Join(tmp, "blobs")

	// Empty workspaceRoot must succeed with nil WorkspaceRoot().
	noWS, err := OpenWorkspaceJail("", scratchDir, blobsDir)
	if err != nil {
		t.Fatalf("OpenWorkspaceJail empty workspace: %v", err)
	}
	if noWS.WorkspaceRoot() != nil || noWS.WorkspacePath() != "" {
		t.Fatalf("expected nil WorkspaceRoot for empty workspace")
	}
	if noWS.ScratchRoot() == nil || noWS.BlobsRoot() == nil {
		t.Fatalf("expected non-nil scratch and blobs roots")
	}
	if err := noWS.Close(); err != nil {
		t.Fatalf("Close empty workspace jail: %v", err)
	}

	// Non-empty workspace must confine writes and block symlink escapes.
	wsDir := filepath.Join(tmp, "repo")
	outsideDir := filepath.Join(tmp, "outside")
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}
	if err := os.MkdirAll(outsideDir, 0o700); err != nil {
		t.Fatalf("mkdir outside: %v", err)
	}
	secretPath := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(secretPath, []byte("top-secret"), 0o600); err != nil {
		t.Fatalf("write secret: %v", err)
	}
	if err := os.Symlink(secretPath, filepath.Join(wsDir, "escape.txt")); err != nil {
		t.Fatalf("symlink escape: %v", err)
	}

	jail, err := OpenWorkspaceJail(wsDir, scratchDir, blobsDir)
	if err != nil {
		t.Fatalf("OpenWorkspaceJail: %v", err)
	}
	defer func() { _ = jail.Close() }()

	if _, err := jail.WorkspaceRoot().Open("escape.txt"); err == nil {
		t.Fatalf("expected os.Root.Open to block symlink escaping workspace")
	}
}

func TestVerifyNoSymlinkComponents(t *testing.T) {
	t.Parallel()

	wsDir := t.TempDir()
	hooksDir := filepath.Join(wsDir, ".git", "hooks")
	if err := os.MkdirAll(hooksDir, 0o700); err != nil {
		t.Fatalf("mkdir hooks: %v", err)
	}
	if err := os.WriteFile(filepath.Join(hooksDir, "pre-commit"), []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatalf("write hook: %v", err)
	}
	// Relative in-root symlink dir -> .git/hooks (M2 attack vector).
	if err := os.Symlink(".git/hooks", filepath.Join(wsDir, "dir")); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "plain.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatalf("write plain: %v", err)
	}

	root, err := os.OpenRoot(wsDir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer func() { _ = root.Close() }()

	if _, err := VerifyNoSymlinkComponents(root, "dir/pre-commit", false); !errors.Is(err, ErrSymlinkBlocked) {
		t.Fatalf("symlink ancestor err = %v, want ErrSymlinkBlocked", err)
	}
	if _, err := VerifyNoSymlinkComponents(root, "dir/new-hook", true); !errors.Is(err, ErrSymlinkBlocked) {
		t.Fatalf("symlink ancestor create err = %v, want ErrSymlinkBlocked", err)
	}
	if got, err := VerifyNoSymlinkComponents(root, "plain.txt", false); err != nil || got != "plain.txt" {
		t.Fatalf("plain.txt got (%q, %v), want (plain.txt, nil)", got, err)
	}
	if got, err := VerifyNoSymlinkComponents(root, "new-file.txt", true); err != nil || got != "new-file.txt" {
		t.Fatalf("new-file.txt got (%q, %v), want (new-file.txt, nil)", got, err)
	}
	if _, err := VerifyNoSymlinkComponents(root, "../escape.txt", true); !errors.Is(err, ErrPathEscaped) {
		t.Fatalf("traversal err = %v, want ErrPathEscaped", err)
	}
}
