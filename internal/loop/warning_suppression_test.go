package loop_test

import (
	"context"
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

// drainWarningEvents collects warning payloads from the session event channel
// for a short quiet window and returns them.
func drainWarningEvents(t *testing.T, evCh <-chan loop.Event, quiet time.Duration) []string {
	t.Helper()
	var warnings []string
	deadline := time.After(quiet)
collect:
	for {
		select {
		case ev := <-evCh:
			if ev.Type == "warning" {
				warnings = append(warnings, string(ev.Payload))
			}
		case <-deadline:
			break collect
		}
	}
	return warnings
}

func waitForPendingApproval(t *testing.T, st *store.Store, sessID string) string {
	t.Helper()
	dl := time.Now().Add(3 * time.Second)
	for time.Now().Before(dl) {
		aps, _ := st.ListPendingApprovals(t.Context(), sessID)
		if len(aps) > 0 {
			return aps[0].ID
		}
		time.Sleep(15 * time.Millisecond)
	}
	return ""
}

// An approval card carries the verdict, confidence, host/degraded badges, and
// risk summary, so policy-eval warning splashes must not duplicate them.
func TestWarningSuppression_ApprovalCardHidesDegradedSplash(t *testing.T) {
	t.Parallel()

	dataDir, wsDir, homeDir, cfgMgr, st := setupParallelBase(t)
	bg := &spyBatchGuard{resp: engine.GuardResponse{Decision: "allow", Confidence: 0.99}}
	ds := &spyDecisionStatus{}
	ds.loaded.Store(false)
	eval, err := policy.NewEvaluator(cfgMgr, bg, policy.WithDecisionStatus(ds))
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}
	reg, err := tools.NewRegistry(tools.RegistryDeps{
		Runner: &callbackShellRunner{fn: func(_ context.Context, req sandbox.ShellRequest) (sandbox.ShellResult, error) {
			return sandbox.ShellResult{Stdout: []byte("ran:" + req.Command), ExitCode: 0}, nil
		}},
		Blobs: st,
		Plans: st,
	})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	eng := &fakeEngine{
		chatHandler: func(_ context.Context, callNum int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			if callNum == 1 {
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{
						toolCallDelta(0, "tc_sh", "run_shell", `{"command":"git status"}`),
					},
					FinishReason: "tool_calls",
				})
			}
			return onChunk(engine.ChatChunk{TextDelta: "done", FinishReason: "stop"})
		},
	}
	h := newParallelHarness(t, eng, eval, cfgMgr, st, dataDir, wsDir, homeDir, reg, config.ModeSandboxAuto, "")

	evCh, _, _, unsub := h.mgr.Subscribe(t.Context(), h.sess.ID, nil)
	defer unsub()

	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "check status"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	if apID := waitForPendingApproval(t, st, h.sess.ID); apID == "" {
		t.Fatal("expected run_shell to pause for approval while Decision Model is unloaded")
	}
	warnings := drainWarningEvents(t, evCh, 400*time.Millisecond)
	for _, w := range warnings {
		if strings.Contains(w, "SIDECAR_DEGRADED") || strings.Contains(w, "SANDBOX_ENFORCED") {
			t.Fatalf("redundant policy warning emitted alongside approval card: %s", w)
		}
	}
}

func TestWarningSuppression_HostLowConfidenceCardHidesFallbackSplash(t *testing.T) {
	t.Parallel()

	dataDir, wsDir, homeDir, cfgMgr, st := setupParallelBase(t)
	confirm := "confirm"
	bg := &spyBatchGuard{resp: engine.GuardResponse{Decision: "confirm", Confidence: 0.83, ModelDecision: &confirm}}
	ds := &spyDecisionStatus{}
	ds.loaded.Store(true)
	eval, err := policy.NewEvaluator(cfgMgr, bg, policy.WithDecisionStatus(ds))
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}
	reg, err := tools.NewRegistry(tools.RegistryDeps{
		Runner: &callbackShellRunner{fn: func(_ context.Context, req sandbox.ShellRequest) (sandbox.ShellResult, error) {
			return sandbox.ShellResult{Stdout: []byte("ran:" + req.Command), ExitCode: 0}, nil
		}},
		Blobs: st,
		Plans: st,
	})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	eng := &fakeEngine{
		chatHandler: func(_ context.Context, callNum int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			if callNum == 1 {
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{
						toolCallDelta(0, "tc_sh", "run_shell", `{"command":"touch out.txt"}`),
					},
					FinishReason: "tool_calls",
				})
			}
			return onChunk(engine.ChatChunk{TextDelta: "done", FinishReason: "stop"})
		},
	}
	h := newParallelHarness(t, eng, eval, cfgMgr, st, dataDir, wsDir, homeDir, reg, config.ModeSandboxAuto, `{"execution_scope":"host"}`)

	evCh, _, _, unsub := h.mgr.Subscribe(t.Context(), h.sess.ID, nil)
	defer unsub()

	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "touch file"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	if apID := waitForPendingApproval(t, st, h.sess.ID); apID == "" {
		t.Fatal("expected host-scope below-rail command to pause for approval")
	}
	warnings := drainWarningEvents(t, evCh, 400*time.Millisecond)
	for _, w := range warnings {
		if strings.Contains(w, "SANDBOX_ENFORCED") || strings.Contains(w, "SIDECAR_DEGRADED") {
			t.Fatalf("redundant host fallback warning emitted alongside approval card: %s", w)
		}
	}
}

// Control: when no approval card is shown (disk-locked host allow), the
// fallback warning is still the only operator trace and must keep firing.
func TestWarningSuppression_DiskLockedAllowStillWarns(t *testing.T) {
	t.Parallel()

	dataDir, wsDir, homeDir, cfgMgr, st := setupParallelBase(t)
	updateTestLockedSettings(t, cfgMgr, func(l map[string]any) {
		l["allow_unsandboxed_exec"] = false
	})
	allow := "allow"
	bg := &spyBatchGuard{resp: engine.GuardResponse{Decision: "allow", Confidence: 0.99, ModelDecision: &allow}}
	ds := &spyDecisionStatus{}
	ds.loaded.Store(true)
	eval, err := policy.NewEvaluator(cfgMgr, bg, policy.WithDecisionStatus(ds))
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}
	reg, err := tools.NewRegistry(tools.RegistryDeps{
		Runner: &callbackShellRunner{fn: func(_ context.Context, req sandbox.ShellRequest) (sandbox.ShellResult, error) {
			return sandbox.ShellResult{Stdout: []byte("ran:" + req.Command), ExitCode: 0}, nil
		}},
		Blobs: st,
		Plans: st,
	})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	eng := &fakeEngine{
		chatHandler: func(_ context.Context, callNum int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			if callNum == 1 {
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{
						toolCallDelta(0, "tc_sh", "run_shell", `{"command":"touch out.txt"}`),
					},
					FinishReason: "tool_calls",
				})
			}
			return onChunk(engine.ChatChunk{TextDelta: "done", FinishReason: "stop"})
		},
	}
	h := newParallelHarness(t, eng, eval, cfgMgr, st, dataDir, wsDir, homeDir, reg, config.ModeSandboxAuto, `{"execution_scope":"host"}`)

	evCh, _, _, unsub := h.mgr.Subscribe(t.Context(), h.sess.ID, nil)
	defer unsub()

	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "touch file"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	waitForSessionStatus(t, st, h.sess.ID, store.SessionIdle)

	var sawDiskLockWarning bool
	deadline := time.After(300 * time.Millisecond)
collect:
	for {
		select {
		case ev := <-evCh:
			if ev.Type == "warning" && strings.Contains(string(ev.Payload), "DISK_POLICY_LOCKED") {
				sawDiskLockWarning = true
				break collect
			}
		case <-deadline:
			break collect
		}
	}
	if !sawDiskLockWarning {
		t.Fatal("expected DISK_POLICY_LOCKED warning when host exec is disk-locked (no approval card)")
	}
	aps, _ := st.ListPendingApprovals(t.Context(), h.sess.ID)
	if len(aps) > 0 {
		t.Fatalf("disk-locked allow must not create an approval card, got %d pending", len(aps))
	}
}
