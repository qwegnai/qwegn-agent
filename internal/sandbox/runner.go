package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/qwegnai/qwegn-agent/internal/config"
)

const (
	defaultSandboxExecPath = "/usr/bin/sandbox-exec"
	defaultShellTimeout    = 60 * time.Second
	defaultMaxOutputBytes  = 16 * 1024 * 1024
	killGracePeriod        = 3 * time.Second
	streamDrainGrace       = 250 * time.Millisecond
	sandboxPATH            = "/opt/homebrew/bin:/opt/homebrew/sbin:/usr/local/bin:/usr/local/go/bin:/Library/Developer/CommandLineTools/usr/bin:/Applications/Xcode.app/Contents/Developer/usr/bin:/usr/bin:/bin:/usr/sbin:/sbin"
)

// ShellRequest configures one /bin/sh -c -- command execution (sandboxed by default).
type ShellRequest struct {
	Command                string
	DirectExec             []string   // Optional direct argv (no /bin/sh -c -- wrapper); used for pipe_fd isolation.
	ExtraFiles             []*os.File // Optional inherited FDs (FD 3+); RunShell closes parent handles after Start/error.
	Cwd                    string     // Optional working directory inside WorkspaceRoot (run_shell cwd parameter); empty means WorkspaceRoot.
	WorkspaceRoot          string
	ScratchEnvDir          string
	ScratchWorkDir         string
	ArtifactsDir           string
	AgentDataDir           string
	RealHomeDir            string
	EnvAllowlist           []string
	EnvVars                map[string]string
	SandboxExtraReadPaths  []string
	SandboxExtraWritePaths []string
	AllowLoopback          bool
	ReadOnlyWorkspace      bool
	HostExec               bool // Host Mode: only set by policy after live Decision Model approval or explicit user approval.
	FullAccessEnv          bool // Full Access Mode: inherit full user login-shell env (scrubbing only harness-private & loader-hijack vars).
	Timeout                time.Duration
	MaxOutputBytes         int64
	OnOutput               func(stream string, chunk []byte)
}

// ShellResult captures exit status, bounded output streams, and structured sandbox error tags.
type ShellResult struct {
	Stdout    []byte
	Stderr    []byte
	ExitCode  int
	Truncated bool
	Duration  time.Duration
	ErrorCode string // "", "SEATBELT_DENIED", "TIMEOUT"
	Sandboxed bool
}

// Runner executes commands inside an OS sandbox and renders/probes Seatbelt profiles.
type Runner interface {
	RenderProfile(opts ProfileOptions) (string, error)
	RunShell(ctx context.Context, req ShellRequest) (ShellResult, error)
	SmokeTest(ctx context.Context, scratchDir string) error
}

// Option configures a SeatbeltRunner.
type Option func(*SeatbeltRunner) error

// WithSandboxExecPath overrides /usr/bin/sandbox-exec (for unit tests).
func WithSandboxExecPath(path string) Option {
	return func(r *SeatbeltRunner) error {
		if path == "" {
			return errors.New("sandbox: sandbox-exec path must not be empty")
		}
		r.sandboxExecPath = path
		return nil
	}
}

// WithKillGrace overrides the SIGTERM -> SIGKILL escalation delay (for fast tests).
func WithKillGrace(d time.Duration) Option {
	return func(r *SeatbeltRunner) error {
		if d <= 0 {
			return errors.New("sandbox: kill grace duration must be positive")
		}
		r.killGrace = d
		return nil
	}
}

// WithHostEnvProvider overrides the login-shell environment resolver (for deterministic tests).
func WithHostEnvProvider(provider HostEnvProvider) Option {
	return func(r *SeatbeltRunner) error {
		r.hostEnv = newHostEnvCache(provider)
		return nil
	}
}

// SeatbeltRunner runs POSIX shell commands inside macOS inline -p Seatbelt jails.
type SeatbeltRunner struct {
	sandboxExecPath string
	killGrace       time.Duration
	hostEnv         *hostEnvCache
}

var _ Runner = (*SeatbeltRunner)(nil)

// NewSeatbeltRunner constructs a validated SeatbeltRunner.
func NewSeatbeltRunner(opts ...Option) (*SeatbeltRunner, error) {
	r := &SeatbeltRunner{
		sandboxExecPath: defaultSandboxExecPath,
		killGrace:       killGracePeriod,
		hostEnv:         newHostEnvCache(nil),
	}
	for _, opt := range opts {
		if err := opt(r); err != nil {
			return nil, err
		}
	}
	if r.hostEnv == nil {
		r.hostEnv = newHostEnvCache(nil)
	}
	return r, nil
}

// RefreshHostEnv clears the cached login-shell environment so the next Host Mode
// command re-probes the user's shell startup files.
func (r *SeatbeltRunner) RefreshHostEnv() {
	if r != nil && r.hostEnv != nil {
		r.hostEnv.Invalidate()
	}
}

// RenderProfile validates opts and returns the inline SBPL profile string.
func (r *SeatbeltRunner) RenderProfile(opts ProfileOptions) (string, error) {
	vp, err := validateProfileOptions(opts)
	if err != nil {
		return "", err
	}
	return vp.profileText, nil
}

// RunShell executes req.Command via /usr/bin/sandbox-exec -p <sbpl> ... /bin/sh -c -- <cmd>,
// or req.DirectExec directly inside Seatbelt when non-empty (no shell wrapper).
// Ownership of every non-nil *os.File in req.ExtraFiles transfers to RunShell.
func (r *SeatbeltRunner) RunShell(ctx context.Context, req ShellRequest) (ShellResult, error) {
	defer closeExtraFiles(&req.ExtraFiles)
	if req.Command == "" && len(req.DirectExec) == 0 {
		return ShellResult{}, errors.New("sandbox: command or direct exec must not be empty")
	}
	vp, err := validateProfileOptions(ProfileOptions{
		WorkspaceRoot:          req.WorkspaceRoot,
		ScratchEnvDir:          req.ScratchEnvDir,
		ScratchWorkDir:         req.ScratchWorkDir,
		ArtifactsDir:           req.ArtifactsDir,
		AgentDataDir:           req.AgentDataDir,
		RealHomeDir:            req.RealHomeDir,
		SandboxExtraReadPaths:  req.SandboxExtraReadPaths,
		SandboxExtraWritePaths: req.SandboxExtraWritePaths,
		AllowLoopback:          req.AllowLoopback,
		ReadOnlyWorkspace:      req.ReadOnlyWorkspace,
	})
	if err != nil {
		return ShellResult{}, err
	}

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = defaultShellTimeout
	}
	maxOut := req.MaxOutputBytes
	if maxOut <= 0 {
		maxOut = defaultMaxOutputBytes
	}

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd, err := r.buildExecCmd(runCtx, vp, req)
	if err != nil {
		return ShellResult{}, err
	}
	cmdDir := defaultShellCwd(vp)
	if req.Cwd != "" {
		resolved, err := validateShellCwd(req.Cwd, vp.workspace, vp.artifacts, vp.scratchWork)
		if err != nil {
			return ShellResult{}, err
		}
		cmdDir = resolved
	}
	cmd.Dir = cmdDir
	cmd.Env = buildCommandEnv(runCtx, vp, req.HostExec, req.FullAccessEnv, req.EnvAllowlist, req.EnvVars, r.hostEnv)
	if len(req.ExtraFiles) > 0 {
		cmd.ExtraFiles = append([]*os.File(nil), req.ExtraFiles...)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Delegate process-group termination to terminateProcessGroup (SIGTERM -> killGrace -> SIGKILL on -pgid).
	cmd.Cancel = func() error { return nil }

	pipes, err := openCommandPipes()
	if err != nil {
		return ShellResult{}, err
	}
	cmd.Stdout = pipes.outW
	cmd.Stderr = pipes.errW

	started := time.Now()
	if err := cmd.Start(); err != nil {
		closeExtraFiles(&req.ExtraFiles)
		pipes.closeWrites()
		pipes.closeReads()
		return ShellResult{}, fmt.Errorf("sandbox: start command: %w", err)
	}
	// Close extra FDs and write ends immediately in parent so child owns them cleanly.
	closeExtraFiles(&req.ExtraFiles)
	pipes.closeWrites()
	defer pipes.closeReads()

	outBuf, errBuf, timedOut, canceled, waitErr := waitSandboxedProcess(runCtx, cmd, pipes, maxOut, r.killGrace, req.OnOutput)
	res, resErr := buildShellResult(outBuf, errBuf, time.Since(started), timeout, waitErr, timedOut, canceled, runCtx.Err())
	res.Sandboxed = !req.HostExec
	return res, resErr
}

func (r *SeatbeltRunner) buildExecCmd(runCtx context.Context, vp validatedProfileParams, req ShellRequest) (*exec.Cmd, error) {
	if len(req.DirectExec) > 0 {
		bin := strings.TrimSpace(req.DirectExec[0])
		if bin == "" {
			return nil, errors.New("sandbox: direct exec binary must not be empty")
		}
		resolved := bin
		if !filepath.IsAbs(bin) {
			found, err := lookPathInPATH(bin, sandboxPATH)
			if err != nil {
				return nil, fmt.Errorf("sandbox: resolve direct exec %q: %w", bin, err)
			}
			resolved = found
		}
		directArgs := append([]string{resolved}, req.DirectExec[1:]...)
		if req.HostExec {
			//nolint:gosec // G204: HostExec is reachable only after policy/user approval.
			return exec.CommandContext(runCtx, resolved, req.DirectExec[1:]...), nil
		}
		//nolint:gosec // G204: sandboxExecPath is fixed to /usr/bin/sandbox-exec and command runs inside Seatbelt.
		return exec.CommandContext(runCtx, r.sandboxExecPath, vp.sandboxExecDirectArgs(directArgs)...), nil
	}
	if req.HostExec {
		//nolint:gosec // G204: HostExec is reachable only after live Decision Model approval or explicit user approval, with AST red-lines enforced.
		return exec.CommandContext(runCtx, "/bin/sh", "-c", "--", req.Command), nil
	}
	//nolint:gosec // G204: sandboxExecPath is fixed to /usr/bin/sandbox-exec and command runs inside Seatbelt.
	return exec.CommandContext(runCtx, r.sandboxExecPath, vp.sandboxExecArgs(req.Command)...), nil
}

func closeExtraFiles(files *[]*os.File) {
	if files == nil || len(*files) == 0 {
		return
	}
	for i, f := range *files {
		if f != nil {
			_ = f.Close()
			(*files)[i] = nil
		}
	}
	*files = nil
}

func lookPathInPATH(bin, pathEnv string) (string, error) {
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, bin)
		info, err := os.Stat(cand)
		if err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return cand, nil
		}
	}
	return exec.LookPath(bin)
}

func defaultShellCwd(vp validatedProfileParams) string {
	if vp.workspace != "" {
		return vp.workspace
	}
	if vp.scratchWork != "" {
		return vp.scratchWork
	}
	if vp.artifacts != "" {
		return vp.artifacts
	}
	return vp.scratchEnv
}

// validateShellCwd resolves cwd against workspaceRoot, artifactsDir, or scratchWorkDir,
// verifies containment, and rejects symlink escapes in Host Mode and Seatbelt alike.
func validateShellCwd(cwd, workspaceRoot, artifactsDir, scratchWorkDir string) (string, error) {
	vScope, vRel, vErr := config.ClassifyVirtualPath(cwd)
	if vErr != nil {
		return "", fmt.Errorf("sandbox: %w", vErr)
	}
	if vScope != config.VirtualNone {
		base := artifactsDir
		if vScope == config.VirtualScratch {
			base = scratchWorkDir
		}
		if base == "" {
			return "", fmt.Errorf("sandbox: cwd %q requires an available %s directory", cwd, vScope.String())
		}
		target := base
		if vRel != "." {
			target = filepath.Join(base, filepath.FromSlash(vRel))
		}
		return verifyCwdInsideRoot(target, base, cwd)
	}
	if filepath.IsAbs(cwd) {
		clean := filepath.Clean(cwd)
		for _, base := range []string{workspaceRoot, artifactsDir, scratchWorkDir} {
			if base == "" {
				continue
			}
			if clean == base || config.IsPathContained(clean, base) {
				return verifyCwdInsideRoot(clean, base, cwd)
			}
		}
		return "", fmt.Errorf("sandbox: cwd %q must stay inside the workspace root (or artifacts/scratch root)", cwd)
	}
	if workspaceRoot == "" {
		return "", fmt.Errorf("sandbox: relative cwd %q requires an attached workspace root", cwd)
	}
	return verifyCwdInsideRoot(filepath.Join(workspaceRoot, cwd), workspaceRoot, cwd)
}

func verifyCwdInsideRoot(candidate, rootDir, rawCwd string) (string, error) {
	rootCanon := resolveExistingAncestor(rootDir)
	candCanon := resolveExistingAncestor(candidate)
	if _, err := containedRelPath(rootCanon, candCanon); err != nil {
		return "", fmt.Errorf("sandbox: cwd %q must stay inside the workspace root", rawCwd)
	}
	return candCanon, nil
}

// buildCommandEnv selects the environment profile for one command execution:
// Host Mode and Full Access inherit the user's cached login-shell environment
// (decoupled from scratch-env overrides); sandboxed execution keeps the fully
// scrubbed scratch-env profile unchanged.
func buildCommandEnv(
	ctx context.Context,
	vp validatedProfileParams,
	hostMode, fullAccess bool,
	allowlist []string,
	envVars map[string]string,
	cache *hostEnvCache,
) []string {
	if hostMode {
		var loginEnv map[string]string
		if cache != nil {
			loginEnv = cache.Resolve(ctx, vp.realHome)
		}
		return buildHostEnv(vp, fullAccess, allowlist, envVars, loginEnv)
	}
	return buildScrubbedEnv(vp.scratchEnv, vp.artifacts, vp.scratchWork, vp.extraReads, allowlist, envVars)
}

// buildHostEnv returns the Host Mode / Full Access child environment derived from
// the user's cached login-shell environment rather than buildScrubbedEnv so real
// XDG_*, ~/.gitconfig, TMPDIR, SSH_AUTH_SOCK, and login PATH work naturally.
func buildHostEnv(
	vp validatedProfileParams,
	fullAccess bool,
	allowlist []string,
	envVars map[string]string,
	loginEnv map[string]string,
) []string {
	envMap := make(map[string]string, len(loginEnv)+len(envVars)+8)
	for key, val := range loginEnv {
		if isAlwaysScrubbedHostKey(key) {
			continue
		}
		if !fullAccess && isHostCredentialEnvKey(key) {
			continue
		}
		envMap[key] = val
	}

	envMap["HOME"] = vp.realHome
	envMap["PATH"] = mergeHostPath(loginEnv["PATH"], os.Getenv("PATH"), sandboxPATH, vp.realHome)
	setDefaultEnv(envMap, "GIT_TERMINAL_PROMPT", "0")
	setDefaultEnv(envMap, "LC_ALL", "en_US.UTF-8")
	setDefaultEnv(envMap, "LANG", "en_US.UTF-8")

	applyHostUserOverrides(envMap, envVars, allowlist, loginEnv)
	if vp.artifacts != "" {
		envMap["QWG_ARTIFACTS"] = vp.artifacts
	}
	if vp.scratchWork != "" {
		envMap["QWG_SCRATCH"] = vp.scratchWork
	}

	keys := slices.Sorted(maps.Keys(envMap))
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+envMap[k])
	}
	return out
}

func setDefaultEnv(envMap map[string]string, key, fallback string) {
	if envMap[key] == "" {
		envMap[key] = fallback
	}
}

func applyHostUserOverrides(
	envMap map[string]string,
	envVars map[string]string,
	allowlist []string,
	loginEnv map[string]string,
) {
	explicit := make(map[string]struct{}, len(envVars))
	for key, val := range envVars {
		if !config.IsAllowedEnvKey(key) || isAlwaysScrubbedHostKey(key) {
			continue
		}
		envMap[key] = val
		explicit[key] = struct{}{}
	}
	for _, key := range allowlist {
		if !config.IsAllowedEnvKey(key) || isAlwaysScrubbedHostKey(key) {
			continue
		}
		if _, set := explicit[key]; set {
			continue
		}
		if val, ok := loginEnv[key]; ok {
			envMap[key] = val
			continue
		}
		if val, ok := os.LookupEnv(key); ok {
			envMap[key] = val
		}
	}
}

// isAlwaysScrubbedHostKey matches harness-private credentials and dynamic-loader
// or shell-startup injection vectors that are stripped in both Host Mode and Full Access.
func isAlwaysScrubbedHostKey(key string) bool {
	return config.IsAlwaysScrubbedHostEnvKey(key)
}

// isHostCredentialEnvKey matches user CLI token/secret variables that stay scrubbed
// in regular Host Mode unless explicitly allowlisted, while Full Access inherits them.
func isHostCredentialEnvKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	if upper == "" {
		return false
	}
	switch upper {
	case "GITHUB_TOKEN", "GH_TOKEN", "AWS_SECRET_ACCESS_KEY", "AZURE_CLIENT_SECRET":
		return true
	}
	return strings.HasSuffix(upper, "_API_KEY") ||
		strings.HasSuffix(upper, "_AUTH_TOKEN") ||
		strings.HasSuffix(upper, "_SECRET") ||
		strings.HasSuffix(upper, "_PASSWORD")
}

// hostExtraPathDirs are probed for existence so Host Mode resolves the same
// toolchain locations the MCP stdio transport enriches with.
func hostExtraPathDirs() []string {
	return []string{
		".local/bin",
		"go/bin",
		".cargo/bin",
		".volta/bin",
		".bun/bin",
		".asdf/shims",
		".mise/shims",
		".fnm/current/bin",
	}
}

// mergeHostPath orders PATH entries so the user's login-shell PATH takes precedence,
// followed by the daemon PATH, probed local bin directories, and sandboxPATH as fallback.
func mergeHostPath(loginPath, processPath, fallbackPath, realHome string) string {
	var dirs []string
	seen := make(map[string]struct{})
	addDir := func(dir string, mustExist bool) {
		trimmed := strings.TrimSpace(dir)
		if trimmed == "" {
			return
		}
		if _, dup := seen[trimmed]; dup {
			return
		}
		if mustExist {
			info, err := os.Stat(trimmed) //nolint:gosec // probing standard local bin directories for Host Mode commands
			if err != nil || !info.IsDir() {
				return
			}
		}
		seen[trimmed] = struct{}{}
		dirs = append(dirs, trimmed)
	}
	for _, p := range filepath.SplitList(loginPath) {
		addDir(p, false)
	}
	for _, p := range filepath.SplitList(processPath) {
		addDir(p, false)
	}
	if realHome != "" {
		for _, rel := range hostExtraPathDirs() {
			addDir(filepath.Join(realHome, rel), true)
		}
		if nvmBins, err := filepath.Glob(filepath.Join(realHome, ".nvm", "versions", "node", "*", "bin")); err == nil && len(nvmBins) > 0 {
			slices.SortFunc(nvmBins, func(a, b string) int { return strings.Compare(b, a) })
			addDir(nvmBins[0], true)
		}
	}
	for _, p := range filepath.SplitList(fallbackPath) {
		addDir(p, false)
	}
	return strings.Join(dirs, string(os.PathListSeparator))
}

type pipeSet struct {
	outR *os.File
	outW *os.File
	errR *os.File
	errW *os.File
}

func openCommandPipes() (pipeSet, error) {
	outR, outW, err := os.Pipe()
	if err != nil {
		return pipeSet{}, fmt.Errorf("sandbox: stdout pipe: %w", err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		_ = outR.Close()
		_ = outW.Close()
		return pipeSet{}, fmt.Errorf("sandbox: stderr pipe: %w", err)
	}
	return pipeSet{outR: outR, outW: outW, errR: errR, errW: errW}, nil
}

func (p pipeSet) closeWrites() {
	_ = p.outW.Close()
	_ = p.errW.Close()
}

func (p pipeSet) closeReads() {
	_ = p.outR.Close()
	_ = p.errR.Close()
}

func waitSandboxedProcess(
	runCtx context.Context,
	cmd *exec.Cmd,
	pipes pipeSet,
	maxOut int64,
	killGrace time.Duration,
	onOutput func(string, []byte),
) (*cappedBuffer, *cappedBuffer, bool, bool, error) {
	pgid := cmd.Process.Pid
	outBuf := &cappedBuffer{limit: maxOut}
	errBuf := &cappedBuffer{limit: maxOut}

	streamsDone := startStreamDrainers(pipes, outBuf, errBuf, onOutput)

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()

	var (
		waitErr  error
		timedOut bool
		canceled bool
	)
	select {
	case waitErr = <-waitDone:
	case <-runCtx.Done():
		timedOut = errors.Is(runCtx.Err(), context.DeadlineExceeded)
		canceled = !timedOut
		terminateProcessGroup(pgid, killGrace, waitDone, &waitErr)
	}
	awaitStreamsDrain(pipes, streamsDone, streamDrainGrace)
	return outBuf, errBuf, timedOut, canceled, waitErr
}

func startStreamDrainers(pipes pipeSet, outBuf, errBuf *cappedBuffer, onOutput func(string, []byte)) <-chan struct{} {
	var streamsWG sync.WaitGroup
	streamsWG.Go(func() {
		drainPipe(pipes.outR, outBuf, "stdout", onOutput)
	})
	streamsWG.Go(func() {
		drainPipe(pipes.errR, errBuf, "stderr", onOutput)
	})
	done := make(chan struct{})
	go func() {
		streamsWG.Wait()
		close(done)
	}()
	return done
}

func awaitStreamsDrain(pipes pipeSet, streamsDone <-chan struct{}, grace time.Duration) {
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-streamsDone:
		return
	case <-timer.C:
		// Detached grandchildren (e.g. setsid) may hold pipe write ends open; close read ends to unblock drainers.
		pipes.closeReads()
		<-streamsDone
	}
}

func buildShellResult(
	outBuf, errBuf *cappedBuffer,
	duration, timeout time.Duration,
	waitErr error,
	timedOut, canceled bool,
	ctxErr error,
) (ShellResult, error) {
	res := ShellResult{
		Stdout:    outBuf.Bytes(),
		Stderr:    errBuf.Bytes(),
		Truncated: outBuf.Truncated() || errBuf.Truncated(),
		Duration:  duration,
	}
	if timedOut {
		res.ExitCode = -1
		res.ErrorCode = "TIMEOUT"
		return res, fmt.Errorf("%w: command exceeded %s", ErrTimeout, timeout)
	}
	if canceled {
		res.ExitCode = -1
		return res, ctxErr
	}
	if waitErr == nil {
		return res, nil
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](waitErr); ok {
		res.ExitCode = exitErr.ExitCode()
		if detectSeatbeltDenial(res.Stderr) {
			res.ErrorCode = "SEATBELT_DENIED"
			return res, fmt.Errorf("%w: exit code %d", ErrSeatbeltDenied, res.ExitCode)
		}
		return res, nil
	}
	res.ExitCode = -1
	return res, fmt.Errorf("sandbox: wait process: %w", waitErr)
}

func terminateProcessGroup(pgid int, grace time.Duration, waitDone <-chan error, waitErr *error) {
	_ = unix.Kill(-pgid, unix.SIGTERM)
	timer := time.NewTimer(grace)
	defer timer.Stop()

	select {
	case *waitErr = <-waitDone:
		return
	case <-timer.C:
		_ = unix.Kill(-pgid, unix.SIGKILL)
		*waitErr = <-waitDone
	}
}

func drainPipe(r io.Reader, dst *cappedBuffer, stream string, onOutput func(string, []byte)) {
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			_, _ = dst.Write(chunk)
			if onOutput != nil {
				cp := make([]byte, n)
				copy(cp, chunk)
				onOutput(stream, cp)
			}
		}
		if err != nil {
			return
		}
	}
}

type cappedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int64
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	rem := c.limit - int64(c.buf.Len())
	if rem <= 0 {
		c.truncated = true
		return len(p), nil
	}
	if int64(len(p)) > rem {
		c.buf.Write(p[:rem])
		c.truncated = true
		return len(p), nil
	}
	c.buf.Write(p)
	return len(p), nil
}

func (c *cappedBuffer) Bytes() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]byte, c.buf.Len())
	copy(out, c.buf.Bytes())
	return out
}

func (c *cappedBuffer) Truncated() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.truncated
}

func buildScrubbedEnv(scratchEnv, artifactsDir, scratchWorkDir string, extraReads, allowlist []string, envVars map[string]string) []string {
	env := []string{
		"PATH=" + sandboxPATH,
		"HOME=" + scratchEnv,
		"TMPDIR=" + filepath.Join(scratchEnv, "tmp"),
		"GOCACHE=" + filepath.Join(scratchEnv, "gocache"),
		"GOPATH=" + filepath.Join(scratchEnv, "gopath"),
		"XDG_CACHE_HOME=" + filepath.Join(scratchEnv, "cache"),
		"XDG_CONFIG_HOME=" + filepath.Join(scratchEnv, "config"),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"PYTHONDONTWRITEBYTECODE=1",
		"NO_COLOR=1",
		"TERM=dumb",
		"LC_ALL=en_US.UTF-8",
		"LANG=en_US.UTF-8",
	}
	if artifactsDir != "" {
		env = append(env, "QWG_ARTIFACTS="+artifactsDir)
	}
	if scratchWorkDir != "" {
		env = append(env, "QWG_SCRATCH="+scratchWorkDir)
	}

	if devDir := detectDeveloperDir(); devDir != "" {
		env = append(env, "DEVELOPER_DIR="+devDir)
	}
	if sdkRoot := detectSDKRoot(); sdkRoot != "" {
		env = append(env, "SDKROOT="+sdkRoot)
	}

	if modCache := findConfiguredGoModCache(extraReads); modCache != "" {
		env = append(env, "GOMODCACHE="+modCache, "GOFLAGS=-mod=readonly")
	} else {
		env = append(env, "GOMODCACHE="+filepath.Join(scratchEnv, "gomodcache"))
	}

	fixedKeys := make(map[string]struct{}, len(env))
	for _, entry := range env {
		if k, _, ok := strings.Cut(entry, "="); ok {
			fixedKeys[k] = struct{}{}
		}
	}

	env = appendUserEnvVars(env, fixedKeys, envVars)
	return appendAllowlistEnvVars(env, fixedKeys, allowlist)
}

func appendUserEnvVars(env []string, fixedKeys map[string]struct{}, envVars map[string]string) []string {
	if len(envVars) == 0 {
		return env
	}
	keys := make([]string, 0, len(envVars))
	for k := range envVars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if !config.IsAllowedEnvKey(key) {
			continue
		}
		if _, reserved := fixedKeys[key]; reserved {
			continue
		}
		env = append(env, key+"="+envVars[key])
		fixedKeys[key] = struct{}{}
	}
	return env
}

func appendAllowlistEnvVars(env []string, fixedKeys map[string]struct{}, allowlist []string) []string {
	for _, key := range allowlist {
		if !config.IsAllowedEnvKey(key) {
			continue
		}
		if _, reserved := fixedKeys[key]; reserved {
			continue
		}
		if val, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+val)
			fixedKeys[key] = struct{}{}
		}
	}
	return env
}

func detectDeveloperDir() string {
	for _, dir := range []string{
		"/Library/Developer/CommandLineTools",
		"/Applications/Xcode.app/Contents/Developer",
	} {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return dir
		}
	}
	return ""
}

func detectSDKRoot() string {
	for _, dir := range []string{
		"/Library/Developer/CommandLineTools/SDKs/MacOSX.sdk",
		"/Applications/Xcode.app/Contents/Developer/Platforms/MacOSX.platform/Developer/SDKs/MacOSX.sdk",
	} {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return dir
		}
	}
	return ""
}

func findConfiguredGoModCache(extraReads []string) string {
	for _, p := range extraReads {
		if strings.HasSuffix(filepath.ToSlash(p), "/go/pkg/mod") {
			return p
		}
	}
	return ""
}

func detectSeatbeltDenial(stderr []byte) bool {
	s := strings.ToLower(string(stderr))
	return strings.Contains(s, "operation not permitted") || strings.Contains(s, "sandbox-exec:")
}
