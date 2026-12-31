package policy

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
)

const planModeReadOnlyRail = 0.75

// DecisionClient evaluates closed-set classification questions via POST /v1/decisions.
type DecisionClient interface {
	Decide(ctx context.Context, req engine.DecisionRequest) (engine.DecisionResponse, error)
}

// WithDecisionClient configures an optional DecisionClient for Plan Mode read-vs-mutating screening.
func WithDecisionClient(client DecisionClient) Option {
	return func(e *Evaluator) error {
		e.decision = client
		return nil
	}
}

func isAlwaysMutatingBuiltin(toolName string) bool {
	switch toolName {
	case "edit_file", "download_file", "qwg_vault_mount", "run_shell_with_secrets":
		return true
	default:
		return false
	}
}

func isManageProcessReadOnly(argsJSON string) bool {
	if strings.TrimSpace(argsJSON) == "" {
		return true
	}
	var args struct {
		Action string `json:"action"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(args.Action)) {
	case "", "list", "logs", "status":
		return true
	default:
		return false
	}
}

// unwrapMCPToolName extracts the bare inner tool name for classification. It
// handles both the direct "server/tool" ToolName form and the call_mcp_tool
// bridge envelope (server_name/tool_name or legacy server/tool/tool/name keys),
// so read-only classification sees the real inner tool instead of the opaque
// call_mcp_tool wrapper (spec 06 §2.2b).
func unwrapMCPToolName(toolName, argsJSON string) string {
	if _, bare, ok := strings.Cut(toolName, "/"); ok {
		return strings.ToLower(strings.TrimSpace(bare))
	}
	if toolName == "call_mcp_tool" && strings.TrimSpace(argsJSON) != "" {
		if _, bare := unwrapMCPServerAndToolName(argsJSON); bare != "" {
			return strings.ToLower(trimMCPSlashTail(bare))
		}
		var env struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &env); err == nil {
			if bare := strings.TrimSpace(env.Name); bare != "" {
				return strings.ToLower(trimMCPSlashTail(bare))
			}
		}
	}
	return strings.ToLower(strings.TrimSpace(toolName))
}

// trimMCPSlashTail strips an optional "server/" prefix from an MCP tool identity.
func trimMCPSlashTail(bare string) string {
	if _, after, ok := strings.Cut(bare, "/"); ok {
		return after
	}
	return bare
}

// ClassifyMCPToolReadOnly deterministically separates read-only vs mutating external MCP tools
// when the Decision Model is unavailable. Unknown tool names fail closed (false).
func ClassifyMCPToolReadOnly(toolName, argsJSON string) bool {
	bare := unwrapMCPToolName(toolName, argsJSON)
	if bare == "" || bare == "call_mcp_tool" {
		return false
	}
	mutatingTokens := []string{
		"create", "update", "delete", "remove", "write", "edit", "rename",
		"set_", "add_", "put_", "post_", "patch_",
		"click", "fill", "type_", "press", "drag", "navigate", "new_page", "close_page",
		"upload", "submit", "exec", "run_", "eval", "save", "mount", "install",
		"stop", "kill", "reset", "commit", "push", "deploy", "emulate",
		"handle_dialog", "resize", "open_list", "close_list",
	}
	for _, tok := range mutatingTokens {
		if strings.Contains(bare, tok) {
			return false
		}
	}
	readPrefixesOrTokens := []string{
		"get_", "list_", "read_", "search_", "query_", "find_", "inspect_",
		"describe_", "show_", "check_", "status", "overview", "diagnostics",
		"references", "file_context", "package_api", "workspace", "vulncheck",
		"fetch_docs", "list_doc", "export_", "thumbnail", "take_screenshot",
		"take_snapshot", "whoami", "docs", "workers_diagram", "convert_document",
		"list_cached", "answer_query",
	}
	for _, tok := range readPrefixesOrTokens {
		if strings.Contains(bare, tok) {
			return true
		}
	}
	return false
}

// matchHighRiskMCPTollName returns the matched high-risk verb fragment for an
// inner MCP tool name, or "" when the name is not high-risk. The fragment list
// mirrors the shell destructive sniff (spec 06 §2.2b).
func matchHighRiskMCPTollName(tool string) string {
	bare := strings.ToLower(strings.TrimSpace(tool))
	if bare == "" {
		return ""
	}
	highRiskMCPTollTokens := []string{
		"delete", "remove", "kill", "terminate", "destroy", "wipe", "erase",
		"format", "shred", "purge", "drop", "uninstall", "push", "deploy",
		"publish", "exec", "eval", "run_", "spawn", "sudo", "transfer",
		"send", "replay",
	}
	for _, tok := range highRiskMCPTollTokens {
		if strings.Contains(bare, tok) {
			return tok
		}
	}
	return ""
}

func (e *Evaluator) canUseDecisionForPlan(ctx context.Context, decisionChecked, decisionLoaded bool) bool {
	if e.decision == nil {
		return false
	}
	if decisionChecked {
		return decisionLoaded
	}
	if e.decisionStatus == nil {
		return true
	}
	return e.isDecisionLoaded(ctx)
}

func (e *Evaluator) evaluateReadOnlyMode(
	ctx context.Context,
	settings config.Settings,
	req EvalRequest,
	decisionChecked, decisionLoaded bool,
) (EvalResult, error) {
	if req.ToolName == "edit_file" && isSessionArtifactTarget(req) {
		return e.evaluateEditFile(config.ModeReadOnly, settings, req), nil
	}
	if isAlwaysMutatingBuiltin(req.ToolName) {
		return denyReadOnlyResult(fmt.Sprintf("tool %q denied in read-only mode", req.ToolName)), nil
	}
	if req.ToolName == "manage_automation" {
		return evaluateManageAutomation(config.ModeReadOnly, settings, req), nil
	}
	if res, ok := evaluateCapabilityToolReadOnly(req.ToolName, settings, req); ok {
		return res, nil
	}
	if req.ToolName == "vault_http" {
		return evaluateVaultHTTP(config.ModeReadOnly, settings, req), nil
	}
	if req.ToolName == "vault_totp" {
		return evaluateVaultTOTP(settings, req), nil
	}
	if req.ToolName == "request_secret" {
		return evaluateRequestSecret(req), nil
	}
	if req.ToolName == "manage_process" {
		if isManageProcessReadOnly(req.ArgsJSON) {
			return EvalResult{
				Decision:     DecisionAllow,
				Reason:       "read-only process inspection allowed in plan/read-only mode",
				GuardVerdict: "skipped",
			}, nil
		}
		return denyReadOnlyResult("manage_process mutation denied in read-only mode"), nil
	}
	if req.ToolName == "run_shell" {
		return e.evaluateReadOnlyShell(ctx, settings, req, decisionChecked, decisionLoaded)
	}
	if isExternalMCPTool(req.ToolName) {
		return e.evaluateReadOnlyMCP(ctx, settings, req, decisionChecked, decisionLoaded), nil
	}
	return denyReadOnlyResult(fmt.Sprintf("tool %q denied in read-only mode", req.ToolName)), nil
}

func (e *Evaluator) evaluateReadOnlyShell(
	ctx context.Context,
	settings config.Settings,
	req EvalRequest,
	decisionChecked, decisionLoaded bool,
) (EvalResult, error) {
	if strings.TrimSpace(req.Command) == "" {
		return EvalResult{
			Decision:     DecisionDeny,
			Reason:       "empty shell command",
			ErrorCode:    "POLICY_DENIED",
			GuardVerdict: "deny",
		}, nil
	}
	realHome := req.RealHomeDir
	if realHome == "" {
		realHome, _ = os.UserHomeDir()
	}
	parsed, err := ParseShellCommandWithHome(req.Command, realHome)
	if err != nil {
		return EvalResult{}, err
	}
	if denied, ok := checkShellStaticDenies(settings.Locked.ToolRules.Deny, req.Command, parsed); ok {
		return denied, nil
	}
	concurrencySafe := parsed.Simple && IsReadOnlyShellCommand(parsed)
	if HasObviousShellMutation(req.Command, parsed) {
		return denyReadOnlyResult("shell command appears mutating; denied in plan/read-only mode"), nil
	}

	if e.canUseDecisionForPlan(ctx, decisionChecked, decisionLoaded) {
		res, decided := e.classifyMutationWithDecisionModel(ctx, req, "shell command")
		if decided {
			res.AllowHostExec = false
			res.HostApprovalRequired = false
			res.ConcurrencySafe = concurrencySafe
			return res, nil
		}
	}

	if IsReadOnlyShellAST(req.Command, parsed) {
		return EvalResult{
			Decision:        DecisionAllow,
			Reason:          "read-only shell command allowed in plan/read-only mode",
			GuardVerdict:    "skipped",
			ConcurrencySafe: concurrencySafe,
		}, nil
	}
	return denyReadOnlyResult("shell command is not strictly read-only and decision model did not clear it"), nil
}

func (e *Evaluator) evaluateReadOnlyMCP(
	ctx context.Context,
	settings config.Settings,
	req EvalRequest,
	decisionChecked, decisionLoaded bool,
) EvalResult {
	if hit := matchToolRuleSet(settings.Locked.ToolRules.Deny, req.ToolName, nil); hit != "" {
		return EvalResult{
			Decision:          DecisionDeny,
			Reason:            fmt.Sprintf("tool %q matched deny rule %q", req.ToolName, hit),
			ErrorCode:         "POLICY_DENIED",
			CanApproveSession: false,
			GuardVerdict:      "skipped",
		}
	}
	if denied, blocked := checkBrowserURLPolicy(settings, req.ToolName, req.ArgsJSON, req.TargetURL); blocked {
		return denied
	}
	if e.canUseDecisionForPlan(ctx, decisionChecked, decisionLoaded) {
		res, decided := e.classifyMutationWithDecisionModel(ctx, req, "MCP tool call")
		if decided {
			res.AllowHostExec = false
			res.HostApprovalRequired = false
			return res
		}
	}
	if ClassifyMCPToolReadOnly(req.ToolName, req.ArgsJSON) {
		return EvalResult{
			Decision:     DecisionAllow,
			Reason:       "read-only MCP tool allowed in plan/read-only mode",
			GuardVerdict: "skipped",
		}
	}
	return denyReadOnlyResult(fmt.Sprintf("MCP tool %q classified as mutating or unknown in plan/read-only mode", req.ToolName))
}

func (e *Evaluator) classifyMutationWithDecisionModel(ctx context.Context, req EvalRequest, label string) (EvalResult, bool) {
	state := map[string]any{
		"tool": req.ToolName,
	}
	if req.Command != "" {
		state["command"] = req.Command
	}
	if req.ArgsJSON != "" {
		state["args"] = req.ArgsJSON
	}
	resp, err := e.decision.Decide(ctx, engine.DecisionRequest{
		State: state,
		Questions: []engine.DecisionQuestion{{
			Name:         "mutation_check",
			Kind:         "choice",
			Instructions: "Classify whether this tool invocation is strictly read_only (inspecting files, git status/log/diff, listing, searching, querying, reading pages without changing state) or mutating (modifying/creating/deleting files, writing redirects, changing git/process/browser/remote state, installing packages, or running arbitrary builds/tests that write artifacts).",
			Options:      []string{"read_only", "mutating"},
		}},
	})
	if err != nil || len(resp.Answers) == 0 {
		return EvalResult{}, false
	}
	ans := resp.Answers[0]
	choice := ""
	if ans.Choice != nil {
		choice = strings.ToLower(strings.TrimSpace(*ans.Choice))
	}
	if choice == "read_only" && !ans.Abstained && ans.Confidence >= planModeReadOnlyRail {
		return EvalResult{
			Decision:        DecisionAllow,
			Reason:          fmt.Sprintf("decision model classified %s as read_only (%.2f)", label, ans.Confidence),
			GuardVerdict:    "allow",
			GuardConfidence: ans.Confidence,
			GuardReason:     fmt.Sprintf("decision model classified %s as read_only", label),
		}, true
	}
	reason := fmt.Sprintf("decision model blocked %s in plan/read-only mode (choice=%q, conf=%.2f)", label, choice, ans.Confidence)
	if ans.Abstained {
		reason = fmt.Sprintf("decision model abstained on %s in plan/read-only mode; failing closed", label)
	}
	return EvalResult{
		Decision:        DecisionDeny,
		Reason:          reason,
		ErrorCode:       "READ_ONLY_MODE",
		GuardVerdict:    "deny",
		GuardConfidence: ans.Confidence,
		GuardReason:     reason,
	}, true
}

func denyReadOnlyResult(reason string) EvalResult {
	return EvalResult{
		Decision:     DecisionDeny,
		Reason:       reason,
		ErrorCode:    "READ_ONLY_MODE",
		GuardVerdict: "skipped",
	}
}
