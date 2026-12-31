package policy

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/config"
)

// Capability tools (spec 09): manage_mcp_servers and manage_skills are post-prefix
// mixed read/mutate tools screened by dedicated evaluators, mirroring manage_automation
// (policy/automation.go). Read-only queries are free in every interactive mode;
// mutations are interactive-root-only and ask-card gated (MCP configuration changes
// are always Ask, mirroring the autopilot ASK tier for persistent external code).

func capabilityEnvelopeAction(argsJSON string) string {
	if strings.TrimSpace(argsJSON) == "" {
		return ""
	}
	var env struct {
		Action string `json:"action"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &env); err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(env.Action))
}

func isManageMCPServersReadOnly(argsJSON string) bool {
	switch capabilityEnvelopeAction(argsJSON) {
	case "list", "get", "presets", "reconnect":
		return true
	default:
		return false
	}
}

func evaluateManageMCPServers(mode config.ApprovalMode, settings config.Settings, req EvalRequest) EvalResult {
	if req.Unattended {
		return EvalResult{
			Decision:     DecisionDeny,
			Reason:       "manage_mcp_servers is disabled inside unattended automation runs",
			ErrorCode:    "POLICY_DENIED",
			GuardVerdict: "skipped",
		}
	}
	if hit := matchToolRuleSet(settings.Locked.ToolRules.Deny, "manage_mcp_servers", nil); hit != "" {
		return EvalResult{
			Decision:     DecisionDeny,
			Reason:       fmt.Sprintf("manage_mcp_servers matched deny rule %q", hit),
			ErrorCode:    "POLICY_DENIED",
			GuardVerdict: "skipped",
		}
	}
	if hit := matchToolRuleSet(settings.Locked.ToolRules.Ask, "manage_mcp_servers", nil); hit != "" {
		return EvalResult{
			Decision:     DecisionAsk,
			Reason:       fmt.Sprintf("manage_mcp_servers matched ask rule %q", hit),
			GuardVerdict: "skipped",
		}
	}
	if isManageMCPServersReadOnly(req.ArgsJSON) {
		return EvalResult{
			Decision:     DecisionAllow,
			Reason:       "MCP catalog query allowed",
			GuardVerdict: "skipped",
		}
	}
	if mode == config.ModeReadOnly {
		return denyReadOnlyResult("manage_mcp_servers mutation denied in read-only mode")
	}
	// Persisting external code (install / enable / remove) is an ASK-tier operation in
	// every interactive mode, including sandbox-auto and full-access (spec 09 §3.1).
	return EvalResult{
		Decision:     DecisionAsk,
		Reason:       "MCP server configuration change requires approval; the card shows the exact config before apply",
		GuardVerdict: "skipped",
	}
}

// evaluateCapabilityToolReadOnly screens manage_mcp_servers/manage_skills inside
// read-only/plan mode, keeping evaluateReadOnlyMode's cyclomatic complexity low.
// ok is false when toolName is not one of the capability tools.
func evaluateCapabilityToolReadOnly(toolName string, settings config.Settings, req EvalRequest) (EvalResult, bool) {
	switch toolName {
	case "manage_mcp_servers":
		return evaluateManageMCPServers(config.ModeReadOnly, settings, req), true
	case "manage_skills":
		return evaluateManageSkills(config.ModeReadOnly, settings, req), true
	default:
		return EvalResult{}, false
	}
}

func isManageSkillsReadOnly(argsJSON string) bool {
	switch capabilityEnvelopeAction(argsJSON) {
	case "list", "read":
		return true
	default:
		return false
	}
}

// isManageSkillsGlobalScope reports whether the action writes outside the workspace
// jail: promote always targets the user-global skill root, and remove targets global
// scope when scope=global.
func isManageSkillsGlobalScope(argsJSON string) bool {
	if strings.TrimSpace(argsJSON) == "" {
		return false
	}
	var env struct {
		Action string `json:"action"`
		Scope  string `json:"scope"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &env); err != nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(env.Action)) {
	case "promote":
		return true
	case "remove":
		return strings.EqualFold(strings.TrimSpace(env.Scope), "global")
	default:
		return false
	}
}

func evaluateManageSkills(mode config.ApprovalMode, settings config.Settings, req EvalRequest) EvalResult {
	if req.Unattended {
		return EvalResult{
			Decision:     DecisionDeny,
			Reason:       "manage_skills is disabled inside unattended automation runs",
			ErrorCode:    "POLICY_DENIED",
			GuardVerdict: "skipped",
		}
	}
	if hit := matchToolRuleSet(settings.Locked.ToolRules.Deny, "manage_skills", nil); hit != "" {
		return EvalResult{
			Decision:     DecisionDeny,
			Reason:       fmt.Sprintf("manage_skills matched deny rule %q", hit),
			ErrorCode:    "POLICY_DENIED",
			GuardVerdict: "skipped",
		}
	}
	if hit := matchToolRuleSet(settings.Locked.ToolRules.Ask, "manage_skills", nil); hit != "" {
		return EvalResult{
			Decision:     DecisionAsk,
			Reason:       fmt.Sprintf("manage_skills matched ask rule %q", hit),
			GuardVerdict: "skipped",
		}
	}
	if isManageSkillsReadOnly(req.ArgsJSON) {
		return EvalResult{
			Decision:     DecisionAllow,
			Reason:       "skill discovery/read query allowed",
			GuardVerdict: "skipped",
		}
	}
	if mode == config.ModeReadOnly {
		return denyReadOnlyResult("manage_skills mutation denied in read-only mode")
	}
	if isManageSkillsGlobalScope(req.ArgsJSON) {
		return EvalResult{
			Decision:     DecisionAsk,
			Reason:       "promoting or removing a user-global skill requires approval",
			GuardVerdict: "skipped",
		}
	}
	if mode == config.ModeAsk {
		return EvalResult{
			Decision:     DecisionAsk,
			Reason:       "composing a project skill requires approval in ask mode",
			GuardVerdict: "skipped",
		}
	}
	return EvalResult{
		Decision:     DecisionAllow,
		Reason:       "project skill authoring allowed (workspace-scoped)",
		GuardVerdict: "skipped",
	}
}
