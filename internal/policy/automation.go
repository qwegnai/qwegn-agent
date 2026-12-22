package policy

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/config"
)

const (
	// ErrCodeUnattendedPermissionRequired reports a DecisionAsk blocked during unattended execution.
	ErrCodeUnattendedPermissionRequired = "UNATTENDED_PERMISSION_REQUIRED"
	// ErrCodeUnattendedHostDenied reports an outside-workspace or Host Mode attempt during unattended execution.
	ErrCodeUnattendedHostDenied = "UNATTENDED_HOST_ACCESS_DENIED"
	// MaxPreflightScriptBytes bounds preflight_script length.
	MaxPreflightScriptBytes = 1024
)

func clampUnattendedRequest(req EvalRequest, mode config.ApprovalMode) (EvalRequest, config.ApprovalMode) {
	if !req.Unattended {
		return req, mode
	}
	req.ExecutionScope = config.ScopeSandbox
	if mode == config.ModeReadOnly {
		return req, config.ModeReadOnly
	}
	return req, config.ModeSandboxAuto
}

func finalizeUnattendedDecision(req EvalRequest, res EvalResult) EvalResult {
	if !req.Unattended {
		return res
	}
	res.AllowHostExec = false
	res.HostApprovalRequired = false
	res.FullAccessHostEnv = false
	if res.Decision != DecisionAsk {
		return res
	}
	reason := strings.TrimSpace(res.Reason)
	if res.AllowPattern != "" {
		if reason == "" {
			reason = fmt.Sprintf("unattended automation requires grant %q", res.AllowPattern)
		} else {
			reason = fmt.Sprintf("%s (required grant: %q)", reason, res.AllowPattern)
		}
	} else if reason == "" {
		reason = "unattended automation cannot prompt for interactive approval"
	}
	res.Decision = DecisionDeny
	res.ErrorCode = ErrCodeUnattendedPermissionRequired
	res.Reason = reason
	res.CanApproveSession = false
	return res
}

func isManageAutomationReadOnly(argsJSON string) bool {
	var env struct {
		Action string `json:"action"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &env); err != nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(env.Action)) {
	case "validate", "list", "get":
		return true
	default:
		return false
	}
}

func evaluateManageAutomation(mode config.ApprovalMode, settings config.Settings, req EvalRequest) EvalResult {
	if req.Unattended {
		return EvalResult{
			Decision:     DecisionDeny,
			Reason:       "manage_automation is disabled inside unattended automation runs",
			ErrorCode:    "POLICY_DENIED",
			GuardVerdict: "skipped",
		}
	}
	if hit := matchToolRuleSet(settings.Locked.ToolRules.Deny, "manage_automation", nil); hit != "" {
		return EvalResult{
			Decision:     DecisionDeny,
			Reason:       fmt.Sprintf("manage_automation matched deny rule %q", hit),
			ErrorCode:    "POLICY_DENIED",
			GuardVerdict: "skipped",
		}
	}
	if hit := matchToolRuleSet(settings.Locked.ToolRules.Ask, "manage_automation", nil); hit != "" {
		return EvalResult{
			Decision:     DecisionAsk,
			Reason:       fmt.Sprintf("manage_automation matched ask rule %q", hit),
			GuardVerdict: "skipped",
		}
	}
	if isManageAutomationReadOnly(req.ArgsJSON) {
		return EvalResult{
			Decision:     DecisionAllow,
			Reason:       "read-only automation query allowed",
			GuardVerdict: "skipped",
		}
	}
	if mode == config.ModeReadOnly {
		return denyReadOnlyResult("manage_automation draft mutation denied in read-only mode")
	}
	if mode == config.ModeAsk {
		return EvalResult{
			Decision:     DecisionAsk,
			Reason:       "creating or editing an automation draft requires approval in ask mode",
			GuardVerdict: "skipped",
		}
	}
	return EvalResult{
		Decision:     DecisionAllow,
		Reason:       "automation draft management allowed (always created disabled)",
		GuardVerdict: "skipped",
	}
}

func scopedMCPAllowPattern(toolName, argsJSON string) string {
	if toolName != "call_mcp_tool" {
		return toolName
	}
	server, innerTool := unwrapMCPServerAndToolName(argsJSON)
	if server == "" || innerTool == "" {
		return ""
	}
	return "call_mcp_tool:" + server + "/" + innerTool
}

func unwrapMCPServerAndToolName(argsJSON string) (server, tool string) {
	if strings.TrimSpace(argsJSON) == "" {
		return "", ""
	}
	var env struct {
		ServerName string `json:"server_name"`
		Server     string `json:"server"`
		ToolName   string `json:"tool_name"`
		Tool       string `json:"tool"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &env); err != nil {
		return "", ""
	}
	server = strings.TrimSpace(env.ServerName)
	if server == "" {
		server = strings.TrimSpace(env.Server)
	}
	tool = strings.TrimSpace(env.ToolName)
	if tool == "" {
		tool = strings.TrimSpace(env.Tool)
	}
	return server, tool
}

// ValidatePreflightScript validates an automation preflight shell script against POSIX parsing,
// Tier-1 red-lines, tool_rules.deny, and Tier-2 high-risk/destructive heuristics.
func ValidatePreflightScript(script, realHomeDir string, rules config.ToolRules) error {
	trimmed := strings.TrimSpace(script)
	if trimmed == "" {
		return nil
	}
	if len(trimmed) > MaxPreflightScriptBytes {
		return fmt.Errorf("preflight_script exceeds %d bytes", MaxPreflightScriptBytes)
	}
	parsed, err := ParseShellCommandWithHome(trimmed, realHomeDir)
	if err != nil {
		return fmt.Errorf("invalid preflight_script syntax: %w", err)
	}
	if denied, ok := checkShellStaticDenies(rules.Deny, trimmed, parsed); ok {
		return errors.New(denied.Reason)
	}
	if reason := matchAutopilotHighRiskShell(trimmed, parsed); reason != "" {
		return fmt.Errorf("preflight_script rejected: %s", reason)
	}
	return nil
}

// HasHighRiskShellCommand reports whether cmd contains a Tier-2 high-risk/destructive command.
func HasHighRiskShellCommand(cmd, realHomeDir string) (string, bool) {
	parsed, err := ParseShellCommandWithHome(cmd, realHomeDir)
	if err != nil {
		return "", false
	}
	reason := matchAutopilotHighRiskShell(cmd, parsed)
	return reason, reason != ""
}

// SanitizeHarvestedPattern rejects wildcards, empty patterns, bare call_mcp_tool, Tier-1
// red-lines, and persistence vectors, returning a canonical grant pattern and blast-radius label.
func SanitizeHarvestedPattern(pattern, toolName string) (clean, blastRadius string, ok bool) {
	p := strings.TrimSpace(pattern)
	t := strings.TrimSpace(toolName)
	if !isAllowedPatternSyntax(p, t) {
		return "", "", false
	}
	if blast, matched := classifyHarvestedPattern(p); matched {
		return p, blast, true
	}
	if blast, matched, valid := classifyPrefixedPattern(p); matched {
		if !valid {
			return "", "", false
		}
		return p, blast, true
	}
	return p, "Tool allow rule: " + p, true
}

func isAllowedPatternSyntax(p, t string) bool {
	switch p {
	case "", "*", "/", "shell:*", "mcp:*", "call_mcp_tool", "qwg_vault_mount", "use_secret":
		return false
	}
	if t == "qwg_vault_mount" {
		return false
	}
	if strings.Contains(p, "?") && strings.HasPrefix(p, "secret:") {
		return false
	}
	if strings.Contains(p, "*") && !strings.HasPrefix(p, "web_fetch:") && !strings.HasPrefix(p, "download_file:") {
		return false
	}
	return !isForbiddenPersistencePattern(p)
}

func classifyHarvestedPattern(p string) (string, bool) {
	if p == "edit_file" {
		return "Edits any non-sensitive file in the workspace", true
	}
	if strings.HasPrefix(p, "web_fetch:") || strings.HasPrefix(p, "download_file:") {
		return "Accesses this specific host", true
	}
	if strings.Contains(p, "/") && !strings.HasPrefix(p, "qwegn/") && !strings.HasPrefix(p, "call_mcp_tool:") && !strings.HasPrefix(p, "secret:") {
		return "Calls this external MCP tool with any arguments", true
	}
	return "", false
}

func classifyPrefixedPattern(p string) (blast string, matched, valid bool) {
	if rest, ok := strings.CutPrefix(p, "shell:"); ok {
		if strings.TrimSpace(rest) == "" {
			return "", true, false
		}
		return "Exact simple shell command inside Seatbelt", true, true
	}
	if rest, ok := strings.CutPrefix(p, "call_mcp_tool:"); ok {
		if !strings.Contains(strings.TrimSpace(rest), "/") {
			return "", true, false
		}
		return "Calls this MCP tool with any arguments", true, true
	}
	return classifySecretHarvestPattern(p)
}

func isForbiddenPersistencePattern(p string) bool {
	low := strings.ToLower(p)
	blocked := []string{
		"launchagents", "launchdaemons", "crontab",
		".git/hooks", ".git/config", ".mcp.json",
		"/.qwg", "~/.qwg", "$home/.qwg",
	}
	for _, b := range blocked {
		if strings.Contains(low, b) {
			return true
		}
	}
	return false
}
