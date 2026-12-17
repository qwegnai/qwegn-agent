package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/sandbox"
)

type fakeRunner struct {
	lastReq sandbox.ShellRequest
	res     sandbox.ShellResult
	err     error
}

func (f *fakeRunner) RenderProfile(_ sandbox.ProfileOptions) (string, error) { return "", nil }
func (f *fakeRunner) SmokeTest(_ context.Context, _ string) error            { return nil }
func (f *fakeRunner) RunShell(_ context.Context, req sandbox.ShellRequest) (sandbox.ShellResult, error) {
	f.lastReq = req
	return f.res, f.err
}

func TestRunShell_TimeoutClampingAndErrorCode(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	scratchDir := filepath.Join(tmp, "scratch", testUUIDv7)
	blobsDir := filepath.Join(tmp, "blobs")
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}
	jail, err := sandbox.OpenWorkspaceJail(wsDir, scratchDir, blobsDir)
	if err != nil {
		t.Fatalf("OpenWorkspaceJail: %v", err)
	}
	defer func() { _ = jail.Close() }()

	runner := &fakeRunner{
		res: sandbox.ShellResult{
			Stderr:    []byte("cat: Operation not permitted\n"),
			ExitCode:  1,
			ErrorCode: "SEATBELT_DENIED",
		},
		err: sandbox.ErrSeatbeltDenied,
	}

	env := ExecEnv{
		SessionID:     testUUIDv7,
		WorkspaceRoot: jail.WorkspacePath(),
		AgentDataDir:  filepath.Join(tmp, "qwg"),
		RealHomeDir:   "/Users/alice",
		Jail:          jail,
		ToolTimeout:   30 * time.Second,
	}

	// Requested timeout 120s must be clamped to env.ToolTimeout (30s).
	out, err := executeRunShell(t.Context(), runner, env, json.RawMessage(`{"command":"cat ~/.ssh/id_rsa","timeout_seconds":120}`))
	if !errors.Is(err, sandbox.ErrSeatbeltDenied) {
		t.Fatalf("err = %v, want ErrSeatbeltDenied", err)
	}
	if runner.lastReq.Timeout != 30*time.Second {
		t.Errorf("Timeout = %s, want 30s clamp", runner.lastReq.Timeout)
	}
	if out.ErrorCode != "SEATBELT_DENIED" || out.ExitCode == nil || *out.ExitCode != 1 {
		t.Errorf("unexpected shell output meta: %+v", out)
	}
	if !strings.Contains(string(out.Raw), "SEATBELT_DENIED") {
		t.Errorf("missing tag in output: %q", string(out.Raw))
	}
}
