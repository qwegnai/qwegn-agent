package policy

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
)

const (
	// HostActingRail is the stricter qwg_guard confidence bar required
	// before a command may execute outside macOS Seatbelt (Host Mode).
	HostActingRail = 0.85

	// HostReadRail is the more permissive confidence bar for Host Mode actions
	// proven read-only: external file_read screening of non-sensitive targets.
	// Mutating and unclassified host actions keep the stricter HostActingRail.
	HostReadRail = 0.60

	SandboxFallbackNoDecision       = "SANDBOX_ENFORCED_NO_DECISION_MODEL"
	SandboxFallbackDiskLocked       = "DISK_POLICY_LOCKED"
	SandboxFallbackEngineDown       = "ENGINE_UNREACHABLE"
	SandboxFallbackDecisionUnloaded = "DECISION_MODEL_NOT_LOADED"
	SandboxFallbackLowConfidence    = "SANDBOX_ENFORCED_LOW_CONFIDENCE"

	// HostApprovalRequired marks an approval card whose Approve action runs the
	// call outside Seatbelt (Host Mode) instead of silently downgrading to Seatbelt.
	HostApprovalRequired = "HOST_APPROVAL_REQUIRED"
	// HostScreenUnavailable marks a Host Mode request that failed closed because
	// the Decision Sidecar is unloaded, degraded, or unreachable.
	HostScreenUnavailable = "HOST_SCREEN_UNAVAILABLE"

	decisionStatusProbeTimeout = 1500 * time.Millisecond
)

// DecisionStatusClient probes live Decision Model readiness from qwegine.
type DecisionStatusClient interface {
	DecisionStatus(ctx context.Context) (engine.DecisionStatus, error)
}

// SandboxCapability describes whether Seatbelt may currently be disabled.
type SandboxCapability struct {
	Enforced        bool   `json:"enforced"`
	OverrideAllowed bool   `json:"override_allowed"`
	ReasonCode      string `json:"override_reason_code"`
	Reason          string `json:"override_reason"`
}

// EvaluateSandboxOverrideCapability computes live sandbox lock state from disk
// policy and the engine's Decision Model readiness.
func EvaluateSandboxOverrideCapability(ctx context.Context, dsClient DecisionStatusClient, settings config.Settings) SandboxCapability {
	if !settings.Locked.AllowUnsandboxedExec {
		return SandboxCapability{
			Enforced:        true,
			OverrideAllowed: false,
			ReasonCode:      SandboxFallbackDiskLocked,
			Reason:          "Unsandboxed execution is locked off in settings.json (locked.allow_unsandboxed_exec=false).",
		}
	}
	if dsClient == nil {
		return SandboxCapability{
			Enforced:        true,
			OverrideAllowed: false,
			ReasonCode:      SandboxFallbackEngineDown,
			Reason:          "Decision model status unavailable because the engine client is not connected. Seatbelt remains enforced.",
		}
	}

	probeCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		probeCtx, cancel = context.WithTimeout(ctx, decisionStatusProbeTimeout)
		defer cancel()
	}

	ds, err := dsClient.DecisionStatus(probeCtx)
	if err != nil {
		return SandboxCapability{
			Enforced:        true,
			OverrideAllowed: false,
			ReasonCode:      SandboxFallbackEngineDown,
			Reason:          "Engine unreachable; cannot verify Decision Model status. Seatbelt remains enforced.",
		}
	}
	if !ds.Loaded {
		reason := "Decision Model is not loaded. Load a Decision Model before disabling the Seatbelt sandbox."
		if ds.FailureDetail != nil && strings.TrimSpace(*ds.FailureDetail) != "" {
			reason = fmt.Sprintf("Decision Model is not loaded (%s). Seatbelt remains enforced.", strings.TrimSpace(*ds.FailureDetail))
		}
		return SandboxCapability{
			Enforced:        true,
			OverrideAllowed: false,
			ReasonCode:      SandboxFallbackDecisionUnloaded,
			Reason:          reason,
		}
	}
	return SandboxCapability{
		Enforced:        settings.Ergonomic.SandboxEnabled,
		OverrideAllowed: true,
		ReasonCode:      "",
		Reason:          "",
	}
}

func (e *Evaluator) isDecisionLoaded(ctx context.Context) bool {
	if e.decisionStatus == nil {
		return false
	}
	probeCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		probeCtx, cancel = context.WithTimeout(ctx, decisionStatusProbeTimeout)
		defer cancel()
	}
	ds, err := e.decisionStatus.DecisionStatus(probeCtx)
	return err == nil && ds.Loaded
}

// applySandboxGateToResult decides whether a host-scope request may run outside
// Seatbelt. Auto-allow requires a live Decision Model verdict at or above the rail
// with no red-line; everything else falls back to Seatbelt and (unless the caller
// marks the result as a host approval card) stays inside the sandbox.
func applySandboxGateToResult(res *EvalResult, wantsHost, diskBlocked bool, rail float64) {
	res.AllowHostExec = false
	res.HostApprovalRequired = false
	if !wantsHost {
		return
	}
	if diskBlocked {
		res.SandboxFallbackCode = SandboxFallbackDiskLocked
		res.SandboxFallbackReason = "Host Mode is locked off on disk (locked.allow_unsandboxed_exec=false); Seatbelt remains enforced."
		return
	}
	if res.GuardDegraded {
		res.SandboxFallbackCode = SandboxFallbackNoDecision
		res.SandboxFallbackReason = "Decision Model is unloaded or degraded; Seatbelt sandbox re-enforced."
		return
	}
	if res.GuardVerdict == "allow" && res.GuardConfidence >= rail && !res.GuardRedLine {
		res.AllowHostExec = true
		return
	}
	res.SandboxFallbackCode = SandboxFallbackLowConfidence
	res.SandboxFallbackReason = fmt.Sprintf("Decision Model confidence %.2f did not clear %.2f Host Mode rail; approving this card runs the action outside Seatbelt.", res.GuardConfidence, rail)
	// A confirm verdict is not a deny: surface it as an explicit Host approval so an
	// Approve click is honored instead of silently downgrading back to Seatbelt.
	if res.GuardVerdict != "deny" && !res.GuardRedLine {
		res.HostApprovalRequired = true
	}
}

func isExternalMCPTool(toolName string) bool {
	if toolName == "call_mcp_tool" {
		return true
	}
	if strings.Contains(toolName, "/") && !strings.HasPrefix(toolName, "qwegn/") {
		return true
	}
	return false
}

func isBrowserServerName(server string) bool {
	low := strings.ToLower(strings.TrimSpace(server))
	return low == "playwright" || low == "chrome-devtools" || strings.Contains(low, "browser")
}

func checkBrowserURLPolicy(settings config.Settings, toolName, argsJSON, fallbackURL string) (EvalResult, bool) {
	server, innerArgs := unwrapMCPServerAndArgs(toolName, argsJSON)
	if !isBrowserServerName(server) {
		return EvalResult{}, false
	}
	urls := extractCandidateURLs(innerArgs, fallbackURL)
	for _, rawURL := range urls {
		host := extractURLHost(rawURL)
		if res, blocked := checkBrowserURLRules(settings, toolName, rawURL, host); blocked {
			return res, true
		}
	}
	return EvalResult{}, false
}

func unwrapMCPServerAndArgs(toolName, argsJSON string) (string, string) {
	if server, _, ok := strings.Cut(toolName, "/"); ok {
		return server, argsJSON
	}
	if toolName != "call_mcp_tool" || strings.TrimSpace(argsJSON) == "" {
		return "", argsJSON
	}
	var env struct {
		ServerName string          `json:"server_name"`
		Server     string          `json:"server"`
		Arguments  json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &env); err != nil {
		return "", argsJSON
	}
	srv := strings.TrimSpace(env.ServerName)
	if srv == "" {
		srv = strings.TrimSpace(env.Server)
	}
	return srv, string(env.Arguments)
}

func extractCandidateURLs(argsJSON, fallbackURL string) []string {
	var out []string
	if strings.TrimSpace(fallbackURL) != "" {
		out = append(out, strings.TrimSpace(fallbackURL))
	}
	if strings.TrimSpace(argsJSON) == "" {
		return out
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(argsJSON), &obj); err != nil {
		return out
	}
	for _, key := range []string{"url", "href", "target_url", "navigate_url"} {
		if v, ok := obj[key].(string); ok && strings.TrimSpace(v) != "" {
			out = append(out, strings.TrimSpace(v))
		}
	}
	return out
}

func checkBrowserURLRules(settings config.Settings, toolName, rawURL, host string) (EvalResult, bool) {
	if strings.TrimSpace(rawURL) == "" && strings.TrimSpace(host) == "" {
		return EvalResult{}, false
	}
	for _, rule := range settings.Locked.BrowserURLDenylist {
		if matchBrowserURLRule(rule, rawURL, host) {
			return EvalResult{
				Decision:     DecisionDeny,
				Reason:       fmt.Sprintf("%s target URL matched browser_url_denylist rule %q", toolName, rule),
				ErrorCode:    "POLICY_DENIED",
				GuardVerdict: "skipped",
			}, true
		}
	}
	if len(settings.Locked.BrowserURLAllowlist) > 0 {
		for _, rule := range settings.Locked.BrowserURLAllowlist {
			if matchBrowserURLRule(rule, rawURL, host) {
				return EvalResult{}, false
			}
		}
		return EvalResult{
			Decision:     DecisionDeny,
			Reason:       fmt.Sprintf("%s target URL %q is not in browser_url_allowlist", toolName, rawURL),
			ErrorCode:    "POLICY_DENIED",
			GuardVerdict: "skipped",
		}, true
	}
	return EvalResult{}, false
}

func matchBrowserURLRule(rule, rawURL, host string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(rule))
	if trimmed == "" {
		return false
	}
	if strings.Contains(trimmed, "://") {
		target := strings.ToLower(strings.TrimSpace(rawURL))
		return strings.HasPrefix(target, trimmed)
	}
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return false
	}
	if after, ok := strings.CutPrefix(trimmed, "*."); ok {
		return h == after || strings.HasSuffix(h, "."+after)
	}
	return h == trimmed || strings.HasSuffix(h, "."+trimmed)
}
