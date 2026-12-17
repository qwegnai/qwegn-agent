package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
)

const maxStdioLineBytes = 4 * 1024 * 1024

type rpcError struct {
	code    int
	method  string
	message string
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("mcp stdio: error %d (%s): %s", e.code, e.method, e.message)
}

// StdioTransport implements newline-delimited JSON-RPC 2.0 over a child MCP subprocess.
type StdioTransport struct {
	command string
	args    []string
	env     map[string]string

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
}

// NewStdioTransport configures a lazily started stdio MCP subprocess transport.
func NewStdioTransport(command string, args []string, env map[string]string) (*StdioTransport, error) {
	trimmed := strings.TrimSpace(command)
	if trimmed == "" {
		return nil, errors.New("mcp: stdio command must not be empty")
	}
	return &StdioTransport{
		command: trimmed,
		args:    append([]string(nil), args...),
		env:     env,
		sem:     make(chan struct{}, 1),
	}, nil
}

// SessionGeneration returns the current subprocess generation counter.
func (t *StdioTransport) SessionGeneration() uint64 {
	return t.gen.Load()
}

// IsBusy reports whether a JSON-RPC call currently owns the stdio subprocess.
func (t *StdioTransport) IsBusy() bool {
	return t.busy.Load()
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
		t.reset()
		return nil, fmt.Errorf("mcp stdio: write %s: %w", method, err)
	}
	if isNotification {
		return nil, nil
	}

	return t.awaitResponse(ctx, reader, wantID, method)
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
		t.reset()
		<-ch
		return nil, ctx.Err()
	case out := <-ch:
		if out.err != nil {
			if _, isRPC := errors.AsType[*rpcError](out.err); !isRPC {
				t.reset()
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
		return nil
	}
	procCtx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(procCtx, t.command, t.args...) //nolint:gosec // user-configured external MCP command in ~/.qwg/agent-mcp.json
	if len(t.env) > 0 {
		env := os.Environ()
		for k, v := range t.env {
			env = append(env, k+"="+v)
		}
		cmd.Env = env
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return fmt.Errorf("mcp stdio: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		_ = stdin.Close()
		return fmt.Errorf("mcp stdio: stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		cancel()
		_ = stdin.Close()
		_ = stdout.Close()
		return fmt.Errorf("mcp stdio: start %q: %w", t.command, err)
	}
	t.cmd = cmd
	t.cmdCancel = cancel
	t.stdin = stdin
	t.stdout = stdout
	t.reader = bufio.NewReaderSize(stdout, 64*1024)
	t.gen.Add(1)
	return nil
}

func (t *StdioTransport) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.resetLocked()
}

func (t *StdioTransport) resetLocked() {
	hadProcess := t.cmd != nil || t.stdin != nil || t.stdout != nil || t.reader != nil || t.cmdCancel != nil
	if t.cmdCancel != nil {
		t.cmdCancel()
	}
	if t.stdin != nil {
		_ = t.stdin.Close()
	}
	if t.cmd != nil && t.cmd.Process != nil {
		_ = t.cmd.Process.Kill()
		_ = t.cmd.Wait()
	}
	if t.stdout != nil {
		_ = t.stdout.Close()
	}
	t.cmd = nil
	t.cmdCancel = nil
	t.stdin = nil
	t.stdout = nil
	t.reader = nil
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
