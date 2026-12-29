package sandbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestValidateShellCwd(t *testing.T) {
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
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := validateShellCwd(tc.cwd, ws, "", "")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("validateShellCwd(%q) = %q, want error", tc.cwd, got)
				}
				if !strings.Contains(err.Error(), "must stay inside the workspace root") {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("validateShellCwd(%q): %v", tc.cwd, err)
			}
			if got != tc.want {
				t.Fatalf("validateShellCwd(%q) = %q, want %q", tc.cwd, got, tc.want)
			}
		})
	}
}

func TestRunShell_CwdInsideWorkspace(t *testing.T) {
	t.Parallel()

	if _, err := os.Stat("/usr/bin/sandbox-exec"); err != nil {
		t.Skip("sandbox-exec unavailable")
	}

	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	sub := filepath.Join(wsDir, "sub")
	agentRoot := filepath.Join(tmp, "qwg-root")
	scratchDir := filepath.Join(agentRoot, "agent", "scratch", smokeUUIDv7)
	blobsDir := filepath.Join(agentRoot, "agent", "blobs")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	jail, err := OpenWorkspaceJail(wsDir, scratchDir, blobsDir)
	if err != nil {
		t.Fatalf("OpenWorkspaceJail: %v", err)
	}
	defer func() { _ = jail.Close() }()

	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}

	runner, err := NewSeatbeltRunner(WithKillGrace(100 * time.Millisecond))
	if err != nil {
		t.Fatalf("NewSeatbeltRunner: %v", err)
	}

	res, err := runner.RunShell(t.Context(), ShellRequest{
		Command:       "pwd",
		Cwd:           "sub",
		WorkspaceRoot: jail.WorkspacePath(),
		ScratchEnvDir: jail.ScratchEnvDir(),
		AgentDataDir:  agentRoot,
		RealHomeDir:   home,
		Timeout:       10 * time.Second,
	})
	if err != nil {
		t.Fatalf("RunShell with cwd=sub: %v", err)
	}
	out := strings.TrimSpace(string(res.Stdout))
	if !strings.HasSuffix(out, "sub") {
		t.Fatalf("pwd output %q does not end with %q (cwd not honored?)", out, "sub")
	}
}

func TestRunShell_CwdOutsideWorkspace(t *testing.T) {
	t.Parallel()

	if _, err := os.Stat("/usr/bin/sandbox-exec"); err != nil {
		t.Skip("sandbox-exec unavailable")
	}

	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	agentRoot := filepath.Join(tmp, "qwg-root")
	scratchDir := filepath.Join(agentRoot, "agent", "scratch", smokeUUIDv7)
	blobsDir := filepath.Join(agentRoot, "agent", "blobs")
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}
	jail, err := OpenWorkspaceJail(wsDir, scratchDir, blobsDir)
	if err != nil {
		t.Fatalf("OpenWorkspaceJail: %v", err)
	}
	defer func() { _ = jail.Close() }()

	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}

	runner, err := NewSeatbeltRunner(WithKillGrace(100 * time.Millisecond))
	if err != nil {
		t.Fatalf("NewSeatbeltRunner: %v", err)
	}

	_, err = runner.RunShell(t.Context(), ShellRequest{
		Command:       "pwd",
		Cwd:           "/tmp",
		WorkspaceRoot: jail.WorkspacePath(),
		ScratchEnvDir: jail.ScratchEnvDir(),
		AgentDataDir:  agentRoot,
		RealHomeDir:   home,
		Timeout:       10 * time.Second,
	})
	if err == nil {
		t.Fatal("RunShell with cwd=/tmp must fail (outside workspace)")
	}
	if !strings.Contains(err.Error(), "must stay inside the workspace root") {
		t.Fatalf("unexpected error: %v", err)
	}
}
