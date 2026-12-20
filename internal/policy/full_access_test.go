package policy

import (
	"strings"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
)

func TestFullAccess_UnlockedFailsClosed(t *testing.T) {
	t.Parallel()

	s := config.DefaultSettings(t.TempDir()) // AllowFullAccess=false
	allow := "allow"
	guard := &stubGuard{resp: engine.GuardResponse{Decision: "allow", Confidence: 0.95, ModelDecision: &allow}}
	eval, err := NewEvaluator(stubSettings{s: s}, guard)
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}
	res, err := eval.Evaluate(t.Context(), EvalRequest{
		Mode:      config.ModeFullAccess,
		ToolName:  "run_shell",
		Command:   "touch out.txt",
		Autopilot: true,
	})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if res.Decision != DecisionAsk {
		t.Fatalf("unlocked full-access must fail closed to ask, got (%+v)", res)
	}
	if res.AllowHostExec || res.FullAccessHostEnv {
		t.Fatalf("unlocked full-access must not run outside Seatbelt, got (%+v)", res)
	}
	if guard.calls != 1 {
		t.Fatalf("unlocked full-access must use the normal guard path, got %d calls", guard.calls)
	}
}

func TestFullAccess_LockedBenignRunsOutsideSeatbelt(t *testing.T) {
	t.Parallel()

	// A guard that would DENY proves the full-access path never reaches it.
	guard := &stubGuard{resp: engine.GuardResponse{Decision: "deny", Confidence: 0.99}}
	eval, err := NewEvaluator(stubSettings{s: fullAccessLockedSettings(t)}, guard)
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}
	res, err := eval.Evaluate(t.Context(), EvalRequest{
		Mode:      config.ModeFullAccess,
		ToolName:  "run_shell",
		Command:   "touch out.txt",
		Autopilot: true,
	})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if res.Decision != DecisionAllow || !res.AllowHostExec || !res.FullAccessHostEnv {
		t.Fatalf("locked full-access benign command must allow host exec with FullAccessHostEnv, got (%+v)", res)
	}
	if guard.calls != 0 {
		t.Fatalf("full-access must skip the Decision sidecar, got %d calls", guard.calls)
	}
}

func TestFullAccess_DestructiveSniffStillAsks(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		cmd  string
	}{
		{"git push", "git push origin main"},
		{"rm .git metadata", "rm -rf .git"},
		{"gh release create", "gh release create v1.0 --notes x"},
		{"kubectl delete", "kubectl delete pod nginx"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			guard := &stubGuard{resp: engine.GuardResponse{Decision: "allow", Confidence: 0.99}}
			eval, err := NewEvaluator(stubSettings{s: fullAccessLockedSettings(t)}, guard)
			if err != nil {
				t.Fatalf("NewEvaluator: %v", err)
			}
			res, err := eval.Evaluate(t.Context(), EvalRequest{
				Mode:      config.ModeFullAccess,
				ToolName:  "run_shell",
				Command:   tc.cmd,
				Autopilot: true,
			})
			if err != nil {
				t.Fatalf("Evaluate: %v", err)
			}
			if res.Decision != DecisionAsk || res.AllowHostExec {
				t.Fatalf("destructive command %q must stop for approval, got (%+v)", tc.cmd, res)
			}
			if !res.HostApprovalRequired || !res.FullAccessHostEnv {
				t.Fatalf("approved destructive command %q must execute on Host with FullAccessHostEnv, got (%+v)", tc.cmd, res)
			}
			if !strings.Contains(res.Reason, "destructive or irreversible") {
				t.Fatalf("expected destructive-sniff reason for %q, got %q", tc.cmd, res.Reason)
			}
			if guard.calls != 0 {
				t.Fatalf("destructive sniff must not call the guard, got %d calls", guard.calls)
			}
			if !res.CanApproveSession || res.AllowPattern == "" {
				t.Fatalf("destructive card should stay session-approvable, got (%+v)", res)
			}
		})
	}
}

func TestFullAccess_RedLineStillDenies(t *testing.T) {
	t.Parallel()

	guard := &stubGuard{resp: engine.GuardResponse{Decision: "allow", Confidence: 0.99}}
	eval, err := NewEvaluator(stubSettings{s: fullAccessLockedSettings(t)}, guard)
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}
	res, err := eval.Evaluate(t.Context(), EvalRequest{
		Mode:      config.ModeFullAccess,
		ToolName:  "run_shell",
		Command:   "sudo ls",
		Autopilot: true,
	})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if res.Decision != DecisionDeny || !res.GuardRedLine {
		t.Fatalf("hard red-line must deny even in full-access, got (%+v)", res)
	}
	if guard.calls != 0 {
		t.Fatalf("red-line must short-circuit before the guard, got %d calls", guard.calls)
	}
}

func TestFullAccess_AskRuleStillWins(t *testing.T) {
	t.Parallel()

	s := fullAccessLockedSettings(t)
	s.Locked.ToolRules.Ask = []string{"rm *"}
	guard := &stubGuard{resp: engine.GuardResponse{Decision: "allow", Confidence: 0.99}}
	eval, err := NewEvaluator(stubSettings{s: s}, guard)
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}
	res, err := eval.Evaluate(t.Context(), EvalRequest{
		Mode:      config.ModeFullAccess,
		ToolName:  "run_shell",
		Command:   "rm build",
		Autopilot: true,
	})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if res.Decision != DecisionAsk || res.AllowHostExec {
		t.Fatalf("disk ask rule must win in full-access, got (%+v)", res)
	}
	if !strings.Contains(res.Reason, "ask rule") {
		t.Fatalf("expected ask-rule reason, got %q", res.Reason)
	}
}

func TestFullAccess_HostDiskLockFailsClosed(t *testing.T) {
	t.Parallel()

	s := fullAccessLockedSettings(t)
	s.Locked.AllowUnsandboxedExec = false
	guard := &stubGuard{resp: engine.GuardResponse{Decision: "allow", Confidence: 0.99}}
	eval, err := NewEvaluator(stubSettings{s: s}, guard)
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}
	res, err := eval.Evaluate(t.Context(), EvalRequest{
		Mode:      config.ModeFullAccess,
		ToolName:  "run_shell",
		Command:   "touch out.txt",
		Autopilot: true,
	})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if res.Decision != DecisionAsk || res.AllowHostExec || res.FullAccessHostEnv {
		t.Fatalf("disk-locked host exec must fail closed to ask without FullAccessHostEnv, got (%+v)", res)
	}
	if !strings.Contains(res.Reason, "allow_unsandboxed_exec") {
		t.Fatalf("expected disk-lock reason, got %q", res.Reason)
	}
}

func TestFullAccess_BatchParity(t *testing.T) {
	t.Parallel()

	guard := &stubGuard{resp: engine.GuardResponse{Decision: "deny", Confidence: 0.99}}
	eval, err := NewEvaluator(stubSettings{s: fullAccessLockedSettings(t)}, guard)
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}
	results, err := eval.EvaluateBatch(t.Context(), []EvalRequest{
		{Mode: config.ModeFullAccess, ToolName: "run_shell", Command: "touch out.txt", Autopilot: true},
		{Mode: config.ModeFullAccess, ToolName: "run_shell", Command: "git push origin main", Autopilot: true},
	})
	if err != nil {
		t.Fatalf("EvaluateBatch: %v", err)
	}
	if results[0].Decision != DecisionAllow || !results[0].AllowHostExec || !results[0].FullAccessHostEnv {
		t.Fatalf("batch benign full-access got (%+v)", results[0])
	}
	if results[1].Decision != DecisionAsk || results[1].AllowHostExec || !results[1].HostApprovalRequired || !results[1].FullAccessHostEnv {
		t.Fatalf("batch destructive full-access got (%+v)", results[1])
	}
	if guard.calls != 0 {
		t.Fatalf("batch full-access must skip the guard, got %d calls", guard.calls)
	}
}

func TestFullAccess_ReadOnlySubcommandAllows(t *testing.T) {
	t.Parallel()

	// A guard that would DENY proves the read-only subcommand path never reaches it.
	guard := &stubGuard{resp: engine.GuardResponse{Decision: "deny", Confidence: 0.99}}
	eval, err := NewEvaluator(stubSettings{s: fullAccessLockedSettings(t)}, guard)
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}
	res, err := eval.Evaluate(t.Context(), EvalRequest{
		Mode:      config.ModeFullAccess,
		ToolName:  "run_shell",
		Command:   "gh repo view --json name",
		Autopilot: true,
	})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if res.Decision != DecisionAllow || !res.AllowHostExec || !res.FullAccessHostEnv {
		t.Fatalf("read-only subcommand must allow host exec in full-access, got (%+v)", res)
	}
	if guard.calls != 0 {
		t.Fatalf("full-access must skip the Decision sidecar, got %d calls", guard.calls)
	}
}

func TestFullAccess_UnknownSubcommandFailsClosed(t *testing.T) {
	t.Parallel()

	guard := &stubGuard{resp: engine.GuardResponse{Decision: "allow", Confidence: 0.99}}
	eval, err := NewEvaluator(stubSettings{s: fullAccessLockedSettings(t)}, guard)
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}
	res, err := eval.Evaluate(t.Context(), EvalRequest{
		Mode:      config.ModeFullAccess,
		ToolName:  "run_shell",
		Command:   "gh api repos/qwegnai/qwegn",
		Autopilot: true,
	})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if res.Decision != DecisionAsk || res.AllowHostExec {
		t.Fatalf("unclassified subcommand must fail closed to ask in full-access, got (%+v)", res)
	}
	if !res.HostApprovalRequired || !res.FullAccessHostEnv {
		t.Fatalf("unclassified subcommand card must execute on Host once approved, got (%+v)", res)
	}
	if !strings.Contains(res.Reason, "unclassified subcommands") {
		t.Fatalf("expected unclassified-subcommand reason, got %q", res.Reason)
	}
	if guard.calls != 0 {
		t.Fatalf("full-access must skip the Decision sidecar, got %d calls", guard.calls)
	}
}

func fullAccessLockedSettings(t *testing.T) config.Settings {
	t.Helper()
	s := config.DefaultSettings(t.TempDir())
	s.Locked.AllowFullAccess = true
	return s
}
