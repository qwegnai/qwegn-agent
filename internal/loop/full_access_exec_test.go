package loop_test

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/policy"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/tools"
)

type recordingHostRunner struct {
	mu   sync.Mutex
	reqs []sandbox.ShellRequest
}

func (r *recordingHostRunner) RenderProfile(_ sandbox.ProfileOptions) (string, error) {
	return "", nil
}

func (r *recordingHostRunner) SmokeTest(_ context.Context, _ string) error { return nil }

func (r *recordingHostRunner) RunShell(_ context.Context, req sandbox.ShellRequest) (sandbox.ShellResult, error) {
	r.mu.Lock()
	r.reqs = append(r.reqs, req)
	r.mu.Unlock()
	return sandbox.ShellResult{ExitCode: 0, Stdout: []byte("pushed\n")}, nil
}

func TestFullAccess_ApprovedDestructiveRunsHostWithFullAccessEnv(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	dataDir := filepath.Join(base, "qwg", "agent")
	wsDir := filepath.Join(base, "workspace")
	homeDir := filepath.Join(base, "home")
	for _, d := range []string{wsDir, homeDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}

	cfgMgr, err := config.NewManager(dataDir)
	if err != nil {
		t.Fatalf("config.NewManager: %v", err)
	}
	allowFullAccess := true
	if _, err := cfgMgr.PatchErgonomic(t.Context(), config.SettingsPatch{AllowFullAccess: &allowFullAccess}); err != nil {
		t.Fatalf("PatchErgonomic(allow_full_access): %v", err)
	}

	st, err := store.Open(t.Context(), dataDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	allow := "allow"
	eval, err := policy.NewEvaluator(cfgMgr, &fakeGuard{
		resp: engine.GuardResponse{Decision: "allow", Confidence: 0.99, ModelDecision: &allow},
	})
	if err != nil {
		t.Fatalf("policy.NewEvaluator: %v", err)
	}

	runner := &recordingHostRunner{}
	reg, err := tools.NewRegistry(tools.RegistryDeps{Runner: runner, Blobs: st, Plans: st})
	if err != nil {
		t.Fatalf("tools.NewRegistry: %v", err)
	}

	eng := &fakeEngine{
		contextBudget: 65536,
		chatHandler: func(_ context.Context, callNum int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			if callNum == 1 {
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0,
						ID:    "tc_push",
						Type:  "function",
						Function: engine.ToolCallFunction{
							Name:      "run_shell",
							Arguments: `{"command":"git push origin main"}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			}
			return onChunk(engine.ChatChunk{TextDelta: "Done.", FinishReason: "stop"})
		},
	}

	mgr, err := loop.NewManager(loop.Deps{
		Store:        st,
		Settings:     cfgMgr,
		Engine:       eng,
		Policy:       eval,
		Tools:        reg,
		DataDir:      dataDir,
		AgentDataDir: filepath.Join(base, "qwg"),
		RealHomeDir:  homeDir,
	})
	if err != nil {
		t.Fatalf("loop.NewManager: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = mgr.Shutdown(ctx)
	})

	sess, err := st.CreateSession(t.Context(), store.Session{
		Title:         "FA destructive push",
		WorkspacePath: wsDir,
		ApprovalMode:  config.ModeFullAccess,
		ParamsJSON:    `{}`,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	if _, err := mgr.StartTurn(t.Context(), sess.ID, loop.TurnRequest{Content: "push main"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	waitForSessionStatus(t, st, sess.ID, store.SessionAwaitingApproval)

	snap, err := mgr.SessionSnapshot(t.Context(), sess.ID)
	if err != nil || len(snap.PendingApprovals) != 1 {
		t.Fatalf("expected 1 pending approval, got %d (err=%v)", len(snap.PendingApprovals), err)
	}
	if _, err := mgr.ResolveApproval(t.Context(), snap.PendingApprovals[0].ID, store.ApprovalApprovedOnce, "", ""); err != nil {
		t.Fatalf("ResolveApproval: %v", err)
	}
	waitForSessionStatus(t, st, sess.ID, store.SessionIdle)

	runner.mu.Lock()
	reqs := append([]sandbox.ShellRequest(nil), runner.reqs...)
	runner.mu.Unlock()
	if len(reqs) != 1 {
		t.Fatalf("expected 1 shell request, got %d", len(reqs))
	}
	if !reqs[0].HostExec || !reqs[0].FullAccessEnv {
		t.Fatalf("approved Full Access destructive command got HostExec=%v FullAccessEnv=%v, want true/true",
			reqs[0].HostExec, reqs[0].FullAccessEnv)
	}
}
