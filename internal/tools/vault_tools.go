package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/vault"
)

// SecretVault is the narrow interface tools need from internal/vault.Manager.
type SecretVault interface {
	Status() vault.VaultStatus
	ListMetadata(ctx context.Context) ([]vault.SecretMetadata, error)
	ListMetadataForSession(ctx context.Context, sessionID string) ([]vault.SecretMetadata, error)
	GetMetadataByName(ctx context.Context, name string) (vault.SecretMetadata, error)
	ResolveForHTTP(ctx context.Context, name, targetURL, actorKind, actorID string) ([]byte, vault.SecretMetadata, error)
	OpenPipeFD(ctx context.Context, name, binary, actorKind, actorID string, writeTimeout time.Duration) (*os.File, []byte, vault.SecretMetadata, error)
	ResolveForEnv(ctx context.Context, name, binary, actorKind, actorID string, requireBin bool) ([]byte, vault.SecretMetadata, error)
	MintTOTP(ctx context.Context, name, actorKind, actorID string) (code string, period, remainingSec int, meta vault.SecretMetadata, err error)
}

// SecretRequestPayload carries parameters from request_secret to the loop broker.
type SecretRequestPayload struct {
	Name         string   `json:"name"`
	Description  string   `json:"description,omitempty"`
	ExposureMode string   `json:"exposure_mode,omitempty"`
	AllowedHosts []string `json:"allowed_hosts,omitempty"`
	AllowedBins  []string `json:"allowed_bins,omitempty"`
	HeaderName   string   `json:"header_name,omitempty"`
	HeaderFormat string   `json:"header_format,omitempty"`
	Reason       string   `json:"reason,omitempty"`
}

// SecretRequestResult reports the outcome of a blind secret entry prompt.
type SecretRequestResult struct {
	Status     string `json:"status"`
	SecretName string `json:"name,omitempty"`
	SecretID   string `json:"secret_id,omitempty"`
}

// VaultToolDefs returns the post-prefix Vault tool definitions (preserving the frozen 8-tool prefix).
func VaultToolDefs(includeRequestSecret bool) []engine.ToolDef {
	defs := []engine.ToolDef{
		vaultListSecretsToolDef(),
		vaultHTTPToolDef(),
		vaultTOTPToolDef(),
		runShellWithSecretsToolDef(),
	}
	if includeRequestSecret {
		defs = append(defs, requestSecretToolDef())
	}
	return defs
}

func buildVaultTools(sv SecretVault, runner sandbox.Runner, vaultHTTPClient *http.Client) []Tool {
	return []Tool{
		&builtinTool{
			name:            "vault_list_secrets",
			mutating:        false,
			concurrencySafe: true,
			def:             vaultListSecretsToolDef(),
			fn: func(ctx context.Context, env ExecEnv, _ json.RawMessage) (Output, error) {
				return executeVaultListSecrets(ctx, sv, env)
			},
		},
		&builtinTool{
			name:     "request_secret",
			mutating: true,
			def:      requestSecretToolDef(),
			fn:       executeRequestSecret,
		},
		&builtinTool{
			name:     "vault_http",
			mutating: true,
			def:      vaultHTTPToolDef(),
			fn: func(ctx context.Context, env ExecEnv, args json.RawMessage) (Output, error) {
				return executeVaultHTTP(ctx, sv, vaultHTTPClient, env, args)
			},
		},
		&builtinTool{
			name:     "vault_totp",
			mutating: true,
			def:      vaultTOTPToolDef(),
			fn: func(ctx context.Context, env ExecEnv, args json.RawMessage) (Output, error) {
				return executeVaultTOTP(ctx, sv, env, args)
			},
		},
		&builtinTool{
			name:     "run_shell_with_secrets",
			mutating: true,
			def:      runShellWithSecretsToolDef(),
			fn: func(ctx context.Context, env ExecEnv, args json.RawMessage) (Output, error) {
				return executeRunShellWithSecrets(ctx, sv, runner, env, args)
			},
		},
	}
}

func vaultListSecretsToolDef() engine.ToolDef {
	return engine.ToolDef{
		Type: "function",
		Function: engine.ToolFunction{
			Name:        "vault_list_secrets",
			Description: "List metadata (name, exposure mode, allowed hosts/bins, last used) for Secrets Vault entries. Never returns secret values.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
		},
	}
}

func requestSecretToolDef() engine.ToolDef {
	return engine.ToolDef{
		Type: "function",
		Function: engine.ToolFunction{
			Name:        "request_secret",
			Description: "Ask the user to enter or grant a Vault secret out-of-band via a blind entry card. The secret value is never sent to the model.",
			Parameters:  json.RawMessage(`{"type":"object","required":["name"],"properties":{"name":{"type":"string"},"description":{"type":"string"},"exposure_mode":{"type":"string","enum":["http","http_basic","http_hmac","pipe_fd","env","totp"]},"allowed_hosts":{"type":"array","items":{"type":"string"}},"allowed_bins":{"type":"array","items":{"type":"string"}},"header_name":{"type":"string"},"header_format":{"type":"string"},"reason":{"type":"string"}},"additionalProperties":false}`),
		},
	}
}

func runShellWithSecretsToolDef() engine.ToolDef {
	return engine.ToolDef{
		Type: "function",
		Function: engine.ToolFunction{
			Name:        "run_shell_with_secrets",
			Description: "Run a simple command inside the network-isolated Seatbelt sandbox with explicitly bound pipe_fd or env Vault secrets. Streams stdout/stderr through Aho-Corasick redaction.",
			Parameters:  json.RawMessage(`{"type":"object","required":["command","secrets"],"properties":{"command":{"type":"string"},"secrets":{"type":"array","minItems":1,"items":{"type":"string"}},"cwd":{"type":"string"},"timeout_seconds":{"type":"integer","minimum":1,"maximum":600}},"additionalProperties":false}`),
		},
	}
}

func vaultTOTPToolDef() engine.ToolDef {
	return engine.ToolDef{
		Type: "function",
		Function: engine.ToolFunction{
			Name:        "vault_totp",
			Description: "Mint a short-lived RFC 6238 2FA code from a totp-mode Vault secret without exposing the underlying seed.",
			Parameters:  json.RawMessage(`{"type":"object","required":["name"],"properties":{"name":{"type":"string"}},"additionalProperties":false}`),
		},
	}
}

func executeVaultTOTP(ctx context.Context, sv SecretVault, env ExecEnv, rawArgs json.RawMessage) (Output, error) {
	if sv == nil {
		return Output{ErrorCode: "VAULT_UNAVAILABLE", VaultDenied: true}, errors.New("vault_totp: vault unavailable")
	}
	var args struct {
		Name string `json:"name"`
	}
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return Output{ErrorCode: "INVALID_ARGS"}, err
	}
	name := strings.TrimSpace(args.Name)
	if err := vault.ValidateSecretName(name); err != nil {
		return Output{ErrorCode: "SECRET_KEY_RESERVED"}, err
	}
	actorKind, actorID := resolveActor(env)
	code, period, remaining, _, err := sv.MintTOTP(ctx, name, actorKind, actorID)
	if err != nil {
		return Output{ErrorCode: "VAULT_DENIED", VaultDenied: true}, fmt.Errorf("vault_totp: %w", err)
	}
	if env.Redactor != nil && len(code) >= 6 {
		env.Redactor.RegisterSecret([]byte(code))
	}
	payload, err := json.Marshal(map[string]any{
		"secret":             name,
		"code":               code,
		"period_seconds":     period,
		"expires_in_seconds": remaining,
	})
	if err != nil {
		return Output{}, err
	}
	return Output{Raw: payload}, nil
}

func executeVaultListSecrets(ctx context.Context, sv SecretVault, env ExecEnv) (Output, error) {
	if sv == nil {
		return Output{ErrorCode: "VAULT_UNAVAILABLE"}, errors.New("vault_list_secrets: vault unavailable")
	}
	actorKind, actorID := resolveActor(env)
	sessID := ""
	if actorKind == "session" {
		sessID = actorID
	}
	items, err := sv.ListMetadataForSession(ctx, sessID)
	if err != nil {
		return Output{ErrorCode: "VAULT_ERROR"}, err
	}
	payload, err := json.Marshal(map[string]any{
		"status":  sv.Status(),
		"secrets": items,
	})
	if err != nil {
		return Output{}, err
	}
	return Output{Raw: payload}, nil
}

func executeRequestSecret(ctx context.Context, env ExecEnv, rawArgs json.RawMessage) (Output, error) {
	if env.RequestSecret == nil {
		return Output{ErrorCode: "UNAVAILABLE"}, errors.New("request_secret: interactive secret broker unavailable")
	}
	var req SecretRequestPayload
	if err := decodeStrictArgs(rawArgs, &req); err != nil {
		return Output{ErrorCode: "INVALID_ARGS"}, err
	}
	if err := vault.ValidateSecretName(req.Name); err != nil {
		return Output{ErrorCode: "SECRET_KEY_RESERVED"}, err
	}
	res, err := env.RequestSecret(ctx, req)
	if err != nil {
		return Output{ErrorCode: "SECRET_REQUEST_FAILED"}, err
	}
	payload, err := json.Marshal(res)
	if err != nil {
		return Output{}, err
	}
	return Output{Raw: payload}, nil
}

type runShellWithSecretsArgs struct {
	Command        string   `json:"command"`
	Secrets        []string `json:"secrets"`
	Cwd            string   `json:"cwd"`
	TimeoutSeconds int      `json:"timeout_seconds"`
}

func executeRunShellWithSecrets(ctx context.Context, sv SecretVault, runner sandbox.Runner, env ExecEnv, rawArgs json.RawMessage) (Output, error) {
	args, timeout, err := checkRunShellWithSecretsPreconditions(sv, runner, env, rawArgs)
	if err != nil {
		return Output{ErrorCode: "INVALID_ARGS", VaultDenied: sv == nil}, err
	}
	metas, hasPipeFD, err := loadBoundSecretMetas(ctx, sv, args.Secrets)
	if err != nil {
		return Output{ErrorCode: "VAULT_DENIED", VaultDenied: true}, err
	}
	argv, targetBin, err := parseSecretShellTarget(args.Command, hasPipeFD)
	if err != nil {
		return Output{ErrorCode: "INVALID_ARGS", VaultDenied: true}, err
	}
	redactor, cleanup := resolveRunRedactor(env.Redactor)
	defer cleanup()

	envVars := cloneEnvMap(env.EnvVars)
	extraFiles, err := bindShellSecrets(ctx, sv, metas, targetBin, env, envVars, redactor, timeout)
	if err != nil {
		closeFiles(extraFiles)
		return Output{ErrorCode: "VAULT_DENIED", VaultDenied: true}, err
	}
	defer clear(envVars)

	var directExec []string
	if hasPipeFD {
		directExec = argv
	}
	liveOut := newStreamRedactorPair(redactor, env.OnOutput)
	res, runErr := runner.RunShell(ctx, sandbox.ShellRequest{
		Command:                args.Command,
		DirectExec:             directExec,
		ExtraFiles:             extraFiles,
		Cwd:                    args.Cwd,
		WorkspaceRoot:          env.Jail.WorkspacePath(),
		ScratchEnvDir:          env.Jail.ScratchEnvDir(),
		AgentDataDir:           env.AgentDataDir,
		RealHomeDir:            env.RealHomeDir,
		EnvAllowlist:           env.EnvAllowlist,
		EnvVars:                envVars,
		SandboxExtraReadPaths:  env.SandboxExtraReadPaths,
		SandboxExtraWritePaths: env.SandboxExtraWritePaths,
		HostExec:               false,
		FullAccessEnv:          false,
		Timeout:                timeout,
		OnOutput:               liveOut.emit,
	})
	return finishSecretShellOutput(redactor, res, runErr)
}

func checkRunShellWithSecretsPreconditions(sv SecretVault, runner sandbox.Runner, env ExecEnv, rawArgs json.RawMessage) (runShellWithSecretsArgs, time.Duration, error) {
	if sv == nil {
		return runShellWithSecretsArgs{}, 0, errors.New("run_shell_with_secrets: vault unavailable")
	}
	if runner == nil {
		return runShellWithSecretsArgs{}, 0, errors.New("run_shell_with_secrets: sandbox runner unavailable")
	}
	if env.Jail == nil || env.Jail.WorkspaceRoot() == nil {
		return runShellWithSecretsArgs{}, 0, ErrNoWorkspace
	}
	return parseRunShellWithSecretsArgs(rawArgs, env)
}

func parseSecretShellTarget(cmd string, hasPipeFD bool) ([]string, string, error) {
	argv, err := splitSimplePOSIXArgs(cmd)
	if err != nil && hasPipeFD {
		return nil, "", fmt.Errorf("run_shell_with_secrets: pipe_fd requires simple command: %w", err)
	}
	targetBin := ""
	if len(argv) > 0 {
		targetBin = filepath.Base(argv[0])
	}
	return argv, targetBin, nil
}

func resolveRunRedactor(r *vault.SessionRedactor) (*vault.SessionRedactor, func()) {
	if r != nil {
		return r, func() {}
	}
	created := vault.NewSessionRedactor()
	return created, created.Clear
}

func finishSecretShellOutput(redactor *vault.SessionRedactor, res sandbox.ShellResult, runErr error) (Output, error) {
	// Scrub stdout and stderr through separate stream redactors + Flush() BEFORE combineShellOutput/BudgetOutput.
	cleanStdout := redactCompleteStream(redactor, res.Stdout)
	cleanStderr := redactCompleteStream(redactor, res.Stderr)
	combined := combineShellOutput(cleanStdout, cleanStderr, res.ExitCode, res.ErrorCode)
	exitCode := res.ExitCode
	out := Output{Raw: combined, ExitCode: &exitCode, ErrorCode: res.ErrorCode}
	if runErr != nil {
		return out, errors.New(redactor.RedactString(runErr.Error()))
	}
	return out, nil
}

func parseRunShellWithSecretsArgs(rawArgs json.RawMessage, env ExecEnv) (runShellWithSecretsArgs, time.Duration, error) {
	var args runShellWithSecretsArgs
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return runShellWithSecretsArgs{}, 0, err
	}
	args.Command = strings.TrimSpace(args.Command)
	if args.Command == "" {
		return runShellWithSecretsArgs{}, 0, fmt.Errorf("%w: command is required", ErrInvalidArgs)
	}
	if len(args.Secrets) == 0 {
		return runShellWithSecretsArgs{}, 0, fmt.Errorf("%w: at least one secret is required", ErrInvalidArgs)
	}
	if cwd := strings.TrimSpace(args.Cwd); cwd != "" {
		resolved, err := resolveShellCwd(cwd, env.Jail.WorkspacePath(), env.Jail.ArtifactsPath(), env.Jail.ScratchWorkPath())
		if err != nil {
			return runShellWithSecretsArgs{}, 0, err
		}
		args.Cwd = resolved
	}
	timeout := env.ToolTimeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	if args.TimeoutSeconds > 0 {
		if reqTimeout := time.Duration(args.TimeoutSeconds) * time.Second; reqTimeout < timeout {
			timeout = reqTimeout
		}
	}
	return args, timeout, nil
}

func loadBoundSecretMetas(ctx context.Context, sv SecretVault, names []string) ([]vault.SecretMetadata, bool, error) {
	seen := make(map[string]struct{}, len(names))
	metas := make([]vault.SecretMetadata, 0, len(names))
	hasPipeFD := false
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		meta, err := sv.GetMetadataByName(ctx, name)
		if err != nil {
			return nil, false, err
		}
		if meta.ExposureMode == vault.ExposureHTTP {
			return nil, false, fmt.Errorf("secret %q uses http mode; use vault_http instead", meta.Name)
		}
		if meta.ExposureMode == vault.ExposurePipeFD {
			hasPipeFD = true
		}
		metas = append(metas, meta)
	}
	if len(metas) == 0 {
		return nil, false, errors.New("no valid secrets specified")
	}
	return metas, hasPipeFD, nil
}

func bindShellSecrets(
	ctx context.Context,
	sv SecretVault,
	metas []vault.SecretMetadata,
	targetBin string,
	env ExecEnv,
	envVars map[string]string,
	redactor *vault.SessionRedactor,
	timeout time.Duration,
) ([]*os.File, error) {
	actorKind, actorID := resolveActor(env)
	var extraFiles []*os.File
	for _, meta := range metas {
		switch meta.ExposureMode {
		case vault.ExposurePipeFD:
			r, plain, _, err := sv.OpenPipeFD(ctx, meta.Name, targetBin, actorKind, actorID, timeout)
			if err != nil {
				return extraFiles, err
			}
			redactor.RegisterSecret(plain)
			clear(plain)
			fdNum := 3 + len(extraFiles)
			extraFiles = append(extraFiles, r)
			envVars["QWG_SECRET_FD_"+meta.Name] = fmt.Sprintf("/dev/fd/%d", fdNum)
		case vault.ExposureEnv:
			plain, _, err := sv.ResolveForEnv(ctx, meta.Name, targetBin, actorKind, actorID, true)
			if err != nil {
				return extraFiles, err
			}
			redactor.RegisterSecret(plain)
			envVars[meta.Name] = string(plain)
			clear(plain)
		default:
			return extraFiles, fmt.Errorf("unsupported exposure mode %q for %q", meta.ExposureMode, meta.Name)
		}
	}
	return extraFiles, nil
}

func resolveActor(env ExecEnv) (kind, id string) {
	kind = env.ActorKind
	if kind == "" {
		kind = "session"
	}
	id = env.ActorID
	if id == "" {
		id = env.SessionID
	}
	return kind, id
}

func cloneEnvMap(src map[string]string) map[string]string {
	dst := make(map[string]string, len(src)+4)
	maps.Copy(dst, src)
	return dst
}

func closeFiles(files []*os.File) {
	for _, f := range files {
		if f != nil {
			_ = f.Close()
		}
	}
}

func redactCompleteStream(redactor *vault.SessionRedactor, data []byte) []byte {
	if len(data) == 0 || redactor == nil {
		return data
	}
	sw := redactor.NewStreamWriter()
	out := sw.Write(data)
	out = append(out, sw.Flush()...)
	return out
}

type streamRedactorPair struct {
	out *vault.StreamWriter
	err *vault.StreamWriter
	cb  func(stream string, chunk []byte)
}

func newStreamRedactorPair(redactor *vault.SessionRedactor, cb func(stream string, chunk []byte)) *streamRedactorPair {
	if cb == nil {
		return &streamRedactorPair{}
	}
	return &streamRedactorPair{
		out: redactor.NewStreamWriter(),
		err: redactor.NewStreamWriter(),
		cb:  cb,
	}
}

func (p *streamRedactorPair) emit(stream string, chunk []byte) {
	if p == nil || p.cb == nil || len(chunk) == 0 {
		return
	}
	var scrubbed []byte
	if stream == "stderr" {
		scrubbed = p.err.Write(chunk)
	} else {
		scrubbed = p.out.Write(chunk)
	}
	if len(scrubbed) > 0 {
		p.cb(stream, scrubbed)
	}
}

type posixSplitter struct {
	args         []string
	cur          strings.Builder
	inSingle     bool
	inDouble     bool
	escaped      bool
	tokenStarted bool
}

func (s *posixSplitter) step(c byte) error {
	if s.escaped {
		s.cur.WriteByte(c)
		s.escaped = false
		s.tokenStarted = true
		return nil
	}
	if s.inSingle {
		if c == '\'' {
			s.inSingle = false
		} else {
			s.cur.WriteByte(c)
		}
		return nil
	}
	if s.inDouble {
		return handleDoubleQuoteByte(c, &s.cur, &s.inDouble, &s.escaped)
	}
	return s.stepUnquoted(c)
}

func (s *posixSplitter) stepUnquoted(c byte) error {
	switch c {
	case '\\':
		s.escaped = true
		s.tokenStarted = true
	case '\'':
		s.inSingle = true
		s.tokenStarted = true
	case '"':
		s.inDouble = true
		s.tokenStarted = true
	case ' ', '\t':
		if s.tokenStarted {
			s.args = append(s.args, s.cur.String())
			s.cur.Reset()
			s.tokenStarted = false
		}
	case '|', '&', ';', '<', '>', '(', ')', '$', '`', '\n', '\r', '\x00':
		return fmt.Errorf("disallowed shell metacharacter %q", c)
	default:
		s.cur.WriteByte(c)
		s.tokenStarted = true
	}
	return nil
}

func splitSimplePOSIXArgs(cmd string) ([]string, error) {
	var s posixSplitter
	for i := range len(cmd) {
		if err := s.step(cmd[i]); err != nil {
			return nil, err
		}
	}
	if s.inSingle || s.inDouble || s.escaped {
		return nil, errors.New("unterminated quote or escape")
	}
	if s.tokenStarted {
		s.args = append(s.args, s.cur.String())
	}
	if len(s.args) == 0 {
		return nil, errors.New("empty command")
	}
	return s.args, nil
}

func handleDoubleQuoteByte(c byte, cur *strings.Builder, inDouble, escaped *bool) error {
	switch c {
	case '"':
		*inDouble = false
	case '\\':
		*escaped = true
	case '$', '`', '\x00':
		return fmt.Errorf("disallowed expansion character %q", c)
	default:
		cur.WriteByte(c)
	}
	return nil
}
