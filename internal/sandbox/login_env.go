package sandbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	loginEnvProbeTotalTimeout     = 6 * time.Second
	loginEnvInteractiveTimeout    = 4 * time.Second
	loginEnvNonInteractiveTimeout = 2 * time.Second
	loginEnvHelperTimeout         = 1 * time.Second
	loginEnvLaunchctlTimeout      = 500 * time.Millisecond
	loginEnvProbeKillGrace        = 250 * time.Millisecond
	loginEnvProbeMaxOutputBytes   = 2 * 1024 * 1024
)

// HostEnvProvider resolves the host login-shell environment for a given real home directory.
type HostEnvProvider func(ctx context.Context, realHome string) map[string]string

type hostEnvCache struct {
	mu            sync.Mutex
	probeMu       sync.Mutex
	provider      HostEnvProvider
	cachedHome    string
	cachedRCStamp string
	cachedEnv     map[string]string
}

func newHostEnvCache(provider HostEnvProvider) *hostEnvCache {
	return &hostEnvCache{provider: provider}
}

func (c *hostEnvCache) Resolve(ctx context.Context, realHome string) map[string]string {
	if c == nil {
		return nil
	}
	if c.provider != nil {
		return maps.Clone(c.provider(ctx, realHome))
	}
	// Hermetic test guard: skip live login-shell probing when RealHomeDir differs
	// from the current process's real home directory so tests never leak host state.
	if !isCurrentProcessHome(realHome) {
		return nil
	}

	rcStamp := computeShellRCFingerprint(realHome)
	if out, ok := c.lookupCached(realHome, rcStamp); ok {
		return out
	}

	c.probeMu.Lock()
	defer c.probeMu.Unlock()

	// Re-check after acquiring probeMu so concurrent callers share one probe.
	rcStamp = computeShellRCFingerprint(realHome)
	if out, ok := c.lookupCached(realHome, rcStamp); ok {
		return out
	}

	probeCtx := context.Background()
	if ctx != nil {
		probeCtx = ctx
	}
	probeCtx, cancel := context.WithTimeout(probeCtx, loginEnvProbeTotalTimeout)
	defer cancel()

	resolved := probeUserLoginEnv(probeCtx, realHome)
	c.storeCached(realHome, rcStamp, resolved)
	return maps.Clone(resolved)
}

func isCurrentProcessHome(realHome string) bool {
	procHome, _ := os.UserHomeDir()
	return realHome != "" && procHome != "" && filepath.Clean(realHome) == filepath.Clean(procHome)
}

func (c *hostEnvCache) lookupCached(realHome, rcStamp string) (map[string]string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cachedEnv != nil && c.cachedHome == realHome && c.cachedRCStamp == rcStamp {
		return maps.Clone(c.cachedEnv), true
	}
	return nil, false
}

func (c *hostEnvCache) storeCached(realHome, rcStamp string, env map[string]string) {
	if len(env) == 0 {
		return
	}
	c.mu.Lock()
	c.cachedHome = realHome
	c.cachedRCStamp = rcStamp
	c.cachedEnv = maps.Clone(env)
	c.mu.Unlock()
}

func (c *hostEnvCache) Invalidate() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.cachedEnv = nil
	c.cachedHome = ""
	c.cachedRCStamp = ""
	c.mu.Unlock()
}

func shellRCFiles() []string {
	return []string{
		".zshenv",
		".zprofile",
		".zshrc",
		".bash_profile",
		".bashrc",
		".profile",
	}
}

func computeShellRCFingerprint(realHome string) string {
	var b strings.Builder
	for _, name := range shellRCFiles() {
		info, err := os.Stat(filepath.Join(realHome, name))
		if err != nil {
			continue
		}
		b.WriteString(name)
		b.WriteByte(':')
		b.WriteString(strconv.FormatInt(info.Size(), 10))
		b.WriteByte(':')
		b.WriteString(strconv.FormatInt(info.ModTime().UnixNano(), 10))
		b.WriteByte(';')
	}
	return b.String()
}

func probeUserLoginEnv(ctx context.Context, realHome string) map[string]string {
	userName := resolveUserName(ctx, realHome)
	shellPath := resolveUserLoginShell(ctx, userName)

	envMap, ok := runShellEnvProbe(ctx, shellPath, realHome, userName, true, loginEnvInteractiveTimeout)
	if !ok {
		envMap, ok = runShellEnvProbe(ctx, shellPath, realHome, userName, false, loginEnvNonInteractiveTimeout)
	}
	if !ok {
		envMap = parseEnvironSlice(os.Environ())
	}
	enrichMacOSSessionEnv(ctx, envMap, userName, shellPath)
	return envMap
}

// resolveUserName avoids os/user.Current() because CGO_ENABLED=0 builds on macOS
// cannot query Open Directory through getpwuid_r.
func resolveUserName(ctx context.Context, realHome string) string {
	for _, key := range []string{"USER", "LOGNAME"} {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
	}
	if out, err := runProbeHelper(ctx, loginEnvLaunchctlTimeout, "/usr/bin/id", "-un"); err == nil && out != "" {
		return out
	}
	if base := filepath.Base(filepath.Clean(realHome)); base != "" && base != "." && base != string(filepath.Separator) {
		return base
	}
	return ""
}

func resolveUserLoginShell(ctx context.Context, userName string) string {
	if envShell := strings.TrimSpace(os.Getenv("SHELL")); isAllowedLoginShell(envShell) {
		return envShell
	}
	if sh := lookupDSCLUserShell(ctx, userName); sh != "" {
		return sh
	}
	if isAllowedLoginShell("/bin/zsh") {
		return "/bin/zsh"
	}
	return "/bin/sh"
}

func lookupDSCLUserShell(ctx context.Context, userName string) string {
	if userName == "" {
		return ""
	}
	out, err := runProbeHelper(ctx, loginEnvHelperTimeout, "/usr/bin/dscl", ".", "-read", "/Users/"+userName, "UserShell")
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(out, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), "UserShell:")
		if !ok {
			continue
		}
		if sh := strings.TrimSpace(rest); isAllowedLoginShell(sh) {
			return sh
		}
	}
	return ""
}

func isAllowedLoginShell(path string) bool {
	if path == "" || !filepath.IsAbs(path) {
		return false
	}
	switch filepath.Base(path) {
	case "zsh", "bash", "fish", "sh", "dash", "ksh":
	default:
		return false
	}
	info, err := os.Stat(path) //nolint:gosec // checks candidate login shell path returned by SHELL/dscl
	if err != nil || info.IsDir() || !info.Mode().IsRegular() {
		return false
	}
	return info.Mode()&0o111 != 0
}

func runShellEnvProbe(
	parentCtx context.Context,
	shellPath, realHome, userName string,
	interactive bool,
	timeout time.Duration,
) (map[string]string, bool) {
	startMark, err := randomEnvSentinel("S")
	if err != nil {
		return nil, false
	}
	endMark, err := randomEnvSentinel("E")
	if err != nil {
		return nil, false
	}

	args := buildShellProbeArgs(shellPath, interactive, startMark, endMark)
	runCtx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, shellPath, args...) //nolint:gosec // shellPath validated by isAllowedLoginShell
	cmd.Dir = realHome
	cmd.Stdin = nil
	cmd.Env = buildShellProbeEnv(realHome, userName, shellPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return nil }

	pipes, err := openCommandPipes()
	if err != nil {
		return nil, false
	}
	cmd.Stdout = pipes.outW
	cmd.Stderr = pipes.errW

	if err := cmd.Start(); err != nil {
		pipes.closeWrites()
		pipes.closeReads()
		return nil, false
	}
	pipes.closeWrites()
	defer pipes.closeReads()

	outBuf, _, timedOut, canceled, waitErr := waitSandboxedProcess(runCtx, cmd, pipes, loginEnvProbeMaxOutputBytes, loginEnvProbeKillGrace, nil)
	if timedOut || canceled || waitErr != nil {
		return nil, false
	}
	return parseSentinelNulEnv(outBuf.Bytes(), startMark, endMark)
}

func buildShellProbeArgs(shellPath string, interactive bool, startMark, endMark string) []string {
	var args []string
	if interactive {
		args = append(args, "-i")
	}
	if filepath.Base(shellPath) == "fish" {
		args = append(args, "-l", "-c", "printf %s $argv[1]; /usr/bin/env -0; printf %s $argv[2]", startMark, endMark)
		return args
	}
	args = append(args, "-l", "-c", `printf '%s' "$1"; /usr/bin/env -0; printf '%s' "$2"`, "_", startMark, endMark)
	return args
}

func buildShellProbeEnv(realHome, userName, shellPath string) []string {
	env := []string{
		"HOME=" + realHome,
		"TERM=dumb",
		"DISABLE_AUTO_UPDATE=true",
		"ZSH_TMUX_AUTOSTART=false",
		"POWERLEVEL9K_INSTANT_PROMPT=off",
	}
	if userName != "" {
		env = append(env, "USER="+userName, "LOGNAME="+userName)
	}
	if shellPath != "" {
		env = append(env, "SHELL="+shellPath)
	}
	if path := os.Getenv("PATH"); path != "" {
		env = append(env, "PATH="+path)
	}
	return env
}

func randomEnvSentinel(tag string) (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("__QWG_ENV_%s_%s__", tag, hex.EncodeToString(raw[:])), nil
}

func parseSentinelNulEnv(stdout []byte, startMark, endMark string) (map[string]string, bool) {
	_, rest, found := bytes.Cut(stdout, []byte(startMark))
	if !found {
		return nil, false
	}
	payload, _, found := bytes.Cut(rest, []byte(endMark))
	if !found {
		return nil, false
	}
	out := make(map[string]string)
	for entry := range bytes.SplitSeq(payload, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		k, v, ok := strings.Cut(string(entry), "=")
		if ok && k != "" {
			out[k] = v
		}
	}
	return out, true
}

func parseEnvironSlice(entries []string) map[string]string {
	out := make(map[string]string, len(entries))
	for _, entry := range entries {
		k, v, ok := strings.Cut(entry, "=")
		if ok && k != "" {
			out[k] = v
		}
	}
	return out
}

func enrichMacOSSessionEnv(ctx context.Context, envMap map[string]string, userName, shellPath string) {
	if envMap == nil {
		return
	}
	setDefaultEnv(envMap, "USER", userName)
	setDefaultEnv(envMap, "LOGNAME", userName)
	setDefaultEnv(envMap, "SHELL", shellPath)
	fillEnvFromOSOrHelper(ctx, envMap, "SSH_AUTH_SOCK", "", "/bin/launchctl", "getenv", "SSH_AUTH_SOCK")
	fillEnvFromOSOrHelper(ctx, envMap, "TMPDIR", "/tmp", "/usr/bin/getconf", "DARWIN_USER_TEMP_DIR")
}

func fillEnvFromOSOrHelper(ctx context.Context, envMap map[string]string, key, fallback, binary string, args ...string) {
	if envMap[key] != "" {
		return
	}
	if val := strings.TrimSpace(os.Getenv(key)); val != "" {
		envMap[key] = val
		return
	}
	if out, err := runProbeHelper(ctx, loginEnvLaunchctlTimeout, binary, args...); err == nil && out != "" {
		envMap[key] = out
		return
	}
	if fallback != "" {
		envMap[key] = fallback
	}
}

func runProbeHelper(parentCtx context.Context, timeout time.Duration, binary string, args ...string) (string, error) {
	runCtx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, binary, args...) //nolint:gosec // callers pass fixed macOS system binaries
	cmd.Stdin = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return nil }

	pipes, err := openCommandPipes()
	if err != nil {
		return "", err
	}
	cmd.Stdout = pipes.outW
	cmd.Stderr = pipes.errW

	if err := cmd.Start(); err != nil {
		pipes.closeWrites()
		pipes.closeReads()
		return "", err
	}
	pipes.closeWrites()
	defer pipes.closeReads()

	outBuf, _, timedOut, canceled, waitErr := waitSandboxedProcess(runCtx, cmd, pipes, 64*1024, loginEnvProbeKillGrace, nil)
	if timedOut || canceled || waitErr != nil {
		if waitErr != nil {
			return "", waitErr
		}
		return "", runCtx.Err()
	}
	return strings.TrimSpace(string(outBuf.Bytes())), nil
}
