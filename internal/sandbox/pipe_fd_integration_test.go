//go:build integration

package sandbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSeatbeltExtraFilesFD3 verifies macOS sandbox-exec preserves cmd.ExtraFiles (FD 3)
// across exec when invoked with DirectExec (no /bin/sh -c -- wrapper).
func TestSeatbeltExtraFilesFD3(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	ws := filepath.Join(base, "ws")
	dataDir := filepath.Join(base, "data")
	home := filepath.Join(base, "home")
	scratchEnv := filepath.Join(dataDir, "scratch", "019d0000-0000-7000-8000-000000000001", "env")
	for _, d := range []string{ws, scratchEnv, home} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	const payload = "pipe-fd3-canary-value"
	go func() {
		defer func() { _ = w.Close() }()
		_ = w.SetWriteDeadline(time.Now().Add(5 * time.Second))
		_, _ = w.Write([]byte(payload))
	}()

	runner, err := NewSeatbeltRunner()
	if err != nil {
		_ = r.Close()
		t.Fatalf("NewSeatbeltRunner: %v", err)
	}

	res, err := runner.RunShell(t.Context(), ShellRequest{
		DirectExec:    []string{"/bin/cat", "/dev/fd/3"},
		ExtraFiles:    []*os.File{r},
		WorkspaceRoot: ws,
		ScratchEnvDir: scratchEnv,
		AgentDataDir:  dataDir,
		RealHomeDir:   home,
		Timeout:       10 * time.Second,
	})
	if err != nil {
		t.Fatalf("RunShell DirectExec FD 3 failed: %v (stderr=%q)", err, string(res.Stderr))
	}
	got := strings.TrimSpace(string(res.Stdout))
	if got != payload {
		t.Fatalf("FD 3 output = %q, want %q (stderr=%q)", got, payload, string(res.Stderr))
	}
}
