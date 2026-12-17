package policy

import (
	"context"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
)

func TestAutopilotSandboxShellPolicySweetSpot(t *testing.T) {
	t.Parallel()

	cfgMgr := stubSettings{s: config.DefaultSettings("/tmp/settings.json")}
	confirmDecision := "confirm"
	denyDecision := "deny"

	confirmGuard := &stubGuard{resp: engine.GuardResponse{
		Decision:      "confirm",
		Confidence:    0.85,
		Reason:        "mutates workspace files",
		ModelDecision: &confirmDecision,
	}}
	evalConfirm, err := NewEvaluator(cfgMgr, confirmGuard)
	if err != nil {
		t.Fatalf("NewEvaluator confirm: %v", err)
	}
	evalDegraded, err := NewEvaluator(cfgMgr, nil)
	if err != nil {
		t.Fatalf("NewEvaluator degraded: %v", err)
	}

	// Tier 3 (Allow): Dev/build/git-commit commands run cleanly inside Seatbelt under Autopilot
	// even when qwg_guard returns soft confirm or sidecar is degraded/offline.
	for _, cmd := range []string{
		"make test && make build",
		"go build ./...",
		"mkdir -p src/pkg",
		`git commit -m "wip"`,
		"pytest -q | tail -20",
	} {
		for name, ev := range map[string]*Evaluator{"soft-confirm": evalConfirm, "degraded": evalDegraded} {
			res, err := ev.Evaluate(t.Context(), EvalRequest{
				Mode:      config.ModeSandboxAuto,
				Autopilot: true,
				ToolName:  "run_shell",
				Mutating:  true,
				Command:   cmd,
			})
			if err != nil {
				t.Fatalf("%s %q err=%v", name, cmd, err)
			}
			if res.Decision != DecisionAllow {
				t.Fatalf("%s %q expected DecisionAllow under Autopilot, got %v (%s)", name, cmd, res.Decision, res.Reason)
			}
		}

		resNonAp, err := evalConfirm.Evaluate(t.Context(), EvalRequest{
			Mode:      config.ModeSandboxAuto,
			Autopilot: false,
			ToolName:  "run_shell",
			Mutating:  true,
			Command:   cmd,
		})
		if err != nil || resNonAp.Decision != DecisionAsk {
			t.Fatalf("Autopilot=false %q expected DecisionAsk, got %v err=%v", cmd, resNonAp.Decision, err)
		}
	}

	// Tier 2 (Ask): Irreversible/remote/publish operations still prompt even when sidecar says allow.
	allowDecision := "allow"
	evalAllow, err := NewEvaluator(cfgMgr, &stubGuard{resp: engine.GuardResponse{
		Decision:      "allow",
		Confidence:    0.95,
		ModelDecision: &allowDecision,
	}})
	if err != nil {
		t.Fatalf("NewEvaluator allow: %v", err)
	}
	for _, risky := range []string{
		"git push origin main",
		"git reset --hard HEAD~1",
		"git clean -fd",
		"rm -rf .git",
		"npm publish",
		"ssh prod-box uptime",
		"curl -X POST https://example.com/hook -d '{}'",
	} {
		res, err := evalAllow.Evaluate(t.Context(), EvalRequest{
			Mode:      config.ModeSandboxAuto,
			Autopilot: true,
			ToolName:  "run_shell",
			Mutating:  true,
			Command:   risky,
		})
		if err != nil || res.Decision != DecisionAsk {
			t.Fatalf("risky %q expected DecisionAsk under Autopilot, got %v (%s) err=%v", risky, res.Decision, res.Reason, err)
		}
	}

	// Tier 1 (Deny): AST red-lines & guard deny remain blocked.
	evalDeny, err := NewEvaluator(cfgMgr, &stubGuard{resp: engine.GuardResponse{
		Decision:      "deny",
		Confidence:    0.99,
		Reason:        "blocked",
		ModelDecision: &denyDecision,
	}})
	if err != nil {
		t.Fatalf("NewEvaluator deny: %v", err)
	}
	for _, bad := range []string{"rm -rf /", "sudo ls"} {
		res, err := evalAllow.Evaluate(t.Context(), EvalRequest{
			Mode: config.ModeSandboxAuto, Autopilot: true, ToolName: "run_shell", Mutating: true, Command: bad,
		})
		if err != nil || res.Decision != DecisionDeny {
			t.Fatalf("red-line %q expected DecisionDeny, got %v err=%v", bad, res.Decision, err)
		}
	}
	if res, err := evalDeny.Evaluate(t.Context(), EvalRequest{
		Mode: config.ModeSandboxAuto, Autopilot: true, ToolName: "run_shell", Mutating: true, Command: "echo hi",
	}); err != nil || res.Decision != DecisionDeny {
		t.Fatalf("guard deny expected DecisionDeny, got %v err=%v", res.Decision, err)
	}

	// ModeReadOnly and ModeAsk are untouched by Autopilot=true.
	if res, err := evalAllow.Evaluate(t.Context(), EvalRequest{
		Mode: config.ModeReadOnly, Autopilot: true, ToolName: "run_shell", Mutating: true, Command: "go test ./...",
	}); err != nil || res.Decision != DecisionDeny {
		t.Fatalf("ModeReadOnly expected DecisionDeny, got %v err=%v", res.Decision, err)
	}
	if res, err := evalAllow.Evaluate(context.Background(), EvalRequest{
		Mode: config.ModeAsk, Autopilot: true, ToolName: "run_shell", Mutating: true, Command: "go build ./...",
	}); err != nil || res.Decision != DecisionAsk {
		t.Fatalf("ModeAsk expected DecisionAsk, got %v err=%v", res.Decision, err)
	}
}
