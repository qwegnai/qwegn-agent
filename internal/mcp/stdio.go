package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/qwegnai/qwegn-agent/internal/config"
)

// ErrSecretResolverUnavailable reports a secret:// reference encountered with no resolver configured.
var ErrSecretResolverUnavailable = errors.New("mcp: secret resolver unavailable for secret:// reference")

const (
	maxStdioLineBytes   = 4 * 1024 * 1024
	maxStdioStderrBytes = 2048
)

type rpcError struct {
	code    int
	method  string
	message string
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("mcp stdio: error %d (%s): %s", e.code, e.method, e.message)
}

type stderrTail struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newStderrTail(maxBytes int) *stderrTail {
	return &stderrTail{max: maxBytes}
}

func (s *stderrTail) Write(p []byte) (int, error) {
	if s == nil || len(p) == 0 {
		return len(p), nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(p) >= s.max {
		s.buf = append(s.buf[:0], p[len(p)-s.max:]...)
		return len(p), nil
	}
	overflow := len(s.buf) + len(p) - s.max
	if overflow > 0 {
		copy(s.buf, s.buf[overflow:])
		s.buf = s.buf[:len(s.buf)-overflow]
	}
	s.buf = append(s.buf, p...)
	return len(p), nil
}

func (s *stderrTail) Reset() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.buf = s.buf[:0]
	s.mu.Unlock()
}

func (s *stderrTail) String() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	raw := string(s.buf)
	s.mu.Unlock()
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	return strings.Join(strings.Fields(trimmed), " ")
}

// StdioTransport implements newline-delimited JSON-RPC 2.0 over a child MCP subprocess.
type StdioTransport struct {
	command    string
	args       []string
	env        map[string]string
	serverName string
	resolver   SecretResolver
	redactor   OutputRedactor

	nextID atomic.Int64
	busy   atomic.Bool
	gen    atomic.Uint64
	sem    chan struct{}

	mu        sync.Mutex
	cmd       *exec.Cmd
	cmdCancel context.CancelFunc
	stdin     io.WriteCloser
	stdout    io.ReadCloser
	reader    *bufio.Reader
	stderr    *stderrTail
	waitDone  chan struct{}
}

// StdioOption customizes a StdioTransport.
type StdioOption func(*StdioTransport)

// WithStdioSecurity configures server identity, secret resolution, and redaction on a StdioTransport.
func WithStdioSecurity(serverName string, resolver SecretResolver, redactor OutputRedactor) StdioOption {
	return func(t *StdioTransport) {
		t.serverName = serverName
		t.resolver = resolver
		t.redactor = redactor
	}
}

// NewStdioTransport configures a lazily started stdio MCP subprocess transport.
func NewStdioTransport(command string, args []string, env map[string]string, opts ...StdioOption) (*StdioTransport, error) {
	trimmed := strings.TrimSpace(command)
	if trimmed == "" {
		return nil, errors.New("mcp: stdio command must not be empty")
	}
	t := &StdioTransport{
		command: trimmed,
		args:    append([]string(nil), args...),
		env:     maps.Clone(env),
		sem:     make(chan struct{}, 1),
		stderr:  newStderrTail(maxStdioStderrBytes),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(t)
		}
	}
	return t, nil
}

// SessionGeneration returns the current subprocess generation counter.
func (t *StdioTransport) SessionGeneration() uint64 {
	return t.gen.Load()
}

// IsBusy reports whether a JSON-RPC call currently owns the stdio subprocess.
func (t *StdioTransport) IsBusy() bool {
	return t.busy.Load()
}

// IsAlive reports whether the child subprocess has been started and has not exited yet.
func (t *StdioTransport) IsAlive() bool {
	t.mu.Lock()
	cmd := t.cmd
	done := t.waitDone
	t.mu.Unlock()
	if cmd == nil || done == nil {
		return false
	}
	select {
	case <-done:
		return false
	default:
		return true
	}
}

// Reset tears down any active stdio subprocess so subsequent calls respawn cleanly.
func (t *StdioTransport) Reset() {
	t.reset()
}

// Call sends one JSON-RPC 2.0 message over stdin and awaits its matching response line.
func (t *StdioTransport) Call(ctx context.Context, _, _, method string, params any) (json.RawMessage, error) {
	if err := t.acquireSlot(ctx); err != nil {
		return nil, err
	}
	defer func() {
		t.busy.Store(false)
		<-t.sem
	}()

	stdin, reader, err := t.prepareStreams()
	if err != nil {
		return nil, err
	}

	isNotification := strings.HasPrefix(method, "notifications/")
	lineBytes, wantID, err := t.marshalRequest(method, params, isNotification)
	if err != nil {
		return nil, err
	}
	if _, err := stdin.Write(lineBytes); err != nil {
		// Reap first: cmd.Wait() (via reset) guarantees the stderr copy
		// goroutine has drained before withStderr reads the tail.
		t.reset()
		return nil, t.withStderr(fmt.Errorf("mcp stdio: write %s: %w", method, err))
	}
	if isNotification {
		return nil, nil
	}

	return t.awaitResponse(ctx, reader, wantID, method)
}

func (t *StdioTransport) withStderr(err error) error {
	if err == nil {
		return nil
	}
	cleanErr := errors.New(redactStringIfSet(t.redactor, err.Error()))
	tail := redactStringIfSet(t.redactor, t.stderr.String())
	if tail == "" {
		return cleanErr
	}
	return fmt.Errorf("%s (stderr: %s)", cleanErr.Error(), tail)
}

func (t *StdioTransport) acquireSlot(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case t.sem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		<-t.sem
		return err
	}
	t.busy.Store(true)
	return nil
}

func (t *StdioTransport) prepareStreams() (io.WriteCloser, *bufio.Reader, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.ensureStartedLocked(); err != nil {
		return nil, nil, err
	}
	return t.stdin, t.reader, nil
}

func (t *StdioTransport) marshalRequest(method string, params any, isNotification bool) ([]byte, int64, error) {
	req := jsonRPCRequest{
		JSONRPC: "2.0",
		Method:  method,
		Params:  params,
	}
	var wantID int64
	if !isNotification {
		wantID = t.nextID.Add(1)
		req.ID = &wantID
	}
	lineBytes, err := json.Marshal(req)
	if err != nil {
		return nil, 0, fmt.Errorf("mcp stdio: marshal %s: %w", method, err)
	}
	return append(lineBytes, '\n'), wantID, nil
}

func (t *StdioTransport) awaitResponse(ctx context.Context, reader *bufio.Reader, wantID int64, method string) (json.RawMessage, error) {
	type readOutcome struct {
		result json.RawMessage
		err    error
	}
	ch := make(chan readOutcome, 1)
	go func(r *bufio.Reader, expectedID int64) {
		res, readErr := readMatchingRPCResponse(r, expectedID, method)
		ch <- readOutcome{result: res, err: readErr}
	}(reader, wantID)

	select {
	case <-ctx.Done():
		// Reap first so the stderr tail is fully drained before wrapping.
		t.reset()
		<-ch
		return nil, t.withStderr(ctx.Err())
	case out := <-ch:
		if out.err != nil {
			if rpcErr, isRPC := errors.AsType[*rpcError](out.err); !isRPC {
				// Reap first: EOF on stdout does not imply the stderr copy
				// goroutine has finished; cmd.Wait() (via reset) does.
				t.reset()
				return nil, t.withStderr(out.err)
			} else if t.redactor != nil {
				return nil, &rpcError{code: rpcErr.code, method: rpcErr.method, message: t.redactor.RedactString(rpcErr.message)}
			}
			return nil, out.err
		}
		return out.result, nil
	}
}

func readMatchingRPCResponse(r *bufio.Reader, wantID int64, method string) (json.RawMessage, error) {
	for {
		line, err := readLineBounded(r, maxStdioLineBytes)
		if err != nil {
			return nil, fmt.Errorf("mcp stdio: read %s: %w", method, err)
		}
		if len(strings.TrimSpace(line)) == 0 {
			continue
		}
		var resp jsonRPCResponse
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			continue
		}
		// Skip server-to-client notifications (empty/null ID).
		if len(resp.ID) == 0 || string(resp.ID) == "null" {
			continue
		}
		var gotID int64
		if err := json.Unmarshal(resp.ID, &gotID); err != nil || gotID != wantID {
			continue
		}
		if resp.Error != nil {
			return nil, &rpcError{code: resp.Error.Code, method: method, message: resp.Error.Message}
		}
		return resp.Result, nil
	}
}

func readLineBounded(r *bufio.Reader, maxBytes int) (string, error) {
	var b strings.Builder
	for {
		frag, isPrefix, err := r.ReadLine()
		if len(frag) > 0 {
			if b.Len()+len(frag) > maxBytes {
				return "", errors.New("response line exceeds maximum size")
			}
			b.Write(frag)
		}
		if err != nil {
			return "", err
		}
		if !isPrefix {
			return b.String(), nil
		}
	}
}

func (t *StdioTransport) ensureStartedLocked() error {
	if t.cmd != nil && t.stdin != nil && t.reader != nil {
		select {
		case <-t.waitDone:
			t.resetLocked()
		default:
			return nil
		}
	}
	if t.stderr != nil {
		t.stderr.Reset()
	} else {
		t.stderr = newStderrTail(maxStdioStderrBytes)
	}

	resolvedEnv := make(map[string]string, len(t.env))
	for k, v := range t.env {
		val, resolveErr := resolveSecretTokensInValue(context.Background(), v, t.serverName, t.resolver, t.redactor)
		if resolveErr != nil {
			return fmt.Errorf("mcp stdio: resolve env %q: %w", k, resolveErr)
		}
		resolvedEnv[k] = val
	}
	env, enrichedPath := buildStdioEnv(resolvedEnv)
	clear(resolvedEnv)
	resolvedCmd := resolveStdioCommand(t.command, enrichedPath)

	procCtx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(procCtx, resolvedCmd, t.args...) //nolint:gosec // user-configured external MCP command in ~/.qwg/agent-mcp.json
	cmd.Env = env
	cmd.Stderr = t.stderr

	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return fmt.Errorf("mcp stdio: stdin pipe: %w", err)
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		cancel()
		_ = stdin.Close()
		return fmt.Errorf("mcp stdio: stdout pipe: %w", err)
	}
	cmd.Stdout = pw

	if err := cmd.Start(); err != nil {
		cancel()
		_ = stdin.Close()
		_ = pr.Close()
		_ = pw.Close()
		return t.withStderr(fmt.Errorf("mcp stdio: start %q: %w", t.command, err))
	}
	_ = pw.Close()

	waitDone := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(waitDone)
	}()

	t.cmd = cmd
	t.cmdCancel = cancel
	t.stdin = stdin
	t.stdout = pr
	t.reader = bufio.NewReaderSize(pr, 64*1024)
	t.waitDone = waitDone
	t.gen.Add(1)
	return nil
}

func (t *StdioTransport) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.resetLocked()
}

func (t *StdioTransport) resetLocked() {
	hadProcess := t.cmd != nil || t.stdin != nil || t.stdout != nil || t.reader != nil || t.cmdCancel != nil || t.waitDone != nil
	if t.cmdCancel != nil {
		t.cmdCancel()
	}
	if t.stdin != nil {
		_ = t.stdin.Close()
	}
	if t.cmd != nil && t.cmd.Process != nil {
		_ = t.cmd.Process.Kill()
	}
	if t.stdout != nil {
		_ = t.stdout.Close()
	}
	if t.waitDone != nil {
		<-t.waitDone
	}
	t.cmd = nil
	t.cmdCancel = nil
	t.stdin = nil
	t.stdout = nil
	t.reader = nil
	t.waitDone = nil
	if hadProcess {
		t.gen.Add(1)
	}
}

// Close terminates the external stdio child process if running.
func (t *StdioTransport) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.resetLocked()
	return nil
}

// buildStdioEnv returns a child process environment with an enriched macOS/user PATH
// so external user-configured stdio MCPs (npx, uvx, go, etc.) work even when Qwegn.app
// launches qwg-agent with LaunchServices' minimal /usr/bin:/bin:/usr/sbin:/sbin PATH.
func buildStdioEnv(customEnv map[string]string) ([]string, string) {
	home, _ := os.UserHomeDir()
	enrichedPath := buildEnrichedStdioPath(customEnv["PATH"], os.Getenv("PATH"), home)

	overrides := make(map[string]string, len(customEnv)+1)
	maps.Copy(overrides, customEnv)
	overrides["PATH"] = enrichedPath

	base := os.Environ()
	out := make([]string, 0, len(base)+len(overrides))
	seen := make(map[string]struct{}, len(overrides))
	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			out = append(out, entry)
			continue
		}
		if config.IsAlwaysScrubbedHostEnvKey(k) {
			continue
		}
		if v, hasOverride := overrides[k]; hasOverride {
			if _, dup := seen[k]; !dup {
				out = append(out, k+"="+v)
				seen[k] = struct{}{}
			}
			continue
		}
		out = append(out, entry)
	}
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		if _, done := seen[k]; !done {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, k := range keys {
		out = append(out, k+"="+overrides[k])
	}
	return out, enrichedPath
}

func buildEnrichedStdioPath(customPath, currentPath, homeDir string) string {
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
			info, err := os.Stat(trimmed) //nolint:gosec // probing standard local bin directories for user-configured stdio MCP
			if err != nil || !info.IsDir() {
				return
			}
		}
		seen[trimmed] = struct{}{}
		dirs = append(dirs, trimmed)
	}

	for _, p := range filepath.SplitList(customPath) {
		addDir(p, false)
	}
	for _, p := range filepath.SplitList(currentPath) {
		addDir(p, false)
	}

	for _, dir := range []string{
		"/opt/homebrew/bin",
		"/opt/homebrew/sbin",
		"/usr/local/bin",
		"/usr/local/sbin",
		"/usr/local/go/bin",
	} {
		addDir(dir, true)
	}
	appendHomeStdioBins(addDir, homeDir)
	for _, sys := range []string{"/usr/bin", "/bin", "/usr/sbin", "/sbin"} {
		addDir(sys, false)
	}
	return strings.Join(dirs, string(os.PathListSeparator))
}

func appendHomeStdioBins(addDir func(dir string, mustExist bool), homeDir string) {
	if homeDir == "" {
		return
	}
	for _, rel := range []string{
		".local/bin",
		"go/bin",
		".cargo/bin",
		".volta/bin",
		".bun/bin",
		".asdf/shims",
		".mise/shims",
		".fnm/current/bin",
	} {
		addDir(filepath.Join(homeDir, rel), true)
	}
	if nvmBins, err := filepath.Glob(filepath.Join(homeDir, ".nvm", "versions", "node", "*", "bin")); err == nil && len(nvmBins) > 0 {
		slices.SortFunc(nvmBins, func(a, b string) int {
			return strings.Compare(b, a) // newest lexicographical version first
		})
		addDir(nvmBins[0], true)
	}
}

func resolveStdioCommand(command, enrichedPath string) string {
	trimmed := strings.TrimSpace(command)
	if trimmed == "" || strings.ContainsRune(trimmed, filepath.Separator) {
		return trimmed
	}
	for _, dir := range filepath.SplitList(enrichedPath) {
		if dir == "" {
			continue
		}
		candidate := filepath.Join(dir, trimmed)
		info, err := os.Stat(candidate)
		if err != nil || info.IsDir() {
			continue
		}
		if info.Mode()&0o111 != 0 {
			return candidate
		}
	}
	return trimmed
}
