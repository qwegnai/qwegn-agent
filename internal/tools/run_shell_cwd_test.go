package tools

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveShellCwd(t *testing.T) {
	t.Parallel()

	ws := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(ws); err == nil {
		ws = resolved
	}
	outside := t.TempDir()

	cases := []struct {
		name    string
		cwd     string
		want    string
		wantErr bool
	}{
		{"relative inside", "out/worktrees/x", filepath.Join(ws, "out/worktrees/x"), false},
		{"dot resolves to root", ".", ws, false},
		{"absolute inside", filepath.Join(ws, "sub"), filepath.Join(ws, "sub"), false},
		{"relative escape", "../escape", "", true},
		{"absolute outside", outside, "", true},
		{"dotdot escape via intermediate", "a/../../b", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := resolveShellCwd(tc.cwd, ws, "", "")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("resolveShellCwd(%q) = %q, want error", tc.cwd, got)
				}
				if !strings.Contains(err.Error(), "must stay inside the workspace") {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveShellCwd(%q): %v", tc.cwd, err)
			}
			if got != tc.want {
				t.Fatalf("resolveShellCwd(%q) = %q, want %q", tc.cwd, got, tc.want)
			}
		})
	}
}
