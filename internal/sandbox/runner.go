package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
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
	WorkspaceRoot          string
	ScratchEnvDir          string
	AgentDataDir           string
	RealHomeDir            string
	EnvAllowlist           []string
	EnvVars                map[string]string
	SandboxExtraReadPaths  []string
	SandboxExtraWritePaths []string
	AllowLoopback          bool
	HostExec               bool // Host Mode: only set by policy after live Decision Model approval or explicit user approval.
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

// SeatbeltRunner runs POSIX shell commands inside macOS inline -p Seatbelt jails.
type SeatbeltRunner struct {
	sandboxExecPath string
	killGrace       time.Duration
}

var _ Runner = (*SeatbeltRunner)(nil)

// NewSeatbeltRunner constructs a validated SeatbeltRunner.
func NewSeatbeltRunner(opts ...Option) (*SeatbeltRunner, error) {
	r := &SeatbeltRunner{
		sandboxExecPath: defaultSandboxExecPath,
		killGrace:       killGracePeriod,
	}
	for _, opt := range opts {
		if err := opt(r); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// RenderProfile validates opts and returns the inline SBPL profile string.
func (r *SeatbeltRunner) RenderProfile(opts ProfileOptions) (string, error) {
	vp, err := validateProfileOptions(opts)
	if err != nil {
		return "", err
	}
	return vp.profileText, nil
}

// RunShell executes req.Command via /usr/bin/sandbox-exec -p <sbpl> ... /bin/sh -c -- <cmd>.
func (r *SeatbeltRunner) RunShell(ctx context.Context, req ShellRequest) (ShellResult, error) {
	if req.Command == "" {
		return ShellResult{}, errors.New("sandbox: command must not be empty")
	}
	vp, err := validateProfileOptions(ProfileOptions{
		WorkspaceRoot:          req.WorkspaceRoot,
		ScratchEnvDir:          req.ScratchEnvDir,
		AgentDataDir:           req.AgentDataDir,
		RealHomeDir:            req.RealHomeDir,
		SandboxExtraReadPaths:  req.SandboxExtraReadPaths,
		SandboxExtraWritePaths: req.SandboxExtraWritePaths,
		AllowLoopback:          req.AllowLoopback,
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

	var cmd *exec.Cmd
	if req.HostExec {
		//nolint:gosec // G204: HostExec is reachable only after live Decision Model approval or explicit user approval, with AST red-lines enforced.
		cmd = exec.CommandContext(runCtx, "/bin/sh", "-c", "--", req.Command)
	} else {
		//nolint:gosec // G204: sandboxExecPath is fixed to /usr/bin/sandbox-exec and command runs inside Seatbelt.
		cmd = exec.CommandContext(runCtx, r.sandboxExecPath, vp.sandboxExecArgs(req.Command)...)
	}
	cmd.Dir = vp.workspace
	cmd.Env = buildCommandEnv(vp, req.HostExec, req.EnvAllowlist, req.EnvVars)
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
		pipes.closeWrites()
		pipes.closeReads()
		return ShellResult{}, fmt.Errorf("sandbox: start command: %w", err)
	}
	// Close write ends in the parent immediately so EOF arrives as soon as child processes close theirs.
	pipes.closeWrites()
	defer pipes.closeReads()

	outBuf, errBuf, timedOut, canceled, waitErr := waitSandboxedProcess(runCtx, cmd, pipes, maxOut, r.killGrace, req.OnOutput)
	res, resErr := buildShellResult(outBuf, errBuf, time.Since(started), timeout, waitErr, timedOut, canceled, runCtx.Err())
	res.Sandboxed = !req.HostExec
	return res, resErr
}

// buildCommandEnv selects the environment profile for one command execution:
// Host Mode keeps secrets and injection vectors scrubbed but enriches PATH and
// exposes the real HOME so host developer tooling works; sandboxed execution keeps
// the fully scrubbed scratch-env profile.
func buildCommandEnv(vp validatedProfileParams, hostMode bool, allowlist []string, envVars map[string]string) []string {
	if hostMode {
		return buildHostEnv(vp, allowlist, envVars)
	}
	return buildScrubbedEnv(vp.scratchEnv, vp.extraReads, allowlist, envVars)
}

// buildHostEnv returns the Host Mode child environment: real $HOME plus an enriched
// PATH so host developer tooling (docker, gh, brew, nvm, cargo) works, while agent
// state, dynamic-loader hijacks, shell startup injection, and credentials stay scrubbed.
func buildHostEnv(vp validatedProfileParams, allowlist []string, envVars map[string]string) []string {
	base := buildScrubbedEnv(vp.scratchEnv, vp.extraReads, nil, nil)
	filtered := make([]string, 0, len(base)+8)
	fixed := make(map[string]struct{}, len(base))
	for _, entry := range base {
		key, val, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if isHostScrubbedKey(key) {
			continue
		}
		switch key {
		case "PATH":
			val = buildHostPath(val, vp.realHome)
		case "HOME":
			val = vp.realHome
		}
		filtered = append(filtered, key+"="+val)
		fixed[key] = struct{}{}
	}
	filtered = appendUserEnvVars(filtered, fixed, envVars)
	filtered = appendAllowlistEnvVars(filtered, fixed, allowlist)
	return filtered
}

func isHostScrubbedKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	if upper == "" {
		return false
	}
	for _, scrubbed := range hostScrubbedEnvKeys() {
		if upper == strings.ToUpper(scrubbed) {
			return true
		}
	}
	return strings.HasPrefix(upper, "QWG_") ||
		strings.HasPrefix(upper, "DYLD_") ||
		strings.HasPrefix(upper, "LD_") ||
		strings.HasSuffix(upper, "_API_KEY") ||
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

// buildHostPath enriches the sandbox PATH with the user's real PATH entries and
// standard local bin directories so host-installed CLIs resolve under Host Mode.
func buildHostPath(sandboxPath, realHome string) string {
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
	for _, p := range filepath.SplitList(sandboxPath) {
		addDir(p, false)
	}
	for _, p := range filepath.SplitList(os.Getenv("PATH")) {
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
	return strings.Join(dirs, string(os.PathListSeparator))
}

// hostScrubbedEnvKeys are never inherited into Host Mode commands even when the
// allowlist or user env vars mention them: agent state, dynamic loader hijacks,
// shell startup injection, and every QWG/API credential the agent process holds.
func hostScrubbedEnvKeys() []string {
	return []string{
		"QWG_ENGINE_URL",
		"QWG_API_KEY",
		"QWG_TOKEN",
		"QWEN_API_KEY",
		"DYLD_INSERT_LIBRARIES",
		"DYLD_LIBRARY_PATH",
		"DYLD_FRAMEWORK_PATH",
		"DYLD_FALLBACK_LIBRARY_PATH",
		"LD_PRELOAD",
		"LD_LIBRARY_PATH",
		"BASH_ENV",
		"ENV",
		"ZDOTDIR",
		"SHELLOPTS",
		"PYTHONSTARTUP",
		"NODE_OPTIONS",
		"PERL5OPT",
		"RUBYOPT",
		"GITHUB_TOKEN",
		"GH_TOKEN",
		"AWS_SECRET_ACCESS_KEY",
		"AZURE_CLIENT_SECRET",
	}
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

func buildScrubbedEnv(scratchEnv string, extraReads, allowlist []string, envVars map[string]string) []string {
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
