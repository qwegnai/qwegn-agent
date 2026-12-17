package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/sandbox"
)

type fakeProcessController struct {
	startedReq sandbox.BackgroundRequest
	listOut    []sandbox.BackgroundProcessInfo
	sentInput  string
	killedID   string
}

func (f *fakeProcessController) Start(_ context.Context, req sandbox.BackgroundRequest) (sandbox.BackgroundProcessInfo, error) {
	f.startedReq = req
	return sandbox.BackgroundProcessInfo{
		ID:      "proc_abc123",
		Command: req.Command,
		Label:   req.Label,
		PID:     4242,
		Running: true,
	}, nil
}

func (f *fakeProcessController) List(_ string) []sandbox.BackgroundProcessInfo {
	return f.listOut
}

func (f *fakeProcessController) Read(_, procID string, offset int64, _ int) (sandbox.BackgroundReadResult, error) {
	return sandbox.BackgroundReadResult{
		Info:       sandbox.BackgroundProcessInfo{ID: procID, Running: true},
		Output:     "server listening",
		Offset:     offset,
		NextOffset: offset + 16,
	}, nil
}

func (f *fakeProcessController) SendInput(_, _, input string) (sandbox.BackgroundProcessInfo, error) {
	f.sentInput = input
	return sandbox.BackgroundProcessInfo{ID: "proc_abc123", Running: true}, nil
}

func (f *fakeProcessController) Kill(_ context.Context, _, procID string) (sandbox.BackgroundProcessInfo, error) {
	f.killedID = procID
	return sandbox.BackgroundProcessInfo{ID: procID, Running: false}, nil
}

func TestBackgroundRunShellAndManageProcess(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}
	jail, err := sandbox.OpenWorkspaceJail(wsDir, filepath.Join(tmp, "scratch", testUUIDv7), filepath.Join(tmp, "blobs"))
	if err != nil {
		t.Fatalf("OpenWorkspaceJail: %v", err)
	}
	defer func() { _ = jail.Close() }()

	reg, err := NewRegistry(RegistryDeps{Blobs: newMemBlobStore()})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	if len(reg.FrozenDefinitions()) != 8 {
		t.Fatalf("FrozenDefinitions len = %d, want 8", len(reg.FrozenDefinitions()))
	}

	ctrl := &fakeProcessController{
		listOut: []sandbox.BackgroundProcessInfo{{ID: "proc_abc123", PID: 4242, Running: true}},
	}
	changedCount := 0
	env := ExecEnv{
		SessionID:               testUUIDv7,
		WorkspaceRoot:           jail.WorkspacePath(),
		AgentDataDir:            filepath.Join(tmp, "qwg"),
		RealHomeDir:             "/Users/alice",
		Jail:                    jail,
		Processes:               ctrl,
		AllowBackgroundLoopback: true,
		OnProcessesChanged:      func() { changedCount++ },
	}

	startOut, err := reg.Execute(t.Context(), env, "run_shell", json.RawMessage(`{"command":"python3 -m http.server","background":true,"label":"http"}`))
	if err != nil {
		t.Fatalf("run_shell background failed: %v", err)
	}
	if !strings.Contains(startOut.LLMExcerpt, "proc_abc123") || !ctrl.startedReq.AllowLoopback || changedCount != 1 {
		t.Fatalf("unexpected background start: excerpt=%q req=%+v changed=%d", startOut.LLMExcerpt, ctrl.startedReq, changedCount)
	}

	if _, err := reg.Execute(t.Context(), env, "manage_process", json.RawMessage(`{"action":"list"}`)); err != nil {
		t.Fatalf("manage_process list failed: %v", err)
	}
	readOut, err := reg.Execute(t.Context(), env, "manage_process", json.RawMessage(`{"action":"read","process_id":"proc_abc123","offset":4}`))
	if err != nil || !strings.Contains(readOut.LLMExcerpt, "server listening") {
		t.Fatalf("manage_process read = %q err=%v", readOut.LLMExcerpt, err)
	}
	if _, err := reg.Execute(t.Context(), env, "manage_process", json.RawMessage(`{"action":"send_input","process_id":"proc_abc123","input":"quit\n"}`)); err != nil || ctrl.sentInput != "quit\n" {
		t.Fatalf("manage_process send_input err=%v sent=%q", err, ctrl.sentInput)
	}
	if _, err := reg.Execute(t.Context(), env, "manage_process", json.RawMessage(`{"action":"kill","process_id":"proc_abc123"}`)); err != nil || ctrl.killedID != "proc_abc123" || changedCount != 2 {
		t.Fatalf("manage_process kill err=%v killed=%q changed=%d", err, ctrl.killedID, changedCount)
	}

	for _, bad := range []string{
		`{"action":"read"}`,
		`{"action":"send_input","process_id":"proc_abc123"}`,
		`{"action":"kill"}`,
		`{"action":"bogus"}`,
	} {
		if _, err := reg.Execute(t.Context(), env, "manage_process", json.RawMessage(bad)); !errors.Is(err, ErrInvalidArgs) {
			t.Errorf("expected ErrInvalidArgs for %s, got %v", bad, err)
		}
	}
}
