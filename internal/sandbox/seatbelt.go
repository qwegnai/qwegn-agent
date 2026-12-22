package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/config"
)

const baselineSBPLHeader = `(version 1)
(deny default)

;; Process lifecycle & minimal BSD/Mach services (no SecurityServer/Keychain or CoreServices IPC, no global POSIX shm)
(allow process-exec*)
(allow process-fork)
(allow signal (target same-sandbox))
(allow sysctl-read)
(allow mach-lookup
  (global-name "com.apple.system.logger")
  (global-name "com.apple.bsd.dirhelper"))
(allow file-ioctl (literal "/dev/null") (literal "/dev/tty") (literal "/dev/dtracehelper"))

;; Metadata traversal (stat parent dirs without reading real $HOME directory listings)
(allow file-read-metadata)

;; Read-only OS & Apple Silicon developer toolchains
(allow file-read*
  (literal "/")
  (subpath "/System")
  (subpath "/usr/lib")
  (subpath "/usr/share")
  (subpath "/usr/bin")
  (subpath "/usr/sbin")
  (subpath "/usr/libexec")
  (subpath "/usr/include")
  (subpath "/bin")
  (subpath "/sbin")
  (subpath "/opt/homebrew")
  (subpath "/usr/local")
  (subpath "/Library/Developer")
  (subpath "/Applications/Xcode.app")
  (subpath "/Library/Frameworks")
  (subpath "/Library/Preferences")
  (literal "/dev/null")
  (literal "/dev/zero")
  (literal "/dev/random")
  (literal "/dev/urandom")
  (literal "/dev/fd")
  (subpath "/dev/fd")
  (literal "/private/etc/localtime")
  (literal "/private/etc/passwd")
  (literal "/private/etc/group")
  (literal "/private/etc/protocols")
  (literal "/private/etc/services")
  (subpath "/private/etc/ssl")
  (subpath "/private/var/db/timezone")
  (subpath "/private/var/select"))
`

const baselineSBPLFooter = `
;; Deny entire ~/.qwg data dir BEFORE carving out only validated SCRATCH_ENV (~/.qwg/agent/scratch/<uuidv7>/env)
(deny file-read* file-write*
  (subpath (param "AGENT_DATA_DIR")))

;; Read-write jail: active workspace + validated scratch/<session_id>/env/ only
(allow file-read* file-write*
  (subpath (param "WORKSPACE"))
  (subpath (param "SCRATCH_ENV")))
(allow file-write*
  (literal "/dev/null")
  (literal "/dev/zero"))

;; Terminal hard denies (last-match-wins: blocks network incl. localhost:8080, privileged tools, all 10 credential trees)
(deny network*)
(deny process-exec
  (literal "/usr/bin/sudo")
  (literal "/usr/bin/su")
  (literal "/usr/bin/osascript")
  (literal "/usr/bin/security")
  (literal "/usr/bin/open"))
(deny file-read* file-write*
  (subpath (param "REAL_HOME_SSH"))
  (subpath (param "REAL_HOME_AWS"))
  (subpath (param "REAL_HOME_GNUPG"))
  (subpath (param "REAL_HOME_KUBE"))
  (subpath (param "REAL_HOME_GCLOUD"))
  (subpath (param "REAL_HOME_KEYCHAINS"))
  (subpath (param "REAL_HOME_COOKIES"))
  (subpath (param "REAL_HOME_APP_KEYCHAIN"))
  (subpath (param "REAL_HOME_MAIL"))
  (subpath (param "REAL_HOME_MESSAGES")))
`

var uuidv7SegmentRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// ProfileOptions defines validated inputs for rendering an inline -p macOS Seatbelt SBPL profile.
type ProfileOptions struct {
	WorkspaceRoot          string
	ScratchEnvDir          string
	AgentDataDir           string
	RealHomeDir            string
	SandboxExtraReadPaths  []string
	SandboxExtraWritePaths []string
	AllowLoopback          bool
}

type validatedProfileParams struct {
	workspace   string
	scratchEnv  string
	agentData   string
	realHome    string
	extraReads  []string
	extraWrites []string
	profileText string
}

func validateSBPLParamValue(name, val string) error {
	if val == "" {
		return fmt.Errorf("%w: SBPL parameter %s must not be empty", ErrPathEscaped, name)
	}
	if strings.ContainsAny(val, "\x00\r\n\")") {
		return fmt.Errorf("%w: SBPL parameter %s contains forbidden characters", ErrPathEscaped, name)
	}
	return nil
}

func validateProfileOptions(opts ProfileOptions) (validatedProfileParams, error) {
	wsCanon, err := canonicalExistingDir(opts.WorkspaceRoot, "WORKSPACE")
	if err != nil {
		return validatedProfileParams{}, err
	}
	scCanon, err := canonicalExistingDir(opts.ScratchEnvDir, "SCRATCH_ENV")
	if err != nil {
		return validatedProfileParams{}, err
	}
	agentCanon, err := canonicalPathOrExisting(opts.AgentDataDir, "AGENT_DATA_DIR")
	if err != nil {
		return validatedProfileParams{}, err
	}
	homeCanon, err := canonicalPathOrExisting(opts.RealHomeDir, "REAL_HOME")
	if err != nil {
		return validatedProfileParams{}, err
	}
	if config.IsPathContained(wsCanon, agentCanon) {
		return validatedProfileParams{}, fmt.Errorf("%w: WORKSPACE %q must not be inside AGENT_DATA_DIR %q", ErrPathEscaped, wsCanon, agentCanon)
	}
	if err := validateScratchEnvLayout(scCanon, agentCanon); err != nil {
		return validatedProfileParams{}, err
	}

	extraReads, err := validateExtraPaths(opts.SandboxExtraReadPaths, agentCanon, "EXTRA_READ", config.ValidateExtraReadPath)
	if err != nil {
		return validatedProfileParams{}, err
	}
	extraWrites, err := validateExtraPaths(opts.SandboxExtraWritePaths, agentCanon, "EXTRA_WRITE", config.ValidateExtraWritePath)
	if err != nil {
		return validatedProfileParams{}, err
	}

	var sb strings.Builder
	sb.WriteString(baselineSBPLHeader)
	for i := range extraReads {
		fmt.Fprintf(&sb, "(allow file-read* (subpath (param \"EXTRA_READ_%d\")))\n", i)
	}
	for i := range extraWrites {
		fmt.Fprintf(&sb, "(allow file-read* file-write* (subpath (param \"EXTRA_WRITE_%d\")))\n", i)
	}
	sb.WriteString(baselineSBPLFooter)
	if opts.AllowLoopback {
		sb.WriteString("\n;; Opt-in local dev server bind/inbound ONLY (outbound network remains denied, protecting localhost:8080/8081)\n")
		sb.WriteString("(allow network-bind (local ip \"localhost:*\"))\n")
		sb.WriteString("(allow network-inbound (local ip \"localhost:*\"))\n")
	}

	return validatedProfileParams{
		workspace:   wsCanon,
		scratchEnv:  scCanon,
		agentData:   agentCanon,
		realHome:    homeCanon,
		extraReads:  extraReads,
		extraWrites: extraWrites,
		profileText: sb.String(),
	}, nil
}

func validateExtraPaths(rawPaths []string, agentCanon, paramLabel string, validateFn func(string) (string, error)) ([]string, error) {
	out := make([]string, 0, len(rawPaths))
	for _, raw := range rawPaths {
		clean, err := validateFn(raw)
		if err != nil {
			return nil, err
		}
		if config.IsPathContained(clean, agentCanon) {
			return nil, fmt.Errorf("%w: extra path %q inside AGENT_DATA_DIR", ErrPathEscaped, clean)
		}
		if err := validateSBPLParamValue(paramLabel, clean); err != nil {
			return nil, err
		}
		out = append(out, clean)
	}
	return out, nil
}

// validateScratchEnvLayout ensures SCRATCH_ENV is strictly <agentData>/[agent/]scratch/<uuidv7>/env
// with zero symlinks on the leaf segments so carving out SCRATCH_ENV can never expose state.db or settings.json.
func validateScratchEnvLayout(scratchEnv, agentData string) error {
	if filepath.Base(scratchEnv) != "env" {
		return fmt.Errorf("%w: SCRATCH_ENV must end with /env", ErrPathEscaped)
	}
	sessionDir := filepath.Dir(scratchEnv)
	sessionID := filepath.Base(sessionDir)
	if !uuidv7SegmentRe.MatchString(sessionID) {
		return fmt.Errorf("%w: SCRATCH_ENV parent %q must be a lowercase UUIDv7", ErrPathEscaped, sessionID)
	}
	scratchParent := filepath.Dir(sessionDir)
	if filepath.Base(scratchParent) != "scratch" {
		return fmt.Errorf("%w: SCRATCH_ENV must reside under scratch/<uuidv7>/env", ErrPathEscaped)
	}
	for _, check := range []string{scratchParent, sessionDir, scratchEnv} {
		info, err := os.Lstat(check)
		if err != nil {
			return fmt.Errorf("%w: stat %q: %w", ErrPathEscaped, check, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: SCRATCH_ENV component %q must not be a symlink", ErrSymlinkBlocked, check)
		}
	}
	if config.IsPathContained(scratchEnv, agentData) {
		wantDirect := filepath.Join(agentData, "scratch", sessionID, "env")
		wantNested := filepath.Join(agentData, "agent", "scratch", sessionID, "env")
		if scratchEnv != wantDirect && scratchEnv != wantNested {
			return fmt.Errorf("%w: SCRATCH_ENV %q violates <agent_data>/[agent/]scratch/<uuidv7>/env", ErrPathEscaped, scratchEnv)
		}
	}
	return nil
}

func canonicalExistingDir(raw, name string) (string, error) {
	if err := validateSBPLParamValue(name, raw); err != nil {
		return "", err
	}
	canon, err := filepath.EvalSymlinks(raw)
	if err != nil {
		return "", fmt.Errorf("%w: resolve %s: %w", ErrPathEscaped, name, err)
	}
	canon = filepath.Clean(canon)
	if err := validateSBPLParamValue(name, canon); err != nil {
		return "", err
	}
	info, err := os.Stat(canon)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("%w: %s %q must be an existing directory", ErrPathEscaped, name, canon)
	}
	return canon, nil
}

func canonicalPathOrExisting(raw, name string) (string, error) {
	if err := validateSBPLParamValue(name, raw); err != nil {
		return "", err
	}
	abs, err := filepath.Abs(raw)
	if err != nil {
		return "", fmt.Errorf("%w: %s: %w", ErrPathEscaped, name, err)
	}
	canon := filepath.Clean(abs)
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		canon = filepath.Clean(resolved)
	}
	if err := validateSBPLParamValue(name, canon); err != nil {
		return "", err
	}
	return canon, nil
}

func (p validatedProfileParams) sandboxExecArgs(command string) []string {
	return p.sandboxExecDirectArgs([]string{"/bin/sh", "-c", "--", command})
}

func (p validatedProfileParams) sandboxExecDirectArgs(execArgv []string) []string {
	args := []string{
		"-p", p.profileText,
		"-D", "WORKSPACE=" + p.workspace,
		"-D", "SCRATCH_ENV=" + p.scratchEnv,
		"-D", "AGENT_DATA_DIR=" + p.agentData,
		"-D", "REAL_HOME_SSH=" + filepath.Join(p.realHome, ".ssh"),
		"-D", "REAL_HOME_AWS=" + filepath.Join(p.realHome, ".aws"),
		"-D", "REAL_HOME_GNUPG=" + filepath.Join(p.realHome, ".gnupg"),
		"-D", "REAL_HOME_KUBE=" + filepath.Join(p.realHome, ".kube"),
		"-D", "REAL_HOME_GCLOUD=" + filepath.Join(p.realHome, ".config", "gcloud"),
		"-D", "REAL_HOME_KEYCHAINS=" + filepath.Join(p.realHome, "Library", "Keychains"),
		"-D", "REAL_HOME_COOKIES=" + filepath.Join(p.realHome, "Library", "Cookies"),
		"-D", "REAL_HOME_APP_KEYCHAIN=" + filepath.Join(p.realHome, "Library", "Application Support", "Keychain"),
		"-D", "REAL_HOME_MAIL=" + filepath.Join(p.realHome, "Library", "Mail"),
		"-D", "REAL_HOME_MESSAGES=" + filepath.Join(p.realHome, "Library", "Messages"),
	}
	for i, extra := range p.extraReads {
		args = append(args, "-D", fmt.Sprintf("EXTRA_READ_%d=%s", i, extra))
	}
	for i, extra := range p.extraWrites {
		args = append(args, "-D", fmt.Sprintf("EXTRA_WRITE_%d=%s", i, extra))
	}
	args = append(args, execArgv...)
	return args
}
