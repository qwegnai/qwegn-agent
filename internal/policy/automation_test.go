package policy

import (
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
)

type staticSettingsProvider struct{ s config.Settings }

func (p staticSettingsProvider) Get() config.Settings { return p.s }

func TestUnattendedSandboxSealEvaluateAndBatch(t *testing.T) {
	t.Parallel()
	s := config.DefaultSettings("/tmp/settings.json")
	s.Ergonomic.SandboxEnabled = false // Global host preference must NOT leak into unattended runs.
	s.Locked.AllowUnsandboxedExec = true
	ev, err := NewEvaluator(staticSettingsProvider{s: s}, nil)
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}

	// 1. Outside-workspace read denied in unattended mode.
	extRes, err := ev.Evaluate(t.Context(), EvalRequest{
		Mode:          config.ModeSandboxAuto,
		Unattended:    true,
		WorkspaceRoot: "/tmp/ws",
		ToolName:      "read_file",
		EditedPath:    "/etc/hosts",
	})
	if err != nil || extRes.Decision != DecisionDeny || extRes.AllowHostExec {
		t.Fatalf("expected external file deny, got %+v err=%v", extRes, err)
	}

	// 2. Mutating external call_mcp_tool requires scoped call_mcp_tool:<server>/<tool> grant.
	mcpReq := EvalRequest{
		Mode:       config.ModeSandboxAuto,
		Unattended: true,
		ToolName:   "call_mcp_tool",
		Mutating:   true,
		ArgsJSON:   `{"server_name":"github","tool_name":"create_issue","arguments":{}}`,
	}
	mcpDenied, err := ev.Evaluate(t.Context(), mcpReq)
	if err != nil || mcpDenied.Decision != DecisionDeny || mcpDenied.ErrorCode != ErrCodeUnattendedPermissionRequired {
		t.Fatalf("expected unattended MCP deny, got %+v err=%v", mcpDenied, err)
	}
	mcpReq.SessionAllowRules = []string{"call_mcp_tool:github/create_issue"}
	mcpAllowed, err := ev.Evaluate(t.Context(), mcpReq)
	if err != nil || mcpAllowed.Decision != DecisionAllow || mcpAllowed.AllowHostExec {
		t.Fatalf("expected scoped MCP grant allow, got %+v err=%v", mcpAllowed, err)
	}

	// 3. EvaluateBatch applies identical unattended seal to every element.
	batchRes, err := ev.EvaluateBatch(t.Context(), []EvalRequest{
		{
			Mode:          config.ModeFullAccess,
			Unattended:    true,
			WorkspaceRoot: "/tmp/ws",
			ToolName:      "edit_file",
			Mutating:      true,
			EditedPath:    ".env",
		},
		{
			Mode:          config.ModeSandboxAuto,
			Unattended:    true,
			WorkspaceRoot: "/tmp/ws",
			ToolName:      "manage_automation",
			ArgsJSON:      `{"action":"list"}`,
		},
	})
	if err != nil || len(batchRes) != 2 {
		t.Fatalf("EvaluateBatch err=%v len=%d", err, len(batchRes))
	}
	if batchRes[0].Decision != DecisionDeny || batchRes[0].ErrorCode != ErrCodeUnattendedPermissionRequired || batchRes[0].AllowHostExec {
		t.Fatalf("batch[0] expected unattended deny, got %+v", batchRes[0])
	}
	if batchRes[1].Decision != DecisionDeny {
		t.Fatalf("batch[1] expected manage_automation denied unattended, got %+v", batchRes[1])
	}
}

func TestManageAutomationModePolicyAndSanitizer(t *testing.T) {
	t.Parallel()
	s := config.DefaultSettings("/tmp/settings.json")
	ev, err := NewEvaluator(staticSettingsProvider{s: s}, nil)
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}

	roList, _ := ev.Evaluate(t.Context(), EvalRequest{Mode: config.ModeReadOnly, ToolName: "manage_automation", ArgsJSON: `{"action":"list"}`})
	if roList.Decision != DecisionAllow {
		t.Fatalf("read-only list should allow, got %+v", roList)
	}
	roCreate, _ := ev.Evaluate(t.Context(), EvalRequest{Mode: config.ModeReadOnly, ToolName: "manage_automation", ArgsJSON: `{"action":"create"}`})
	if roCreate.Decision != DecisionDeny {
		t.Fatalf("read-only create should deny, got %+v", roCreate)
	}
	askCreate, _ := ev.Evaluate(t.Context(), EvalRequest{Mode: config.ModeAsk, ToolName: "manage_automation", ArgsJSON: `{"action":"create"}`})
	if askCreate.Decision != DecisionAsk {
		t.Fatalf("ask create should ask, got %+v", askCreate)
	}

	if err := ValidatePreflightScript("git status", "/tmp/home", config.ToolRules{}); err != nil {
		t.Fatalf("expected valid preflight script, got %v", err)
	}
	if err := ValidatePreflightScript("git push origin main", "/tmp/home", config.ToolRules{}); err == nil {
		t.Fatalf("expected git push rejected in preflight script")
	}

	for _, bad := range []string{"", "*", "shell:*", "call_mcp_tool", "shell:cat ~/.qwg/agent/settings.json"} {
		if _, _, ok := SanitizeHarvestedPattern(bad, "run_shell"); ok {
			t.Errorf("expected pattern %q rejected", bad)
		}
	}
	if clean, br, ok := SanitizeHarvestedPattern("call_mcp_tool:github/create_issue", "call_mcp_tool"); !ok || clean == "" || br == "" {
		t.Fatalf("expected scoped MCP pattern accepted, got (%q, %q, %v)", clean, br, ok)
	}
}
