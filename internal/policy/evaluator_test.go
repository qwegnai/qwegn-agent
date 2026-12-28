package policy

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
)

type stubSettings struct {
	s config.Settings
}

func (st stubSettings) Get() config.Settings { return st.s }

type stubGuard struct {
	resp    engine.GuardResponse
	err     error
	lastReq engine.GuardRequest
	calls   int
}

func (g *stubGuard) Guard(_ context.Context, req engine.GuardRequest) (engine.GuardResponse, error) {
	g.calls++
	g.lastReq = req
	if g.err != nil {
		return engine.GuardResponse{}, g.err
	}
	return g.resp, nil
}

func TestEvaluator_ModesAndGuardDegradation(t *testing.T) {
	t.Parallel()

	baseSettings := config.DefaultSettings("/tmp/settings.json")
	allowDecision := "allow"

	t.Run("read-only denies mutating tools and allows read-only tools", func(t *testing.T) {
		t.Parallel()
		eval, err := NewEvaluator(stubSettings{s: baseSettings}, &stubGuard{})
		if err != nil {
			t.Fatalf("NewEvaluator: %v", err)
		}

		res, err := eval.Evaluate(t.Context(), EvalRequest{
			Mode:     config.ModeReadOnly,
			ToolName: "read_file",
			Mutating: false,
		})
		if err != nil || res.Decision != DecisionAllow {
			t.Fatalf("read_file got (%+v, %v), want allow", res, err)
		}

		res, err = eval.Evaluate(t.Context(), EvalRequest{
			Mode:       config.ModeReadOnly,
			ToolName:   "edit_file",
			Mutating:   true,
			EditedPath: "main.go",
		})
		if err != nil || res.Decision != DecisionDeny || res.ErrorCode != "READ_ONLY_MODE" {
			t.Fatalf("edit_file in read-only got (%+v, %v), want deny READ_ONLY_MODE", res, err)
		}
	})

	t.Run("sandbox-auto allows AST-simple glob without calling guard, blocks compound injection", func(t *testing.T) {
		t.Parallel()
		g := &stubGuard{
			resp: engine.GuardResponse{Decision: "confirm", Confidence: 0.9, ModelDecision: &allowDecision},
		}
		eval, err := NewEvaluator(stubSettings{s: baseSettings}, g)
		if err != nil {
			t.Fatalf("NewEvaluator: %v", err)
		}

		// Simple allowlisted command bypasses guard.
		res, err := eval.Evaluate(t.Context(), EvalRequest{
			Mode:     config.ModeSandboxAuto,
			ToolName: "run_shell",
			Mutating: true,
			Command:  "go test ./...",
		})
		if err != nil || res.Decision != DecisionAllow || g.calls != 0 {
			t.Fatalf("simple allow got (%+v, %v, guardCalls=%d), want allow with 0 calls", res, err, g.calls)
		}

		// Literal && chain skips disk tool_rules.allow (guard still called) but can offer session scopes.
		res, err = eval.Evaluate(t.Context(), EvalRequest{
			Mode:     config.ModeSandboxAuto,
			ToolName: "run_shell",
			Mutating: true,
			Command:  "go test ./... && echo done",
		})
		if err != nil || res.Decision != DecisionAsk || g.calls != 1 || !res.CanApproveSession {
			t.Fatalf("literal && compound got (%+v, %v, guardCalls=%d), want ask with CanApproveSession=true", res, err, g.calls)
		}

		// Piped compound cannot offer session scopes.
		res, err = eval.Evaluate(t.Context(), EvalRequest{
			Mode:     config.ModeSandboxAuto,
			ToolName: "run_shell",
			Mutating: true,
			Command:  "go test ./... | cat",
		})
		if err != nil || res.Decision != DecisionAsk || g.calls != 2 || res.CanApproveSession {
			t.Fatalf("piped compound got (%+v, %v, guardCalls=%d), want ask with CanApproveSession=false", res, err, g.calls)
		}
	})

	t.Run("degraded sidecar drops sandbox-auto to ask and omits bare sudo in extra_red_lines", func(t *testing.T) {
		t.Parallel()
		g := &stubGuard{
			resp: engine.GuardResponse{
				Decision:         "confirm",
				Confidence:       0.0,
				Reason:           "decision sidecar unavailable",
				RedLineTriggered: false,
				ModelDecision:    nil,
			},
		}
		eval, err := NewEvaluator(stubSettings{s: baseSettings}, g)
		if err != nil {
			t.Fatalf("NewEvaluator: %v", err)
		}

		res, err := eval.Evaluate(t.Context(), EvalRequest{
			Mode:        config.ModeSandboxAuto,
			ToolName:    "run_shell",
			Mutating:    true,
			Command:     "echo pseudo code",
			RealHomeDir: "/Users/alice",
		})
		if err != nil {
			t.Fatalf("Evaluate: %v", err)
		}
		if res.Decision != DecisionAsk || !res.GuardDegraded || !res.CanApproveSession {
			t.Fatalf("degraded result = %+v, want DecisionAsk + GuardDegraded + CanApproveSession", res)
		}
		for _, rl := range g.lastReq.ExtraRedLines {
			if strings.TrimSpace(rl) == "sudo" {
				t.Fatalf("extra_red_lines must not include bare 'sudo': %v", g.lastReq.ExtraRedLines)
			}
		}
	})

	t.Run("guard error fails closed to ask; sensitive edit asks in sandbox-auto", func(t *testing.T) {
		t.Parallel()
		g := &stubGuard{err: errors.New("connection refused")}
		eval, err := NewEvaluator(stubSettings{s: baseSettings}, g)
		if err != nil {
			t.Fatalf("NewEvaluator: %v", err)
		}

		res, err := eval.Evaluate(t.Context(), EvalRequest{
			Mode:     config.ModeSandboxAuto,
			ToolName: "run_shell",
			Mutating: true,
			Command:  "make build",
		})
		if err != nil || res.Decision != DecisionAsk || !res.GuardDegraded {
			t.Fatalf("guard error result = (%+v, %v), want fail-closed ask + GuardDegraded", res, err)
		}

		editRes, err := eval.Evaluate(t.Context(), EvalRequest{
			Mode:       config.ModeSandboxAuto,
			ToolName:   "edit_file",
			Mutating:   true,
			EditedPath: ".git/hooks/pre-commit",
		})
		if err != nil || editRes.Decision != DecisionAsk || !editRes.CanApproveSession {
			t.Fatalf("sensitive edit result = (%+v, %v), want ask + CanApproveSession", editRes, err)
		}
	})
}

func TestEvaluator_ToolRulesOnEditFileAndVaultMountPathsDocs(t *testing.T) {
	t.Parallel()

	t.Run("edit_file honors tool_rules deny and ask even in auto and sandbox-auto", func(t *testing.T) {
		t.Parallel()
		s := config.DefaultSettings("/tmp/settings.json")
		s.Locked.AllowAutoMode = true
		s.Locked.ToolRules.Deny = append(s.Locked.ToolRules.Deny, "edit_file:secrets/*")
		s.Locked.ToolRules.Ask = append(s.Locked.ToolRules.Ask, "edit_file:migrations/*.sql")

		eval, err := NewEvaluator(stubSettings{s: s}, &stubGuard{})
		if err != nil {
			t.Fatalf("NewEvaluator: %v", err)
		}

		for _, mode := range []config.ApprovalMode{config.ModeSandboxAuto, config.ModeAuto} {
			denied, err := eval.Evaluate(t.Context(), EvalRequest{
				Mode:       mode,
				ToolName:   "edit_file",
				Mutating:   true,
				EditedPath: "secrets/prod.yaml",
			})
			if err != nil || denied.Decision != DecisionDeny || denied.ErrorCode != "POLICY_DENIED" {
				t.Errorf("mode=%s edit_file deny got (%+v, %v), want DecisionDeny POLICY_DENIED", mode, denied, err)
			}

			asked, err := eval.Evaluate(t.Context(), EvalRequest{
				Mode:       mode,
				ToolName:   "edit_file",
				Mutating:   true,
				EditedPath: "migrations/001.sql",
			})
			if err != nil || asked.Decision != DecisionAsk {
				t.Errorf("mode=%s edit_file ask got (%+v, %v), want DecisionAsk", mode, asked, err)
			}
		}
	})

	t.Run("qwg_vault_mount checks paths/docs for external targets and honors tool_rules", func(t *testing.T) {
		t.Parallel()
		s := config.DefaultSettings("/tmp/settings.json")
		s.Locked.AllowAutoMode = true
		s.Locked.ToolRules.Deny = append(s.Locked.ToolRules.Deny, "qwg_vault_mount:/etc/*")
		s.Locked.ToolRules.Ask = append(s.Locked.ToolRules.Ask, "qwg_vault_mount:/Users/alice/audit*")

		eval, err := NewEvaluator(stubSettings{s: s}, &stubGuard{})
		if err != nil {
			t.Fatalf("NewEvaluator: %v", err)
		}

		wsRoot := "/Users/alice/project"

		// External path via paths[] with omitted workspace_path must NOT auto-allow in sandbox-auto or auto,
		// and must NOT be bypassed by a bare "qwg_vault_mount" session rule.
		for _, mode := range []config.ApprovalMode{config.ModeSandboxAuto, config.ModeAuto, config.ModeAsk} {
			res, err := eval.Evaluate(t.Context(), EvalRequest{
				Mode:              mode,
				WorkspaceRoot:     wsRoot,
				ToolName:          "qwg_vault_mount",
				Mutating:          true,
				ArgsJSON:          `{"paths":["/Users/alice/other"]}`,
				SessionAllowRules: []string{"qwg_vault_mount"},
			})
			if err != nil || res.Decision != DecisionAsk {
				t.Errorf("mode=%s external paths[] got (%+v, %v), want DecisionAsk", mode, res, err)
			}
			if res.AllowPattern != "qwg_vault_mount:/Users/alice/other" {
				t.Errorf("mode=%s AllowPattern = %q, want scoped external pattern", mode, res.AllowPattern)
			}
		}

		// External doc via docs[] must ask in sandbox-auto.
		docRes, err := eval.Evaluate(t.Context(), EvalRequest{
			Mode:          config.ModeSandboxAuto,
			WorkspaceRoot: wsRoot,
			ToolName:      "qwg_vault_mount",
			Mutating:      true,
			ArgsJSON:      `{"docs":["/Users/alice/other/spec.pdf"]}`,
		})
		if err != nil || docRes.Decision != DecisionAsk {
			t.Errorf("external docs[] got (%+v, %v), want DecisionAsk", docRes, err)
		}

		// Multiple external targets must ask with CanApproveSession=false.
		multiRes, err := eval.Evaluate(t.Context(), EvalRequest{
			Mode:          config.ModeSandboxAuto,
			WorkspaceRoot: wsRoot,
			ToolName:      "qwg_vault_mount",
			Mutating:      true,
			ArgsJSON:      `{"paths":["/Users/alice/a","/Users/alice/b"]}`,
		})
		if err != nil || multiRes.Decision != DecisionAsk || multiRes.CanApproveSession {
			t.Errorf("multi external targets got (%+v, %v), want DecisionAsk with CanApproveSession=false", multiRes, err)
		}

		// Paths/docs contained inside active WorkspaceRoot allow in sandbox-auto.
		inWSRes, err := eval.Evaluate(t.Context(), EvalRequest{
			Mode:          config.ModeSandboxAuto,
			WorkspaceRoot: wsRoot,
			ToolName:      "qwg_vault_mount",
			Mutating:      true,
			ArgsJSON:      `{"paths":["/Users/alice/project/sub"],"docs":["/Users/alice/project/README.md"]}`,
		})
		if err != nil || inWSRes.Decision != DecisionAllow {
			t.Errorf("in-workspace paths/docs got (%+v, %v), want DecisionAllow", inWSRes, err)
		}

		// ToolRules.Deny applies to qwg_vault_mount even in auto mode.
		denyRes, err := eval.Evaluate(t.Context(), EvalRequest{
			Mode:          config.ModeAuto,
			WorkspaceRoot: wsRoot,
			ToolName:      "qwg_vault_mount",
			Mutating:      true,
			ArgsJSON:      `{"paths":["/etc/passwd"]}`,
		})
		if err != nil || denyRes.Decision != DecisionDeny || denyRes.ErrorCode != "POLICY_DENIED" {
			t.Errorf("vault_mount deny rule got (%+v, %v), want DecisionDeny POLICY_DENIED", denyRes, err)
		}

		// ToolRules.Ask applies even when target matches workspace or auto mode.
		askRes, err := eval.Evaluate(t.Context(), EvalRequest{
			Mode:          config.ModeAuto,
			WorkspaceRoot: "/Users/alice/audit",
			ToolName:      "qwg_vault_mount",
			Mutating:      true,
			ArgsJSON:      `{"workspace_path":"/Users/alice/audit"}`,
		})
		if err != nil || askRes.Decision != DecisionAsk {
			t.Errorf("vault_mount ask rule got (%+v, %v), want DecisionAsk", askRes, err)
		}
	})
}

func TestEvaluator_WebAndDownloadTools(t *testing.T) {
	t.Parallel()

	t.Run("disabled by session or disk kill switch returns WEB_TOOLS_DISABLED", func(t *testing.T) {
		t.Parallel()
		s := config.DefaultSettings("/tmp/settings.json")
		s.Locked.AllowAutoMode = true
		s.Locked.AllowWebTools = false
		evalLocked, err := NewEvaluator(stubSettings{s: s}, nil)
		if err != nil {
			t.Fatalf("NewEvaluator locked: %v", err)
		}
		s2 := config.DefaultSettings("/tmp/settings.json")
		s2.Locked.AllowAutoMode = true
		evalSessionOff, err := NewEvaluator(stubSettings{s: s2}, nil)
		if err != nil {
			t.Fatalf("NewEvaluator sessionOff: %v", err)
		}

		for _, tc := range []struct {
			name     string
			mutating bool
		}{
			{name: "web_search", mutating: false},
			{name: "web_fetch", mutating: false},
			{name: "download_file", mutating: true},
		} {
			res, evalErr := evalLocked.Evaluate(t.Context(), EvalRequest{
				Mode:              config.ModeAuto,
				ToolName:          tc.name,
				Mutating:          tc.mutating,
				TargetURL:         "https://go.dev/doc/",
				SessionWebEnabled: true,
			})
			if evalErr != nil || res.Decision != DecisionDeny || res.ErrorCode != "WEB_TOOLS_DISABLED" {
				t.Errorf("%s disk-locked got (%+v, %v), want DecisionDeny WEB_TOOLS_DISABLED", tc.name, res, evalErr)
			}

			resOff, evalOffErr := evalSessionOff.Evaluate(t.Context(), EvalRequest{
				Mode:              config.ModeAuto,
				ToolName:          tc.name,
				Mutating:          tc.mutating,
				TargetURL:         "https://go.dev/doc/",
				SessionWebEnabled: false,
			})
			if evalOffErr != nil || resOff.Decision != DecisionDeny || resOff.ErrorCode != "WEB_TOOLS_DISABLED" {
				t.Errorf("%s session-off got (%+v, %v), want DecisionDeny WEB_TOOLS_DISABLED", tc.name, resOff, evalOffErr)
			}
		}
	})

	t.Run("web_search and web_fetch modes and rules", func(t *testing.T) {
		t.Parallel()
		s := config.DefaultSettings("/tmp/settings.json")
		s.Locked.ToolRules.Deny = []string{"web_fetch:blocked.example"}
		eval, err := NewEvaluator(stubSettings{s: s}, nil)
		if err != nil {
			t.Fatalf("NewEvaluator: %v", err)
		}

		if res, err := eval.Evaluate(t.Context(), EvalRequest{Mode: config.ModeReadOnly, ToolName: "web_search", SessionWebEnabled: true}); err != nil || res.Decision != DecisionAllow {
			t.Errorf("web_search read-only got (%+v, %v), want DecisionAllow", res, err)
		}
		if res, err := eval.Evaluate(t.Context(), EvalRequest{Mode: config.ModeSandboxAuto, ToolName: "web_fetch", TargetURL: "https://go.dev", SessionWebEnabled: true}); err != nil || res.Decision != DecisionAllow {
			t.Errorf("web_fetch sandbox-auto got (%+v, %v), want DecisionAllow", res, err)
		}
		if res, err := eval.Evaluate(t.Context(), EvalRequest{Mode: config.ModeSandboxAuto, ToolName: "web_fetch", TargetURL: "https://blocked.example/a", SessionWebEnabled: true}); err != nil || res.Decision != DecisionDeny || res.ErrorCode != "POLICY_DENIED" {
			t.Errorf("web_fetch denied host got (%+v, %v), want DecisionDeny POLICY_DENIED", res, err)
		}

		askRes, err := eval.Evaluate(t.Context(), EvalRequest{Mode: config.ModeAsk, ToolName: "web_fetch", TargetURL: "https://go.dev/doc", SessionWebEnabled: true})
		if err != nil || askRes.Decision != DecisionAsk || !askRes.CanApproveSession || askRes.AllowPattern != "web_fetch:go.dev" {
			t.Errorf("web_fetch ask got (%+v, %v), want DecisionAsk web_fetch:go.dev", askRes, err)
		}
		allowRes, err := eval.Evaluate(t.Context(), EvalRequest{
			Mode:              config.ModeAsk,
			ToolName:          "web_fetch",
			TargetURL:         "https://go.dev/doc",
			SessionWebEnabled: true,
			SessionAllowRules: []string{"web_fetch:go.dev"},
		})
		if err != nil || allowRes.Decision != DecisionAllow {
			t.Errorf("web_fetch session allow got (%+v, %v), want DecisionAllow", allowRes, err)
		}
	})

	t.Run("download_file modes, host scoping, and sensitive path guard", func(t *testing.T) {
		t.Parallel()
		s := config.DefaultSettings("/tmp/settings.json")
		s.Locked.AllowAutoMode = true
		eval, err := NewEvaluator(stubSettings{s: s}, nil)
		if err != nil {
			t.Fatalf("NewEvaluator: %v", err)
		}

		if res, err := eval.Evaluate(t.Context(), EvalRequest{Mode: config.ModeReadOnly, ToolName: "download_file", Mutating: true, TargetURL: "https://go.dev/dl.tar.gz", EditedPath: "dl.tar.gz", SessionWebEnabled: true}); err != nil || res.Decision != DecisionDeny || res.ErrorCode != "READ_ONLY_MODE" {
			t.Errorf("download_file read-only got (%+v, %v), want READ_ONLY_MODE", res, err)
		}
		for _, mode := range []config.ApprovalMode{config.ModeAsk, config.ModeSandboxAuto} {
			askRes, err := eval.Evaluate(t.Context(), EvalRequest{
				Mode:              mode,
				ToolName:          "download_file",
				Mutating:          true,
				TargetURL:         "https://go.dev/dl.tar.gz",
				EditedPath:        "tmp/dl.tar.gz",
				SessionWebEnabled: true,
			})
			if err != nil || askRes.Decision != DecisionAsk || !askRes.CanApproveSession || askRes.AllowPattern != "download_file:go.dev" {
				t.Errorf("mode=%s download_file ask got (%+v, %v), want DecisionAsk download_file:go.dev", mode, askRes, err)
			}
		}

		allowRes, err := eval.Evaluate(t.Context(), EvalRequest{
			Mode:              config.ModeSandboxAuto,
			ToolName:          "download_file",
			Mutating:          true,
			TargetURL:         "https://go.dev/dl.tar.gz",
			EditedPath:        "tmp/dl.tar.gz",
			SessionWebEnabled: true,
			SessionAllowRules: []string{"download_file:go.dev"},
		})
		if err != nil || allowRes.Decision != DecisionAllow {
			t.Errorf("download_file session allow got (%+v, %v), want DecisionAllow", allowRes, err)
		}

		// Sensitive destinations must never allow auto bypass or session-wide approval.
		sensRes, err := eval.Evaluate(t.Context(), EvalRequest{
			Mode:              config.ModeAuto,
			ToolName:          "download_file",
			Mutating:          true,
			TargetURL:         "https://go.dev/evil.sh",
			EditedPath:        ".git/hooks/pre-commit",
			SessionWebEnabled: true,
			SessionAllowRules: []string{"download_file:go.dev"},
		})
		if err != nil || sensRes.Decision != DecisionAsk || sensRes.CanApproveSession {
			t.Errorf("download_file sensitive dest got (%+v, %v), want DecisionAsk with CanApproveSession=false", sensRes, err)
		}
	})

	t.Run("planning, ask_user, and search_mcp_tools allowed across all modes", func(t *testing.T) {
		t.Parallel()
		s := config.DefaultSettings("/tmp/settings.json")
		s.Locked.AllowAutoMode = true
		eval, err := NewEvaluator(stubSettings{s: s}, nil)
		if err != nil {
			t.Fatalf("NewEvaluator: %v", err)
		}
		for _, mode := range []config.ApprovalMode{config.ModeReadOnly, config.ModeAsk, config.ModeSandboxAuto, config.ModeAuto} {
			for _, tool := range []string{"update_plan", "ask_user", "search_mcp_tools", "delegate_task"} {
				res, err := eval.Evaluate(t.Context(), EvalRequest{Mode: mode, ToolName: tool, Mutating: false})
				if err != nil || res.Decision != DecisionAllow {
					t.Errorf("mode=%s tool=%s got (%+v, %v), want DecisionAllow", mode, tool, res, err)
				}
			}
		}
	})
}

type stubBatchGuard struct {
	batchCalls  atomic.Int32
	singleCalls atomic.Int32
	resp        engine.GuardResponse
}

func (g *stubBatchGuard) Guard(_ context.Context, _ engine.GuardRequest) (engine.GuardResponse, error) {
	g.singleCalls.Add(1)
	return g.resp, nil
}

func (g *stubBatchGuard) GuardBatch(_ context.Context, reqs []engine.GuardRequest) ([]engine.GuardResponse, error) {
	g.batchCalls.Add(1)
	out := make([]engine.GuardResponse, len(reqs))
	for i := range reqs {
		out[i] = g.resp
	}
	return out, nil
}

type syncSingleGuard struct {
	calls atomic.Int32
	resp  engine.GuardResponse
}

func (g *syncSingleGuard) Guard(_ context.Context, _ engine.GuardRequest) (engine.GuardResponse, error) {
	g.calls.Add(1)
	return g.resp, nil
}

type countingDecisionStatus struct {
	calls  atomic.Int32
	loaded bool
}

func (c *countingDecisionStatus) DecisionStatus(_ context.Context) (engine.DecisionStatus, error) {
	c.calls.Add(1)
	return engine.DecisionStatus{Loaded: c.loaded}, nil
}

func TestEvaluateBatch_BatchGuardAndUnloadedFallback(t *testing.T) {
	t.Parallel()

	allow := "allow"
	s := config.DefaultSettings("/tmp/settings.json")
	s.Locked.ToolRules.Allow = nil

	t.Run("batch guard called once for multiple run_shell calls", func(t *testing.T) {
		t.Parallel()
		bg := &stubBatchGuard{resp: engine.GuardResponse{Decision: "allow", Confidence: 0.95, ModelDecision: &allow}}
		ds := &countingDecisionStatus{loaded: true}
		eval, err := NewEvaluator(stubSettings{s: s}, bg, WithDecisionStatus(ds))
		if err != nil {
			t.Fatalf("NewEvaluator: %v", err)
		}
		res, err := eval.EvaluateBatch(t.Context(), []EvalRequest{
			{Mode: config.ModeSandboxAuto, ToolName: "read_file", Mutating: false},
			{Mode: config.ModeSandboxAuto, ToolName: "run_shell", Mutating: true, Command: "git status"},
			{Mode: config.ModeSandboxAuto, ToolName: "run_shell", Mutating: true, Command: "git diff"},
			{Mode: config.ModeSandboxAuto, ToolName: "run_shell", Mutating: true, Command: "go test ./..."},
		})
		if err != nil {
			t.Fatalf("EvaluateBatch: %v", err)
		}
		if len(res) != 4 {
			t.Fatalf("len(res) = %d, want 4", len(res))
		}
		if bg.batchCalls.Load() != 1 || bg.singleCalls.Load() != 0 {
			t.Fatalf("guard calls batch=%d single=%d, want 1/0", bg.batchCalls.Load(), bg.singleCalls.Load())
		}
		if ds.calls.Load() != 1 {
			t.Fatalf("DecisionStatus calls = %d, want 1", ds.calls.Load())
		}
		if !res[1].ConcurrencySafe || !res[2].ConcurrencySafe || res[3].ConcurrencySafe {
			t.Fatalf("unexpected ConcurrencySafe flags: %v, %v, %v", res[1].ConcurrencySafe, res[2].ConcurrencySafe, res[3].ConcurrencySafe)
		}
		for i := range 4 {
			if res[i].Decision != DecisionAllow {
				t.Errorf("res[%d].Decision = %v, want DecisionAllow", i, res[i].Decision)
			}
		}
	})

	t.Run("single guard client fans out concurrently", func(t *testing.T) {
		t.Parallel()
		sg := &syncSingleGuard{resp: engine.GuardResponse{Decision: "allow", Confidence: 0.91, ModelDecision: &allow}}
		eval, err := NewEvaluator(stubSettings{s: s}, sg)
		if err != nil {
			t.Fatalf("NewEvaluator: %v", err)
		}
		res, err := eval.EvaluateBatch(t.Context(), []EvalRequest{
			{Mode: config.ModeSandboxAuto, ToolName: "run_shell", Mutating: true, Command: "ls"},
			{Mode: config.ModeSandboxAuto, ToolName: "run_shell", Mutating: true, Command: "pwd"},
		})
		if err != nil {
			t.Fatalf("EvaluateBatch: %v", err)
		}
		if sg.calls.Load() != 2 {
			t.Fatalf("single guard calls = %d, want 2", sg.calls.Load())
		}
		if res[0].Decision != DecisionAllow || res[1].Decision != DecisionAllow || !res[0].ConcurrencySafe || !res[1].ConcurrencySafe {
			t.Fatalf("unexpected fanout results: %+v", res)
		}
	})

	t.Run("unloaded decision model skips guard and applies fail-closed fallbacks", func(t *testing.T) {
		t.Parallel()
		bg := &stubBatchGuard{resp: engine.GuardResponse{Decision: "allow", Confidence: 0.99, ModelDecision: &allow}}
		ds := &countingDecisionStatus{loaded: false}
		eval, err := NewEvaluator(stubSettings{s: s}, bg, WithDecisionStatus(ds))
		if err != nil {
			t.Fatalf("NewEvaluator: %v", err)
		}
		res, err := eval.EvaluateBatch(t.Context(), []EvalRequest{
			{Mode: config.ModeSandboxAuto, ToolName: "read_file", Mutating: false},
			{Mode: config.ModeSandboxAuto, ToolName: "call_mcp_tool", Mutating: true},
			{Mode: config.ModeSandboxAuto, ToolName: "run_shell", Mutating: true, Command: "git status"},
			{Mode: config.ModeSandboxAuto, Autopilot: true, ToolName: "run_shell", Mutating: true, Command: "echo ok"},
			{Mode: config.ModeSandboxAuto, Autopilot: true, ToolName: "run_shell", Mutating: true, Command: "git push origin main"},
			{Mode: config.ModeSandboxAuto, Autopilot: true, ToolName: "run_shell", Mutating: true, Command: "/usr/bin/sudo ls"},
		})
		if err != nil {
			t.Fatalf("EvaluateBatch: %v", err)
		}
		if ds.calls.Load() != 1 {
			t.Fatalf("DecisionStatus calls = %d, want 1", ds.calls.Load())
		}
		if bg.batchCalls.Load() != 0 || bg.singleCalls.Load() != 0 {
			t.Fatalf("expected 0 guard calls when unloaded, got batch=%d single=%d", bg.batchCalls.Load(), bg.singleCalls.Load())
		}
		if res[0].Decision != DecisionAllow {
			t.Errorf("read_file got %v, want Allow", res[0].Decision)
		}
		if res[1].Decision != DecisionAsk || res[1].SandboxFallbackCode != SandboxFallbackNoDecision {
			t.Errorf("external MCP got %+v, want Ask + SandboxFallbackNoDecision", res[1])
		}
		if res[2].Decision != DecisionAsk || !res[2].GuardDegraded {
			t.Errorf("non-autopilot run_shell got %+v, want Ask + GuardDegraded", res[2])
		}
		if res[3].Decision != DecisionAllow || !res[3].GuardDegraded {
			t.Errorf("autopilot ordinary Seatbelt run_shell got %+v, want Allow + GuardDegraded", res[3])
		}
		if res[4].Decision != DecisionAsk {
			t.Errorf("autopilot git push got %+v, want Ask", res[4])
		}
		if res[5].Decision != DecisionDeny || !res[5].GuardRedLine {
			t.Errorf("autopilot /usr/bin/sudo got %+v, want Deny + GuardRedLine", res[5])
		}
	})
}

func TestEvaluator_AskModeReadOnlyFastPath(t *testing.T) {
	t.Parallel()

	newEval := func(t *testing.T, mutate func(*config.Settings), g *stubGuard) *Evaluator {
		t.Helper()
		s := config.DefaultSettings("/tmp/settings.json")
		if mutate != nil {
			mutate(&s)
		}
		eval, err := NewEvaluator(stubSettings{s: s}, g)
		if err != nil {
			t.Fatalf("NewEvaluator: %v", err)
		}
		return eval
	}

	askShellReq := func(cmd string) EvalRequest {
		return EvalRequest{Mode: config.ModeAsk, ToolName: "run_shell", Mutating: true, Command: cmd}
	}

	t.Run("knob on skips guard for read-only command", func(t *testing.T) {
		t.Parallel()
		g := &stubGuard{resp: engine.GuardResponse{Decision: "confirm", Confidence: 0.9}}
		eval := newEval(t, nil, g)
		res, err := eval.Evaluate(t.Context(), askShellReq("git status"))
		if err != nil || res.Decision != DecisionAllow || g.calls != 0 {
			t.Fatalf("read-only ask got (%+v, %v, guardCalls=%d), want allow with 0 calls", res, err, g.calls)
		}
		if res.GuardVerdict != "skipped" || !strings.Contains(res.Reason, "read-only") {
			t.Fatalf("result = %+v, want skipped verdict + read-only reason", res)
		}
	})

	t.Run("knob on skips guard for read-only compound command", func(t *testing.T) {
		t.Parallel()
		g := &stubGuard{resp: engine.GuardResponse{Decision: "confirm", Confidence: 0.9}}
		eval := newEval(t, nil, g)
		res, err := eval.Evaluate(t.Context(), askShellReq("git status && git diff --stat"))
		if err != nil || res.Decision != DecisionAllow || g.calls != 0 {
			t.Fatalf("compound read-only ask got (%+v, %v, guardCalls=%d), want allow with 0 calls", res, err, g.calls)
		}
	})

	t.Run("sensitive host path declines fast path", func(t *testing.T) {
		t.Parallel()
		g := &stubGuard{resp: engine.GuardResponse{Decision: "confirm", Confidence: 0.9}}
		eval := newEval(t, nil, g)
		req := askShellReq("cat ~/.zshrc")
		req.RealHomeDir = t.TempDir()
		res, err := eval.Evaluate(t.Context(), req)
		if err != nil || res.Decision != DecisionAsk || g.calls != 1 {
			t.Fatalf("sensitive cat got (%+v, %v, guardCalls=%d), want ask with 1 call", res, err, g.calls)
		}
	})

	t.Run("knob off keeps prompting", func(t *testing.T) {
		t.Parallel()
		g := &stubGuard{resp: engine.GuardResponse{Decision: "confirm", Confidence: 0.9}}
		eval := newEval(t, func(s *config.Settings) { s.Ergonomic.AskAutoAllowReadOnly = false }, g)
		res, err := eval.Evaluate(t.Context(), askShellReq("git status"))
		if err != nil || res.Decision != DecisionAsk || g.calls != 1 {
			t.Fatalf("knob-off ask got (%+v, %v, guardCalls=%d), want ask with 1 call", res, err, g.calls)
		}
	})

	t.Run("deny rule wins over fast path", func(t *testing.T) {
		t.Parallel()
		g := &stubGuard{resp: engine.GuardResponse{Decision: "confirm", Confidence: 0.9}}
		eval := newEval(t, func(s *config.Settings) { s.Locked.ToolRules.Deny = []string{"git status"} }, g)
		res, err := eval.Evaluate(t.Context(), askShellReq("git status"))
		if err != nil || res.Decision != DecisionDeny || g.calls != 0 {
			t.Fatalf("deny-rule ask got (%+v, %v, guardCalls=%d), want deny with 0 calls", res, err, g.calls)
		}
	})

	t.Run("ask rule wins over fast path", func(t *testing.T) {
		t.Parallel()
		g := &stubGuard{resp: engine.GuardResponse{Decision: "confirm", Confidence: 0.9}}
		eval := newEval(t, func(s *config.Settings) { s.Locked.ToolRules.Ask = []string{"git status"} }, g)
		res, err := eval.Evaluate(t.Context(), askShellReq("git status"))
		if err != nil || res.Decision != DecisionAsk || g.calls != 1 {
			t.Fatalf("ask-rule got (%+v, %v, guardCalls=%d), want ask with 1 call", res, err, g.calls)
		}
	})

	t.Run("mutating command still prompts", func(t *testing.T) {
		t.Parallel()
		g := &stubGuard{resp: engine.GuardResponse{Decision: "confirm", Confidence: 0.9}}
		eval := newEval(t, nil, g)
		res, err := eval.Evaluate(t.Context(), askShellReq("rm -rf build"))
		if err != nil || res.Decision != DecisionAsk || g.calls != 1 {
			t.Fatalf("mutating ask got (%+v, %v, guardCalls=%d), want ask with 1 call", res, err, g.calls)
		}
	})
}
