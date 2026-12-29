package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func TestBuildScrubbedEnv(t *testing.T) {
	t.Setenv("QWG_API_KEY", "super-secret")
	t.Setenv("DYLD_INSERT_LIBRARIES", "/evil.dylib")
	t.Setenv("HOME", "/Users/real-victim")
	t.Setenv("TMPDIR", "/tmp/real-host-tmp")
	t.Setenv("GOPRIVATE", "github.com/qwegnai/*")

	env := buildScrubbedEnv("/tmp/sc/env", "/tmp/art", "/tmp/sc/work", nil, []string{"QWG_API_KEY", "DYLD_INSERT_LIBRARIES", "HOME", "TMPDIR", "PATH", "GOPRIVATE"}, nil)
	joined := strings.Join(env, "\n")

	if strings.Contains(joined, "super-secret") || strings.Contains(joined, "QWG_API_KEY") {
		t.Errorf("QWG_API_KEY leaked into sandbox env")
	}
	if strings.Contains(joined, "DYLD_INSERT_LIBRARIES") {
		t.Errorf("DYLD_INSERT_LIBRARIES leaked into sandbox env")
	}
	if strings.Contains(joined, "/Users/real-victim") || strings.Contains(joined, "/tmp/real-host-tmp") {
		t.Errorf("sandbox-managed HOME/TMPDIR was clobbered by host env allowlist: %s", joined)
	}
	if !strings.Contains(joined, "GOPRIVATE=github.com/qwegnai/*") {
		t.Errorf("allowlisted GOPRIVATE missing from sandbox env")
	}
	if !strings.Contains(joined, "HOME=/tmp/sc/env") {
		t.Errorf("HOME not redirected to scratch env")
	}
}

func TestRunShell_TimeoutReapsProcessGroup(t *testing.T) {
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

	res, err := runner.RunShell(t.Context(), ShellRequest{
		Command:       "sleep 30 & wait",
		WorkspaceRoot: jail.WorkspacePath(),
		ScratchEnvDir: jail.ScratchEnvDir(),
		AgentDataDir:  agentRoot,
		RealHomeDir:   home,
		Timeout:       200 * time.Millisecond,
	})
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("timeout err = %v, want ErrTimeout", err)
	}
	if res.ErrorCode != "TIMEOUT" {
		t.Errorf("ErrorCode = %q, want TIMEOUT", res.ErrorCode)
	}
}

func TestRunShell_DetachedSetsidGrandchildDoesNotHang(t *testing.T) {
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

	// Fork a detached grandchild via os.setsid() that holds stdout open for 2s while parent exits immediately.
	// RunShell must return promptly via bounded stream drain instead of deadlocking on stdout EOF.
	start := time.Now()
	res, err := runner.RunShell(t.Context(), ShellRequest{
		Command:       `python3 -c "import os, sys, time; pid=os.fork(); (os.setsid(), time.sleep(2), os._exit(0)) if pid==0 else (sys.stdout.write('parent-done\n'), sys.stdout.flush(), os._exit(0))"`,
		WorkspaceRoot: jail.WorkspacePath(),
		ScratchEnvDir: jail.ScratchEnvDir(),
		AgentDataDir:  agentRoot,
		RealHomeDir:   home,
		Timeout:       5 * time.Second,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("RunShell detached grandchild err = %v (stderr=%q)", err, string(res.Stderr))
	}
	if !strings.Contains(string(res.Stdout), "parent-done") {
		t.Errorf("expected parent-done in stdout, got %q", string(res.Stdout))
	}
	if elapsed >= 1500*time.Millisecond {
		t.Errorf("RunShell waited %s for detached setsid grandchild; want bounded drain (< 1.5s)", elapsed)
	}
}
