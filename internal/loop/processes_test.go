package loop_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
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

func TestLoopBackgroundProcessLifecycle(t *testing.T) {
	t.Parallel()

	if _, err := os.Stat("/usr/bin/sandbox-exec"); err != nil {
		t.Skip("sandbox-exec unavailable")
	}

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
	st, err := store.Open(t.Context(), dataDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	allowDecision := "allow"
	eval, err := policy.NewEvaluator(cfgMgr, &fakeGuard{
		resp: engine.GuardResponse{
			Decision:      "allow",
			Confidence:    0.95,
			ModelDecision: &allowDecision,
		},
	})
	if err != nil {
		t.Fatalf("policy.NewEvaluator: %v", err)
	}
	runner, err := sandbox.NewSeatbeltRunner(sandbox.WithKillGrace(50 * time.Millisecond))
	if err != nil {
		t.Fatalf("NewSeatbeltRunner: %v", err)
	}
	procMgr := sandbox.NewProcessManager(runner)
	reg, err := tools.NewRegistry(tools.RegistryDeps{Runner: runner, Blobs: st})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	eng := &fakeEngine{
		chatHandler: func(_ context.Context, call int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			switch call {
			case 1:
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0, ID: "bg_start", Type: "function",
						Function: engine.ToolCallFunction{
							Name:      "run_shell",
							Arguments: `{"command":"echo bg_ready && sleep 30","background":true,"label":"watcher"}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			case 2:
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0, ID: "bg_list", Type: "function",
						Function: engine.ToolCallFunction{
							Name:      "manage_process",
							Arguments: `{"action":"list"}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			default:
				return onChunk(engine.ChatChunk{TextDelta: "Background process running.", FinishReason: "stop"})
			}
		},
	}

	mgr, err := loop.NewManager(loop.Deps{
		Store:        st,
		Settings:     cfgMgr,
		Engine:       eng,
		Policy:       eval,
		Processes:    procMgr,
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
		Title:         "BG Test",
		WorkspacePath: wsDir,
		ApprovalMode:  config.ModeSandboxAuto,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	eventsCh, _, _, unsub := mgr.Subscribe(t.Context(), sess.ID, nil)
	defer unsub()

	if _, err := mgr.StartTurn(t.Context(), sess.ID, loop.TurnRequest{Content: "start watcher"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	waitForSessionStatus(t, st, sess.ID, store.SessionIdle)

	snap, err := mgr.SessionSnapshot(t.Context(), sess.ID)
	if err != nil || len(snap.Processes) != 1 || !snap.Processes[0].Running {
		t.Fatalf("expected 1 running process in snapshot, got %+v err=%v", snap.Processes, err)
	}
	procID := snap.Processes[0].ID

	// Verify SSE included process.updated.
	var sawProcessEvent bool
	drainDeadline := time.After(500 * time.Millisecond)
drainLoop:
	for {
		select {
		case ev := <-eventsCh:
			if ev.Type == "process.updated" {
				var p struct {
					Processes []loop.ProcessDTO `json:"processes"`
				}
				if err := json.Unmarshal(ev.Payload, &p); err == nil && len(p.Processes) == 1 && p.Processes[0].ID == procID {
					sawProcessEvent = true
					break drainLoop
				}
			}
		case <-drainDeadline:
			break drainLoop
		}
	}
	if !sawProcessEvent {
		t.Fatal("expected process.updated SSE event")
	}

	var gotOut string
	readDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(readDeadline) {
		res, rErr := mgr.ReadSessionProcessOutput(sess.ID, procID, 0, 4096)
		if rErr != nil {
			t.Fatalf("ReadSessionProcessOutput: %v", rErr)
		}
		if strings.Contains(res.Output, "bg_ready") {
			gotOut = res.Output
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !strings.Contains(gotOut, "bg_ready") {
		t.Fatalf("expected bg_ready output, got %q", gotOut)
	}

	killed, err := mgr.KillSessionProcess(t.Context(), sess.ID, procID)
	if err != nil || killed.Running {
		t.Fatalf("KillSessionProcess = (%+v, %v)", killed, err)
	}
	if _, err := mgr.KillSessionProcess(t.Context(), sess.ID, "missing"); !errors.Is(err, loop.ErrProcessNotFound) {
		t.Fatalf("expected ErrProcessNotFound, got %v", err)
	}
}
