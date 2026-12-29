package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	maxBackgroundProcsPerSession = 8
	maxBackgroundProcsGlobal     = 24
	bgProcessRingBytes           = 256 * 1024
	defaultBgReadBytes           = 16 * 1024
	maxBgReadBytes               = 64 * 1024
)

var (
	// ErrProcessNotFound reports a background process ID missing from the session registry.
	ErrProcessNotFound = errors.New("sandbox: background process not found")
	// ErrProcessLimitReached reports too many active background processes in the session or daemon.
	ErrProcessLimitReached = errors.New("sandbox: background process limit reached")
	// ErrProcessExited reports stdin/signal attempts against an already terminated process.
	ErrProcessExited = errors.New("sandbox: background process has exited")
)

// BackgroundRequest configures a long-running background shell command (sandboxed by default).
type BackgroundRequest struct {
	SessionID              string
	Command                string
	Cwd                    string // Optional working directory inside WorkspaceRoot (run_shell cwd parameter); empty means WorkspaceRoot.
	Label                  string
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
	HostExec               bool // Host Mode: only set by policy after live Decision Model approval or explicit user approval.
	FullAccessEnv          bool // Full Access Mode: inherit full user login-shell env (scrubbing only harness-private & loader-hijack vars).
	OnChange               func(sessionID string)
}

// BackgroundProcessInfo captures immutable/live metadata for one session-owned background process.
type BackgroundProcessInfo struct {
	ID               string     `json:"id"`
	SessionID        string     `json:"session_id"`
	Command          string     `json:"command"`
	Label            string     `json:"label,omitempty"`
	PID              int        `json:"pid"`
	Running          bool       `json:"running"`
	ExitCode         *int       `json:"exit_code,omitempty"`
	ErrorCode        string     `json:"error_code,omitempty"`
	StartedAt        time.Time  `json:"started_at"`
	FinishedAt       *time.Time `json:"finished_at,omitempty"`
	TotalOutputBytes int64      `json:"total_output_bytes"`
	Truncated        bool       `json:"truncated"`
}

// BackgroundReadResult returns one incremental output slice from a background process ring buffer.
type BackgroundReadResult struct {
	Info       BackgroundProcessInfo `json:"info"`
	Output     string                `json:"output"`
	Offset     int64                 `json:"offset"`
	NextOffset int64                 `json:"next_offset"`
	Truncated  bool                  `json:"truncated"`
}

type managedProcess struct {
	id        string
	sessionID string
	command   string
	label     string
	startedAt time.Time
	killGrace time.Duration
	onChange  func(string)

	cmd    *exec.Cmd
	cancel context.CancelFunc
	pgid   int
	stdinW *os.File
	pipes  pipeSet
	ring   *ringBuffer
	done   chan struct{}

	mu         sync.Mutex
	running    bool
	exitCode   *int
	errorCode  string
	finishedAt *time.Time
}

// ProcessManager owns long-running session-scoped Seatbelt background processes with bounded output rings
// and guaranteed SIGTERM -> SIGKILL teardown on Kill, KillSession, and Close.
type ProcessManager struct {
	sandboxExecPath string
	killGrace       time.Duration
	hostEnv         *hostEnvCache

	wg sync.WaitGroup

	mu        sync.Mutex
	closed    bool
	bySession map[string][]*managedProcess
	total     int
}

// NewProcessManager constructs a background process manager sharing Seatbelt configuration from runner.
func NewProcessManager(runner *SeatbeltRunner) *ProcessManager {
	execPath := defaultSandboxExecPath
	grace := killGracePeriod
	var hostEnv *hostEnvCache
	if runner != nil {
		if runner.sandboxExecPath != "" {
			execPath = runner.sandboxExecPath
		}
		if runner.killGrace > 0 {
			grace = runner.killGrace
		}
		hostEnv = runner.hostEnv
	}
	if hostEnv == nil {
		hostEnv = newHostEnvCache(nil)
	}
	return &ProcessManager{
		sandboxExecPath: execPath,
		killGrace:       grace,
		hostEnv:         hostEnv,
		bySession:       make(map[string][]*managedProcess),
	}
}

// Start spawns req.Command under the session's Seatbelt jail and returns immediately with its process ID.
func (pm *ProcessManager) Start(_ context.Context, req BackgroundRequest) (BackgroundProcessInfo, error) {
	if strings.TrimSpace(req.SessionID) == "" || strings.TrimSpace(req.Command) == "" {
		return BackgroundProcessInfo{}, errors.New("sandbox: background process requires session_id and command")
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
	})
	if err != nil {
		return BackgroundProcessInfo{}, err
	}

	if err := pm.reserveSlot(req.SessionID); err != nil {
		return BackgroundProcessInfo{}, err
	}

	proc, err := pm.launchManagedProcess(req, vp)
	if err != nil {
		return BackgroundProcessInfo{}, err
	}

	pm.mu.Lock()
	if pm.closed {
		pm.mu.Unlock()
		_ = unix.Kill(-proc.pgid, unix.SIGKILL)
		return BackgroundProcessInfo{}, errors.New("sandbox: process manager closed")
	}
	pm.bySession[req.SessionID] = append(pm.bySession[req.SessionID], proc)
	pm.total++
	pm.mu.Unlock()

	pm.wg.Go(func() {
		pm.waitAndDrainProcess(proc)
	})
	return proc.snapshot(), nil
}

// List returns chronological snapshots of all retained background processes for sessionID.
func (pm *ProcessManager) List(sessionID string) []BackgroundProcessInfo {
	pm.mu.Lock()
	list := slices.Clone(pm.bySession[sessionID])
	pm.mu.Unlock()

	out := make([]BackgroundProcessInfo, 0, len(list))
	for _, p := range list {
		out = append(out, p.snapshot())
	}
	return out
}

// Read returns buffered stdout/stderr starting at byte offset for sessionID/procID.
func (pm *ProcessManager) Read(sessionID, procID string, offset int64, maxBytes int) (BackgroundReadResult, error) {
	p := pm.lookup(sessionID, procID)
	if p == nil {
		return BackgroundReadResult{}, ErrProcessNotFound
	}
	if maxBytes <= 0 {
		maxBytes = defaultBgReadBytes
	} else if maxBytes > maxBgReadBytes {
		maxBytes = maxBgReadBytes
	}
	if offset < 0 {
		offset = 0
	}
	chunk, actualOffset, nextOffset, truncated := p.ring.readFrom(offset, maxBytes)
	return BackgroundReadResult{
		Info:       p.snapshot(),
		Output:     string(chunk),
		Offset:     actualOffset,
		NextOffset: nextOffset,
		Truncated:  truncated,
	}, nil
}

// SendInput writes input to the running background process's stdin pipe.
func (pm *ProcessManager) SendInput(sessionID, procID, input string) (BackgroundProcessInfo, error) {
	p := pm.lookup(sessionID, procID)
	if p == nil {
		return BackgroundProcessInfo{}, ErrProcessNotFound
	}
	p.mu.Lock()
	if !p.running || p.stdinW == nil {
		p.mu.Unlock()
		return p.snapshot(), ErrProcessExited
	}
	w := p.stdinW
	_, err := io.WriteString(w, input)
	p.mu.Unlock()
	if err != nil {
		return p.snapshot(), fmt.Errorf("sandbox: write process stdin: %w", err)
	}
	return p.snapshot(), nil
}

// Kill terminates procID's process group (SIGTERM -> grace -> SIGKILL) and waits for cleanup.
func (pm *ProcessManager) Kill(ctx context.Context, sessionID, procID string) (BackgroundProcessInfo, error) {
	p := pm.lookup(sessionID, procID)
	if p == nil {
		return BackgroundProcessInfo{}, ErrProcessNotFound
	}
	p.terminateGroup()
	select {
	case <-p.done:
	case <-ctx.Done():
		return p.snapshot(), ctx.Err()
	}
	return p.snapshot(), nil
}

// KillSession terminates all running processes owned by sessionID and removes session records.
func (pm *ProcessManager) KillSession(sessionID string) {
	pm.mu.Lock()
	list := pm.bySession[sessionID]
	delete(pm.bySession, sessionID)
	pm.total -= len(list)
	if pm.total < 0 {
		pm.total = 0
	}
	pm.mu.Unlock()

	for _, p := range list {
		p.terminateGroup()
	}
	for _, p := range list {
		<-p.done
	}
}

// Close terminates every running background process across all sessions and waits for drainers.
func (pm *ProcessManager) Close(ctx context.Context) error {
	pm.mu.Lock()
	pm.closed = true
	var all []*managedProcess
	for _, list := range pm.bySession {
		all = append(all, list...)
	}
	pm.mu.Unlock()

	for _, p := range all {
		p.terminateGroup()
	}
	done := make(chan struct{})
	go func() {
		pm.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (pm *ProcessManager) lookup(sessionID, procID string) *managedProcess {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	for _, p := range pm.bySession[sessionID] {
		if p.id == procID {
			return p
		}
	}
	return nil
}

func (pm *ProcessManager) reserveSlot(sessionID string) error {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	if pm.closed {
		return errors.New("sandbox: process manager closed")
	}
	pm.pruneExitedLocked(sessionID)
	if len(pm.bySession[sessionID]) >= maxBackgroundProcsPerSession {
		return fmt.Errorf("%w: session limit (%d)", ErrProcessLimitReached, maxBackgroundProcsPerSession)
	}
	if pm.total >= maxBackgroundProcsGlobal {
		pm.pruneAnyExitedLocked()
	}
	if pm.total >= maxBackgroundProcsGlobal {
		return fmt.Errorf("%w: daemon limit (%d)", ErrProcessLimitReached, maxBackgroundProcsGlobal)
	}
	return nil
}

func (pm *ProcessManager) pruneExitedLocked(sessionID string) {
	list := pm.bySession[sessionID]
	if len(list) < maxBackgroundProcsPerSession {
		return
	}
	kept := list[:0]
	pruned := false
	for _, p := range list {
		if !pruned && !p.isRunning() {
			pruned = true
			pm.total--
			continue
		}
		kept = append(kept, p)
	}
	pm.bySession[sessionID] = kept
}

func (pm *ProcessManager) pruneAnyExitedLocked() {
	for sid, list := range pm.bySession {
		kept := list[:0]
		for _, p := range list {
			if pm.total >= maxBackgroundProcsGlobal && !p.isRunning() {
				pm.total--
				continue
			}
			kept = append(kept, p)
		}
		if len(kept) == 0 {
			delete(pm.bySession, sid)
		} else {
			pm.bySession[sid] = kept
		}
	}
}

func (pm *ProcessManager) launchManagedProcess(req BackgroundRequest, vp validatedProfileParams) (*managedProcess, error) {
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("sandbox: stdin pipe: %w", err)
	}
	pipes, err := openCommandPipes()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		return nil, err
	}

	procCtx, procCancel := context.WithCancel(context.Background())
	var cmd *exec.Cmd
	if req.HostExec {
		// #nosec G204 -- reachable only after live Decision Model approval or explicit user approval, with AST red-lines enforced.
		cmd = exec.CommandContext(procCtx, "/bin/sh", "-c", "--", req.Command)
	} else {
		// #nosec G204 -- fixed /usr/bin/sandbox-exec wrapping validated inline Seatbelt profile.
		cmd = exec.CommandContext(procCtx, pm.sandboxExecPath, vp.sandboxExecArgs(req.Command)...)
	}
	cmdDir := defaultShellCwd(vp)
	if req.Cwd != "" {
		resolved, err := validateShellCwd(req.Cwd, vp.workspace, vp.artifacts, vp.scratchWork)
		if err != nil {
			procCancel()
			_ = stdinR.Close()
			_ = stdinW.Close()
			pipes.closeWrites()
			return nil, err
		}
		cmdDir = resolved
	}
	cmd.Dir = cmdDir
	cmd.Env = buildCommandEnv(procCtx, vp, req.HostExec, req.FullAccessEnv, req.EnvAllowlist, req.EnvVars, pm.hostEnv)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Group termination is explicitly orchestrated by terminateGroup (-pgid).
	cmd.Cancel = func() error { return nil }
	cmd.Stdin = stdinR
	cmd.Stdout = pipes.outW
	cmd.Stderr = pipes.errW

	if err := cmd.Start(); err != nil {
		procCancel()
		_ = stdinR.Close()
		_ = stdinW.Close()
		pipes.closeWrites()
		pipes.closeReads()
		return nil, fmt.Errorf("sandbox: start background command: %w", err)
	}
	_ = stdinR.Close()
	pipes.closeWrites()

	return &managedProcess{
		id:        newProcessID(),
		sessionID: req.SessionID,
		command:   req.Command,
		label:     strings.TrimSpace(req.Label),
		startedAt: time.Now().UTC(),
		killGrace: pm.killGrace,
		onChange:  req.OnChange,
		cmd:       cmd,
		cancel:    procCancel,
		pgid:      cmd.Process.Pid,
		stdinW:    stdinW,
		pipes:     pipes,
		ring:      newRingBuffer(bgProcessRingBytes),
		done:      make(chan struct{}),
		running:   true,
	}, nil
}

func (pm *ProcessManager) waitAndDrainProcess(p *managedProcess) {
	defer p.cancel()
	defer close(p.done)
	defer p.pipes.closeReads()

	var drainWG sync.WaitGroup
	drainWG.Go(func() { drainRingPipe(p.pipes.outR, p.ring) })
	drainWG.Go(func() { drainRingPipe(p.pipes.errR, p.ring) })

	drainDone := make(chan struct{})
	go func() {
		drainWG.Wait()
		close(drainDone)
	}()

	waitErr := p.cmd.Wait()
	awaitStreamsDrain(p.pipes, drainDone, streamDrainGrace)

	p.markExited(waitErr)
	if p.onChange != nil {
		p.onChange(p.sessionID)
	}
}

func (p *managedProcess) terminateGroup() {
	if !p.isRunning() {
		return
	}
	_ = unix.Kill(-p.pgid, unix.SIGTERM)
	timer := time.NewTimer(p.killGrace)
	defer timer.Stop()
	select {
	case <-p.done:
		return
	case <-timer.C:
		_ = unix.Kill(-p.pgid, unix.SIGKILL)
	}
}

func (p *managedProcess) markExited(waitErr error) {
	code, errCode := classifyProcessExit(waitErr)
	now := time.Now().UTC()

	p.mu.Lock()
	w := p.stdinW
	p.stdinW = nil
	p.running = false
	p.exitCode = &code
	p.errorCode = errCode
	p.finishedAt = &now
	p.mu.Unlock()

	if w != nil {
		_ = w.Close()
	}
}

func (p *managedProcess) isRunning() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.running
}

func (p *managedProcess) snapshot() BackgroundProcessInfo {
	total, truncated := p.ring.stats()
	p.mu.Lock()
	defer p.mu.Unlock()
	return BackgroundProcessInfo{
		ID:               p.id,
		SessionID:        p.sessionID,
		Command:          p.command,
		Label:            p.label,
		PID:              p.pgid,
		Running:          p.running,
		ExitCode:         p.exitCode,
		ErrorCode:        p.errorCode,
		StartedAt:        p.startedAt,
		FinishedAt:       p.finishedAt,
		TotalOutputBytes: total,
		Truncated:        truncated,
	}
}

func classifyProcessExit(waitErr error) (int, string) {
	if waitErr == nil {
		return 0, ""
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](waitErr); ok {
		return exitErr.ExitCode(), ""
	}
	return -1, "PROCESS_ERROR"
}

func drainRingPipe(r io.Reader, ring *ringBuffer) {
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			ring.write(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

type ringBuffer struct {
	mu           sync.Mutex
	limit        int64
	buf          []byte
	baseOffset   int64
	totalWritten int64
	truncated    bool
}

func newRingBuffer(limit int64) *ringBuffer {
	return &ringBuffer{limit: limit}
}

func (rb *ringBuffer) write(p []byte) {
	rb.mu.Lock()
	defer rb.mu.Unlock()
	rb.totalWritten += int64(len(p))
	rb.buf = append(rb.buf, p...)
	if int64(len(rb.buf)) > rb.limit {
		drop := int64(len(rb.buf)) - rb.limit
		rb.buf = append([]byte(nil), rb.buf[drop:]...)
		rb.baseOffset += drop
		rb.truncated = true
	}
}

func (rb *ringBuffer) stats() (total int64, truncated bool) {
	rb.mu.Lock()
	defer rb.mu.Unlock()
	return rb.totalWritten, rb.truncated
}

func (rb *ringBuffer) readFrom(offset int64, maxBytes int) (chunk []byte, actualOffset, nextOffset int64, truncated bool) {
	rb.mu.Lock()
	defer rb.mu.Unlock()
	actualOffset = offset
	if actualOffset < rb.baseOffset {
		actualOffset = rb.baseOffset
		truncated = true
	}
	if actualOffset >= rb.totalWritten {
		return nil, rb.totalWritten, rb.totalWritten, truncated
	}
	startIdx := int(actualOffset - rb.baseOffset)
	avail := rb.buf[startIdx:]
	if len(avail) > maxBytes {
		avail = avail[:maxBytes]
	}
	out := make([]byte, len(avail))
	copy(out, avail)
	nextOffset = actualOffset + int64(len(out))
	return out, actualOffset, nextOffset, truncated
}

func newProcessID() string {
	var raw [6]byte
	_, _ = rand.Read(raw[:])
	return "proc_" + hex.EncodeToString(raw[:])
}
