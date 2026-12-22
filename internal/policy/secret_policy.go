package policy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/config"
)

const (
	// ErrCodeUnattendedSecretDenied reports a secret access denied under unattended execution.
	ErrCodeUnattendedSecretDenied = "UNATTENDED_SECRET_DENIED"
	// ErrCodeUnattendedNoUserPresent reports an interactive user tool invoked inside an unattended run.
	ErrCodeUnattendedNoUserPresent = "UNATTENDED_NO_USER_PRESENT"
)

// SecretMeta carries non-secret Vault metadata onto EvalRequest without creating an L2->L1.5 import.
type SecretMeta struct {
	Name         string
	ExposureMode string // "http" | "http_basic" | "http_hmac" | "pipe_fd" | "env" | "totp"
	Scope        string // "global" | "workspace" | "session"
	SessionID    string
	AllowedHosts []string
	AllowedBins  []string
}

func isHTTPExposureMode(mode string) bool {
	return mode == "http" || mode == "http_basic" || mode == "http_hmac"
}

func checkSecretScopeAllowed(req EvalRequest, secName string, meta SecretMeta) (EvalResult, bool) {
	if meta.Scope != "session" {
		return EvalResult{}, false
	}
	if req.Unattended || req.RootSessionID == "" || meta.SessionID != req.RootSessionID {
		return denyPolicy(fmt.Sprintf("secret %q is scoped strictly to another session", secName), "SECRET_SCOPE_DENIED"), true
	}
	return EvalResult{}, false
}

func isSecretInterpreterBinary(bin string) bool {
	base := strings.ToLower(strings.TrimSpace(bin))
	if idx := strings.LastIndex(base, "/"); idx >= 0 {
		base = base[idx+1:]
	}
	switch base {
	case "sh", "bash", "zsh", "dash", "ksh", "csh", "tcsh", "fish",
		"osascript", "python", "python2", "python3",
		"node", "deno", "bun", "perl", "ruby", "awk", "gawk", "nawk",
		"php", "lua", "tclsh", "jq", "npx", "uvx", "cargo",
		"make", "go", "env", "xargs", "find":
		return true
	}
	return strings.HasPrefix(base, "python3.") || strings.HasPrefix(base, "python2.")
}

func isValidSecretNameToken(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	if name[0] < 'A' || name[0] > 'Z' {
		return false
	}
	for i := 1; i < len(name); i++ {
		c := name[i]
		if (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return !config.IsForbiddenSecretEnvKey(name)
}

func matchSingleLabelHost(pattern, targetHost string) bool {
	p := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(pattern), ":443"))
	t := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(targetHost), ":443"))
	if p == "" || t == "" {
		return false
	}
	if !strings.HasPrefix(p, "*.") {
		return p == t
	}
	suffix := strings.TrimPrefix(p, "*")
	if !strings.HasSuffix(t, suffix) {
		return false
	}
	prefix := strings.TrimSuffix(t, suffix)
	return prefix != "" && !strings.Contains(prefix, ".")
}

func denyPolicy(reason, code string) EvalResult {
	return EvalResult{Decision: DecisionDeny, Reason: reason, ErrorCode: code, GuardVerdict: "skipped"}
}

func evaluateRequestSecret(req EvalRequest) EvalResult {
	if req.Unattended {
		return denyPolicy("request_secret is unavailable inside unattended automation runs", ErrCodeUnattendedNoUserPresent)
	}
	return EvalResult{
		Decision:     DecisionAllow,
		Reason:       "out-of-band blind secret request card requires explicit human entry",
		GuardVerdict: "skipped",
	}
}

func evaluateVaultHTTP(mode config.ApprovalMode, settings config.Settings, req EvalRequest) EvalResult {
	if hit := matchToolRuleSet(settings.Locked.ToolRules.Deny, "vault_http", nil); hit != "" {
		return denyPolicy(fmt.Sprintf("vault_http matched deny rule %q", hit), "POLICY_DENIED")
	}
	if hit := matchToolRuleSet(settings.Locked.ToolRules.Ask, "vault_http", nil); hit != "" {
		return EvalResult{Decision: DecisionAsk, Reason: fmt.Sprintf("vault_http matched ask rule %q", hit), GuardVerdict: "skipped"}
	}
	secName, method, u, errRes, ok := parseVaultHTTPPolicyArgs(mode, req.ArgsJSON)
	if !ok {
		return errRes
	}
	host := strings.ToLower(u.Hostname())
	if denied, bad := checkVaultHTTPSecretMeta(req, secName, host); bad {
		return denied
	}
	pathPrefix := u.Path
	if pathPrefix == "" {
		pathPrefix = "/"
	}
	grantPattern := fmt.Sprintf("secret:%s:http:%s:%s:%s", secName, host, method, pathPrefix)
	if req.Unattended {
		return checkUnattendedSecretGrant(req, secName, grantPattern, "http")
	}
	if hasInteractiveSecretGrant(req, secName, grantPattern) {
		return EvalResult{Decision: DecisionAllow, Reason: "vault_http authorized by session secret grant", GuardVerdict: "skipped"}
	}
	return EvalResult{
		Decision:          DecisionAsk,
		Reason:            fmt.Sprintf("Send authenticated HTTPS %s to %s%s using secret %s", method, host, pathPrefix, secName),
		AllowPattern:      grantPattern,
		CanApproveSession: true,
		GuardVerdict:      "skipped",
	}
}

func parseVaultHTTPPolicyArgs(mode config.ApprovalMode, argsJSON string) (string, string, *url.URL, EvalResult, bool) {
	var args struct {
		Secret string `json:"secret"`
		Method string `json:"method"`
		URL    string `json:"url"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return "", "", nil, denyPolicy("invalid vault_http arguments", "POLICY_DENIED"), false
	}
	secName := strings.TrimSpace(args.Secret)
	if !isValidSecretNameToken(secName) {
		return "", "", nil, denyPolicy(fmt.Sprintf("invalid or reserved secret name %q", secName), "SECRET_KEY_RESERVED"), false
	}
	method := strings.ToUpper(strings.TrimSpace(args.Method))
	if method == "" {
		method = "GET"
	}
	if mode == config.ModeReadOnly && method != "GET" && method != "HEAD" {
		return "", "", nil, denyReadOnlyResult(fmt.Sprintf("vault_http %s denied in read-only mode", method)), false
	}
	u, err := validateVaultHTTPPolicyURL(args.URL)
	if err != nil {
		return "", "", nil, denyPolicy(err.Error(), "POLICY_DENIED"), false
	}
	return secName, method, u, EvalResult{}, true
}

func validateVaultHTTPPolicyURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" {
		return nil, fmt.Errorf("vault_http requires a valid https:// URL")
	}
	if u.User != nil {
		return nil, fmt.Errorf("vault_http forbids URL userinfo")
	}
	if port := u.Port(); port != "" && port != "443" {
		return nil, fmt.Errorf("vault_http forbids non-443 port %q", port)
	}
	return u, nil
}

func evaluateVaultTOTP(settings config.Settings, req EvalRequest) EvalResult {
	if hit := matchToolRuleSet(settings.Locked.ToolRules.Deny, "vault_totp", nil); hit != "" {
		return denyPolicy(fmt.Sprintf("vault_totp matched deny rule %q", hit), "POLICY_DENIED")
	}
	var args struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(req.ArgsJSON), &args); err != nil {
		return denyPolicy("invalid vault_totp arguments", "POLICY_DENIED")
	}
	secName := strings.TrimSpace(args.Name)
	if !isValidSecretNameToken(secName) {
		return denyPolicy(fmt.Sprintf("invalid or reserved secret name %q", secName), "SECRET_KEY_RESERVED")
	}
	meta, ok := req.SecretsMeta[secName]
	if !ok {
		code := "SECRET_NOT_FOUND"
		if req.Unattended {
			code = ErrCodeUnattendedSecretDenied
		}
		return denyPolicy(fmt.Sprintf("secret %q not found", secName), code)
	}
	if denied, bad := checkSecretScopeAllowed(req, secName, meta); bad {
		return denied
	}
	if meta.ExposureMode != "totp" {
		return denyPolicy(fmt.Sprintf("secret %q has mode %q, not totp", secName, meta.ExposureMode), "POLICY_DENIED")
	}
	grantPattern := fmt.Sprintf("secret:%s:totp", secName)
	if req.Unattended {
		return checkUnattendedSecretGrant(req, secName, grantPattern, "totp")
	}
	if hasInteractiveSecretGrant(req, secName, grantPattern) {
		return EvalResult{Decision: DecisionAllow, Reason: "vault_totp authorized by session secret grant", GuardVerdict: "skipped"}
	}
	return EvalResult{
		Decision:          DecisionAsk,
		Reason:            fmt.Sprintf("Mint a one-time 2FA code using secret %s", secName),
		AllowPattern:      grantPattern,
		CanApproveSession: true,
		GuardVerdict:      "skipped",
	}
}

func checkVaultHTTPSecretMeta(req EvalRequest, secName, host string) (EvalResult, bool) {
	meta, ok := req.SecretsMeta[secName]
	if !ok {
		code := "SECRET_NOT_FOUND"
		if req.Unattended {
			code = ErrCodeUnattendedSecretDenied
		}
		return denyPolicy(fmt.Sprintf("secret %q not found", secName), code), true
	}
	if denied, bad := checkSecretScopeAllowed(req, secName, meta); bad {
		return denied, true
	}
	if !isHTTPExposureMode(meta.ExposureMode) {
		return denyPolicy(fmt.Sprintf("secret %q has mode %q, not http/http_basic/http_hmac", secName, meta.ExposureMode), "POLICY_DENIED"), true
	}
	if !slices.ContainsFunc(meta.AllowedHosts, func(p string) bool { return matchSingleLabelHost(p, host) }) {
		return denyPolicy(fmt.Sprintf("host %q not in allowed_hosts for %q", host, secName), "POLICY_DENIED"), true
	}
	return EvalResult{}, false
}

func hasInteractiveSecretGrant(req EvalRequest, secName, grantPattern string) bool {
	if slices.Contains(req.SessionSecretGrants, secName) {
		return true
	}
	return slices.ContainsFunc(req.SessionAllowRules, func(r string) bool {
		return matchSecretGrant(r, grantPattern)
	})
}

func (e *Evaluator) evaluateRunShellWithSecrets(ctx context.Context, mode config.ApprovalMode, settings config.Settings, req EvalRequest) (EvalResult, error) {
	cmd, secretNames, parsed, denied, ok := prepareSecretShellRequest(settings, req)
	if !ok {
		return denied, nil
	}
	metas, hasPipeFD, denied, ok := resolveSecretShellMetas(req, secretNames)
	if !ok {
		return denied, nil
	}
	if hasPipeFD && !parsed.Simple {
		return denyPolicy("pipe_fd secrets require a single simple command (no pipes, chains, subshells, or redirections)", "POLICY_DENIED"), nil
	}
	allGranted, denied, ok := verifySecretShellBindings(settings, req, metas, secretNames, parsed)
	if !ok {
		return denied, nil
	}

	shellReq := req
	shellReq.ToolName = "run_shell"
	shellReq.Command = cmd
	shellReq.ExecutionScope = config.ScopeSandbox
	shellReq.Autopilot = false
	res, err := e.evaluateRunShell(ctx, mode, settings, shellReq)
	if err != nil {
		return EvalResult{}, err
	}
	return finalizeSecretShellResult(settings, req, cmd, parsed, metas, secretNames, allGranted, res), nil
}

func prepareSecretShellRequest(settings config.Settings, req EvalRequest) (string, []string, ParsedShell, EvalResult, bool) {
	var args struct {
		Command string   `json:"command"`
		Secrets []string `json:"secrets"`
	}
	if err := json.Unmarshal([]byte(req.ArgsJSON), &args); err != nil {
		return "", nil, ParsedShell{}, denyPolicy("invalid run_shell_with_secrets arguments", "POLICY_DENIED"), false
	}
	if len(args.Secrets) == 0 {
		return "", nil, ParsedShell{}, denyPolicy("run_shell_with_secrets requires at least one secret name", "POLICY_DENIED"), false
	}
	cmd := strings.TrimSpace(args.Command)
	if cmd == "" {
		cmd = strings.TrimSpace(req.Command)
	}
	parsed, err := ParseShellCommandWithHome(cmd, req.RealHomeDir)
	if err != nil {
		return "", nil, ParsedShell{}, denyPolicy("failed to parse shell command", "POLICY_DENIED"), false
	}
	if denied, blocked := checkShellStaticDenies(settings.Locked.ToolRules.Deny, cmd, parsed); blocked {
		return "", nil, ParsedShell{}, denied, false
	}
	if reason := CheckSecretShellExfil(parsed, cmd, args.Secrets); reason != "" {
		return "", nil, ParsedShell{}, denyPolicy(reason, "POLICY_DENIED"), false
	}
	if parsed.Program == "" || isSecretInterpreterBinary(parsed.Program) {
		return "", nil, ParsedShell{}, denyPolicy(fmt.Sprintf("interpreter or wrapper %q cannot receive vault secrets", parsed.Program), "POLICY_DENIED"), false
	}
	return cmd, args.Secrets, parsed, EvalResult{}, true
}

func resolveSecretShellMetas(req EvalRequest, secretNames []string) ([]SecretMeta, bool, EvalResult, bool) {
	hasPipeFD := false
	metas := make([]SecretMeta, 0, len(secretNames))
	for _, rawName := range secretNames {
		secName := strings.TrimSpace(rawName)
		if !isValidSecretNameToken(secName) {
			return nil, false, denyPolicy(fmt.Sprintf("invalid or reserved secret name %q", secName), "SECRET_KEY_RESERVED"), false
		}
		meta, ok := req.SecretsMeta[secName]
		if !ok {
			code := "SECRET_NOT_FOUND"
			if req.Unattended {
				code = ErrCodeUnattendedSecretDenied
			}
			return nil, false, denyPolicy(fmt.Sprintf("secret %q not found", secName), code), false
		}
		if denied, bad := checkSecretScopeAllowed(req, secName, meta); bad {
			return nil, false, denied, false
		}
		if meta.ExposureMode == "pipe_fd" {
			hasPipeFD = true
		}
		metas = append(metas, meta)
	}
	return metas, hasPipeFD, EvalResult{}, true
}

func verifySecretShellBindings(settings config.Settings, req EvalRequest, metas []SecretMeta, rawNames []string, parsed ParsedShell) (bool, EvalResult, bool) {
	allGranted := true
	for i, meta := range metas {
		secName := secretNameOrFallback(meta, rawNames[i])
		if res, blocked := validateSecretShellBinding(settings, req, secName, meta, parsed.Program, parsed); blocked {
			return false, res, false
		}
		if !req.Unattended {
			pat := secretShellGrantPattern(secName, meta.ExposureMode, parsed.Program)
			if !hasInteractiveSecretGrant(req, secName, pat) {
				allGranted = false
			}
		}
	}
	return allGranted, EvalResult{}, true
}

func finalizeSecretShellResult(
	settings config.Settings,
	req EvalRequest,
	cmd string,
	parsed ParsedShell,
	metas []SecretMeta,
	rawNames []string,
	allGranted bool,
	res EvalResult,
) EvalResult {
	if res.Decision == DecisionDeny {
		return res
	}
	if len(metas) == 1 {
		secName := secretNameOrFallback(metas[0], rawNames[0])
		res.AllowPattern = secretShellGrantPattern(secName, metas[0].ExposureMode, parsed.Program)
	}
	explicitAsk := matchShellRuleSet(settings.Locked.ToolRules.Ask, cmd, parsed) != ""
	res.AllowHostExec = false
	if req.Unattended {
		return finalizeUnattendedSecretShell(res, explicitAsk)
	}
	if !allGranted {
		res.Decision = DecisionAsk
		res.CanApproveSession = len(metas) == 1 && !explicitAsk
		if res.Reason == "" || res.GuardVerdict == "allow" {
			res.Reason = fmt.Sprintf("run_shell_with_secrets invokes %s with vault secret(s)", parsed.Program)
		}
		return res
	}
	return clearSoftAskIfGranted(res, explicitAsk, "authorized by session secret grant")
}

func finalizeUnattendedSecretShell(res EvalResult, explicitAsk bool) EvalResult {
	return clearSoftAskIfGranted(res, explicitAsk, "authorized by promoted automation secret grant")
}

func clearSoftAskIfGranted(res EvalResult, explicitAsk bool, reason string) EvalResult {
	if res.Decision == DecisionAsk && !res.GuardRedLine && !explicitAsk {
		res.Decision = DecisionAllow
		res.Reason = reason
	}
	return res
}

func secretNameOrFallback(meta SecretMeta, raw string) string {
	if meta.Name != "" {
		return meta.Name
	}
	return strings.TrimSpace(raw)
}

func secretShellGrantPattern(secName, exposureMode, targetBin string) string {
	kind := "bin"
	if exposureMode == "pipe_fd" {
		kind = "pipe"
	}
	return fmt.Sprintf("secret:%s:%s:%s", secName, kind, targetBin)
}

func validateSecretShellBinding(settings config.Settings, req EvalRequest, secName string, meta SecretMeta, targetBin string, parsed ParsedShell) (EvalResult, bool) {
	if meta.ExposureMode != "pipe_fd" && meta.ExposureMode != "env" {
		return denyPolicy(fmt.Sprintf("secret %q uses %s mode; cannot inject into run_shell_with_secrets", secName, meta.ExposureMode), "POLICY_DENIED"), true
	}
	if len(meta.AllowedBins) == 0 || !slices.Contains(meta.AllowedBins, targetBin) {
		return denyPolicy(fmt.Sprintf("binary %q is not in allowed_bins for secret %q", targetBin, secName), "POLICY_DENIED"), true
	}
	if !parsed.Simple {
		if res, blocked := checkCompoundSecretBins(secName, meta.AllowedBins, parsed.Calls); blocked {
			return res, true
		}
	}
	if !req.Unattended {
		return EvalResult{}, false
	}
	if meta.ExposureMode == "env" && !settings.Locked.AllowUnattendedEnvSecrets {
		return denyPolicy(fmt.Sprintf("env secret %q requires locked.allow_unattended_env_secrets=true", secName), ErrCodeUnattendedSecretDenied), true
	}
	res := checkUnattendedSecretGrant(req, secName, secretShellGrantPattern(secName, meta.ExposureMode, targetBin), meta.ExposureMode)
	if res.Decision != DecisionAllow {
		return res, true
	}
	return EvalResult{}, false
}

func checkCompoundSecretBins(secName string, allowedBins []string, calls []ShellCall) (EvalResult, bool) {
	for _, call := range calls {
		if isSecretInterpreterBinary(call.Bin) {
			return denyPolicy(fmt.Sprintf("interpreter or wrapper %q cannot receive vault secrets", call.Bin), "POLICY_DENIED"), true
		}
		if !slices.Contains(allowedBins, call.Bin) {
			return denyPolicy(fmt.Sprintf("binary %q is not in allowed_bins for secret %q", call.Bin, secName), "POLICY_DENIED"), true
		}
	}
	return EvalResult{}, false
}

func checkUnattendedSecretGrant(req EvalRequest, secName, grantPattern, _ string) EvalResult {
	if !slices.Contains(req.BoundSecrets, secName) {
		return denyPolicy(fmt.Sprintf("secret %q is not bound to this automation", secName), ErrCodeUnattendedSecretDenied)
	}
	for _, rule := range req.SessionAllowRules {
		if matchSecretGrant(rule, grantPattern) {
			return EvalResult{Decision: DecisionAllow, Reason: "authorized by promoted automation secret grant", GuardVerdict: "skipped"}
		}
	}
	return EvalResult{
		Decision:     DecisionDeny,
		Reason:       fmt.Sprintf("unattended automation requires promoted grant %q", grantPattern),
		ErrorCode:    ErrCodeUnattendedSecretDenied,
		AllowPattern: grantPattern,
		GuardVerdict: "skipped",
	}
}

func matchSecretGrant(grant, want string) bool {
	if grant == want {
		return true
	}
	gp := strings.SplitN(grant, ":", 6)
	wp := strings.SplitN(want, ":", 6)
	if len(gp) == 6 && len(wp) == 6 && gp[0] == "secret" && gp[2] == "http" {
		if gp[1] == wp[1] && gp[2] == wp[2] && gp[3] == wp[3] && gp[4] == wp[4] {
			return strings.HasPrefix(wp[5], gp[5])
		}
	}
	return false
}

func classifySecretHarvestPattern(p string) (blast string, matched, valid bool) {
	rest, ok := strings.CutPrefix(p, "secret:")
	if !ok {
		return "", false, false
	}
	if strings.ContainsAny(rest, "*?") {
		return "", true, false
	}
	parts := strings.SplitN(rest, ":", 5)
	if len(parts) < 2 || !isValidSecretNameToken(parts[0]) {
		return "", true, false
	}
	return describeSecretGrantParts(parts[0], parts[1], parts[2:])
}

func describeSecretGrantParts(secName, kind string, tail []string) (blast string, matched, valid bool) {
	switch kind {
	case "totp":
		if len(tail) != 0 {
			return "", true, false
		}
		return fmt.Sprintf("Mints 2FA TOTP codes using secret %s", secName), true, true
	case "http":
		if len(tail) < 3 || slices.Contains(tail[:3], "") {
			return "", true, false
		}
		return fmt.Sprintf("Uses secret %s for HTTPS %s to %s%s", secName, tail[1], tail[0], tail[2]), true, true
	case "pipe", "bin":
		if len(tail) != 1 || tail[0] == "" || isSecretInterpreterBinary(tail[0]) {
			return "", true, false
		}
		if kind == "pipe" {
			return fmt.Sprintf("Streams secret %s via pipe_fd to %s", secName, tail[0]), true, true
		}
		return fmt.Sprintf("Injects env secret %s into %s", secName, tail[0]), true, true
	default:
		return "", true, false
	}
}
