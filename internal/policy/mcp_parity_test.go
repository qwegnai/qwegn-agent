package policy

import (
	"context"
	"strings"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
)

// capturingDecisionClient records DecisionRequests so tests can assert the
// resolved server/tool identity reaches the screening state (spec 04 §5).
type capturingDecisionClient struct {
	choice string
	conf   float64
	calls  int
	reqs   []engine.DecisionRequest
}

func (c *capturingDecisionClient) Decide(_ context.Context, req engine.DecisionRequest) (engine.DecisionResponse, error) {
	c.calls++
	c.reqs = append(c.reqs, req)
	choice := c.choice
	return engine.DecisionResponse{
		Answers: []engine.DecisionAnswer{{
			Name:       HostModeScopeDecisionLabel,
			Kind:       "choice",
			Choice:     &choice,
			Confidence: c.conf,
		}},
	}, nil
}

func TestUnwrapMCPToolName_BridgeEnvelopeVariants(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		toolName string
		argsJSON string
		want     string
	}{
		{"server_name/tool_name envelope", "call_mcp_tool", `{"server_name":"cua","tool_name":"list_windows","arguments":{}}`, "list_windows"},
		{"legacy server/tool envelope", "call_mcp_tool", `{"server":"chrome-devtools","tool":"list_pages","arguments":{}}`, "list_pages"},
		{"tool key envelope", "call_mcp_tool", `{"tool":"get_message"}`, "get_message"},
		{"name key envelope", "call_mcp_tool", `{"name":"send_message"}`, "send_message"},
		{"server-prefixed inner tool", "call_mcp_tool", `{"server_name":"cua","tool_name":"cua/get_item"}`, "get_item"},
		{"direct server/tool form", "playwright/click", ``, "click"},
		{"unparseable envelope", "call_mcp_tool", `{`, "call_mcp_tool"},
		{"empty envelope", "call_mcp_tool", ``, "call_mcp_tool"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := unwrapMCPToolName(tc.toolName, tc.argsJSON); got != tc.want {
				t.Fatalf("unwrapMCPToolName(%q, %q) = %q, want %q", tc.toolName, tc.argsJSON, got, tc.want)
			}
		})
	}
}

func TestMatchHighRiskMCPTollName(t *testing.T) {
	t.Parallel()
	cases := []struct{ tool, want string }{
		{"delete_message", "delete"},
		{"kill_app", "kill"},
		{"send_message", "send"},
		{"git_push_branch", "push"},
		{"deploy_stack", "deploy"},
		{"replay_trajectory", "replay"},
		{"get_config", ""},
		{"list_windows", ""},
		{"set_config", ""},
		{"type_text", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := matchHighRiskMCPTollName(tc.tool); got != tc.want {
			t.Errorf("matchHighRiskMCPTollName(%q) = %q, want %q", tc.tool, got, tc.want)
		}
	}
}

func TestEvaluate_ReadOnlyInnerMCPSkipsHostRail(t *testing.T) {
	t.Parallel()
	for _, mode := range []config.ApprovalMode{config.ModeAsk, config.ModeSandboxAuto} {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			s := config.DefaultSettings(t.TempDir())
			dc := &stubDecisionClient{choice: "allow", conf: 0.99}
			eval, err := NewEvaluator(stubSettings{s: s}, nil,
				WithDecisionStatus(stubDecisionStatus{loaded: true}), WithDecisionClient(dc))
			if err != nil {
				t.Fatalf("NewEvaluator: %v", err)
			}
			res, err := eval.Evaluate(t.Context(), EvalRequest{
				Mode:     mode,
				ToolName: "call_mcp_tool",
				Mutating: true,
				ArgsJSON: `{"server_name":"cua","tool_name":"get_window_state","arguments":{}}`,
			})
			if err != nil {
				t.Fatalf("Evaluate: %v", err)
			}
			if res.Decision != DecisionAllow {
				t.Fatalf("read-only inner MCP tool must allow without rail, got %+v", res)
			}
			if !strings.Contains(res.Reason, "cua/get_window_state") {
				t.Fatalf("reason must name the resolved inner tool, got %q", res.Reason)
			}
			if dc.calls != 0 {
				t.Fatalf("Decision Model must not be consulted for read-only MCP tools, got %d calls", dc.calls)
			}
		})
	}
}

func TestEvaluate_MutatingInnerMCPRailUsesResolvedLabel(t *testing.T) {
	t.Parallel()
	s := config.DefaultSettings(t.TempDir())
	dc := &capturingDecisionClient{choice: "allow", conf: 0.99}
	eval, err := NewEvaluator(stubSettings{s: s}, nil,
		WithDecisionStatus(stubDecisionStatus{loaded: true}), WithDecisionClient(dc))
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}
	res, err := eval.Evaluate(t.Context(), EvalRequest{
		Mode:     config.ModeAsk,
		ToolName: "call_mcp_tool",
		Mutating: true,
		ArgsJSON: `{"server_name":"cua","tool_name":"type_text","arguments":{"text":"hi"}}`,
	})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if res.Decision != DecisionAllow || dc.calls != 1 {
		t.Fatalf("mutating MCP must screen through the rail exactly once, got (%+v, calls=%d)", res, dc.calls)
	}
	stateAny := dc.reqs[0].State
	state, ok := stateAny.(map[string]any)
	if !ok {
		t.Fatalf("screening state must be map[string]any, got %T", stateAny)
	}
	if state["tool_name"] != "cua/type_text" || state["server"] != "cua" || state["tool"] != "type_text" {
		t.Fatalf("screening state must carry the resolved identity, got %+v", state)
	}
}

func TestEvaluate_MutatingInnerMCPRailDenyNamesInnerTool(t *testing.T) {
	t.Parallel()
	s := config.DefaultSettings(t.TempDir())
	dc := &capturingDecisionClient{choice: "deny", conf: 0.99}
	eval, err := NewEvaluator(stubSettings{s: s}, nil,
		WithDecisionStatus(stubDecisionStatus{loaded: true}), WithDecisionClient(dc))
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}
	res, err := eval.Evaluate(t.Context(), EvalRequest{
		Mode:     config.ModeAsk,
		ToolName: "call_mcp_tool",
		Mutating: true,
		ArgsJSON: `{"server_name":"cua","tool_name":"delete_message","arguments":{}}`,
	})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if res.Decision != DecisionDeny {
		t.Fatalf("rail deny expected, got %+v", res)
	}
	if !strings.Contains(res.Reason, "cua/delete_message") {
		t.Fatalf("deny reason must name the inner tool, got %q", res.Reason)
	}
}

func TestFullAccess_MCPSkipsRailForNonDestructive(t *testing.T) {
	t.Parallel()
	s := fullAccessLockedSettings(t)
	dc := &stubDecisionClient{choice: "allow", conf: 0.99}
	eval, err := NewEvaluator(stubSettings{s: s}, nil,
		WithDecisionStatus(stubDecisionStatus{loaded: true}), WithDecisionClient(dc))
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}
	res, err := eval.Evaluate(t.Context(), EvalRequest{
		Mode:     config.ModeFullAccess,
		ToolName: "call_mcp_tool",
		Mutating: true,
		ArgsJSON: `{"server_name":"cua","tool_name":"set_config","arguments":{}}`,
	})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if res.Decision != DecisionAllow {
		t.Fatalf("full-access non-destructive MCP must allow without rail, got %+v", res)
	}
	if !strings.Contains(res.Reason, "Full Access") {
		t.Fatalf("reason must cite Full Access parity, got %q", res.Reason)
	}
	if dc.calls != 0 {
		t.Fatalf("full-access MCP parity must not call the Decision Model, got %d calls", dc.calls)
	}
}

func TestFullAccess_MCPHighRiskVerbAsksSessionApprovable(t *testing.T) {
	t.Parallel()
	cases := []struct{ tool, server, wantPattern, wantHit string }{
		{"delete_message", "cua", "call_mcp_tool:cua/delete_message", "delete"},
		{"kill_app", "cua", "call_mcp_tool:cua/kill_app", "kill"},
		{"send_message", "mail", "call_mcp_tool:mail/send_message", "send"},
	}
	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			t.Parallel()
			s := fullAccessLockedSettings(t)
			dc := &stubDecisionClient{choice: "allow", conf: 0.99}
			eval, err := NewEvaluator(stubSettings{s: s}, nil,
				WithDecisionStatus(stubDecisionStatus{loaded: true}), WithDecisionClient(dc))
			if err != nil {
				t.Fatalf("NewEvaluator: %v", err)
			}
			res, err := eval.Evaluate(t.Context(), EvalRequest{
				Mode:     config.ModeFullAccess,
				ToolName: "call_mcp_tool",
				Mutating: true,
				ArgsJSON: `{"server_name":"` + tc.server + `","tool_name":"` + tc.tool + `","arguments":{}}`,
			})
			if err != nil {
				t.Fatalf("Evaluate: %v", err)
			}
			if res.Decision != DecisionAsk {
				t.Fatalf("high-risk MCP tool must ask under full access, got %+v", res)
			}
			if !res.CanApproveSession || res.AllowPattern != tc.wantPattern {
				t.Fatalf("card must be session-approvable with pattern %q, got %+v", tc.wantPattern, res)
			}
			if !res.HostApprovalRequired {
				t.Fatalf("full-access MCP card must set HostApprovalRequired, got %+v", res)
			}
			if !strings.Contains(res.Reason, tc.wantHit) {
				t.Fatalf("reason must cite the matched verb %q, got %q", tc.wantHit, res.Reason)
			}
			if dc.calls != 0 {
				t.Fatalf("full-access sniff must never call the Decision Model, got %d calls", dc.calls)
			}
		})
	}
}

func TestFullAccess_MCPUnlockedFallsThroughToRail(t *testing.T) {
	t.Parallel()
	s := config.DefaultSettings(t.TempDir()) // AllowFullAccess=false
	eval, err := NewEvaluator(stubSettings{s: s}, nil, WithDecisionStatus(stubDecisionStatus{loaded: false}))
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}
	res, err := eval.Evaluate(t.Context(), EvalRequest{
		Mode:     config.ModeFullAccess,
		ToolName: "call_mcp_tool",
		Mutating: true,
		ArgsJSON: `{"server_name":"cua","tool_name":"type_text","arguments":{}}`,
	})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if res.Decision != DecisionAsk || res.SandboxFallbackCode != SandboxFallbackNoDecision {
		t.Fatalf("unlocked full-access MCP must fail closed to ask, got %+v", res)
	}
}

func TestFullAccess_MCPHostDiskLockFallsThroughToRail(t *testing.T) {
	t.Parallel()
	s := fullAccessLockedSettings(t)
	s.Locked.AllowUnsandboxedExec = false
	dc := &capturingDecisionClient{choice: "allow", conf: 0.99}
	eval, err := NewEvaluator(stubSettings{s: s}, nil,
		WithDecisionStatus(stubDecisionStatus{loaded: true}), WithDecisionClient(dc))
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}
	res, err := eval.Evaluate(t.Context(), EvalRequest{
		Mode:     config.ModeFullAccess,
		ToolName: "call_mcp_tool",
		Mutating: true,
		ArgsJSON: `{"server_name":"cua","tool_name":"set_config","arguments":{}}`,
	})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if dc.calls != 1 || res.Decision != DecisionAllow {
		t.Fatalf("host disk lock must fall through to the rail, got (%+v, calls=%d)", res, dc.calls)
	}
}

func TestEvaluate_UnattendedReadOnlyMCPSkipsGrant(t *testing.T) {
	t.Parallel()
	s := config.DefaultSettings(t.TempDir())
	eval, err := NewEvaluator(stubSettings{s: s}, nil)
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}
	res, err := eval.Evaluate(t.Context(), EvalRequest{
		Mode:       config.ModeSandboxAuto,
		Unattended: true,
		ToolName:   "call_mcp_tool",
		Mutating:   true,
		ArgsJSON:   `{"server_name":"mail","tool_name":"list_messages"}`,
	})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if res.Decision != DecisionAllow {
		t.Fatalf("unattended read-only MCP must not require a grant, got %+v", res)
	}
	res2, err := eval.Evaluate(t.Context(), EvalRequest{
		Mode:       config.ModeSandboxAuto,
		Unattended: true,
		ToolName:   "call_mcp_tool",
		Mutating:   true,
		ArgsJSON:   `{"server_name":"mail","tool_name":"send_message"}`,
	})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if res2.Decision != DecisionDeny {
		t.Fatalf("unattended mutating MCP without grant must deny, got %+v", res2)
	}
}
