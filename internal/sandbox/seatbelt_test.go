package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRenderProfile_OrderingAndValidation(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	agentRoot := filepath.Join(tmp, "qwg-root")
	scratchEnv := filepath.Join(agentRoot, "agent", "scratch", smokeUUIDv7, "env")
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}
	if err := os.MkdirAll(scratchEnv, 0o700); err != nil {
		t.Fatalf("mkdir scratchEnv: %v", err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}

	runner, err := NewSeatbeltRunner()
	if err != nil {
		t.Fatalf("NewSeatbeltRunner: %v", err)
	}

	profile, err := runner.RenderProfile(ProfileOptions{
		WorkspaceRoot: wsDir,
		ScratchEnvDir: scratchEnv,
		AgentDataDir:  agentRoot,
		RealHomeDir:   home,
	})
	if err != nil {
		t.Fatalf("RenderProfile: %v", err)
	}

	denyAgentIdx := strings.Index(profile, `(param "AGENT_DATA_DIR")`)
	allowScratchIdx := strings.Index(profile, `(param "SCRATCH_ENV")`)
	denyNetIdx := strings.Index(profile, `(deny network*)`)
	denyOpenIdx := strings.Index(profile, `(literal "/usr/bin/open")`)
	denySSHIdx := strings.Index(profile, `(param "REAL_HOME_SSH")`)

	if denyAgentIdx < 0 || allowScratchIdx < 0 || denyAgentIdx >= allowScratchIdx {
		t.Fatalf("AGENT_DATA_DIR deny (%d) must precede SCRATCH_ENV allow (%d)", denyAgentIdx, allowScratchIdx)
	}
	if denyNetIdx <= allowScratchIdx || denyOpenIdx <= allowScratchIdx || denySSHIdx <= allowScratchIdx {
		t.Fatalf("terminal denies must follow SCRATCH_ENV allow")
	}
	if strings.Contains(profile, "ipc-posix-shm") || strings.Contains(profile, "coreservicesd") {
		t.Fatalf("profile must not allow global ipc-posix-shm or coreservicesd")
	}
	if strings.Contains(profile, "network-bind") || strings.Contains(profile, "network-inbound") {
		t.Fatalf("default profile must not enable loopback bind/inbound rules")
	}

	loopProfile, err := runner.RenderProfile(ProfileOptions{
		WorkspaceRoot: wsDir,
		ScratchEnvDir: scratchEnv,
		AgentDataDir:  agentRoot,
		RealHomeDir:   home,
		AllowLoopback: true,
	})
	if err != nil {
		t.Fatalf("RenderProfile AllowLoopback: %v", err)
	}
	if !strings.Contains(loopProfile, `(allow network-bind (local ip "localhost:*"))`) ||
		!strings.Contains(loopProfile, `(allow network-inbound (local ip "localhost:*"))`) ||
		strings.Contains(loopProfile, "network-outbound") {
		t.Fatalf("unexpected loopback profile:\n%s", loopProfile)
	}

	// Non-UUIDv7 scratch dir must be rejected.
	badScratch := filepath.Join(agentRoot, "agent", "scratch", "not-a-uuid", "env")
	if err := os.MkdirAll(badScratch, 0o700); err != nil {
		t.Fatalf("mkdir badScratch: %v", err)
	}
	if _, err := runner.RenderProfile(ProfileOptions{
		WorkspaceRoot: wsDir,
		ScratchEnvDir: badScratch,
		AgentDataDir:  agentRoot,
		RealHomeDir:   home,
	}); !errors.Is(err, ErrPathEscaped) {
		t.Fatalf("non-UUIDv7 scratch err = %v, want ErrPathEscaped", err)
	}

	// Extra read path inside AGENT_DATA_DIR must be rejected.
	if _, err := runner.RenderProfile(ProfileOptions{
		WorkspaceRoot:         wsDir,
		ScratchEnvDir:         scratchEnv,
		AgentDataDir:          agentRoot,
		RealHomeDir:           home,
		SandboxExtraReadPaths: []string{agentRoot},
	}); err == nil {
		t.Fatalf("expected extra read path inside AGENT_DATA_DIR to fail")
	}

	// Workspace inside AGENT_DATA_DIR must be rejected (defense-in-depth because WORKSPACE allow follows AGENT_DATA_DIR deny).
	wsInsideAgent := filepath.Join(agentRoot, "nested-ws")
	if err := os.MkdirAll(wsInsideAgent, 0o700); err != nil {
		t.Fatalf("mkdir wsInsideAgent: %v", err)
	}
	if _, err := runner.RenderProfile(ProfileOptions{
		WorkspaceRoot: wsInsideAgent,
		ScratchEnvDir: scratchEnv,
		AgentDataDir:  agentRoot,
		RealHomeDir:   home,
	}); !errors.Is(err, ErrPathEscaped) {
		t.Fatalf("workspace inside AGENT_DATA_DIR err = %v, want ErrPathEscaped", err)
	}

	// Extra write path must render before terminal denies and reject AGENT_DATA_DIR.
	extraWrite := filepath.Join(tmp, "shared-out")
	if err := os.MkdirAll(extraWrite, 0o700); err != nil {
		t.Fatalf("mkdir extraWrite: %v", err)
	}
	writeProfile, err := runner.RenderProfile(ProfileOptions{
		WorkspaceRoot:          wsDir,
		ScratchEnvDir:          scratchEnv,
		AgentDataDir:           agentRoot,
		RealHomeDir:            home,
		SandboxExtraWritePaths: []string{extraWrite},
	})
	if err != nil {
		t.Fatalf("RenderProfile extra write: %v", err)
	}
	extraWriteIdx := strings.Index(writeProfile, `(param "EXTRA_WRITE_0")`)
	writeDenyAgentIdx := strings.Index(writeProfile, `(param "AGENT_DATA_DIR")`)
	if extraWriteIdx < 0 || extraWriteIdx >= writeDenyAgentIdx {
		t.Fatalf("EXTRA_WRITE_0 (%d) must precede AGENT_DATA_DIR deny (%d)", extraWriteIdx, writeDenyAgentIdx)
	}
	if _, err := runner.RenderProfile(ProfileOptions{
		WorkspaceRoot:          wsDir,
		ScratchEnvDir:          scratchEnv,
		AgentDataDir:           agentRoot,
		RealHomeDir:            home,
		SandboxExtraWritePaths: []string{agentRoot},
	}); err == nil {
		t.Fatalf("expected extra write path inside AGENT_DATA_DIR to fail")
	}

	env := buildScrubbedEnv(scratchEnv, "", "", nil, []string{"MY_TEST_KEY"}, map[string]string{
		"HOME":        "/evil",
		"MY_TEST_KEY": "explicit-value",
	})
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "HOME=/evil") {
		t.Fatalf("EnvVars must never override sandbox-managed HOME")
	}
	if !strings.Contains(joined, "MY_TEST_KEY=explicit-value") {
		t.Fatalf("expected explicit MY_TEST_KEY in scrubbed env")
	}

	roProfile, err := runner.RenderProfile(ProfileOptions{
		WorkspaceRoot:     wsDir,
		ScratchEnvDir:     scratchEnv,
		AgentDataDir:      agentRoot,
		RealHomeDir:       home,
		ReadOnlyWorkspace: true,
	})
	if err != nil {
		t.Fatalf("RenderProfile ReadOnlyWorkspace: %v", err)
	}
	rwIdx := strings.Index(roProfile, "(allow file-read* file-write*")
	roIdx := strings.Index(roProfile, "(allow file-read*\n  (subpath (param \"WORKSPACE\")))")
	if roIdx < 0 || rwIdx < 0 || roIdx >= rwIdx {
		t.Fatalf("ReadOnlyWorkspace must allow file-read* only on WORKSPACE before scratch rw block:\n%s", roProfile)
	}
	denyWSIdx := strings.Index(roProfile, "(deny file-write*\n  (subpath (param \"WORKSPACE\")))")
	if denyWSIdx < 0 || denyWSIdx <= rwIdx {
		t.Fatalf("ReadOnlyWorkspace must emit explicit (deny file-write* (subpath WORKSPACE)) after allow blocks:\n%s", roProfile)
	}
	if strings.Contains(roProfile[rwIdx:denyWSIdx], `(param "WORKSPACE")`) {
		t.Fatalf("ReadOnlyWorkspace must not grant file-write* on WORKSPACE:\n%s", roProfile)
	}
	if !strings.Contains(roProfile[rwIdx:denyWSIdx], `(param "SCRATCH_ENV")`) {
		t.Fatalf("ReadOnlyWorkspace must keep SCRATCH_ENV writable:\n%s", roProfile)
	}
}
