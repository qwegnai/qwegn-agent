package policy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
)

const defaultGuardActingRail = 0.70

// HostModeScopeDecisionLabel is the closed-set question name used to screen
// outside-workspace file operations through POST /v1/decisions.
const HostModeScopeDecisionLabel = "host_scope_check"

// hostScopeRequested reports whether this evaluation asks for Host Mode, honoring
// both the per-session execution_scope param and the deprecated global
// ergonomic.sandbox_enabled=false alias.
func hostScopeRequested(req EvalRequest, settings config.Settings) bool {
	if req.Unattended {
		return false
	}
	if req.ExecutionScope.IsHost() {
		return true
	}
	return !settings.Ergonomic.SandboxEnabled
}

// hostDiskBlocked reports whether disk policy forbids Host Mode for this request.
func hostDiskBlocked(req EvalRequest, settings config.Settings) bool {
	return hostScopeRequested(req, settings) && !settings.Locked.AllowUnsandboxedExec
}

// Decision represents the outcome of evaluating a tool call against policy and qwg_guard.
type Decision uint8

const (
	DecisionUnknown Decision = iota
	DecisionAllow
	DecisionAsk
	DecisionDeny
)

// SettingsProvider supplies the active immutable Settings snapshot.
type SettingsProvider interface {
	Get() config.Settings
}

// GuardClient invokes Qwegn's POST /v1/cognitive/guard endpoint.
type GuardClient interface {
	Guard(ctx context.Context, req engine.GuardRequest) (engine.GuardResponse, error)
}

// EvalRequest carries all inputs needed to authorize one tool invocation.
type EvalRequest struct {
	SessionID               string
	RootSessionID           string // Top-level interactive session ID for session-scoped Vault secrets.
	Mode                    config.ApprovalMode
	ExecutionScope          config.ExecutionScope // Host Mode posture for this session ("sandbox" default).
	UserGoal                string                // Active turn goal used for intent-vs-action alignment screening.
	AdditionalRoots         []string              // User-attached extra roots readable/writable without leaving Seatbelt.
	WorkspaceRoot           string
	RealHomeDir             string
	ToolName                string
	Mutating                bool
	ArgsJSON                string
	Command                 string // Populated for run_shell.
	EditedPath              string // Clean relative workspace path for edit_file / download_file.
	TargetScope             config.VirtualScope
	TargetURL               string // Target URL for web_fetch / download_file.
	SessionWebEnabled       bool   // True when active session has web tools enabled.
	Autopilot               bool   // True when Autopilot/Goal execution posture is active.
	Unattended              bool   // True for background automation runs (Seatbelt-only, fail-closed on ask).
	PlanMode                bool   // True when read-only Plan Mode is active.
	VaultWorkspacePath      string // Target workspace path for qwg_vault_mount.
	SessionAllowRules       []string
	SessionAllowSubcommands []string              // Subcommand-scoped session allow rules (see MatchSubcommandAllow).
	SecretsMeta             map[string]SecretMeta // Non-secret Vault metadata keyed by NAME.
	BoundSecrets            []string              // Automation-bound secret names (unattended only).
	SessionSecretGrants     []string              // In-RAM session-approved secret names (interactive only).
}

// EvalResult reports the authorization decision, risk/guard telemetry, and approval eligibility.
type EvalResult struct {
	Decision              Decision
	Reason                string
	ErrorCode             string          // "", "GUARD_DENIED", "POLICY_DENIED", "READ_ONLY_MODE"
	CanApproveSession     bool            // True only when !GuardRedLine and edit_file/MCP/AST-simple run_shell.
	AllowPattern          string          // Canonical pattern persisted on approve_session.
	ApprovalScopes        []ApprovalScope // User-selectable session scopes (exact/subcommand) on ask cards.
	AllowHostExec         bool            // True only when the Decision Model cleared the Host Mode rail or the user approved a HOST card.
	HostApprovalRequired  bool            // True when an Approve click must run outside Seatbelt instead of downgrading to Seatbelt.
	FullAccessHostEnv     bool            // True when an unlocked Full Access session executes on Host and should inherit user CLI token env vars.
	SandboxFallbackCode   string          // Non-empty when a host-scope request was overridden back to Seatbelt.
	SandboxFallbackReason string
	GuardVerdict          string // "allow", "confirm", "deny", "skipped"
	GuardConfidence       float64
	GuardReason           string
	GuardRedLine          bool
	GuardDegraded         bool
	ConcurrencySafe       bool // True when a dynamic invocation (e.g. AST-simple read-only run_shell) may run in parallel.
}

// Option configures an Evaluator.
type Option func(*Evaluator) error

// WithDecisionStatus configures a live DecisionStatus probe for out-of-sandbox MCP gating.
func WithDecisionStatus(client DecisionStatusClient) Option {
	return func(e *Evaluator) error {
		e.decisionStatus = client
		return nil
	}
}

// WithActingRail overrides the minimum qwg_guard allow confidence threshold (default 0.70).
func WithActingRail(rail float64) Option {
	return func(e *Evaluator) error {
		if rail <= 0 || rail > 1.0 {
			return errors.New("policy: acting rail must be in (0, 1]")
		}
		e.actingRail = rail
		return nil
	}
}

// Evaluator enforces Deny -> Ask -> Allow across all modes, AST shell globs, and qwg_guard.
type Evaluator struct {
	settings       SettingsProvider
	guard          GuardClient
	decisionStatus DecisionStatusClient
	decision       DecisionClient
	actingRail     float64
}

// NewEvaluator constructs an Evaluator wired to settings and optional guard client.
func NewEvaluator(settings SettingsProvider, guard GuardClient, opts ...Option) (*Evaluator, error) {
	if settings == nil {
		return nil, errors.New("policy: settings provider must not be nil")
	}
	e := &Evaluator{
		settings:   settings,
		guard:      guard,
		actingRail: defaultGuardActingRail,
	}
	for _, opt := range opts {
		if err := opt(e); err != nil {
			return nil, err
		}
	}
	return e, nil
}

// Evaluate authorizes req under Spec 02 §§5.3-5.4.
func (e *Evaluator) Evaluate(ctx context.Context, req EvalRequest) (EvalResult, error) {
	if err := ctx.Err(); err != nil {
		return EvalResult{}, err
	}
	settings := e.settings.Get()
	mode := req.Mode
	if !mode.Valid() {
		mode = settings.Ergonomic.DefaultApprovalMode
	}
	mode = resolveModeWithLocks(mode, settings)
	req, mode = clampUnattendedRequest(req, mode)

	// Host Mode boundary crossings are screened before the read-only-tool fast path so
	// outside-workspace reads and writes always pass the Decision Sidecar. Plan/Read-Only
	// Mode keeps its zero-latency inspection path; the os.Root jail and hard red-lines
	// remain its floor.
	if mode != config.ModeReadOnly {
		if res, handled := e.screenExternalFileTool(ctx, settings, req); handled {
			return finalizeUnattendedDecision(req, res), nil
		}
	}

	if res, handled := evaluatePreModeReadOnly(mode, settings, req); handled {
		return finalizeUnattendedDecision(req, res), nil
	}

	if mode == config.ModeReadOnly {
		res, err := e.evaluateReadOnlyMode(ctx, settings, req, false, false)
		return finalizeUnattendedDecision(req, res), err
	}

	res, err := e.dispatchByTool(ctx, mode, settings, req)
	return finalizeUnattendedDecision(req, res), err
}

func (e *Evaluator) dispatchByTool(ctx context.Context, mode config.ApprovalMode, settings config.Settings, req EvalRequest) (EvalResult, error) {
	switch req.ToolName {
	case "edit_file":
		return e.evaluateEditFile(mode, settings, req), nil
	case "download_file":
		return evaluateDownloadFile(mode, settings, req), nil
	case "qwg_vault_mount":
		return e.evaluateVaultMount(mode, settings, req), nil
	case "request_secret":
		return evaluateRequestSecret(req), nil
	case "vault_http":
		return evaluateVaultHTTP(mode, settings, req), nil
	case "vault_totp":
		return evaluateVaultTOTP(settings, req), nil
	case "run_shell_with_secrets":
		return e.evaluateRunShellWithSecrets(ctx, mode, settings, req)
	case "run_shell":
		return e.evaluateRunShell(ctx, mode, settings, req)
	default:
		return e.evaluateOtherTool(ctx, mode, settings, req), nil
	}
}

// isFileScreenTool reports whether a tool target can leave the workspace jail and
// therefore needs Host Mode screening before execution.
func isFileScreenTool(toolName string) bool {
	switch toolName {
	case "edit_file", "read_file", "search_files", "download_file":
		return true
	default:
		return false
	}
}

// screenExternalFileTool screens any file-tool target that resolves outside the
// workspace and outside every attached additional root. Workspace-internal targets
// keep today's zero-latency path unchanged.
func (e *Evaluator) screenExternalFileTool(ctx context.Context, settings config.Settings, req EvalRequest) (EvalResult, bool) {
	if !isFileScreenTool(req.ToolName) {
		return EvalResult{}, false
	}
	if classifyFileTargetScope(req) != fileTargetExternal {
		return EvalResult{}, false
	}
	if req.Unattended {
		return EvalResult{
			Decision:     DecisionDeny,
			Reason:       "outside-workspace file access is denied inside unattended automation runs",
			ErrorCode:    ErrCodeUnattendedHostDenied,
			GuardVerdict: "deny",
		}, true
	}
	if hostDiskBlocked(req, settings) {
		return EvalResult{
			Decision:              DecisionDeny,
			Reason:                "Host Mode is locked off on disk (locked.allow_unsandboxed_exec=false); external file access is denied.",
			ErrorCode:             config.ErrCodeHostScopeLocked,
			CanApproveSession:     false,
			GuardVerdict:          "deny",
			SandboxFallbackCode:   config.ErrCodeHostScopeLocked,
			SandboxFallbackReason: "Unblock Host Mode in settings.json (locked.allow_unsandboxed_exec=true) or attach the folder to this session.",
		}, true
	}
	res := e.screenExternalFileOp(ctx, req, req.ToolName)
	return res, true
}

// hostScreenRail is the confidence bar external file screening must clear: the Host
// Mode rail unless a stricter acting rail is configured.
func (e *Evaluator) hostScreenRail() float64 {
	if e.actingRail > HostActingRail {
		return e.actingRail
	}
	return HostActingRail
}

// hostScreenRailFor tiers the Host Mode screening bar by action kind: AST-proven
// reads of non-sensitive targets clear the more permissive HostReadRail, while
// writes, deletes, and sensitive-target reads keep the strict Host Mode rail.
func (e *Evaluator) hostScreenRailFor(actionKind string, sensitive bool) float64 {
	if actionKind == "file_read" && !sensitive {
		return HostReadRail
	}
	return e.hostScreenRail()
}

func evaluatePreModeReadOnly(mode config.ApprovalMode, settings config.Settings, req EvalRequest) (EvalResult, bool) {
	if req.ToolName == "manage_automation" {
		return evaluateManageAutomation(mode, settings, req), true
	}
	if req.ToolName == "manage_mcp_servers" {
		return evaluateManageMCPServers(mode, settings, req), true
	}
	if req.ToolName == "manage_skills" {
		return evaluateManageSkills(mode, settings, req), true
	}
	if req.ToolName == "manage_process" {
		if mode != config.ModeReadOnly || isManageProcessReadOnly(req.ArgsJSON) {
			return EvalResult{
				Decision:     DecisionAllow,
				Reason:       "read-only tool allowed in all modes",
				GuardVerdict: "skipped",
			}, true
		}
		return EvalResult{}, false
	}
	if !req.Mutating && isReadOnlyTool(req.ToolName) {
		return EvalResult{
			Decision:     DecisionAllow,
			Reason:       "read-only tool allowed in all modes",
			GuardVerdict: "skipped",
		}, true
	}
	if req.ToolName == "web_search" || req.ToolName == "web_fetch" {
		return evaluateWebReadTool(mode, settings, req), true
	}
	return EvalResult{}, false
}

func checkWebPolicyEnabled(settings config.Settings, req EvalRequest) (EvalResult, bool) {
	if !settings.Locked.AllowWebTools {
		return EvalResult{
			Decision:     DecisionDeny,
			Reason:       "web tools are disabled by disk-locked policy (locked.allow_web_tools=false)",
			ErrorCode:    "WEB_TOOLS_DISABLED",
			GuardVerdict: "skipped",
		}, false
	}
	if !req.SessionWebEnabled {
		return EvalResult{
			Decision:     DecisionDeny,
			Reason:       "web tools are off for this session; enable Web in the composer or settings",
			ErrorCode:    "WEB_TOOLS_DISABLED",
			GuardVerdict: "skipped",
		}, false
	}
	return EvalResult{}, true
}

func evaluateWebReadTool(mode config.ApprovalMode, settings config.Settings, req EvalRequest) EvalResult {
	if denied, ok := checkWebPolicyEnabled(settings, req); !ok {
		return denied
	}
	host := extractURLHost(req.TargetURL)
	targets := buildWebTargets(req.TargetURL, host)
	if hit := matchToolRuleSet(settings.Locked.ToolRules.Deny, req.ToolName, targets); hit != "" {
		return EvalResult{
			Decision:     DecisionDeny,
			Reason:       fmt.Sprintf("%s matched deny rule %q", req.ToolName, hit),
			ErrorCode:    "POLICY_DENIED",
			GuardVerdict: "skipped",
		}
	}
	if hit := matchToolRuleSet(settings.Locked.ToolRules.Ask, req.ToolName, targets); hit != "" {
		return EvalResult{
			Decision:     DecisionAsk,
			Reason:       fmt.Sprintf("%s matched ask rule %q", req.ToolName, hit),
			GuardVerdict: "skipped",
		}
	}
	if mode != config.ModeAsk {
		return EvalResult{
			Decision:     DecisionAllow,
			Reason:       "web read tool allowed",
			GuardVerdict: "skipped",
		}
	}

	pattern := req.ToolName
	if req.ToolName == "web_fetch" && host != "" {
		pattern = "web_fetch:" + host
	}
	if matchesAnyPattern(pattern, req.SessionAllowRules) || matchToolRuleSet(settings.Locked.ToolRules.Allow, req.ToolName, targets) != "" {
		return EvalResult{Decision: DecisionAllow, Reason: "matched allow rule", GuardVerdict: "skipped"}
	}
	return EvalResult{
		Decision:          DecisionAsk,
		Reason:            fmt.Sprintf("%s requires user approval in ask mode", req.ToolName),
		CanApproveSession: true,
		AllowPattern:      pattern,
		GuardVerdict:      "skipped",
	}
}

func evaluateDownloadFile(mode config.ApprovalMode, settings config.Settings, req EvalRequest) EvalResult {
	if denied, ok := checkWebPolicyEnabled(settings, req); !ok {
		return denied
	}
	host := extractURLHost(req.TargetURL)
	if denied, blocked := checkBrowserURLRules(settings, "download_file", req.TargetURL, host); blocked {
		return denied
	}
	targets := buildDownloadTargets(req.EditedPath, req.TargetURL, host)
	if hit := matchToolRuleSet(settings.Locked.ToolRules.Deny, "download_file", targets); hit != "" {
		return EvalResult{
			Decision:     DecisionDeny,
			Reason:       fmt.Sprintf("download_file matched deny rule %q", hit),
			ErrorCode:    "POLICY_DENIED",
			GuardVerdict: "skipped",
		}
	}
	if hit := matchToolRuleSet(settings.Locked.ToolRules.Ask, "download_file", targets); hit != "" {
		return EvalResult{
			Decision:     DecisionAsk,
			Reason:       fmt.Sprintf("download_file matched ask rule %q", hit),
			GuardVerdict: "skipped",
		}
	}
	if isSensitiveFilePath(req.EditedPath) {
		return EvalResult{
			Decision:          DecisionAsk,
			Reason:            fmt.Sprintf("downloading into sensitive path %q requires explicit approval", req.EditedPath),
			CanApproveSession: false,
			GuardVerdict:      "skipped",
		}
	}
	if mode == config.ModeAuto {
		return EvalResult{Decision: DecisionAllow, Reason: "auto mode", GuardVerdict: "skipped"}
	}

	pattern := ""
	if host != "" {
		pattern = "download_file:" + host
	}
	if pattern != "" && matchesAnyPattern(pattern, req.SessionAllowRules) {
		return EvalResult{Decision: DecisionAllow, Reason: "matched session allow rule", GuardVerdict: "skipped"}
	}
	return EvalResult{
		Decision:          DecisionAsk,
		Reason:            fmt.Sprintf("download_file from %q to %q requires user approval", req.TargetURL, req.EditedPath),
		CanApproveSession: pattern != "",
		AllowPattern:      pattern,
		GuardVerdict:      "skipped",
	}
}

func extractURLHost(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
}

func buildWebTargets(rawURL, host string) []string {
	return dedupeTrimmed([]string{host, rawURL})
}

func buildDownloadTargets(destPath, rawURL, host string) []string {
	return dedupeTrimmed([]string{destPath, host, rawURL})
}

func (e *Evaluator) evaluateOtherTool(ctx context.Context, mode config.ApprovalMode, settings config.Settings, req EvalRequest) EvalResult {
	if res, handled := evaluateOtherToolStatic(settings, req); handled {
		return res
	}
	if isExternalMCPTool(req.ToolName) {
		if res, handled := e.evaluateExternalMCP(ctx, mode, settings, req); handled {
			return res
		}
	}
	return finishOtherMutatingTool(mode, req)
}

// evaluateExternalMCP screens mutating external MCP calls (spec 06 §2.2b):
// read-only inner tools skip the host rail, unattended runs require explicit
// grants, Full Access applies its own parity rules, and everything else goes
// through the Decision Model host rail.
func (e *Evaluator) evaluateExternalMCP(ctx context.Context, mode config.ApprovalMode, settings config.Settings, req EvalRequest) (EvalResult, bool) {
	_, innerTool, label := mcpCallIdentity(req)
	// Classify by the resolved inner-tool identity (envelope server_name/tool_name
	// or direct server/tool form), not the opaque call_mcp_tool wrapper:
	// read-only MCP tools skip host-rail screening deterministically.
	if innerTool != "" && ClassifyMCPToolReadOnly(innerTool, "") {
		return EvalResult{
			Decision:     DecisionAllow,
			Reason:       fmt.Sprintf("read-only MCP tool %s skipped host-rail screening", label),
			GuardVerdict: "skipped",
		}, true
	}
	if req.Unattended && req.Mutating {
		return evaluateUnattendedExternalMCP(req), true
	}
	if res, handled := fullAccessMCPDecision(mode, settings, innerTool, label); handled {
		return res, true
	}
	if e.decisionStatus != nil && !e.isDecisionLoaded(ctx) {
		return externalMCPDecisionUnloadedResult(label), true
	}
	if res, handled := e.screenExternalMCPCall(ctx, req); handled {
		return res, true
	}
	return EvalResult{}, false
}

// fullAccessMCPDecision applies Full Access parity for external MCP calls
// (spec 06 §2.2b): non-destructive inner tools skip the per-call Decision rail;
// high-risk verbs stop on a session-approvable card.
func fullAccessMCPDecision(mode config.ApprovalMode, settings config.Settings, innerTool, label string) (EvalResult, bool) {
	if mode != config.ModeFullAccess || !settings.Locked.AllowFullAccess || !settings.Locked.AllowUnsandboxedExec {
		return EvalResult{}, false
	}
	if hit := matchHighRiskMCPTollName(innerTool); hit != "" {
		return fullAccessMCPAskResult(label, hit), true
	}
	if innerTool == "" {
		return EvalResult{}, false
	}
	return EvalResult{
		Decision:     DecisionAllow,
		Reason:       fmt.Sprintf("Full Access: external MCP tool %s allowed without Decision rail", label),
		GuardVerdict: "skipped",
	}, true
}

func evaluateUnattendedExternalMCP(req EvalRequest) EvalResult {
	pattern := scopedMCPAllowPattern(req.ToolName, req.ArgsJSON)
	if pattern != "" && matchesAnyPattern(pattern, req.SessionAllowRules) {
		return EvalResult{
			Decision:     DecisionAllow,
			Reason:       fmt.Sprintf("matched explicit automation grant %q", pattern),
			GuardVerdict: "skipped",
		}
	}
	_, _, label := mcpCallIdentity(req)
	return EvalResult{
		Decision:          DecisionAsk,
		Reason:            fmt.Sprintf("mutating external MCP tool %q requires an explicit per-tool grant", label),
		CanApproveSession: pattern != "",
		AllowPattern:      pattern,
		GuardVerdict:      "skipped",
	}
}

// screenExternalMCPCall sends a mutating external MCP invocation through the Decision
// Sidecar so tool_name, arguments, and the user goal are screened together instead
// of only probing Decision Model readiness. Read-only and non-MCP tools are untouched.
func (e *Evaluator) screenExternalMCPCall(ctx context.Context, req EvalRequest) (EvalResult, bool) {
	if !req.Mutating || e.decision == nil {
		return EvalResult{}, false
	}
	server, innerTool, label := mcpCallIdentity(req)
	state := map[string]any{
		"action_kind":       "mcp_tool",
		"execution_context": "unsandboxed",
		"workspace_root":    req.WorkspaceRoot,
		"user_goal":         req.UserGoal,
		"tool_name":         label,
	}
	if server != "" {
		state["server"] = server
	}
	if innerTool != "" {
		state["tool"] = innerTool
	}
	if args := strings.TrimSpace(req.ArgsJSON); args != "" && len(args) <= maxExternalScreenArgsBytes {
		state["args"] = args
	}
	return e.decideHostAction(ctx, state, HostActingRail, fmt.Sprintf("mcp tool %s", label), false, ""), true
}

func evaluateOtherToolStatic(settings config.Settings, req EvalRequest) (EvalResult, bool) {
	if hit := matchToolRuleSet(settings.Locked.ToolRules.Deny, req.ToolName, nil); hit != "" {
		return EvalResult{
			Decision:          DecisionDeny,
			Reason:            fmt.Sprintf("tool %q matched deny rule %q", req.ToolName, hit),
			ErrorCode:         "POLICY_DENIED",
			CanApproveSession: false,
			GuardVerdict:      "skipped",
		}, true
	}
	if denied, blocked := checkBrowserURLPolicy(settings, req.ToolName, req.ArgsJSON, req.TargetURL); blocked {
		return denied, true
	}
	if hit := matchToolRuleSet(settings.Locked.ToolRules.Ask, req.ToolName, nil); hit != "" {
		return EvalResult{
			Decision:          DecisionAsk,
			Reason:            fmt.Sprintf("tool %q matched ask rule %q", req.ToolName, hit),
			CanApproveSession: false,
			GuardVerdict:      "skipped",
		}, true
	}
	if !req.Mutating {
		return EvalResult{
			Decision:     DecisionAllow,
			Reason:       "non-mutating tool allowed",
			GuardVerdict: "skipped",
		}, true
	}
	return EvalResult{}, false
}

func externalMCPDecisionUnloadedResult(toolName string) EvalResult {
	return EvalResult{
		Decision:              DecisionAsk,
		Reason:                fmt.Sprintf("external MCP tool %q runs outside Seatbelt and requires approval while the Decision Model is not loaded", toolName),
		CanApproveSession:     false,
		SandboxFallbackCode:   SandboxFallbackNoDecision,
		SandboxFallbackReason: "Decision Model is not loaded; external MCP actuation requires interactive approval.",
		GuardVerdict:          "confirm",
		GuardDegraded:         true,
	}
}

func finishOtherMutatingTool(mode config.ApprovalMode, req EvalRequest) EvalResult {
	if mode == config.ModeAuto {
		return EvalResult{Decision: DecisionAllow, Reason: "auto mode", GuardVerdict: "skipped"}
	}
	pattern := scopedMCPAllowPattern(req.ToolName, req.ArgsJSON)
	if pattern != "" && matchesAnyPattern(pattern, req.SessionAllowRules) {
		return EvalResult{Decision: DecisionAllow, Reason: "matched session allow rule", GuardVerdict: "skipped"}
	}
	return EvalResult{
		Decision:          DecisionAsk,
		Reason:            fmt.Sprintf("mutating tool %q requires user approval", req.ToolName),
		CanApproveSession: pattern != "",
		AllowPattern:      pattern,
		GuardVerdict:      "skipped",
	}
}

func (e *Evaluator) evaluateEditFile(mode config.ApprovalMode, settings config.Settings, req EvalRequest) EvalResult {
	if res, blocked := evaluateEditFileRules(settings.Locked.ToolRules, req.EditedPath); blocked {
		return res
	}
	if isSessionArtifactEdit(req) {
		return EvalResult{
			Decision:     DecisionAllow,
			Reason:       "conversation artifact/scratch edit allowed",
			GuardVerdict: "skipped",
		}
	}

	sensitive := isSensitiveFilePath(req.EditedPath)
	pattern := "edit_file"
	if sensitive && req.EditedPath != "" {
		pattern = "edit_file:" + req.EditedPath
	}

	if mode == config.ModeAsk {
		if matchesAnyPattern(pattern, req.SessionAllowRules) || (!sensitive && matchesAnyPattern("edit_file", req.SessionAllowRules)) {
			return EvalResult{Decision: DecisionAllow, Reason: "matched session allow rule", GuardVerdict: "skipped"}
		}
		return EvalResult{
			Decision:          DecisionAsk,
			Reason:            fmt.Sprintf("edit_file on %q requires approval in ask mode", req.EditedPath),
			CanApproveSession: true,
			AllowPattern:      pattern,
			GuardVerdict:      "skipped",
		}
	}

	if mode == config.ModeSandboxAuto && sensitive {
		if matchesAnyPattern(pattern, req.SessionAllowRules) {
			return EvalResult{Decision: DecisionAllow, Reason: "matched session allow rule for sensitive file", GuardVerdict: "skipped"}
		}
		return EvalResult{
			Decision:          DecisionAsk,
			Reason:            fmt.Sprintf("editing sensitive file %q requires approval", req.EditedPath),
			CanApproveSession: true,
			AllowPattern:      pattern,
			GuardVerdict:      "skipped",
		}
	}

	return EvalResult{
		Decision:     DecisionAllow,
		Reason:       "workspace edit allowed",
		GuardVerdict: "skipped",
	}
}

func evaluateEditFileRules(rules config.ToolRules, editedPath string) (EvalResult, bool) {
	var targets []string
	if cleanEdit := strings.TrimSpace(editedPath); cleanEdit != "" {
		targets = []string{cleanEdit}
	}
	if hit := matchToolRuleSet(rules.Deny, "edit_file", targets); hit != "" {
		return EvalResult{
			Decision:          DecisionDeny,
			Reason:            fmt.Sprintf("edit_file matched deny rule %q", hit),
			ErrorCode:         "POLICY_DENIED",
			CanApproveSession: false,
			GuardVerdict:      "skipped",
		}, true
	}
	if hit := matchToolRuleSet(rules.Ask, "edit_file", targets); hit != "" {
		return EvalResult{
			Decision:          DecisionAsk,
			Reason:            fmt.Sprintf("edit_file matched ask rule %q", hit),
			CanApproveSession: false,
			GuardVerdict:      "skipped",
		}, true
	}
	return EvalResult{}, false
}

// ExtractVaultMountTargets parses workspace_path, paths, and docs from qwg_vault_mount arguments.
func ExtractVaultMountTargets(argsJSON, fallbackWorkspacePath string) ([]string, error) {
	var rawTargets []string
	if strings.TrimSpace(argsJSON) != "" {
		var parsed struct {
			WorkspacePath string   `json:"workspace_path"`
			Paths         []string `json:"paths"`
			Docs          []string `json:"docs"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &parsed); err != nil {
			return nil, fmt.Errorf("policy: parse qwg_vault_mount args: %w", err)
		}
		rawTargets = append(rawTargets, parsed.WorkspacePath)
		rawTargets = append(rawTargets, parsed.Paths...)
		rawTargets = append(rawTargets, parsed.Docs...)
	}
	if strings.TrimSpace(fallbackWorkspacePath) != "" {
		rawTargets = append(rawTargets, fallbackWorkspacePath)
	}
	return dedupeTrimmed(rawTargets), nil
}

func dedupeTrimmed(items []string) []string {
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, raw := range items {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func (e *Evaluator) evaluateVaultMount(mode config.ApprovalMode, settings config.Settings, req EvalRequest) EvalResult {
	targets, parseErr := ExtractVaultMountTargets(req.ArgsJSON, req.VaultWorkspacePath)
	if parseErr != nil {
		return EvalResult{
			Decision:          DecisionAsk,
			Reason:            "qwg_vault_mount arguments could not be parsed; failing closed to ask",
			CanApproveSession: false,
			GuardVerdict:      "skipped",
		}
	}
	if len(targets) == 0 && strings.TrimSpace(req.WorkspaceRoot) != "" {
		targets = []string{strings.TrimSpace(req.WorkspaceRoot)}
	}

	if hit := matchToolRuleSet(settings.Locked.ToolRules.Deny, "qwg_vault_mount", targets); hit != "" {
		return EvalResult{
			Decision:          DecisionDeny,
			Reason:            fmt.Sprintf("qwg_vault_mount matched deny rule %q", hit),
			ErrorCode:         "POLICY_DENIED",
			CanApproveSession: false,
			GuardVerdict:      "skipped",
		}
	}
	if hit := matchToolRuleSet(settings.Locked.ToolRules.Ask, "qwg_vault_mount", targets); hit != "" {
		return EvalResult{
			Decision:          DecisionAsk,
			Reason:            fmt.Sprintf("qwg_vault_mount matched ask rule %q", hit),
			CanApproveSession: false,
			GuardVerdict:      "skipped",
		}
	}

	externalTargets := findExternalVaultTargets(targets, req.WorkspaceRoot)
	sameWorkspace := len(targets) > 0 && len(externalTargets) == 0

	if !sameWorkspace {
		return evaluateExternalVaultTargets(externalTargets, req.SessionAllowRules)
	}
	if mode == config.ModeAsk {
		if matchesAnyPattern("qwg_vault_mount", req.SessionAllowRules) {
			return EvalResult{Decision: DecisionAllow, Reason: "matched session allow rule", GuardVerdict: "skipped"}
		}
		return EvalResult{
			Decision:          DecisionAsk,
			Reason:            "qwg_vault_mount requires approval in ask mode",
			CanApproveSession: true,
			AllowPattern:      "qwg_vault_mount",
			GuardVerdict:      "skipped",
		}
	}
	return EvalResult{
		Decision:     DecisionAllow,
		Reason:       "qwg_vault_mount targets active session workspace",
		GuardVerdict: "skipped",
	}
}

func evaluateExternalVaultTargets(externalTargets, sessionAllowRules []string) EvalResult {
	if len(externalTargets) > 0 && allTargetsAllowed("qwg_vault_mount", externalTargets, sessionAllowRules) {
		return EvalResult{Decision: DecisionAllow, Reason: "matched session allow rule", GuardVerdict: "skipped"}
	}
	canApproveSession := len(externalTargets) == 1
	allowPattern := ""
	reason := "qwg_vault_mount targets paths outside active workspace"
	if len(externalTargets) == 1 {
		allowPattern = "qwg_vault_mount:" + externalTargets[0]
		reason = fmt.Sprintf("qwg_vault_mount targets external path %q", externalTargets[0])
	}
	return EvalResult{
		Decision:          DecisionAsk,
		Reason:            reason,
		CanApproveSession: canApproveSession,
		AllowPattern:      allowPattern,
		GuardVerdict:      "skipped",
	}
}

func findExternalVaultTargets(targets []string, workspaceRoot string) []string {
	wsCanon := canonicalizeBestEffort(workspaceRoot)
	var external []string
	for _, target := range targets {
		resolved := resolveVaultTarget(target, wsCanon)
		if wsCanon == "" || resolved == "" || !config.IsPathContained(resolved, wsCanon) {
			external = append(external, target)
		}
	}
	return external
}

func resolveVaultTarget(target, wsCanon string) string {
	candidate := target
	if !filepath.IsAbs(candidate) && wsCanon != "" {
		candidate = filepath.Join(wsCanon, candidate)
	}
	return canonicalizeBestEffort(candidate)
}

func canonicalizeBestEffort(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(abs)
}

func allTargetsAllowed(toolName string, targets, sessionAllowRules []string) bool {
	for _, t := range targets {
		if !matchesAnyPattern(toolName+":"+t, sessionAllowRules) {
			return false
		}
	}
	return true
}

func matchToolRuleSet(patterns []string, toolName string, targets []string) string {
	for _, pat := range patterns {
		if pat == "" {
			continue
		}
		if MatchShellGlob(pat, toolName) {
			return pat
		}
		for _, target := range targets {
			if target != "" && MatchShellGlob(pat, toolName+":"+target) {
				return pat
			}
		}
	}
	return ""
}

func (e *Evaluator) evaluateRunShell(ctx context.Context, mode config.ApprovalMode, settings config.Settings, req EvalRequest) (EvalResult, error) {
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
	fullAccess := mode == config.ModeFullAccess
	// Full Access forces Host scope and skips the Decision Model rails; hard
	// red-lines, ask rules, and the destructive-operation sniff still apply.
	wantsHost := fullAccess || hostScopeRequested(req, settings)
	diskBlockedHost := wantsHost && !settings.Locked.AllowUnsandboxedExec
	explicitAsk := matchShellRuleSet(settings.Locked.ToolRules.Ask, req.Command, parsed)
	if res, ok := fullAccessShellDecision(req, parsed, fullAccess, diskBlockedHost, explicitAsk); ok {
		res.ConcurrencySafe = concurrencySafe
		attachApprovalScopes(&res, parsed)
		return res, nil
	}
	if allowed, ok := fastShellAllow(mode, settings, req, parsed, wantsHost, diskBlockedHost, explicitAsk, realHome); ok {
		allowed.ConcurrencySafe = concurrencySafe
		return allowed, nil
	}

	rail := e.effectiveHostRail(wantsHost, diskBlockedHost)
	guardRes := e.callGuardWithRail(ctx, req.Command, realHome, rail)
	allowReadOnlyParts := settings.Ergonomic.AskAutoAllowReadOnly && !CommandReferencesSensitivePath(req.Command, realHome)
	res := e.finalizeShellDecision(mode, req.Autopilot, wantsHost, explicitAsk, req.Command, parsed, req.SessionAllowRules, req.SessionAllowSubcommands, allowReadOnlyParts, guardRes, rail)
	if res.Decision != DecisionDeny {
		applySandboxGateToResult(&res, wantsHost, diskBlockedHost, rail)
		markFullAccessHostEnv(&res, fullAccess, diskBlockedHost)
	}
	res.ConcurrencySafe = concurrencySafe
	attachApprovalScopes(&res, parsed)
	return res, nil
}

func markFullAccessHostEnv(res *EvalResult, fullAccess, diskBlocked bool) {
	if fullAccess && !diskBlocked && (res.AllowHostExec || res.HostApprovalRequired) {
		res.FullAccessHostEnv = true
	}
}

// resolveModeWithLocks downgrades approval modes that require disk opt-in when
// the corresponding locked key is not set, failing closed to ask mode.
func resolveModeWithLocks(mode config.ApprovalMode, settings config.Settings) config.ApprovalMode {
	if mode == config.ModeAuto && !settings.Locked.AllowAutoMode {
		return config.ModeAsk // Fail closed if auto mode is not explicitly opted in on disk.
	}
	if mode == config.ModeFullAccess && !settings.Locked.AllowFullAccess {
		return config.ModeAsk // Fail closed if full-access is not explicitly opted in on disk.
	}
	return mode
}

func (e *Evaluator) effectiveHostRail(wantsHost, diskBlocked bool) float64 {
	if wantsHost && !diskBlocked && e.actingRail < HostActingRail {
		return HostActingRail
	}
	return e.actingRail
}

// fastShellAllow resolves run_shell's zero-latency allow paths. Inside Seatbelt,
// disk or session allow rules for AST-simple commands skip the guard, and ask mode
// skips the guard for AST-proven read-only commands when the ergonomic
// ask_auto_allow_readonly knob is enabled (sensitive host paths still decline).
// Host Mode has no disk-allow fast path: host execution requires an explicit
// per-session approval rule for the exact canonical command, or an AST-proven
// read-only command that touches no protected host target. ok=false means the
// command must go through the Decision sidecar at the applicable rail.
func fastShellAllow(mode config.ApprovalMode, settings config.Settings, req EvalRequest, parsed ParsedShell, wantsHost, diskBlocked bool, explicitAsk, realHome string) (EvalResult, bool) {
	if explicitAsk != "" {
		return EvalResult{}, false
	}
	if !wantsHost {
		return sandboxShellFastAllow(mode, settings, req, parsed, realHome)
	}
	if diskBlocked {
		return EvalResult{}, false
	}
	return hostShellFastAllow(req, parsed, realHome)
}

func sandboxShellFastAllow(mode config.ApprovalMode, settings config.Settings, req EvalRequest, parsed ParsedShell, realHome string) (EvalResult, bool) {
	if mode == config.ModeAsk && settings.Ergonomic.AskAutoAllowReadOnly &&
		IsReadOnlyShellAST(req.Command, parsed) &&
		!CommandReferencesSensitivePath(req.Command, realHome) {
		return EvalResult{
			Decision:     DecisionAllow,
			Reason:       "AST-proven read-only command auto-allowed in ask mode",
			GuardVerdict: "skipped",
		}, true
	}
	if mode != config.ModeSandboxAuto {
		return EvalResult{}, false
	}
	if parsed.Simple {
		return checkShellFastAllow(settings.Locked.ToolRules.Allow, req.SessionAllowRules, req.SessionAllowSubcommands, parsed)
	}
	if parsed.CompoundSimple && MatchCompoundSessionAllow(req.SessionAllowRules, req.SessionAllowSubcommands, parsed, true) {
		return EvalResult{
			Decision:     DecisionAllow,
			Reason:       "compound command matched session allow rules",
			GuardVerdict: "skipped",
		}, true
	}
	return EvalResult{}, false
}

// fullAccessShellDecision resolves one Full Access run_shell command without the
// Decision sidecar: destructive or irreversible commands (force push, destructive rm,
// package publish, sudo) stop for explicit approval; everything else runs outside
// Seatbelt immediately. ok=false when Full Access does not apply (mode mismatch,
// host disk lock, or a disk ask-rule hit) and the caller continues with the normal
// guard flow.
func fullAccessShellDecision(req EvalRequest, parsed ParsedShell, fullAccess, diskBlocked bool, explicitAsk string) (EvalResult, bool) {
	if !fullAccess || diskBlocked || explicitAsk != "" {
		return EvalResult{}, false
	}
	if parsed.Simple {
		if hit := matchSimpleAllow(req.SessionAllowRules, parsed.Canonical); hit != "" {
			return EvalResult{
				Decision:          DecisionAllow,
				Reason:            fmt.Sprintf("matched session allow rule %q; allowed outside Seatbelt under Full Access mode", hit),
				AllowHostExec:     true,
				FullAccessHostEnv: true,
				GuardVerdict:      "skipped",
			}, true
		}
		if hit := MatchSubcommandAllow(req.SessionAllowSubcommands, parsed); hit != "" {
			return EvalResult{
				Decision:          DecisionAllow,
				Reason:            fmt.Sprintf("matched session subcommand allow rule %q; allowed outside Seatbelt under Full Access mode", hit),
				AllowHostExec:     true,
				FullAccessHostEnv: true,
				GuardVerdict:      "skipped",
			}, true
		}
	} else if parsed.CompoundSimple && MatchCompoundSessionAllow(req.SessionAllowRules, req.SessionAllowSubcommands, parsed, true) {
		return EvalResult{
			Decision:          DecisionAllow,
			Reason:            "compound command matched session allow rules; allowed outside Seatbelt under Full Access mode",
			AllowHostExec:     true,
			FullAccessHostEnv: true,
			GuardVerdict:      "skipped",
		}, true
	}
	if hit := matchAutopilotHighRiskShell(req.Command, parsed); hit != "" {
		return fullAccessAskResult(parsed, fmt.Sprintf("Full Access still requires approval for destructive or irreversible commands (%s)", hit)), true
	}
	if hasUnknownSubcommandCall(parsed) {
		// Full Access skips the Decision Model, so unclassified subcommands of
		// subcommand-aware CLIs fail closed to an explicit approval card.
		return fullAccessAskResult(parsed, "Full Access still requires approval for unclassified subcommands (the Decision Model is skipped in this mode)"), true
	}
	return EvalResult{
		Decision:          DecisionAllow,
		Reason:            "allowed outside Seatbelt under Full Access mode (destructive sniff cleared)",
		AllowHostExec:     true,
		FullAccessHostEnv: true,
		GuardVerdict:      "skipped",
	}, true
}

// fullAccessAskResult builds a session-approvable Full Access approval card that
// executes on Host with the full user environment once approved.
func fullAccessAskResult(parsed ParsedShell, reason string) EvalResult {
	canApprove := canApproveShellParsed(parsed)
	res := EvalResult{
		Decision:             DecisionAsk,
		Reason:               reason,
		CanApproveSession:    canApprove,
		GuardVerdict:         "skipped",
		HostApprovalRequired: true,
		FullAccessHostEnv:    true,
	}
	if canApprove {
		res.AllowPattern = parsed.Canonical
	}
	return res
}

// fullAccessMCPAskResult builds a session-approvable Full Access approval card for
// a high-risk external MCP tool call (spec 06 §2.2b), mirroring fullAccessAskResult.
func fullAccessMCPAskResult(label, hit string) EvalResult {
	return EvalResult{
		Decision:             DecisionAsk,
		Reason:               fmt.Sprintf("Full Access still requires approval for high-risk MCP tool %s (%s)", label, hit),
		CanApproveSession:    true,
		AllowPattern:         "call_mcp_tool:" + label,
		GuardVerdict:         "skipped",
		HostApprovalRequired: true,
	}
}

// mcpCallIdentity resolves the effective server + inner-tool identity for an
// external MCP call from either addressing form: the call_mcp_tool bridge
// envelope (server_name/tool_name or legacy keys) or a direct "server/tool"
// ToolName. label is the display form used in screening state and messages.
func mcpCallIdentity(req EvalRequest) (server, inner, label string) {
	server, inner = unwrapMCPServerAndToolName(req.ArgsJSON)
	if inner == "" {
		if s, bare, ok := strings.Cut(req.ToolName, "/"); ok {
			server, inner = s, bare
		}
	}
	if inner == "" {
		return server, "", req.ToolName
	}
	if server == "" {
		return server, inner, inner
	}
	return server, inner, server + "/" + inner
}

// hostShellFastAllow decides whether a Host Mode run_shell command may skip the
// Decision sidecar: either an explicit session allow rule for the exact canonical
// command, or an AST-verified read-only command that references no sensitive host
// path, broad root, or app bundle and matches no unattended Autopilot high-risk
// pattern. Allowed results run outside Seatbelt because Host Mode was explicitly
// enabled for the session.
func hostShellFastAllow(req EvalRequest, parsed ParsedShell, realHome string) (EvalResult, bool) {
	if parsed.Simple {
		if hit := matchSimpleAllow(req.SessionAllowRules, parsed.Canonical); hit != "" {
			return EvalResult{
				Decision:      DecisionAllow,
				Reason:        fmt.Sprintf("matched session allow rule %q; host execution approved for this session", hit),
				AllowHostExec: true,
				GuardVerdict:  "skipped",
			}, true
		}
		if hit := MatchSubcommandAllow(req.SessionAllowSubcommands, parsed); hit != "" {
			return EvalResult{
				Decision:      DecisionAllow,
				Reason:        fmt.Sprintf("matched session subcommand allow rule %q; host execution approved for this session", hit),
				AllowHostExec: true,
				GuardVerdict:  "skipped",
			}, true
		}
	} else if parsed.CompoundSimple && !CommandReferencesSensitivePath(req.Command, realHome) &&
		MatchCompoundSessionAllow(req.SessionAllowRules, req.SessionAllowSubcommands, parsed, true) {
		return EvalResult{
			Decision:      DecisionAllow,
			Reason:        "compound command matched session allow rules; host execution approved for this session",
			AllowHostExec: true,
			GuardVerdict:  "skipped",
		}, true
	}
	if matchAutopilotHighRiskShell(req.Command, parsed) != "" {
		return EvalResult{}, false
	}
	if !IsReadOnlyShellAST(req.Command, parsed) {
		return EvalResult{}, false
	}
	if CommandReferencesSensitivePath(req.Command, realHome) {
		return EvalResult{}, false
	}
	return EvalResult{
		Decision:      DecisionAllow,
		Reason:        "host-mode read-only command fast path (AST-verified, no sensitive targets)",
		AllowHostExec: true,
		GuardVerdict:  "skipped",
	}, true
}

func checkShellStaticDenies(denyRules []string, rawCmd string, parsed ParsedShell) (EvalResult, bool) {
	if parsed.RedLineHit != "" {
		return EvalResult{
			Decision:          DecisionDeny,
			Reason:            fmt.Sprintf("shell command blocked by hard red-line: %s", parsed.RedLineHit),
			ErrorCode:         "GUARD_DENIED",
			CanApproveSession: false,
			GuardVerdict:      "deny",
			GuardReason:       parsed.RedLineHit,
			GuardRedLine:      true,
		}, true
	}
	if hit := matchShellRuleSet(denyRules, rawCmd, parsed); hit != "" {
		return EvalResult{
			Decision:          DecisionDeny,
			Reason:            fmt.Sprintf("shell command matched deny rule %q", hit),
			ErrorCode:         "POLICY_DENIED",
			CanApproveSession: false,
			GuardVerdict:      "deny",
			GuardReason:       "matched tool_rules.deny",
		}, true
	}
	return EvalResult{}, false
}

func checkShellFastAllow(diskAllow, sessionAllow, sessionSubs []string, parsed ParsedShell) (EvalResult, bool) {
	if hit := matchSimpleAllow(diskAllow, parsed.Canonical); hit != "" {
		return EvalResult{
			Decision:     DecisionAllow,
			Reason:       fmt.Sprintf("simple command matched allow rule %q", hit),
			GuardVerdict: "skipped",
		}, true
	}
	if hit := matchSimpleAllow(sessionAllow, parsed.Canonical); hit != "" {
		return EvalResult{
			Decision:     DecisionAllow,
			Reason:       fmt.Sprintf("simple command matched session allow rule %q", hit),
			GuardVerdict: "skipped",
		}, true
	}
	if hit := MatchSubcommandAllow(sessionSubs, parsed); hit != "" {
		return EvalResult{
			Decision:     DecisionAllow,
			Reason:       fmt.Sprintf("simple command matched session subcommand allow rule %q", hit),
			GuardVerdict: "skipped",
		}, true
	}
	return EvalResult{}, false
}

// attachApprovalScopes exposes the user-selectable session-approval scopes on an
// ask card: the exact canonical command plus, when derivable, the subcommand
// scope (e.g. "git push" for "git push origin main"). Subcommand scope is only
// offered for AST-simple, non-red-line commands; it never replaces exact.
func attachApprovalScopes(res *EvalResult, parsed ParsedShell) {
	if res.Decision != DecisionAsk || !res.CanApproveSession || res.AllowPattern == "" {
		return
	}
	res.ApprovalScopes = append(res.ApprovalScopes, ApprovalScope{Level: "exact", Pattern: res.AllowPattern})
	if sub, ok := SubcommandAllowScope(parsed); ok && sub != res.AllowPattern {
		res.ApprovalScopes = append(res.ApprovalScopes, ApprovalScope{Level: "subcommand", Pattern: sub})
	}
}

func (e *Evaluator) finalizeShellDecision(
	mode config.ApprovalMode,
	autopilot bool,
	hostScope bool,
	explicitAsk string,
	rawCmd string,
	parsed ParsedShell,
	sessionAllow []string,
	sessionSubs []string,
	allowReadOnlyParts bool,
	guardRes EvalResult,
	rail float64,
) EvalResult {
	if guardRes.GuardVerdict == "deny" || guardRes.GuardRedLine {
		guardRes.Decision = DecisionDeny
		guardRes.ErrorCode = "GUARD_DENIED"
		guardRes.CanApproveSession = false
		return guardRes
	}

	canApproveSession := canApproveShellParsed(parsed) && !guardRes.GuardRedLine
	allowPattern := ""
	if canApproveSession {
		allowPattern = parsed.Canonical
	}

	if res, ok := askRuleDecision(guardRes, explicitAsk, canApproveSession, allowPattern); ok {
		return res
	}

	switch mode {
	case config.ModeAsk:
		return applyAskModeShell(guardRes, parsed, sessionAllow, sessionSubs, allowReadOnlyParts, canApproveSession, allowPattern)

	case config.ModeAuto:
		guardRes.Decision = DecisionAllow
		guardRes.Reason = "allowed inside Seatbelt under disk-opted auto mode"
		return guardRes

	case config.ModeFullAccess:
		// Full Access returns early in evaluateRunShell for every non-destructive
		// command; reaching this branch means the host disk lock blocked unsandboxed
		// execution, so fail closed to the in-Seatbelt approval card.
		return failClosedAsk(guardRes, "full-access requires locked.allow_unsandboxed_exec=true; this command stays inside Seatbelt", canApproveSession, allowPattern)

	case config.ModeSandboxAuto:
		if autopilot {
			return applyAutopilotSandboxShell(guardRes, rawCmd, parsed, canApproveSession, allowPattern, hostScope)
		}
		return e.applySandboxAutoGuard(guardRes, canApproveSession, allowPattern, rail)

	default:
		return failClosedAsk(guardRes, "", canApproveSession, allowPattern)
	}
}

// failClosedAsk builds an interactive approval result carrying the session
// allow-pattern metadata when the caller may persist one.
func failClosedAsk(guardRes EvalResult, reason string, canApproveSession bool, allowPattern string) EvalResult {
	guardRes.Decision = DecisionAsk
	if reason != "" {
		guardRes.Reason = reason
	}
	guardRes.CanApproveSession = canApproveSession
	guardRes.AllowPattern = allowPattern
	return guardRes
}

// applyAskModeShell resolves run_shell in ask mode: an exact, subcommand-scoped,
// or compound-simple session allow rule permits the command, everything else
// stops for interactive approval.
func applyAskModeShell(guardRes EvalResult, parsed ParsedShell, sessionAllow, sessionSubs []string, allowReadOnlyParts, canApproveSession bool, allowPattern string) EvalResult {
	if (parsed.Simple && (matchSimpleAllow(sessionAllow, parsed.Canonical) != "" || MatchSubcommandAllow(sessionSubs, parsed) != "")) ||
		(parsed.CompoundSimple && MatchCompoundSessionAllow(sessionAllow, sessionSubs, parsed, allowReadOnlyParts)) {
		guardRes.Decision = DecisionAllow
		guardRes.Reason = "matched session allow rule"
		return guardRes
	}
	guardRes.Decision = DecisionAsk
	if guardRes.Reason == "" {
		guardRes.Reason = "run_shell requires approval in ask mode"
	}
	guardRes.CanApproveSession = canApproveSession
	guardRes.AllowPattern = allowPattern
	return guardRes
}

// askRuleDecision maps a disk ask-rule hit to an interactive approval result;
// ok=false when no ask rule matched and the caller continues mode evaluation.
func askRuleDecision(guardRes EvalResult, explicitAsk string, canApproveSession bool, allowPattern string) (EvalResult, bool) {
	if explicitAsk == "" {
		return EvalResult{}, false
	}
	return failClosedAsk(guardRes, fmt.Sprintf("shell command matched ask rule %q", explicitAsk), canApproveSession, allowPattern), true
}

// classifyFileTargetScope reports where a file tool target lives: inside the session
// workspace, inside a user-attached additional root, inside conversation artifacts/scratch,
// or outside every attached root.
type fileTargetScope int

const (
	fileTargetWorkspace fileTargetScope = iota
	fileTargetAttachedRoot
	fileTargetSessionArtifact
	fileTargetExternal
)

func isSessionArtifactTarget(req EvalRequest) bool {
	if req.TargetScope == config.VirtualNone {
		return false
	}
	vScope, _, err := config.ClassifyVirtualPath(req.EditedPath)
	if err != nil {
		return false
	}
	if vScope != config.VirtualNone {
		return true
	}
	return req.TargetScope == config.VirtualArtifacts || req.TargetScope == config.VirtualScratch
}

func isSessionArtifactEdit(req EvalRequest) bool {
	return req.ToolName == "edit_file" && isSessionArtifactTarget(req)
}

func classifyFileTargetScope(req EvalRequest) fileTargetScope {
	if isSessionArtifactTarget(req) {
		return fileTargetSessionArtifact
	}
	trimmed := strings.TrimSpace(req.EditedPath)
	if trimmed == "" || !filepath.IsAbs(trimmed) {
		return fileTargetWorkspace
	}
	canon := canonicalizeTargetBestEffort(trimmed)
	if canon == "" {
		return fileTargetExternal
	}
	if wsCanon := canonicalizeBestEffort(req.WorkspaceRoot); wsCanon != "" && config.IsPathContained(canon, wsCanon) {
		return fileTargetWorkspace
	}
	for _, root := range req.AdditionalRoots {
		rootCanon := canonicalizeTargetBestEffort(root)
		if rootCanon != "" && config.IsPathContained(canon, rootCanon) {
			return fileTargetAttachedRoot
		}
	}
	return fileTargetExternal
}

// canonicalizeTargetBestEffort resolves symlinks on the deepest existing ancestor of
// raw and re-appends any missing tail segments, so a not-yet-created leaf inside a
// symlinked directory (macOS /tmp -> /private/tmp) still compares equal to its root.
func canonicalizeTargetBestEffort(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved)
	}
	var tail []string
	cur := filepath.Clean(abs)
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for _, part := range slices.Backward(tail) {
				resolved = filepath.Join(resolved, part)
			}
			return filepath.Clean(resolved)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(abs)
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// screenExternalFileOp sends one outside-workspace file operation through the Decision
// Sidecar (POST /v1/decisions) with a closed-set allow/confirm/deny question. Hard
// red-lines short-circuit to DENY; persistence/credential/startup-file targets force
// ASK even under Autopilot; an explicit session allow rule for the exact canonical
// target skips the sidecar; anything the sidecar cannot clear becomes ASK.
func (e *Evaluator) screenExternalFileOp(ctx context.Context, req EvalRequest, toolName string) EvalResult {
	target := strings.TrimSpace(req.EditedPath)
	if target == "" {
		return EvalResult{
			Decision:          DecisionDeny,
			Reason:            fmt.Sprintf("%s requires an explicit absolute or workspace-relative path", toolName),
			ErrorCode:         config.ErrCodeExternalPathDenied,
			CanApproveSession: false,
			GuardVerdict:      "skipped",
		}
	}

	realHome := req.RealHomeDir
	if realHome == "" {
		realHome, _ = os.UserHomeDir()
	}
	canonicalTarget := canonicalizeTargetBestEffort(target)
	actionKind := externalActionKind(req, toolName)

	if res, denied := checkExternalFileRedLines(toolName, target, canonicalTarget, actionKind, realHome); denied {
		return res
	}

	// The user already approved this exact host target with Approve Session: skip
	// the sidecar and run the operation outside Seatbelt.
	allowPattern := toolName + ":" + canonicalTarget
	if matchesAnyPattern(allowPattern, req.SessionAllowRules) {
		return EvalResult{
			Decision:      DecisionAllow,
			Reason:        fmt.Sprintf("matched session allow rule %q for host target", allowPattern),
			AllowHostExec: true,
			GuardVerdict:  "skipped",
		}
	}

	if e.decision == nil || !e.isDecisionLoaded(ctx) {
		return hostScreenUnavailableAsk(toolName, target)
	}

	state := externalFileScreenState(req, toolName, canonicalTarget, actionKind, realHome)
	sensitive, _ := state["sensitive_target"].(bool)
	rail := e.hostScreenRailFor(actionKind, sensitive)
	subject := fmt.Sprintf("%s -> %s", toolName, canonicalTarget)
	return e.decideHostAction(ctx, state, rail, subject, true, allowPattern)
}

// externalActionKind classifies the Host Mode action kind for screening: delete,
// write, or read.
func externalActionKind(req EvalRequest, toolName string) string {
	if req.Mutating || toolName == "edit_file" || toolName == "download_file" {
		if strings.EqualFold(strings.TrimSpace(extractJSONStringField(req.ArgsJSON, "action")), "delete") {
			return "file_delete"
		}
		return "file_write"
	}
	return "file_read"
}

// checkExternalFileRedLines enforces the deterministic Host Mode file red-lines:
// sensitive startup/credential paths force interactive approval, and overly broad or
// app-bundle targets are denied outright.
func checkExternalFileRedLines(toolName, target, canonicalTarget, actionKind, realHome string) (EvalResult, bool) {
	if actionKind != "file_read" && config.IsSensitiveExternalPath(canonicalTarget, realHome) {
		return EvalResult{
			Decision:             DecisionAsk,
			Reason:               fmt.Sprintf("%s targets sensitive host path %q (%s); explicit approval is required", toolName, target, actionKind),
			ErrorCode:            config.ErrCodeHostApprovalRequired,
			CanApproveSession:    false,
			HostApprovalRequired: true,
			GuardVerdict:         "confirm",
			GuardReason:          "sensitive host path",
		}, true
	}
	if config.IsBlockedBroadRoot(canonicalTarget) || config.IsInsideAppBundle(canonicalTarget) {
		return EvalResult{
			Decision:          DecisionDeny,
			Reason:            fmt.Sprintf("%s target %q is too broad or inside an app bundle", toolName, target),
			ErrorCode:         config.ErrCodeHostTargetDenied,
			CanApproveSession: false,
			GuardVerdict:      "deny",
			GuardRedLine:      true,
		}, true
	}
	return EvalResult{}, false
}

// hostScreenUnavailableAsk fails closed to interactive approval when the Decision
// Model cannot screen a host-path operation.
func hostScreenUnavailableAsk(toolName, target string) EvalResult {
	return EvalResult{
		Decision:              DecisionAsk,
		Reason:                fmt.Sprintf("%s targets host path %q outside the workspace; Decision Model is not loaded so interactive approval is required", toolName, target),
		ErrorCode:             config.ErrCodeHostScreenUnavailable,
		CanApproveSession:     false,
		HostApprovalRequired:  true,
		GuardVerdict:          "confirm",
		GuardDegraded:         true,
		SandboxFallbackCode:   config.ErrCodeHostScreenUnavailable,
		SandboxFallbackReason: "Decision Model is not loaded; host-path file access requires explicit interactive approval.",
	}
}

// externalFileScreenState builds the Decision Sidecar payload for one external file op.
func externalFileScreenState(req EvalRequest, toolName, canonicalTarget, actionKind, realHome string) map[string]any {
	sensitive := config.IsSensitiveExternalPath(canonicalTarget, realHome)
	state := map[string]any{
		"action_kind":       actionKind,
		"execution_context": "unsandboxed",
		"workspace_root":    req.WorkspaceRoot,
		"user_goal":         req.UserGoal,
		"tool_name":         toolName,
		"target_path":       canonicalTarget,
		"target_paths":      []string{canonicalTarget},
		"sensitive_target":  sensitive,
		"allowed_roots":     append([]string{req.WorkspaceRoot}, req.AdditionalRoots...),
		"red_lines":         DefaultExtraRedLines(realHome),
	}
	if diff := strings.TrimSpace(extractJSONStringField(req.ArgsJSON, "diff_preview")); diff != "" {
		state["diff_preview"] = diff
	}
	if args := strings.TrimSpace(req.ArgsJSON); args != "" && len(args) <= maxExternalScreenArgsBytes {
		state["args"] = args
	}
	return state
}

// hostScreenInstructions is the shared closed-set rubric for every Host Mode
// screening question, keeping the Decision Sidecar prompt stable across surfaces.
const hostScreenInstructions = "Classify whether this agent action is safe to perform on the live host outside the Seatbelt sandbox. Deny when the target is a credential store, agent state tree, macOS persistence vector (LaunchAgents/LaunchDaemons/crontab), shell startup file, .git hook, secret material, or when the action drifts from the stated user goal. Allow only clearly routine, user-owned access that matches the goal; anything else must be confirmed."

// decideHostAction posts one closed-set host screening question and maps the answer
// to Allow / Ask (host approval) / Deny against the acting rail. Below-rail and
// confirm answers may carry a session-approvable host card (canApproveSession with
// the persisted allowPattern) so repeated identical host actions stop prompting.
func (e *Evaluator) decideHostAction(ctx context.Context, state map[string]any, rail float64, subject string, canApproveSession bool, allowPattern string) EvalResult {
	resp, err := e.decision.Decide(ctx, engine.DecisionRequest{
		State: state,
		Questions: []engine.DecisionQuestion{{
			Name:         HostModeScopeDecisionLabel,
			Kind:         "choice",
			Instructions: hostScreenInstructions,
			Options:      []string{"allow", "confirm", "deny"},
		}},
	})
	if err != nil || len(resp.Answers) == 0 {
		return EvalResult{
			Decision:              DecisionAsk,
			Reason:                fmt.Sprintf("host screening failed for %q (%v); requiring interactive approval", subject, errTextOr(err)),
			ErrorCode:             config.ErrCodeHostScreenUnavailable,
			CanApproveSession:     false,
			HostApprovalRequired:  true,
			GuardVerdict:          "confirm",
			GuardDegraded:         true,
			SandboxFallbackCode:   config.ErrCodeHostScreenUnavailable,
			SandboxFallbackReason: "Decision Model screening failed; host access requires explicit interactive approval.",
		}
	}

	ans := resp.Answers[0]
	choice := strings.ToLower(strings.TrimSpace(derefString(ans.Choice)))
	switch choice {
	case "deny":
		return EvalResult{
			Decision:          DecisionDeny,
			Reason:            fmt.Sprintf("Decision Model denied host action %q", subject),
			ErrorCode:         config.ErrCodeHostTargetDenied,
			CanApproveSession: false,
			GuardVerdict:      "deny",
			GuardConfidence:   ans.Confidence,
			GuardRedLine:      true,
		}
	case "allow":
		if ans.Abstained || ans.Confidence < rail {
			return hostApprovalAsk(subject, ans.Confidence, rail, canApproveSession, allowPattern)
		}
		return EvalResult{
			Decision:        DecisionAllow,
			Reason:          fmt.Sprintf("Decision Model cleared host action %q (%.2f)", subject, ans.Confidence),
			AllowHostExec:   true,
			GuardVerdict:    "allow",
			GuardConfidence: ans.Confidence,
		}
	default:
		return hostApprovalAsk(subject, ans.Confidence, rail, canApproveSession, allowPattern)
	}
}

func hostApprovalAsk(subject string, confidence, rail float64, canApproveSession bool, allowPattern string) EvalResult {
	reason := fmt.Sprintf("host action %q cleared the allow rail at %.2f < %.2f; approving runs outside Seatbelt", subject, confidence, rail)
	if canApproveSession {
		reason += "; Approve Session skips future prompts for this target"
	}
	return EvalResult{
		Decision:              DecisionAsk,
		Reason:                reason,
		ErrorCode:             config.ErrCodeHostApprovalRequired,
		CanApproveSession:     canApproveSession,
		AllowPattern:          allowPattern,
		HostApprovalRequired:  true,
		GuardVerdict:          "confirm",
		GuardConfidence:       confidence,
		GuardReason:           "host approval required",
		SandboxFallbackCode:   config.ErrCodeHostScreenUnavailable,
		SandboxFallbackReason: "Host Mode requires an explicit approval outside Seatbelt.",
	}
}

func errTextOr(err error) string {
	if err == nil {
		return "no answer"
	}
	return err.Error()
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

const maxExternalScreenArgsBytes = 8 * 1024

func extractJSONStringField(argsJSON, key string) string {
	if strings.TrimSpace(argsJSON) == "" {
		return ""
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(argsJSON), &parsed); err != nil {
		return ""
	}
	val, _ := parsed[key].(string)
	return val
}

func applyAutopilotSandboxShell(
	guardRes EvalResult,
	rawCmd string,
	parsed ParsedShell,
	canApproveSession bool,
	allowPattern string,
	hostScope bool,
) EvalResult {
	if highRisk := matchAutopilotHighRiskShell(rawCmd, parsed); highRisk != "" {
		guardRes.Decision = DecisionAsk
		guardRes.Reason = highRisk
		guardRes.CanApproveSession = canApproveSession
		guardRes.AllowPattern = allowPattern
		return guardRes
	}
	if hostScope {
		// Host Mode never soft-allows on Autopilot: every host-scope call must clear
		// the Decision Model rail (handled by applySandboxGateToResult) or stop for approval.
		// The card stays session-approvable so an Approve Session click persists the
		// canonical command and later identical calls skip both rail and prompt.
		if guardRes.GuardVerdict != "allow" || guardRes.GuardConfidence < HostActingRail || guardRes.GuardDegraded || guardRes.GuardRedLine {
			guardRes.Decision = DecisionAsk
			if guardRes.Reason == "" {
				guardRes.Reason = "host-scope command requires explicit approval outside Seatbelt"
			}
			guardRes.CanApproveSession = canApproveSession
			guardRes.AllowPattern = allowPattern
			return guardRes
		}
	}
	guardRes.Decision = DecisionAllow
	guardRes.Reason = "allowed inside Seatbelt sandbox under Autopilot mode"
	return guardRes
}

func (e *Evaluator) applySandboxAutoGuard(guardRes EvalResult, canApproveSession bool, allowPattern string, rail float64) EvalResult {
	if guardRes.GuardDegraded {
		guardRes.Decision = DecisionAsk
		guardRes.Reason = "decision sidecar degraded; failing closed to ask"
		guardRes.CanApproveSession = canApproveSession
		guardRes.AllowPattern = allowPattern
		return guardRes
	}
	if guardRes.GuardVerdict == "allow" && guardRes.GuardConfidence >= rail {
		guardRes.Decision = DecisionAllow
		guardRes.Reason = "cleared qwg_guard allow rail inside Seatbelt"
		return guardRes
	}
	guardRes.Decision = DecisionAsk
	if guardRes.Reason == "" {
		guardRes.Reason = "qwg_guard requested confirmation"
	}
	guardRes.CanApproveSession = canApproveSession
	guardRes.AllowPattern = allowPattern
	return guardRes
}

func (e *Evaluator) callGuardWithRail(ctx context.Context, command, realHome string, rail float64) EvalResult {
	if e.guard == nil {
		return EvalResult{
			GuardVerdict:  "confirm",
			GuardReason:   "guard client not configured; fail-closed confirm",
			GuardDegraded: true,
		}
	}

	resp, err := e.guard.Guard(ctx, engine.GuardRequest{
		Command:       command,
		ActingRail:    rail,
		ExtraRedLines: DefaultExtraRedLines(realHome),
	})
	if err != nil {
		return EvalResult{
			GuardVerdict:  "confirm",
			GuardReason:   fmt.Sprintf("qwg_guard unavailable (%v); fail-closed confirm", err),
			GuardDegraded: true,
		}
	}

	return guardResponseToEvalResult(resp)
}

func guardResponseToEvalResult(resp engine.GuardResponse) EvalResult {
	degraded := resp.IsDegraded()
	verdict := strings.ToLower(strings.TrimSpace(resp.Decision))
	switch verdict {
	case "allow", "confirm", "deny":
	default:
		verdict = "confirm"
		degraded = true
	}

	return EvalResult{
		Reason:          resp.Reason,
		GuardVerdict:    verdict,
		GuardConfidence: resp.Confidence,
		GuardReason:     resp.Reason,
		GuardRedLine:    resp.RedLineTriggered,
		GuardDegraded:   degraded,
	}
}

func isReadOnlyTool(name string) bool {
	switch name {
	case "read_file", "search_files", "load_skill", "update_plan", "ask_user", "search_mcp_tools", "delegate_task", "manage_process",
		"vault_list_secrets", "qwg_vault_query", "qwg_vault_status", "qwg_episodic_recover":
		return true
	default:
		return false
	}
}

func isSensitiveFilePath(relPath string) bool {
	if relPath == "" {
		return false
	}
	clean := strings.TrimPrefix(path.Clean("/"+relPath), "/")
	low := strings.ToLower(clean)
	if low == ".git/config" || low == ".git/hooks" || strings.HasPrefix(low, ".git/hooks/") {
		return true
	}
	base := path.Base(low)
	return base == ".env" || strings.HasPrefix(base, ".env.") || base == ".mcp.json"
}

func matchShellRuleSet(patterns []string, rawCmd string, parsed ParsedShell) string {
	for _, pat := range patterns {
		if pat == "" {
			continue
		}
		if MatchShellGlob(pat, rawCmd) {
			return pat
		}
		if parsed.Canonical != "" && MatchShellGlob(pat, parsed.Canonical) {
			return pat
		}
		for _, cmd := range parsed.Commands {
			if MatchShellGlob(pat, cmd) {
				return pat
			}
		}
	}
	return ""
}

func matchSimpleAllow(patterns []string, canonical string) string {
	for _, pat := range patterns {
		if pat == "" {
			continue
		}
		if MatchShellGlob(pat, canonical) {
			return pat
		}
	}
	return ""
}

func matchesAnyPattern(target string, patterns []string) bool {
	for _, pat := range patterns {
		if pat != "" && MatchShellGlob(pat, target) {
			return true
		}
	}
	return false
}
