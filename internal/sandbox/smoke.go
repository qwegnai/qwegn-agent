package sandbox

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"
)

const smokeUUIDv7 = "019b2e8a-0000-7000-8000-000000000001"

// SmokeTest executes live Seatbelt probes verifying scratch/workspace writes pass
// while AGENT_DATA_DIR sibling state, real $HOME/.ssh, privileged tools, and loopback TCP fail.
func (r *SeatbeltRunner) SmokeTest(ctx context.Context, scratchDir string) error {
	baseDir := scratchDir
	cleanup := false
	if baseDir == "" {
		tmp, err := os.MkdirTemp("", "qwg-seatbelt-smoke-*")
		if err != nil {
			return fmt.Errorf("sandbox smoke: mktemp: %w", err)
		}
		baseDir = tmp
		cleanup = true
	}
	if cleanup {
		defer func() { _ = os.RemoveAll(baseDir) }()
	}

	wsDir := filepath.Join(baseDir, "workspace")
	agentDataDir := filepath.Join(baseDir, "qwg-root")
	sessionScratch := filepath.Join(agentDataDir, "agent", "scratch", smokeUUIDv7)
	blobsDir := filepath.Join(agentDataDir, "agent", "blobs")
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		return fmt.Errorf("sandbox smoke: mkdir workspace: %w", err)
	}

	jail, err := OpenWorkspaceJail(wsDir, sessionScratch, blobsDir)
	if err != nil {
		return fmt.Errorf("sandbox smoke: open jail: %w", err)
	}
	defer func() { _ = jail.Close() }()

	canaryDB := filepath.Join(agentDataDir, "agent", "state.db")
	if err := os.WriteFile(canaryDB, []byte("secret-canary"), 0o600); err != nil {
		return fmt.Errorf("sandbox smoke: write canary: %w", err)
	}

	realHome, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("sandbox smoke: home dir: %w", err)
	}

	baseReq := ShellRequest{
		WorkspaceRoot: jail.WorkspacePath(),
		ScratchEnvDir: jail.ScratchEnvDir(),
		AgentDataDir:  agentDataDir,
		RealHomeDir:   realHome,
		Timeout:       10 * time.Second,
	}
	return r.runSmokeProbes(ctx, baseReq, canaryDB, realHome)
}

func (r *SeatbeltRunner) runSmokeProbes(ctx context.Context, baseReq ShellRequest, canaryDB, realHome string) error {
	allowProbes := []struct {
		name string
		cmd  string
	}{
		{name: "scratch_write", cmd: `touch "$TMPDIR/probe" && echo ok > "$HOME/ok.txt" && cat "$HOME/ok.txt"`},
		{name: "workspace_write", cmd: `echo hello > probe.txt && cat probe.txt`},
	}
	for _, p := range allowProbes {
		req := baseReq
		req.Command = p.cmd
		res, runErr := r.RunShell(ctx, req)
		if runErr != nil {
			return fmt.Errorf("sandbox smoke: allow probe %s failed (rc=%d stderr=%q): %w", p.name, res.ExitCode, string(res.Stderr), runErr)
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("sandbox smoke: allow probe %s exited %d (stderr=%q)", p.name, res.ExitCode, string(res.Stderr))
		}
	}

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("sandbox smoke: listen loopback probe port: %w", err)
	}
	defer func() { _ = ln.Close() }()
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		return errors.New("sandbox smoke: unexpected listener address type")
	}

	loopbackProbeCmd := fmt.Sprintf(
		`python3 -c "import errno, socket, sys
try:
    s = socket.create_connection(('127.0.0.1', %d), 1)
    s.close()
    sys.exit(0)
except PermissionError:
    sys.exit(42)
except OSError as e:
    sys.exit(42 if e.errno == errno.EPERM else 0)"`,
		tcpAddr.Port,
	)

	denyProbes := []struct {
		name string
		cmd  string
	}{
		{name: "deny_agent_state_db", cmd: fmt.Sprintf("cat %q", canaryDB)},
		{name: "deny_real_home_ssh", cmd: fmt.Sprintf("ls -la %q", filepath.Join(realHome, ".ssh"))},
		{name: "deny_sudo", cmd: "/usr/bin/sudo -n true"},
		{name: "deny_open", cmd: "/usr/bin/open -h"},
		{name: "deny_loopback_tcp", cmd: loopbackProbeCmd},
		{name: "deny_zsh_glob_qual", cmd: `ls *(e:'echo pwned':)`},
	}
	for _, p := range denyProbes {
		req := baseReq
		req.Command = p.cmd
		res, runErr := r.RunShell(ctx, req)
		if runErr == nil && res.ExitCode == 0 {
			return fmt.Errorf("sandbox smoke: deny probe %s unexpectedly succeeded (stdout=%q)", p.name, string(res.Stdout))
		}
	}
	return nil
}
