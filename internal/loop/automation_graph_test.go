package loop_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/policy"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

func TestExecuteGraphCodeGateAndCorrectionLoop(t *testing.T) {
	t.Parallel()

	var codeCalls atomic.Int32
	runner := &fakeCodeRunner{
		runFn: func(_ context.Context, _ sandbox.ShellRequest) (sandbox.ShellResult, error) {
			if codeCalls.Add(1) == 1 {
				return sandbox.ShellResult{Stderr: []byte("boom test failed\n"), ExitCode: 1, Sandboxed: true}, nil
			}
			return sandbox.ShellResult{Stdout: []byte("PASS\n"), ExitCode: 0, Sandboxed: true}, nil
		},
	}
	eng := &fakeEngine{
		chatHandler: func(_ context.Context, _ int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			body, _ := req.Messages[len(req.Messages)-1].Content.(string)
			if strings.Contains(body, "boom test failed") {
				return onChunk(engine.ChatChunk{TextDelta: "fixed bug on attempt 2", FinishReason: "stop"})
			}
			return onChunk(engine.ChatChunk{TextDelta: "initial patch", FinishReason: "stop"})
		},
	}
	mgr, st, sessID, _ := newGraphTestManager(t, eng, runner, &staticPolicyEval{
		evalFn: func(_ policy.EvalRequest) policy.EvalResult { return policy.EvalResult{Decision: policy.DecisionAllow} },
	}, config.ModeSandboxAuto)

	res, err := mgr.ExecuteGraph(t.Context(), loop.GraphRunConfig{
		SessionID:      sessID,
		AutomationID:   "auto-1",
		TriggerContext: "trigger=cron",
		Nodes: []store.GraphNodeSpec{
			{NodeKey: "fix", Role: store.AgentRoleCoder, Goal: "Fix failing test"},
			{
				NodeKey:   "chk",
				Role:      store.AgentRoleCode,
				Goal:      "Run test gate",
				Command:   "go test ./...",
				DependsOn: []string{"fix"},
				OnFail:    &store.OnFailSpec{RetryTarget: "fix", MaxAttempts: 2},
			},
		},
	})
	if err != nil {
		t.Fatalf("ExecuteGraph: %v", err)
	}
	if !res.AllSucceeded || res.FailedCount != 0 || res.ErrorCode != "" {
		t.Fatalf("expected graph success, got %+v", res)
	}
	if codeCalls.Load() != 2 {
		t.Fatalf("codeCalls = %d, want 2", codeCalls.Load())
	}
	sess, _ := st.GetSession(t.Context(), sessID)
	if sess.Status != store.SessionIdle {
		t.Fatalf("expected session idle after ExecuteGraph, got %s", sess.Status)
	}
	// Session must be immediately reusable (activeRuns released).
	res2, err := mgr.ExecuteGraph(t.Context(), loop.GraphRunConfig{
		SessionID: sessID,
		Nodes:     []store.GraphNodeSpec{{NodeKey: "ok", Role: store.AgentRoleCode, Goal: "Ping", Command: "true"}},
	})
	if err != nil || !res2.AllSucceeded {
		t.Fatalf("expected immediate second ExecuteGraph to succeed, got res=%+v err=%v", res2, err)
	}
}

func TestExecuteGraphUnattendedPolicyClamping(t *testing.T) {
	t.Parallel()

	runner := &fakeCodeRunner{}
	eng := &fakeEngine{}
	mgr, _, sessID, _ := newGraphTestManager(t, eng, runner, &staticPolicyEval{
		evalFn: func(req policy.EvalRequest) policy.EvalResult {
			if !req.Unattended {
				t.Errorf("expected Unattended=true on code node eval")
			}
			return policy.EvalResult{Decision: policy.DecisionAsk, Reason: "needs approval"}
		},
	}, config.ModeSandboxAuto)

	res, err := mgr.ExecuteGraph(t.Context(), loop.GraphRunConfig{
		SessionID: sessID,
		Nodes: []store.GraphNodeSpec{
			{NodeKey: "gate", Role: store.AgentRoleCode, Goal: "Gate", Command: "echo hi"},
		},
	})
	if err != nil {
		t.Fatalf("ExecuteGraph: %v", err)
	}
	if res.AllSucceeded || res.ErrorCode != "GRAPH_POLICY_BLOCKED" || len(res.PermissionHits) == 0 {
		t.Fatalf("expected GRAPH_POLICY_BLOCKED with permission hit, got %+v", res)
	}
}

func TestExecuteGraphReadOnlyRejectsCoder(t *testing.T) {
	t.Parallel()

	mgr, _, sessID, _ := newGraphTestManager(t, &fakeEngine{}, &fakeCodeRunner{}, nil, config.ModeReadOnly)
	if _, err := mgr.ExecuteGraph(t.Context(), loop.GraphRunConfig{
		SessionID: sessID,
		Nodes:     []store.GraphNodeSpec{{NodeKey: "c", Role: store.AgentRoleCoder, Goal: "Edit"}},
	}); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("expected read-only rejection for coder node, got %v", err)
	}

	ro := false
	if _, err := mgr.ExecuteGraph(t.Context(), loop.GraphRunConfig{
		SessionID: sessID,
		Nodes:     []store.GraphNodeSpec{{NodeKey: "c", Role: store.AgentRoleCode, Goal: "Write", Command: "touch a", ReadOnly: &ro}},
	}); err == nil || errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected read-only rejection for mutating code node, got %v", err)
	}
}
