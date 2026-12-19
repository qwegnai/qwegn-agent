package policy

import (
	"context"
	"errors"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
)

type stubDecisionStatus struct {
	loaded bool
	err    error
}

func (s stubDecisionStatus) DecisionStatus(_ context.Context) (engine.DecisionStatus, error) {
	if s.err != nil {
		return engine.DecisionStatus{}, s.err
	}
	return engine.DecisionStatus{Loaded: s.loaded}, nil
}

func TestEvaluateSandboxOverrideCapability(t *testing.T) {
	t.Parallel()

	s := config.DefaultSettings("/tmp/settings.json")
	if got := EvaluateSandboxOverrideCapability(t.Context(), stubDecisionStatus{loaded: false}, s); got.OverrideAllowed || got.ReasonCode != SandboxFallbackDecisionUnloaded || !got.Enforced {
		t.Fatalf("unloaded decision model got %+v", got)
	}
	if got := EvaluateSandboxOverrideCapability(t.Context(), stubDecisionStatus{err: errors.New("down")}, s); got.OverrideAllowed || got.ReasonCode != SandboxFallbackEngineDown || !got.Enforced {
		t.Fatalf("unreachable engine got %+v", got)
	}
	if got := EvaluateSandboxOverrideCapability(t.Context(), stubDecisionStatus{loaded: true}, s); !got.OverrideAllowed || !got.Enforced {
		t.Fatalf("loaded decision model with sandbox_enabled=true got %+v", got)
	}
	s.Locked.AllowUnsandboxedExec = false
	if got := EvaluateSandboxOverrideCapability(t.Context(), stubDecisionStatus{loaded: true}, s); got.OverrideAllowed || got.ReasonCode != SandboxFallbackDiskLocked || !got.Enforced {
		t.Fatalf("disk-locked allow_unsandboxed_exec=false got %+v", got)
	}
}

func TestEvaluator_DecisionModelSandboxGate(t *testing.T) {
	t.Parallel()

	allow := "allow"
	base := config.DefaultSettings("/tmp/settings.json")
	base.Ergonomic.SandboxEnabled = false

	t.Run("unloaded or degraded sidecar forces Seatbelt even in Autopilot", func(t *testing.T) {
		t.Parallel()
		// Mutating command: AST-proven read-only commands take the host fast path
		// (see TestHostMode_DegradedSidecarStillFastPathsReadOnlyShell).
		eval, err := NewEvaluator(stubSettings{s: base}, &stubGuard{
			resp: engine.GuardResponse{Decision: "confirm", Confidence: 0.0, ModelDecision: nil},
		})
		if err != nil {
			t.Fatalf("NewEvaluator: %v", err)
		}
		res, err := eval.Evaluate(t.Context(), EvalRequest{
			Mode:      config.ModeSandboxAuto,
			Autopilot: true,
			ToolName:  "run_shell",
			Command:   "touch host-marker",
		})
		if err != nil {
			t.Fatalf("Evaluate: %v", err)
		}
		if res.AllowHostExec {
			t.Fatalf("expected AllowHostExec=false when sidecar degraded")
		}
		if res.SandboxFallbackCode != SandboxFallbackNoDecision {
			t.Fatalf("SandboxFallbackCode = %q, want %q", res.SandboxFallbackCode, SandboxFallbackNoDecision)
		}
	})

	t.Run("requires 0.85 confidence rail before allowing host execution", func(t *testing.T) {
		t.Parallel()
		// Mutating commands: read-only host commands clear the permissive HostReadRail
		// tier or take the AST fast path instead of the acting rail.
		lowGuard := &stubGuard{resp: engine.GuardResponse{Decision: "allow", Confidence: 0.80, ModelDecision: &allow}}
		evalLow, _ := NewEvaluator(stubSettings{s: base}, lowGuard)
		resLow, err := evalLow.Evaluate(t.Context(), EvalRequest{
			Mode:     config.ModeSandboxAuto,
			ToolName: "run_shell",
			Command:  "touch host-low",
		})
		if err != nil || resLow.AllowHostExec || lowGuard.calls != 1 {
			t.Fatalf("expected fast-allow bypass skipped and AllowHostExec=false at 0.80, got (%+v, calls=%d, err=%v)", resLow, lowGuard.calls, err)
		}
		if resLow.SandboxFallbackCode != SandboxFallbackLowConfidence {
			t.Fatalf("SandboxFallbackCode = %q, want %q", resLow.SandboxFallbackCode, SandboxFallbackLowConfidence)
		}

		highGuard := &stubGuard{resp: engine.GuardResponse{Decision: "allow", Confidence: 0.91, ModelDecision: &allow}}
		evalHigh, _ := NewEvaluator(stubSettings{s: base}, highGuard)
		resHigh, err := evalHigh.Evaluate(t.Context(), EvalRequest{
			Mode:     config.ModeSandboxAuto,
			ToolName: "run_shell",
			Command:  "touch host-high",
		})
		if err != nil || !resHigh.AllowHostExec || resHigh.Decision != DecisionAllow {
			t.Fatalf("expected AllowHostExec=true at 0.91, got (%+v, err=%v)", resHigh, err)
		}
	})

	t.Run("disk ceiling blocks host execution even at 0.99 confidence", func(t *testing.T) {
		t.Parallel()
		locked := base
		locked.Locked.AllowUnsandboxedExec = false
		eval, _ := NewEvaluator(stubSettings{s: locked}, &stubGuard{
			resp: engine.GuardResponse{Decision: "allow", Confidence: 0.99, ModelDecision: &allow},
		})
		res, err := eval.Evaluate(t.Context(), EvalRequest{
			Mode:     config.ModeSandboxAuto,
			ToolName: "run_shell",
			Command:  "echo ok",
		})
		if err != nil || res.AllowHostExec || res.SandboxFallbackCode != SandboxFallbackDiskLocked {
			t.Fatalf("expected disk lock override, got (%+v, err=%v)", res, err)
		}
	})
}

func TestEvaluator_BrowserURLRulesAndExternalMCP(t *testing.T) {
	t.Parallel()

	s := config.DefaultSettings("/tmp/settings.json")
	s.Locked.AllowAutoMode = true
	s.Locked.BrowserURLAllowlist = []string{"https://docs.go.dev", "*.example.com"}
	s.Locked.BrowserURLDenylist = []string{"admin.example.com"}

	eval, _ := NewEvaluator(stubSettings{s: s}, nil, WithDecisionStatus(stubDecisionStatus{loaded: false}))

	denied, err := eval.Evaluate(t.Context(), EvalRequest{
		Mode:     config.ModeAuto,
		ToolName: "playwright/navigate",
		Mutating: true,
		ArgsJSON: `{"url":"https://admin.example.com/panel"}`,
	})
	if err != nil || denied.Decision != DecisionDeny {
		t.Fatalf("expected browser denylist match to deny, got (%+v, err=%v)", denied, err)
	}

	outside, err := eval.Evaluate(t.Context(), EvalRequest{
		Mode:     config.ModeAuto,
		ToolName: "call_mcp_tool",
		Mutating: true,
		ArgsJSON: `{"server":"chrome-devtools","arguments":{"url":"https://evil.org"}}`,
	})
	if err != nil || outside.Decision != DecisionDeny {
		t.Fatalf("expected URL outside browser allowlist to deny, got (%+v, err=%v)", outside, err)
	}

	asked, err := eval.Evaluate(t.Context(), EvalRequest{
		Mode:     config.ModeAuto,
		ToolName: "playwright/click",
		Mutating: true,
		ArgsJSON: `{"url":"https://docs.go.dev/std"}`,
	})
	if err != nil || asked.Decision != DecisionAsk || asked.CanApproveSession {
		t.Fatalf("expected mutating external MCP to ask when decision model unloaded, got (%+v, err=%v)", asked, err)
	}
}
