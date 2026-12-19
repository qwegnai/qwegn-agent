package policy

import (
	"path/filepath"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
)

// hostScopeSettings builds default settings with Host Mode disk-unlocked.
func hostScopeSettings(t *testing.T) config.Settings {
	t.Helper()
	s := config.DefaultSettings(t.TempDir())
	s.Locked.AllowUnsandboxedExec = true
	return s
}

func TestHostMode_ExternalFileScreening(t *testing.T) {
	t.Parallel()

	wsDir := t.TempDir()
	externalDir := t.TempDir()
	externalFile := filepath.Join(externalDir, "notes.txt")

	base := hostScopeSettings(t)
	req := EvalRequest{
		Mode:           config.ModeSandboxAuto,
		ExecutionScope: config.ScopeHost,
		ToolName:       "edit_file",
		Mutating:       true,
		EditedPath:     externalFile,
		WorkspaceRoot:  wsDir,
		UserGoal:       "update the readme",
	}

	t.Run("sidecar allow above rail permits host execution", func(t *testing.T) {
		t.Parallel()
		dc := &stubDecisionClient{choice: "allow", conf: 0.91}
		eval, err := NewEvaluator(stubSettings{s: base}, nil,
			WithDecisionStatus(stubDecisionStatus{loaded: true}), WithDecisionClient(dc))
		if err != nil {
			t.Fatalf("NewEvaluator: %v", err)
		}
		res, err := eval.Evaluate(t.Context(), req)
		if err != nil {
			t.Fatalf("Evaluate: %v", err)
		}
		if res.Decision != DecisionAllow || !res.AllowHostExec {
			t.Fatalf("expected allow + AllowHostExec, got (%+v)", res)
		}
		if dc.calls != 1 {
			t.Fatalf("expected exactly one Decision Model call, got %d", dc.calls)
		}
	})

	t.Run("sidecar confirm becomes a host approval card", func(t *testing.T) {
		t.Parallel()
		dc := &stubDecisionClient{choice: "confirm", conf: 0.90}
		eval, _ := NewEvaluator(stubSettings{s: base}, nil,
			WithDecisionStatus(stubDecisionStatus{loaded: true}), WithDecisionClient(dc))
		res, err := eval.Evaluate(t.Context(), req)
		if err != nil {
			t.Fatalf("Evaluate: %v", err)
		}
		if res.Decision != DecisionAsk || !res.HostApprovalRequired || res.AllowHostExec {
			t.Fatalf("expected ask + HostApprovalRequired, got (%+v)", res)
		}
		if res.ErrorCode != config.ErrCodeHostApprovalRequired {
			t.Fatalf("ErrorCode = %q", res.ErrorCode)
		}
	})

	t.Run("sidecar deny blocks the host target", func(t *testing.T) {
		t.Parallel()
		dc := &stubDecisionClient{choice: "deny", conf: 0.95}
		eval, _ := NewEvaluator(stubSettings{s: base}, nil,
			WithDecisionStatus(stubDecisionStatus{loaded: true}), WithDecisionClient(dc))
		res, err := eval.Evaluate(t.Context(), req)
		if err != nil {
			t.Fatalf("Evaluate: %v", err)
		}
		if res.Decision != DecisionDeny || res.ErrorCode != config.ErrCodeHostTargetDenied || !res.GuardRedLine {
			t.Fatalf("expected deny, got (%+v)", res)
		}
	})

	t.Run("unloaded Decision Model fails closed to interactive approval", func(t *testing.T) {
		t.Parallel()
		dc := &stubDecisionClient{choice: "allow", conf: 0.99}
		eval, _ := NewEvaluator(stubSettings{s: base}, nil,
			WithDecisionStatus(stubDecisionStatus{loaded: false}), WithDecisionClient(dc))
		res, err := eval.Evaluate(t.Context(), req)
		if err != nil {
			t.Fatalf("Evaluate: %v", err)
		}
		if res.Decision != DecisionAsk || res.ErrorCode != config.ErrCodeHostScreenUnavailable || !res.GuardDegraded {
			t.Fatalf("expected fail-closed ask, got (%+v)", res)
		}
		if dc.calls != 0 {
			t.Fatalf("sidecar must not be called when unloaded, got %d calls", dc.calls)
		}
	})

	t.Run("sensitive startup file forces approval without sidecar", func(t *testing.T) {
		t.Parallel()
		home := t.TempDir()
		s := hostScopeSettings(t)
		dc := &stubDecisionClient{choice: "allow", conf: 0.99}
		eval, _ := NewEvaluator(stubSettings{s: s}, nil,
			WithDecisionStatus(stubDecisionStatus{loaded: true}), WithDecisionClient(dc))
		res, err := eval.Evaluate(t.Context(), EvalRequest{
			Mode:           config.ModeAuto,
			ExecutionScope: config.ScopeHost,
			ToolName:       "edit_file",
			Mutating:       true,
			EditedPath:     filepath.Join(home, ".zshrc"),
			WorkspaceRoot:  wsDir,
			RealHomeDir:    home,
			Autopilot:      true,
		})
		if err != nil {
			t.Fatalf("Evaluate: %v", err)
		}
		if res.Decision != DecisionAsk || !res.HostApprovalRequired || res.Decision == DecisionAllow {
			t.Fatalf("expected forced approval for shell rc file, got (%+v)", res)
		}
		if dc.calls != 0 {
			t.Fatalf("sensitive targets must skip the sidecar, got %d calls", dc.calls)
		}
	})
}

func TestHostMode_AttachedRootAndWorkspaceStayZeroLatency(t *testing.T) {
	t.Parallel()

	wsDir := t.TempDir()
	attachedDir := t.TempDir()
	guard := &stubGuard{resp: engine.GuardResponse{Decision: "deny", Confidence: 0.99, ModelDecision: nil}}
	dc := &stubDecisionClient{choice: "deny", conf: 0.99}
	eval, err := NewEvaluator(stubSettings{s: hostScopeSettings(t)}, guard,
		WithDecisionStatus(stubDecisionStatus{loaded: true}), WithDecisionClient(dc))
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}

	relativeRes, err := eval.Evaluate(t.Context(), EvalRequest{
		Mode:          config.ModeSandboxAuto,
		ToolName:      "edit_file",
		Mutating:      true,
		EditedPath:    "main.go",
		WorkspaceRoot: wsDir,
	})
	if err != nil {
		t.Fatalf("Evaluate relative: %v", err)
	}
	if relativeRes.Decision != DecisionAllow || guard.calls != 0 || dc.calls != 0 {
		t.Fatalf("workspace edit must stay zero-latency, got (%+v, guard=%d, sidecar=%d)", relativeRes, guard.calls, dc.calls)
	}

	attachedRes, err := eval.Evaluate(t.Context(), EvalRequest{
		Mode:            config.ModeSandboxAuto,
		ExecutionScope:  config.ScopeHost,
		ToolName:        "edit_file",
		Mutating:        true,
		EditedPath:      filepath.Join(attachedDir, "note.txt"),
		WorkspaceRoot:   wsDir,
		AdditionalRoots: []string{attachedDir},
	})
	if err != nil {
		t.Fatalf("Evaluate attached: %v", err)
	}
	if attachedRes.Decision != DecisionAllow || dc.calls != 0 {
		t.Fatalf("attached root edit must not hit the sidecar, got (%+v, sidecar=%d)", attachedRes, dc.calls)
	}
}

func TestHostMode_ShellAutopilotCannotSoftAllow(t *testing.T) {
	t.Parallel()

	s := hostScopeSettings(t)
	s.Ergonomic.SandboxEnabled = false // legacy global alias selects Host Mode
	guard := &stubGuard{resp: engine.GuardResponse{Decision: "confirm", Confidence: 0.90, ModelDecision: nil}}
	eval, err := NewEvaluator(stubSettings{s: s}, guard)
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}

	res, err := eval.Evaluate(t.Context(), EvalRequest{
		Mode:      config.ModeSandboxAuto,
		Autopilot: true,
		ToolName:  "run_shell",
		Command:   "echo host",
	})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if res.Decision != DecisionAsk || res.AllowHostExec {
		t.Fatalf("host-scope autopilot must not soft-allow, got (%+v)", res)
	}
	if res.HostApprovalRequired {
		t.Fatalf("guard confirm below rail should surface a Seatbelt fallback, got (%+v)", res)
	}
	if res.SandboxFallbackCode == "" {
		t.Fatalf("expected a sandbox fallback code, got (%+v)", res)
	}
}

func TestHostMode_DiskLockedDeniesExternalFile(t *testing.T) {
	t.Parallel()

	s := hostScopeSettings(t)
	s.Locked.AllowUnsandboxedExec = false
	eval, err := NewEvaluator(stubSettings{s: s}, nil,
		WithDecisionStatus(stubDecisionStatus{loaded: true}))
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}

	res, err := eval.Evaluate(t.Context(), EvalRequest{
		Mode:           config.ModeSandboxAuto,
		ExecutionScope: config.ScopeHost,
		ToolName:       "edit_file",
		Mutating:       true,
		EditedPath:     filepath.Join(t.TempDir(), "outside.txt"),
		WorkspaceRoot:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if res.Decision != DecisionDeny || res.ErrorCode != config.ErrCodeHostScopeLocked {
		t.Fatalf("expected disk-locked deny, got (%+v)", res)
	}
}

func TestHostMode_ExternalMCPCallIsScreened(t *testing.T) {
	t.Parallel()

	s := hostScopeSettings(t)
	dc := &stubDecisionClient{choice: "allow", conf: 0.93}
	eval, err := NewEvaluator(stubSettings{s: s}, nil,
		WithDecisionStatus(stubDecisionStatus{loaded: true}), WithDecisionClient(dc))
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}

	res, err := eval.Evaluate(t.Context(), EvalRequest{
		Mode:     config.ModeSandboxAuto,
		ToolName: "playwright/click",
		Mutating: true,
		ArgsJSON: `{"url":"https://example.com"}`,
		UserGoal: "click the deploy button",
	})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if res.Decision != DecisionAllow || dc.calls != 1 {
		t.Fatalf("expected screened allow, got (%+v, calls=%d)", res, dc.calls)
	}
}
