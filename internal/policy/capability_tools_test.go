package policy

import (
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
)

func TestEvaluateManageMCPServersUnattendedDenies(t *testing.T) {
	t.Parallel()
	res := evaluateManageMCPServers(config.ModeSandboxAuto, config.Settings{}, EvalRequest{
		ToolName:   "manage_mcp_servers",
		ArgsJSON:   `{"action":"upsert"}`,
		Unattended: true,
	})
	if res.Decision != DecisionDeny || res.ErrorCode != "POLICY_DENIED" {
		t.Fatalf("unattended upsert = %+v, want deny/POLICY_DENIED", res)
	}
}

func TestEvaluateManageMCPServersReadsAllowedInReadOnlyMode(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"list", "get", "presets", "reconnect"} {
		res := evaluateManageMCPServers(config.ModeReadOnly, config.Settings{}, EvalRequest{
			ToolName: "manage_mcp_servers",
			ArgsJSON: `{"action":"` + action + `"}`,
		})
		if res.Decision != DecisionAllow {
			t.Fatalf("read action %q in read-only mode = %+v, want allow", action, res)
		}
	}
}

func TestEvaluateManageMCPServersMutationsAlwaysAskInInteractiveModes(t *testing.T) {
	t.Parallel()
	for _, mode := range []config.ApprovalMode{config.ModeAsk, config.ModeSandboxAuto, config.ModeFullAccess} {
		for _, args := range []string{
			`{"action":"upsert","server":{"name":"demo","transport":"stdio","command":"npx"}}`,
			`{"action":"enable_preset","preset_id":"playwright"}`,
			`{"action":"set_enabled","name":"demo","enabled":true}`,
			`{"action":"remove","name":"demo"}`,
		} {
			res := evaluateManageMCPServers(mode, config.Settings{}, EvalRequest{ToolName: "manage_mcp_servers", ArgsJSON: args})
			if res.Decision != DecisionAsk {
				t.Fatalf("mode %q args %s = %+v, want ask", mode, args, res)
			}
		}
	}
}

func TestEvaluateManageMCPServersReadOnlyDeniesMutations(t *testing.T) {
	t.Parallel()
	res := evaluateManageMCPServers(config.ModeReadOnly, config.Settings{}, EvalRequest{
		ToolName: "manage_mcp_servers",
		ArgsJSON: `{"action":"remove","name":"demo"}`,
	})
	if res.Decision != DecisionDeny {
		t.Fatalf("read-only remove = %+v, want deny", res)
	}
}

func TestEvaluateManageMCPServersDenyAndAskRules(t *testing.T) {
	t.Parallel()
	settings := config.Settings{Locked: config.LockedSettings{ToolRules: config.ToolRules{
		Deny: []string{"manage_mcp_servers"},
	}}}
	res := evaluateManageMCPServers(config.ModeSandboxAuto, settings, EvalRequest{
		ToolName: "manage_mcp_servers",
		ArgsJSON: `{"action":"list"}`,
	})
	if res.Decision != DecisionDeny {
		t.Fatalf("deny rule hit = %+v, want deny (deny rules win over read actions)", res)
	}

	settings = config.Settings{Locked: config.LockedSettings{ToolRules: config.ToolRules{
		Ask: []string{"manage_mcp_servers"},
	}}}
	res = evaluateManageMCPServers(config.ModeSandboxAuto, settings, EvalRequest{
		ToolName: "manage_mcp_servers",
		ArgsJSON: `{"action":"list"}`,
	})
	if res.Decision != DecisionAsk {
		t.Fatalf("ask rule hit = %+v, want ask", res)
	}
}

func TestEvaluateManageSkillsMatrix(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		args       string
		mode       config.ApprovalMode
		unattended bool
		want       Decision
	}{
		{"list in read-only", `{"action":"list"}`, config.ModeReadOnly, false, DecisionAllow},
		{"read in ask", `{"action":"read","name":"demo"}`, config.ModeAsk, false, DecisionAllow},
		{"create in ask", `{"action":"create","name":"demo","body":"x"}`, config.ModeAsk, false, DecisionAsk},
		{"create in sandbox-auto", `{"action":"create","name":"demo","body":"x"}`, config.ModeSandboxAuto, false, DecisionAllow},
		{"create in full-access", `{"action":"create","name":"demo","body":"x"}`, config.ModeFullAccess, false, DecisionAllow},
		{"promote in ask", `{"action":"promote","name":"demo"}`, config.ModeAsk, false, DecisionAsk},
		{"promote in sandbox-auto", `{"action":"promote","name":"demo"}`, config.ModeSandboxAuto, false, DecisionAsk},
		{"remove global in sandbox-auto", `{"action":"remove","name":"demo","scope":"global"}`, config.ModeSandboxAuto, false, DecisionAsk},
		{"remove project in sandbox-auto", `{"action":"remove","name":"demo"}`, config.ModeSandboxAuto, false, DecisionAllow},
		{"create denied in read-only", `{"action":"create","name":"demo"}`, config.ModeReadOnly, false, DecisionDeny},
		{"promote denied in read-only", `{"action":"promote","name":"demo"}`, config.ModeReadOnly, false, DecisionDeny},
		{"unattended create denied", `{"action":"create","name":"demo"}`, config.ModeSandboxAuto, true, DecisionDeny},
		{"unattended list denied", `{"action":"list"}`, config.ModeSandboxAuto, true, DecisionDeny},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res := evaluateManageSkills(tc.mode, config.Settings{}, EvalRequest{
				ToolName:   "manage_skills",
				ArgsJSON:   tc.args,
				Unattended: tc.unattended,
			})
			if res.Decision != tc.want {
				t.Fatalf("decision = %+v, want %v", res, tc.want)
			}
		})
	}
}
