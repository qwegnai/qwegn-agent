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
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
)

const defaultGuardActingRail = 0.70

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
	SessionID          string
	Mode               config.ApprovalMode
	WorkspaceRoot      string
	RealHomeDir        string
	ToolName           string
	Mutating           bool
	ArgsJSON           string
	Command            string // Populated for run_shell.
	EditedPath         string // Clean relative workspace path for edit_file / download_file.
	TargetURL          string // Target URL for web_fetch / download_file.
	SessionWebEnabled  bool   // True when active session has web tools enabled.
	Autopilot          bool   // True when Autopilot/Goal execution posture is active.
	PlanMode           bool   // True when read-only Plan Mode is active.
	VaultWorkspacePath string // Target workspace path for qwg_vault_mount.
	SessionAllowRules  []string
}

// EvalResult reports the authorization decision, risk/guard telemetry, and approval eligibility.
type EvalResult struct {
	Decision              Decision
	Reason                string
	ErrorCode             string // "", "GUARD_DENIED", "POLICY_DENIED", "READ_ONLY_MODE"
	CanApproveSession     bool   // True only when !GuardRedLine and edit_file/MCP/AST-simple run_shell.
	AllowPattern          string // Canonical pattern persisted on approve_session.
	AllowUnsandboxed      bool   // True only when Decision Model approved unsandboxed execution above 0.85 rail.
	SandboxFallbackCode   string // Non-empty when sandbox_enabled=false was overridden back to Seatbelt.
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
	if mode == config.ModeAuto && !settings.Locked.AllowAutoMode {
		mode = config.ModeAsk // Fail closed if auto mode is not explicitly opted in on disk.
	}

	if res, handled := evaluatePreModeReadOnly(mode, settings, req); handled {
		return res, nil
	}

	if mode == config.ModeReadOnly {
		return e.evaluateReadOnlyMode(ctx, settings, req, false, false)
	}

	switch req.ToolName {
	case "edit_file":
		return e.evaluateEditFile(mode, settings, req), nil
	case "download_file":
		return evaluateDownloadFile(mode, settings, req), nil
	case "qwg_vault_mount":
		return e.evaluateVaultMount(mode, settings, req), nil
	case "run_shell":
		return e.evaluateRunShell(ctx, mode, settings, req)
	default:
		return e.evaluateOtherTool(ctx, mode, settings, req), nil
	}
}

func evaluatePreModeReadOnly(mode config.ApprovalMode, settings config.Settings, req EvalRequest) (EvalResult, bool) {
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
	if isExternalMCPTool(req.ToolName) && e.decisionStatus != nil && !e.isDecisionLoaded(ctx) {
		return externalMCPDecisionUnloadedResult(req.ToolName)
	}
	return finishOtherMutatingTool(mode, req)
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
	if matchesAnyPattern(req.ToolName, req.SessionAllowRules) {
		return EvalResult{Decision: DecisionAllow, Reason: "matched session allow rule", GuardVerdict: "skipped"}
	}
	return EvalResult{
		Decision:          DecisionAsk,
		Reason:            fmt.Sprintf("mutating tool %q requires user approval", req.ToolName),
		CanApproveSession: true,
		AllowPattern:      req.ToolName,
		GuardVerdict:      "skipped",
	}
}

func (e *Evaluator) evaluateEditFile(mode config.ApprovalMode, settings config.Settings, req EvalRequest) EvalResult {
	var targets []string
	if cleanEdit := strings.TrimSpace(req.EditedPath); cleanEdit != "" {
		targets = []string{cleanEdit}
	}
	if hit := matchToolRuleSet(settings.Locked.ToolRules.Deny, "edit_file", targets); hit != "" {
		return EvalResult{
			Decision:          DecisionDeny,
			Reason:            fmt.Sprintf("edit_file matched deny rule %q", hit),
			ErrorCode:         "POLICY_DENIED",
			CanApproveSession: false,
			GuardVerdict:      "skipped",
		}
	}
	if hit := matchToolRuleSet(settings.Locked.ToolRules.Ask, "edit_file", targets); hit != "" {
		return EvalResult{
			Decision:          DecisionAsk,
			Reason:            fmt.Sprintf("edit_file matched ask rule %q", hit),
			CanApproveSession: false,
			GuardVerdict:      "skipped",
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
	wantsUnsandboxed := !settings.Ergonomic.SandboxEnabled
	diskBlockedUnsandboxed := wantsUnsandboxed && !settings.Locked.AllowUnsandboxedExec
	explicitAsk := matchShellRuleSet(settings.Locked.ToolRules.Ask, req.Command, parsed)
	if !wantsUnsandboxed && mode == config.ModeSandboxAuto && explicitAsk == "" && parsed.Simple {
		if allowed, ok := checkShellFastAllow(settings.Locked.ToolRules.Allow, req.SessionAllowRules, parsed.Canonical); ok {
			allowed.ConcurrencySafe = concurrencySafe
			return allowed, nil
		}
	}

	rail := e.effectiveShellRail(wantsUnsandboxed, diskBlockedUnsandboxed)
	guardRes := e.callGuardWithRail(ctx, req.Command, realHome, rail)
	res := e.finalizeShellDecision(mode, req.Autopilot, explicitAsk, req.Command, parsed, req.SessionAllowRules, guardRes, rail)
	if res.Decision != DecisionDeny {
		applySandboxGateToResult(&res, wantsUnsandboxed, diskBlockedUnsandboxed, rail)
	}
	res.ConcurrencySafe = concurrencySafe
	return res, nil
}

func (e *Evaluator) effectiveShellRail(wantsUnsandboxed, diskBlocked bool) float64 {
	if wantsUnsandboxed && !diskBlocked && e.actingRail < UnsandboxedActingRail {
		return UnsandboxedActingRail
	}
	return e.actingRail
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

func checkShellFastAllow(diskAllow, sessionAllow []string, canonical string) (EvalResult, bool) {
	if hit := matchSimpleAllow(diskAllow, canonical); hit != "" {
		return EvalResult{
			Decision:     DecisionAllow,
			Reason:       fmt.Sprintf("simple command matched allow rule %q", hit),
			GuardVerdict: "skipped",
		}, true
	}
	if hit := matchSimpleAllow(sessionAllow, canonical); hit != "" {
		return EvalResult{
			Decision:     DecisionAllow,
			Reason:       fmt.Sprintf("simple command matched session allow rule %q", hit),
			GuardVerdict: "skipped",
		}, true
	}
	return EvalResult{}, false
}

func (e *Evaluator) finalizeShellDecision(
	mode config.ApprovalMode,
	autopilot bool,
	explicitAsk string,
	rawCmd string,
	parsed ParsedShell,
	sessionAllow []string,
	guardRes EvalResult,
	rail float64,
) EvalResult {
	if guardRes.GuardVerdict == "deny" || guardRes.GuardRedLine {
		guardRes.Decision = DecisionDeny
		guardRes.ErrorCode = "GUARD_DENIED"
		guardRes.CanApproveSession = false
		return guardRes
	}

	canApproveSession := parsed.Simple && !guardRes.GuardRedLine
	allowPattern := ""
	if canApproveSession {
		allowPattern = parsed.Canonical
	}

	if explicitAsk != "" {
		guardRes.Decision = DecisionAsk
		guardRes.Reason = fmt.Sprintf("shell command matched ask rule %q", explicitAsk)
		guardRes.CanApproveSession = canApproveSession
		guardRes.AllowPattern = allowPattern
		return guardRes
	}

	switch mode {
	case config.ModeAsk:
		if parsed.Simple && matchSimpleAllow(sessionAllow, parsed.Canonical) != "" {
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

	case config.ModeAuto:
		guardRes.Decision = DecisionAllow
		guardRes.Reason = "allowed inside Seatbelt under disk-opted auto mode"
		return guardRes

	case config.ModeSandboxAuto:
		if autopilot {
			return applyAutopilotSandboxShell(guardRes, rawCmd, parsed, canApproveSession, allowPattern)
		}
		return e.applySandboxAutoGuard(guardRes, canApproveSession, allowPattern, rail)

	default:
		guardRes.Decision = DecisionAsk
		guardRes.CanApproveSession = canApproveSession
		guardRes.AllowPattern = allowPattern
		return guardRes
	}
}

func applyAutopilotSandboxShell(
	guardRes EvalResult,
	rawCmd string,
	parsed ParsedShell,
	canApproveSession bool,
	allowPattern string,
) EvalResult {
	if highRisk := matchAutopilotHighRiskShell(rawCmd, parsed); highRisk != "" {
		guardRes.Decision = DecisionAsk
		guardRes.Reason = highRisk
		guardRes.CanApproveSession = canApproveSession
		guardRes.AllowPattern = allowPattern
		return guardRes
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
		"qwg_vault_query", "qwg_vault_status", "qwg_episodic_recover":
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
