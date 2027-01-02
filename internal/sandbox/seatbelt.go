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

const baselineSBPLDenyDataDir = `
;; Deny entire ~/.qwg data dir BEFORE carving out only validated SCRATCH_ENV / ARTIFACTS_DIR / SCRATCH_WORK
(deny file-read* file-write*
  (subpath (param "AGENT_DATA_DIR")))
`

const baselineSBPLTerminalDenies = `(allow file-write*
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

var (
	uuidv7SegmentRe     = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	subagentNamespaceRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
)

// ProfileOptions defines validated inputs for rendering an inline -p macOS Seatbelt SBPL profile.
type ProfileOptions struct {
	WorkspaceRoot          string
	ScratchEnvDir          string
	ScratchWorkDir         string
	ArtifactsDir           string
	AgentDataDir           string
	RealHomeDir            string
	SandboxExtraReadPaths  []string
	SandboxExtraWritePaths []string
	AllowLoopback          bool
	ReadOnlyWorkspace      bool
}

type validatedProfileParams struct {
	workspace   string
	scratchEnv  string
	scratchWork string
	artifacts   string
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

func validateCoreProfilePaths(opts ProfileOptions) (wsCanon, scCanon, agentCanon, homeCanon string, err error) {
	if opts.WorkspaceRoot == "" && opts.ScratchWorkDir == "" && opts.ArtifactsDir == "" {
		return "", "", "", "", fmt.Errorf("%w: SBPL parameter WORKSPACE must not be empty without scratch work or artifacts dir", ErrPathEscaped)
	}
	if opts.WorkspaceRoot != "" {
		wsCanon, err = canonicalExistingDir(opts.WorkspaceRoot, "WORKSPACE")
		if err != nil {
			return "", "", "", "", err
		}
	}
	scCanon, err = canonicalExistingDir(opts.ScratchEnvDir, "SCRATCH_ENV")
	if err != nil {
		return "", "", "", "", err
	}
	agentCanon, err = canonicalPathOrExisting(opts.AgentDataDir, "AGENT_DATA_DIR")
	if err != nil {
		return "", "", "", "", err
	}
	homeCanon, err = canonicalPathOrExisting(opts.RealHomeDir, "REAL_HOME")
	if err != nil {
		return "", "", "", "", err
	}
	if wsCanon != "" && config.IsPathContained(wsCanon, agentCanon) {
		return "", "", "", "", fmt.Errorf("%w: WORKSPACE %q must not be inside AGENT_DATA_DIR %q", ErrPathEscaped, wsCanon, agentCanon)
	}
	if err := validateScratchEnvLayout(scCanon, agentCanon); err != nil {
		return "", "", "", "", err
	}
	return wsCanon, scCanon, agentCanon, homeCanon, nil
}

func validateProfileOptions(opts ProfileOptions) (validatedProfileParams, error) {
	wsCanon, scCanon, agentCanon, homeCanon, err := validateCoreProfilePaths(opts)
	if err != nil {
		return validatedProfileParams{}, err
	}
	workCanon, artifactsCanon, err := validateOptionalSessionDirs(opts, agentCanon)
	if err != nil {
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

	profileText := renderSBPLProfile(wsCanon, artifactsCanon, workCanon, extraReads, extraWrites, opts.AllowLoopback, opts.ReadOnlyWorkspace)
	return validatedProfileParams{
		workspace:   wsCanon,
		scratchEnv:  scCanon,
		scratchWork: workCanon,
		artifacts:   artifactsCanon,
		agentData:   agentCanon,
		realHome:    homeCanon,
		extraReads:  extraReads,
		extraWrites: extraWrites,
		profileText: profileText,
	}, nil
}

func validateOptionalSessionDirs(opts ProfileOptions, agentCanon string) (workCanon, artifactsCanon string, err error) {
	if opts.ScratchWorkDir != "" {
		workCanon, err = canonicalExistingDir(opts.ScratchWorkDir, "SCRATCH_WORK")
		if err != nil {
			return "", "", err
		}
		if err := validateScratchSubdirLayout(workCanon, agentCanon, "work", "SCRATCH_WORK"); err != nil {
			return "", "", err
		}
	}
	if opts.ArtifactsDir != "" {
		artifactsCanon, err = canonicalExistingDir(opts.ArtifactsDir, "ARTIFACTS_DIR")
		if err != nil {
			return "", "", err
		}
		if err := validateArtifactsDirLayout(artifactsCanon, agentCanon); err != nil {
			return "", "", err
		}
	}
	return workCanon, artifactsCanon, nil
}

func renderSBPLProfile(wsCanon, artifactsCanon, workCanon string, extraReads, extraWrites []string, allowLoopback, readOnlyWorkspace bool) string {
	var sb strings.Builder
	sb.WriteString(baselineSBPLHeader)
	for i := range extraReads {
		fmt.Fprintf(&sb, "(allow file-read* (subpath (param \"EXTRA_READ_%d\")))\n", i)
	}
	for i := range extraWrites {
		fmt.Fprintf(&sb, "(allow file-read* file-write* (subpath (param \"EXTRA_WRITE_%d\")))\n", i)
	}
	sb.WriteString(baselineSBPLDenyDataDir)
	if wsCanon != "" && readOnlyWorkspace {
		sb.WriteString("\n;; Read-only workspace jail (code-node check gate): writes stay confined to scratch/artifacts dirs\n")
		sb.WriteString("(allow file-read*\n  (subpath (param \"WORKSPACE\")))\n")
	}
	sb.WriteString("\n;; Read-write jail: active workspace (if writable) + validated session dirs only\n")
	sb.WriteString("(allow file-read* file-write*\n")
	if wsCanon != "" && !readOnlyWorkspace {
		sb.WriteString("  (subpath (param \"WORKSPACE\"))\n")
	}
	if artifactsCanon != "" {
		sb.WriteString("  (subpath (param \"ARTIFACTS_DIR\"))\n")
	}
	if workCanon != "" {
		sb.WriteString("  (subpath (param \"SCRATCH_WORK\"))\n")
	}
	sb.WriteString("  (subpath (param \"SCRATCH_ENV\")))\n")
	if wsCanon != "" && readOnlyWorkspace {
		sb.WriteString("\n;; Explicit write deny on WORKSPACE so overlapping EXTRA_WRITE paths cannot bypass read_only=true\n")
		sb.WriteString("(deny file-write*\n  (subpath (param \"WORKSPACE\")))\n")
	}
	sb.WriteString(baselineSBPLTerminalDenies)
	if allowLoopback {
		sb.WriteString("\n;; Opt-in local dev server bind/inbound ONLY (outbound network remains denied, protecting localhost:8080/8081)\n")
		sb.WriteString("(allow network-bind (local ip \"localhost:*\"))\n")
		sb.WriteString("(allow network-inbound (local ip \"localhost:*\"))\n")
	}
	return sb.String()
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
	return validateScratchSubdirLayout(scratchEnv, agentData, "env", "SCRATCH_ENV")
}

func validateScratchSubdirLayout(dir, agentData, leafName, paramLabel string) error {
	if filepath.Base(dir) != leafName {
		return fmt.Errorf("%w: %s must end with /%s", ErrPathEscaped, paramLabel, leafName)
	}
	sessionDir := filepath.Dir(dir)
	sessionID := filepath.Base(sessionDir)
	if !uuidv7SegmentRe.MatchString(sessionID) {
		return fmt.Errorf("%w: %s parent %q must be a lowercase UUIDv7", ErrPathEscaped, paramLabel, sessionID)
	}
	scratchParent := filepath.Dir(sessionDir)
	if filepath.Base(scratchParent) != "scratch" {
		return fmt.Errorf("%w: %s must reside under scratch/<uuidv7>/%s", ErrPathEscaped, paramLabel, leafName)
	}
	for _, check := range []string{scratchParent, sessionDir, dir} {
		info, err := os.Lstat(check)
		if err != nil {
			return fmt.Errorf("%w: stat %q: %w", ErrPathEscaped, check, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %s component %q must not be a symlink", ErrSymlinkBlocked, paramLabel, check)
		}
	}
	if config.IsPathContained(dir, agentData) {
		wantDirect := filepath.Join(agentData, "scratch", sessionID, leafName)
		wantNested := filepath.Join(agentData, "agent", "scratch", sessionID, leafName)
		if dir != wantDirect && dir != wantNested {
			return fmt.Errorf("%w: %s %q violates <agent_data>/[agent/]scratch/<uuidv7>/%s", ErrPathEscaped, paramLabel, dir, leafName)
		}
	}
	return nil
}

// validateArtifactsDirLayout ensures ARTIFACTS_DIR is strictly
// <agentData>/[agent/]artifacts/<uuidv7> or .../artifacts/<uuidv7>/subagents/<safe-slug>
// with zero symlink components.
func validateArtifactsDirLayout(artifactsDir, agentData string) error {
	checks := []string{artifactsDir}
	rootDir := artifactsDir
	if filepath.Base(filepath.Dir(artifactsDir)) == "subagents" {
		slug := filepath.Base(artifactsDir)
		if !subagentNamespaceRe.MatchString(slug) {
			return fmt.Errorf("%w: ARTIFACTS_DIR subagent namespace %q is invalid", ErrPathEscaped, slug)
		}
		subagentsDir := filepath.Dir(artifactsDir)
		rootDir = filepath.Dir(subagentsDir)
		checks = append(checks, subagentsDir, rootDir)
	}
	sessionID := filepath.Base(rootDir)
	if !uuidv7SegmentRe.MatchString(sessionID) {
		return fmt.Errorf("%w: ARTIFACTS_DIR session %q must be a lowercase UUIDv7", ErrPathEscaped, sessionID)
	}
	artifactsParent := filepath.Dir(rootDir)
	if filepath.Base(artifactsParent) != "artifacts" {
		return fmt.Errorf("%w: ARTIFACTS_DIR must reside under artifacts/<uuidv7>", ErrPathEscaped)
	}
	checks = append(checks, artifactsParent)
	for _, check := range checks {
		info, err := os.Lstat(check)
		if err != nil {
			return fmt.Errorf("%w: stat %q: %w", ErrPathEscaped, check, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: ARTIFACTS_DIR component %q must not be a symlink", ErrSymlinkBlocked, check)
		}
	}
	if config.IsPathContained(rootDir, agentData) {
		wantDirect := filepath.Join(agentData, "artifacts", sessionID)
		wantNested := filepath.Join(agentData, "agent", "artifacts", sessionID)
		if rootDir != wantDirect && rootDir != wantNested {
			return fmt.Errorf("%w: ARTIFACTS_DIR %q violates <agent_data>/[agent/]artifacts/<uuidv7>", ErrPathEscaped, rootDir)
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
	if p.workspace != "" {
		args = append(args, "-D", "WORKSPACE="+p.workspace)
	}
	if p.artifacts != "" {
		args = append(args, "-D", "ARTIFACTS_DIR="+p.artifacts)
	}
	if p.scratchWork != "" {
		args = append(args, "-D", "SCRATCH_WORK="+p.scratchWork)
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
