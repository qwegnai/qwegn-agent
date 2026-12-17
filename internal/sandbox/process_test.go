package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestProcessManagerStartReadSendInputAndKill(t *testing.T) {
	t.Parallel()

	if _, err := os.Stat(defaultSandboxExecPath); err != nil {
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
	t.Cleanup(func() { _ = jail.Close() })

	runner, err := NewSeatbeltRunner(WithKillGrace(50 * time.Millisecond))
	if err != nil {
		t.Fatalf("NewSeatbeltRunner: %v", err)
	}
	pm := NewProcessManager(runner)
	t.Cleanup(func() { _ = pm.Close(t.Context()) })

	var changes atomic.Int32
	info, err := pm.Start(t.Context(), BackgroundRequest{
		SessionID:     smokeUUIDv7,
		Command:       "cat",
		Label:         "echo-cat",
		WorkspaceRoot: jail.WorkspacePath(),
		ScratchEnvDir: jail.ScratchEnvDir(),
		AgentDataDir:  agentRoot,
		RealHomeDir:   tmp,
		OnChange:      func(string) { changes.Add(1) },
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !info.Running || info.PID <= 0 || info.Label != "echo-cat" {
		t.Fatalf("unexpected start info: %+v", info)
	}

	if _, err := pm.SendInput(smokeUUIDv7, info.ID, "hello_bg\n"); err != nil {
		t.Fatalf("SendInput: %v", err)
	}

	var gotOutput string
	var nextOffset int64
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		res, err := pm.Read(smokeUUIDv7, info.ID, 0, 1024)
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
		if strings.Contains(res.Output, "hello_bg") {
			gotOutput = res.Output
			nextOffset = res.NextOffset
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !strings.Contains(gotOutput, "hello_bg") {
		t.Fatalf("expected echoed hello_bg, got %q", gotOutput)
	}

	if _, err := pm.SendInput(smokeUUIDv7, info.ID, "second_line\n"); err != nil {
		t.Fatalf("SendInput 2: %v", err)
	}
	deadline = time.Now().Add(3 * time.Second)
	var delta string
	for time.Now().Before(deadline) {
		res, _ := pm.Read(smokeUUIDv7, info.ID, nextOffset, 1024)
		if strings.Contains(res.Output, "second_line") {
			delta = res.Output
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !strings.Contains(delta, "second_line") || strings.Contains(delta, "hello_bg") {
		t.Fatalf("expected incremental read with second_line only, got %q", delta)
	}

	killed, err := pm.Kill(t.Context(), smokeUUIDv7, info.ID)
	if err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if killed.Running {
		t.Fatalf("expected Running=false after Kill, got %+v", killed)
	}
	if _, err := pm.SendInput(smokeUUIDv7, info.ID, "after_kill\n"); !errors.Is(err, ErrProcessExited) {
		t.Fatalf("expected ErrProcessExited after kill, got %v", err)
	}
	if changes.Load() < 1 {
		t.Fatalf("expected OnChange callback after process exit")
	}

	// Wrong session isolation check.
	if _, err := pm.Read("other-session", info.ID, 0, 1024); !errors.Is(err, ErrProcessNotFound) {
		t.Fatalf("expected ErrProcessNotFound for cross-session Read, got %v", err)
	}

	pm.KillSession(smokeUUIDv7)
	if len(pm.List(smokeUUIDv7)) != 0 {
		t.Fatalf("expected empty process list after KillSession")
	}
}
