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
		if !res.CanApproveSession || res.AllowPattern != "edit_file:"+canonicalizeTargetBestEffort(externalFile) {
			t.Fatalf("host card must be session-approvable with a target pattern, got (%+v)", res)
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

// TestHostMode_MutatingShellAutopilotCannotSoftAllow pins the invariant that mutating
// host-scope commands under Autopilot never soft-allow. AST-proven read-only commands
// take the fast path instead; see TestHostMode_ReadOnlyShellFastPath.
func TestHostMode_MutatingShellAutopilotCannotSoftAllow(t *testing.T) {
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
		Command:   "touch host-marker",
	})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if res.Decision != DecisionAsk || res.AllowHostExec {
		t.Fatalf("mutating host-scope autopilot must not soft-allow, got (%+v)", res)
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

func TestHostMode_ReadOnlyShellFastPath(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		cmd  string
	}{
		{"simple ls", "ls"},
		{"git status", "git status"},
		{"pipeline", "cat notes.txt | wc -l"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			guard := &stubGuard{resp: engine.GuardResponse{Decision: "confirm", Confidence: 0.10, ModelDecision: nil}}
			eval, err := NewEvaluator(stubSettings{s: hostScopeSettings(t)}, guard)
			if err != nil {
				t.Fatalf("NewEvaluator: %v", err)
			}
			res, err := eval.Evaluate(t.Context(), EvalRequest{
				Mode:           config.ModeSandboxAuto,
				ExecutionScope: config.ScopeHost,
				Autopilot:      true,
				ToolName:       "run_shell",
				Command:        tc.cmd,
			})
			if err != nil {
				t.Fatalf("Evaluate: %v", err)
			}
			if res.Decision != DecisionAllow || !res.AllowHostExec {
				t.Fatalf("read-only host command must fast-path allow, got (%+v)", res)
			}
			if guard.calls != 0 {
				t.Fatalf("read-only host command must skip the guard, got %d calls", guard.calls)
			}
		})
	}
}

func TestHostMode_DegradedSidecarStillFastPathsReadOnlyShell(t *testing.T) {
	t.Parallel()

	guard := &stubGuard{resp: engine.GuardResponse{Decision: "confirm", Confidence: 0.0, ModelDecision: nil}}
	eval, err := NewEvaluator(stubSettings{s: hostScopeSettings(t)}, guard)
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}
	res, err := eval.Evaluate(t.Context(), EvalRequest{
		Mode:           config.ModeSandboxAuto,
		ExecutionScope: config.ScopeHost,
		Autopilot:      true,
		ToolName:       "run_shell",
		Command:        "git status",
	})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if res.Decision != DecisionAllow || !res.AllowHostExec || guard.calls != 0 {
		t.Fatalf("AST-proven read-only commands need no sidecar, got (%+v, calls=%d)", res, guard.calls)
	}
}

func TestHostMode_FastPathDeclinesProtectedTargets(t *testing.T) {
	t.Parallel()

	allow := "allow"
	home := t.TempDir()
	cases := []struct {
		name       string
		cmd        string
		expectDeny bool
	}{
		{"tilde startup file", "cat ~/.zshrc", false},
		{"netrc secret file", "cat ~/.netrc", false},
		{"broad root", "ls /", false},
		{"agent state tree is a hard red-line", "cat ~/.qwg/agent/settings.json", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			guard := &stubGuard{resp: engine.GuardResponse{Decision: "allow", Confidence: 0.95, ModelDecision: &allow}}
			eval, err := NewEvaluator(stubSettings{s: hostScopeSettings(t)}, guard)
			if err != nil {
				t.Fatalf("NewEvaluator: %v", err)
			}
			res, err := eval.Evaluate(t.Context(), EvalRequest{
				Mode:           config.ModeSandboxAuto,
				ExecutionScope: config.ScopeHost,
				Autopilot:      true,
				ToolName:       "run_shell",
				Command:        tc.cmd,
				RealHomeDir:    home,
			})
			if err != nil {
				t.Fatalf("Evaluate: %v", err)
			}
			if tc.expectDeny {
				if res.Decision != DecisionDeny || !res.GuardRedLine || guard.calls != 0 {
					t.Fatalf("red-line %q must deny without guard, got (%+v, calls=%d)", tc.cmd, res, guard.calls)
				}
				return
			}
			if guard.calls != 1 {
				t.Fatalf("protected target %q must fall through to the guard, calls=%d", tc.cmd, guard.calls)
			}
			if res.Decision != DecisionAllow || !res.AllowHostExec {
				t.Fatalf("guarded allow at 0.95 must permit host execution, got (%+v)", res)
			}
		})
	}
}

func TestHostMode_SessionAllowRulesSkipHostScreening(t *testing.T) {
	t.Parallel()

	wsDir := t.TempDir()
	externalDir := t.TempDir()
	externalFile := filepath.Join(externalDir, "notes.txt")

	t.Run("run_shell session rule skips the guard", func(t *testing.T) {
		t.Parallel()
		guard := &stubGuard{resp: engine.GuardResponse{Decision: "deny", Confidence: 0.99, ModelDecision: nil}}
		eval, err := NewEvaluator(stubSettings{s: hostScopeSettings(t)}, guard)
		if err != nil {
			t.Fatalf("NewEvaluator: %v", err)
		}
		res, err := eval.Evaluate(t.Context(), EvalRequest{
			Mode:              config.ModeSandboxAuto,
			ExecutionScope:    config.ScopeHost,
			Autopilot:         true,
			ToolName:          "run_shell",
			Mutating:          true,
			Command:           "rm -rf build",
			WorkspaceRoot:     wsDir,
			SessionAllowRules: []string{"rm -rf build"},
		})
		if err != nil {
			t.Fatalf("Evaluate: %v", err)
		}
		if res.Decision != DecisionAllow || !res.AllowHostExec || guard.calls != 0 {
			t.Fatalf("session-approved host command must skip the guard, got (%+v, calls=%d)", res, guard.calls)
		}
	})

	t.Run("external file tool session rule skips the sidecar", func(t *testing.T) {
		t.Parallel()
		dc := &stubDecisionClient{choice: "deny", conf: 0.99}
		eval, err := NewEvaluator(stubSettings{s: hostScopeSettings(t)}, nil,
			WithDecisionStatus(stubDecisionStatus{loaded: true}), WithDecisionClient(dc))
		if err != nil {
			t.Fatalf("NewEvaluator: %v", err)
		}
		pattern := "read_file:" + canonicalizeTargetBestEffort(externalFile)
		res, err := eval.Evaluate(t.Context(), EvalRequest{
			Mode:              config.ModeSandboxAuto,
			ExecutionScope:    config.ScopeHost,
			ToolName:          "read_file",
			Mutating:          false,
			EditedPath:        externalFile,
			WorkspaceRoot:     wsDir,
			SessionAllowRules: []string{pattern},
		})
		if err != nil {
			t.Fatalf("Evaluate: %v", err)
		}
		if res.Decision != DecisionAllow || !res.AllowHostExec || dc.calls != 0 {
			t.Fatalf("session-approved host target must skip the sidecar, got (%+v, calls=%d)", res, dc.calls)
		}
	})
}

func TestHostMode_TieredRailsForFileScreening(t *testing.T) {
	t.Parallel()

	wsDir := t.TempDir()
	externalDir := t.TempDir()
	externalFile := filepath.Join(externalDir, "notes.txt")
	home := t.TempDir()
	sensitiveFile := filepath.Join(home, ".zshrc")

	t.Run("non-sensitive external read clears the permissive read rail", func(t *testing.T) {
		t.Parallel()
		dc := &stubDecisionClient{choice: "allow", conf: HostReadRail + 0.05}
		eval, err := NewEvaluator(stubSettings{s: hostScopeSettings(t)}, nil,
			WithDecisionStatus(stubDecisionStatus{loaded: true}), WithDecisionClient(dc))
		if err != nil {
			t.Fatalf("NewEvaluator: %v", err)
		}
		res, err := eval.Evaluate(t.Context(), EvalRequest{
			Mode:           config.ModeSandboxAuto,
			ExecutionScope: config.ScopeHost,
			ToolName:       "read_file",
			Mutating:       false,
			EditedPath:     externalFile,
			WorkspaceRoot:  wsDir,
		})
		if err != nil {
			t.Fatalf("Evaluate: %v", err)
		}
		if res.Decision != DecisionAllow || !res.AllowHostExec {
			t.Fatalf("external read at %.2f must clear the %.2f read rail, got (%+v)", HostReadRail+0.05, HostReadRail, res)
		}
	})

	t.Run("external write below the acting rail becomes a session-approvable card", func(t *testing.T) {
		t.Parallel()
		dc := &stubDecisionClient{choice: "allow", conf: 0.70}
		eval, err := NewEvaluator(stubSettings{s: hostScopeSettings(t)}, nil,
			WithDecisionStatus(stubDecisionStatus{loaded: true}), WithDecisionClient(dc))
		if err != nil {
			t.Fatalf("NewEvaluator: %v", err)
		}
		res, err := eval.Evaluate(t.Context(), EvalRequest{
			Mode:           config.ModeSandboxAuto,
			ExecutionScope: config.ScopeHost,
			ToolName:       "edit_file",
			Mutating:       true,
			EditedPath:     externalFile,
			WorkspaceRoot:  wsDir,
		})
		if err != nil {
			t.Fatalf("Evaluate: %v", err)
		}
		if res.Decision != DecisionAsk || !res.HostApprovalRequired || res.AllowHostExec {
			t.Fatalf("external write at 0.70 must ask, got (%+v)", res)
		}
		if !res.CanApproveSession || res.AllowPattern != "edit_file:"+canonicalizeTargetBestEffort(externalFile) {
			t.Fatalf("write card must carry a session-approvable pattern, got (%+v)", res)
		}
		if res.ErrorCode != config.ErrCodeHostApprovalRequired {
			t.Fatalf("ErrorCode = %q", res.ErrorCode)
		}
	})

	t.Run("sensitive external read keeps the strict acting rail", func(t *testing.T) {
		t.Parallel()
		dc := &stubDecisionClient{choice: "allow", conf: 0.70}
		eval, err := NewEvaluator(stubSettings{s: hostScopeSettings(t)}, nil,
			WithDecisionStatus(stubDecisionStatus{loaded: true}), WithDecisionClient(dc))
		if err != nil {
			t.Fatalf("NewEvaluator: %v", err)
		}
		res, err := eval.Evaluate(t.Context(), EvalRequest{
			Mode:           config.ModeSandboxAuto,
			ExecutionScope: config.ScopeHost,
			ToolName:       "read_file",
			Mutating:       false,
			EditedPath:     sensitiveFile,
			WorkspaceRoot:  wsDir,
			RealHomeDir:    home,
		})
		if err != nil {
			t.Fatalf("Evaluate: %v", err)
		}
		if res.Decision != DecisionAsk || !res.HostApprovalRequired {
			t.Fatalf("sensitive read at 0.70 must keep the strict Host Mode rail, got (%+v)", res)
		}
	})
}

func TestHostMode_AutopilotHostCardSessionApprovable(t *testing.T) {
	t.Parallel()

	allow := "allow"
	guard := &stubGuard{resp: engine.GuardResponse{Decision: "confirm", Confidence: 0.90, ModelDecision: &allow}}
	eval, err := NewEvaluator(stubSettings{s: hostScopeSettings(t)}, guard)
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}
	res, err := eval.Evaluate(t.Context(), EvalRequest{
		Mode:           config.ModeSandboxAuto,
		ExecutionScope: config.ScopeHost,
		Autopilot:      true,
		ToolName:       "run_shell",
		Mutating:       true,
		Command:        "touch host-marker",
	})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if res.Decision != DecisionAsk || res.AllowHostExec {
		t.Fatalf("mutating host command below allow verdict must ask, got (%+v)", res)
	}
	if !res.CanApproveSession || res.AllowPattern != "touch host-marker" {
		t.Fatalf("host autopilot card must be session-approvable, got (%+v)", res)
	}
	if !res.HostApprovalRequired {
		t.Fatalf("confirm verdict must surface a host approval, got (%+v)", res)
	}
}
