package loop

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/policy"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/tools"
)

type allowAllInternalPolicy struct{}

func (allowAllInternalPolicy) Evaluate(_ context.Context, _ policy.EvalRequest) (policy.EvalResult, error) {
	return policy.EvalResult{Decision: policy.DecisionAllow}, nil
}

type noopInternalEngine struct{}

func (noopInternalEngine) Info(_ context.Context) (engine.EngineInfo, error) {
	return engine.EngineInfo{ModelLoaded: true, ModelName: "test", ContextBudget: 32768}, nil
}

func (noopInternalEngine) StreamChat(_ context.Context, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
	return onChunk(engine.ChatChunk{TextDelta: "ok", FinishReason: "stop"})
}

func (noopInternalEngine) Compact(_ context.Context, _ engine.CompactRequest) (engine.CompactResponse, error) {
	return engine.CompactResponse{FallbackUsed: true}, nil
}

type noopInternalRunner struct{}

func (noopInternalRunner) RenderProfile(_ sandbox.ProfileOptions) (string, error) { return "", nil }
func (noopInternalRunner) SmokeTest(_ context.Context, _ string) error            { return nil }
func (noopInternalRunner) RunShell(_ context.Context, _ sandbox.ShellRequest) (sandbox.ShellResult, error) {
	return sandbox.ShellResult{Stdout: []byte("ok\n"), ExitCode: 0, Sandboxed: true}, nil
}

func TestExecuteGraphUsesDedicatedAutomationSemaphore(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	wsDir := filepath.Join(base, "ws")
	homeDir := filepath.Join(base, "home")
	for _, d := range []string{dataDir, wsDir, homeDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	st, err := store.Open(t.Context(), dataDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfgMgr, err := config.NewManager(filepath.Join(dataDir, "settings.json"))
	if err != nil {
		t.Fatalf("config.NewManager: %v", err)
	}
	reg, err := tools.NewRegistry(tools.RegistryDeps{Runner: noopInternalRunner{}, Blobs: st, Plans: st})
	if err != nil {
		t.Fatalf("tools.NewRegistry: %v", err)
	}
	mgr, err := NewManager(Deps{
		Store: st, Settings: cfgMgr, Engine: noopInternalEngine{}, Policy: allowAllInternalPolicy{}, Tools: reg,
		Hub: NewEventHub(16), DataDir: dataDir, RealHomeDir: homeDir,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Shutdown(context.Background()) })

	// Saturate all interactive subagent semaphore slots; unattended ExecuteGraph must still finish.
	for range cap(mgr.subagents.sem) {
		mgr.subagents.sem <- struct{}{}
	}
	t.Cleanup(func() {
		for len(mgr.subagents.sem) > 0 {
			<-mgr.subagents.sem
		}
	})

	sess, err := st.CreateSession(t.Context(), store.Session{
		Title:         "auto-sem",
		Origin:        store.SessionOriginAutomation,
		WorkspacePath: wsDir,
		ApprovalMode:  config.ModeSandboxAuto,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	res, err := mgr.ExecuteGraph(ctx, GraphRunConfig{
		SessionID: sess.ID,
		Nodes:     []store.GraphNodeSpec{{NodeKey: "chk", Role: store.AgentRoleCode, Goal: "Check", Command: "true"}},
	})
	if err != nil || !res.AllSucceeded {
		t.Fatalf("expected unattended ExecuteGraph to use autoSem and succeed while sem is full, got res=%+v err=%v", res, err)
	}
}
