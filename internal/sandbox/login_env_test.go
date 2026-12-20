package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseSentinelNulEnv(t *testing.T) {
	t.Parallel()

	startMark := "__QWG_ENV_S_abc__"
	endMark := "__QWG_ENV_E_def__"
	raw := []byte("welcome banner\n" +
		startMark +
		"PATH=/opt/nvm/bin:/usr/bin\x00" +
		"MULTILINE=line1\nline2\x00" +
		"EMPTY=\x00" +
		"MALFORMED\x00" +
		endMark +
		"trailing noise\n")

	got, ok := parseSentinelNulEnv(raw, startMark, endMark)
	if !ok {
		t.Fatalf("parseSentinelNulEnv returned ok=false")
	}
	if got["PATH"] != "/opt/nvm/bin:/usr/bin" {
		t.Errorf("PATH = %q, want /opt/nvm/bin:/usr/bin", got["PATH"])
	}
	if got["MULTILINE"] != "line1\nline2" {
		t.Errorf("MULTILINE = %q, want line1\\nline2", got["MULTILINE"])
	}
	if val, exists := got["EMPTY"]; !exists || val != "" {
		t.Errorf("EMPTY = (%q, %v), want (\"\", true)", val, exists)
	}
	if _, exists := got["MALFORMED"]; exists {
		t.Errorf("MALFORMED entry should be ignored")
	}

	if _, ok := parseSentinelNulEnv([]byte("no sentinels here"), startMark, endMark); ok {
		t.Errorf("expected ok=false when sentinels are missing")
	}
	if _, ok := parseSentinelNulEnv([]byte(startMark+"FOO=bar\x00"), startMark, endMark); ok {
		t.Errorf("expected ok=false when end sentinel is missing")
	}
}

func TestHostEnvCache_HermeticSkipsProbe(t *testing.T) {
	t.Parallel()

	cache := newHostEnvCache(nil)
	fakeHome := filepath.Join(t.TempDir(), "hermetic-home")
	if err := os.MkdirAll(fakeHome, 0o700); err != nil {
		t.Fatalf("mkdir fakeHome: %v", err)
	}
	if got := cache.Resolve(t.Context(), fakeHome); got != nil {
		t.Fatalf("Resolve(fakeHome) = %v, want nil (must skip live login-shell probe)", got)
	}
}

func TestHostEnvCache_RCFingerprintInvalidation(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	rcPath := filepath.Join(home, ".zshrc")
	if err := os.WriteFile(rcPath, []byte("export FOO=1\n"), 0o600); err != nil {
		t.Fatalf("write .zshrc: %v", err)
	}
	before := computeShellRCFingerprint(home)
	if before == "" {
		t.Fatalf("expected non-empty fingerprint after creating .zshrc")
	}

	// Ensure size and/or mtime changes deterministically.
	future := time.Now().Add(2 * time.Second)
	if err := os.WriteFile(rcPath, []byte("export FOO=12345\n"), 0o600); err != nil {
		t.Fatalf("rewrite .zshrc: %v", err)
	}
	if err := os.Chtimes(rcPath, future, future); err != nil {
		t.Fatalf("chtimes .zshrc: %v", err)
	}
	after := computeShellRCFingerprint(home)
	if before == after {
		t.Fatalf("fingerprint did not change after modifying .zshrc: %q", after)
	}
}

func TestBuildHostEnv_Tiers(t *testing.T) {
	t.Setenv("CUSTOM_ALLOW_FROM_OS", "os-val")
	t.Setenv("QWG_API_KEY", "qwg-secret")
	t.Setenv("DYLD_INSERT_LIBRARIES", "/evil.dylib")

	tmp := t.TempDir()
	realHome := filepath.Join(tmp, "real-home")
	scratchEnv := filepath.Join(tmp, "scratch-env")
	vp := validatedProfileParams{
		workspace:  filepath.Join(tmp, "ws"),
		scratchEnv: scratchEnv,
		realHome:   realHome,
	}

	loginEnv := map[string]string{
		"HOME":                  "/ignored-login-home",
		"PATH":                  "/custom/nvm/bin:/opt/custom/bin",
		"XDG_CONFIG_HOME":       filepath.Join(realHome, ".config"),
		"XDG_CACHE_HOME":        filepath.Join(realHome, ".cache"),
		"SSH_AUTH_SOCK":         "/tmp/agent.sock",
		"DOCKER_HOST":           "unix:///var/run/docker.sock",
		"AWS_PROFILE":           "dev",
		"GH_TOKEN":              "ghp_secret",
		"GITHUB_TOKEN":          "github_secret",
		"OPENAI_API_KEY":        "sk-openai",
		"AWS_SECRET_ACCESS_KEY": "aws-secret",
		"CUSTOM_TOKEN":          "allowlisted-login-val",
		"QWG_API_KEY":           "qwg-login-secret",
		"QWG_AGENT_TOKEN":       "qwg-agent-secret",
		"QWG_ENGINE_URL":        "http://127.0.0.1:8080",
		"EXA_API_KEY":           "exa-secret",
		"DYLD_INSERT_LIBRARIES": "/bad.dylib",
		"LD_PRELOAD":            "/bad.so",
		"BASH_ENV":              "/tmp/evil.sh",
		"ENV":                   "/tmp/evil-env.sh",
		"ZDOTDIR":               "/tmp/evil-zsh",
		"NODE_OPTIONS":          "--require /evil.js",
	}

	t.Run("sandbox stays scratch-hermetic", func(t *testing.T) { //nolint:paralleltest // parent uses t.Setenv
		envMap := envSliceToMap(buildCommandEnv(t.Context(), vp, false, false, nil, nil, newHostEnvCache(func(context.Context, string) map[string]string {
			return loginEnv
		})))
		if envMap["HOME"] != scratchEnv {
			t.Errorf("HOME = %q, want %q", envMap["HOME"], scratchEnv)
		}
		if envMap["XDG_CONFIG_HOME"] != filepath.Join(scratchEnv, "config") {
			t.Errorf("XDG_CONFIG_HOME = %q, want scratch config", envMap["XDG_CONFIG_HOME"])
		}
		if envMap["GIT_CONFIG_GLOBAL"] != "/dev/null" {
			t.Errorf("GIT_CONFIG_GLOBAL = %q, want /dev/null", envMap["GIT_CONFIG_GLOBAL"])
		}
		if envMap["PATH"] != sandboxPATH {
			t.Errorf("PATH = %q, want sandboxPATH", envMap["PATH"])
		}
		if _, ok := envMap["GH_TOKEN"]; ok {
			t.Errorf("GH_TOKEN leaked into sandbox")
		}
	})

	t.Run("host mode keeps real config and scrubs raw credentials unless allowlisted", func(t *testing.T) { //nolint:paralleltest // parent uses t.Setenv
		envMap := envSliceToMap(buildHostEnv(vp, false, []string{"CUSTOM_TOKEN", "CUSTOM_ALLOW_FROM_OS", "QWG_API_KEY", "DYLD_INSERT_LIBRARIES"}, nil, loginEnv))
		if envMap["HOME"] != realHome {
			t.Errorf("HOME = %q, want %q", envMap["HOME"], realHome)
		}
		if envMap["XDG_CONFIG_HOME"] != filepath.Join(realHome, ".config") {
			t.Errorf("XDG_CONFIG_HOME = %q, want real .config", envMap["XDG_CONFIG_HOME"])
		}
		if _, bad := envMap["GIT_CONFIG_GLOBAL"]; bad {
			t.Errorf("GIT_CONFIG_GLOBAL must not be forced in Host Mode: %q", envMap["GIT_CONFIG_GLOBAL"])
		}
		if _, bad := envMap["GIT_CONFIG_NOSYSTEM"]; bad {
			t.Errorf("GIT_CONFIG_NOSYSTEM must not be forced in Host Mode")
		}
		if envMap["SSH_AUTH_SOCK"] != "/tmp/agent.sock" || envMap["DOCKER_HOST"] != "unix:///var/run/docker.sock" || envMap["AWS_PROFILE"] != "dev" {
			t.Errorf("missing expected session/config vars: %+v", envMap)
		}
		if !strings.HasPrefix(envMap["PATH"], "/custom/nvm/bin:/opt/custom/bin:") {
			t.Errorf("login PATH must precede sandboxPATH, got %q", envMap["PATH"])
		}
		if !strings.Contains(envMap["PATH"], "/usr/bin") {
			t.Errorf("sandboxPATH fallback missing from PATH: %q", envMap["PATH"])
		}
		if envMap["CUSTOM_TOKEN"] != "allowlisted-login-val" {
			t.Errorf("allowlisted CUSTOM_TOKEN = %q, want allowlisted-login-val", envMap["CUSTOM_TOKEN"])
		}
		if envMap["CUSTOM_ALLOW_FROM_OS"] != "os-val" {
			t.Errorf("allowlisted CUSTOM_ALLOW_FROM_OS = %q, want os-val", envMap["CUSTOM_ALLOW_FROM_OS"])
		}
		for _, scrubbed := range []string{"GH_TOKEN", "GITHUB_TOKEN", "OPENAI_API_KEY", "AWS_SECRET_ACCESS_KEY", "QWG_API_KEY", "DYLD_INSERT_LIBRARIES"} {
			if _, ok := envMap[scrubbed]; ok {
				t.Errorf("Host Mode must scrub %s", scrubbed)
			}
		}
	})

	t.Run("full access inherits cli credentials but still scrubs harness and loader keys", func(t *testing.T) { //nolint:paralleltest // parent uses t.Setenv
		envMap := envSliceToMap(buildHostEnv(vp, true, nil, nil, loginEnv))
		if envMap["HOME"] != realHome {
			t.Errorf("HOME = %q, want %q", envMap["HOME"], realHome)
		}
		if envMap["XDG_CONFIG_HOME"] != filepath.Join(realHome, ".config") {
			t.Errorf("XDG_CONFIG_HOME = %q, want real .config", envMap["XDG_CONFIG_HOME"])
		}
		if _, bad := envMap["GIT_CONFIG_GLOBAL"]; bad {
			t.Errorf("GIT_CONFIG_GLOBAL must not be forced in Full Access")
		}
		if !strings.HasPrefix(envMap["PATH"], "/custom/nvm/bin:/opt/custom/bin:") {
			t.Errorf("login PATH must precede sandboxPATH, got %q", envMap["PATH"])
		}
		for _, want := range []string{"GH_TOKEN", "GITHUB_TOKEN", "OPENAI_API_KEY", "AWS_SECRET_ACCESS_KEY", "SSH_AUTH_SOCK"} {
			if envMap[want] == "" {
				t.Errorf("Full Access must inherit %s", want)
			}
		}
		for _, scrubbed := range []string{
			"QWG_API_KEY", "QWG_AGENT_TOKEN", "QWG_ENGINE_URL", "EXA_API_KEY",
			"DYLD_INSERT_LIBRARIES", "LD_PRELOAD", "BASH_ENV", "ENV", "ZDOTDIR", "NODE_OPTIONS",
		} {
			if _, ok := envMap[scrubbed]; ok {
				t.Errorf("Full Access must always scrub %s", scrubbed)
			}
		}
	})
}

func TestRunShell_FullAccessPreservesRealConfigAndPath(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	agentRoot := filepath.Join(tmp, "qwg-root")
	scratchDir := filepath.Join(agentRoot, "agent", "scratch", smokeUUIDv7)
	blobsDir := filepath.Join(agentRoot, "agent", "blobs")
	realHome := filepath.Join(tmp, "real-home")
	for _, dir := range []string{wsDir, realHome} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	canonicalHome, err := filepath.EvalSymlinks(realHome)
	if err != nil {
		canonicalHome = realHome
	}
	jail, err := OpenWorkspaceJail(wsDir, scratchDir, blobsDir)
	if err != nil {
		t.Fatalf("OpenWorkspaceJail: %v", err)
	}
	t.Cleanup(func() { _ = jail.Close() })

	runner, err := NewSeatbeltRunner(WithHostEnvProvider(func(context.Context, string) map[string]string {
		return map[string]string{
			"PATH":                  "/custom/cli/bin:/usr/bin:/bin",
			"XDG_CONFIG_HOME":       filepath.Join(canonicalHome, ".config"),
			"GH_TOKEN":              "ghp_full_access",
			"QWG_API_KEY":           "must-not-leak",
			"DYLD_INSERT_LIBRARIES": "/must-not-leak.dylib",
		}
	}))
	if err != nil {
		t.Fatalf("NewSeatbeltRunner: %v", err)
	}

	res, err := runner.RunShell(t.Context(), ShellRequest{
		Command:       "env",
		WorkspaceRoot: jail.WorkspacePath(),
		ScratchEnvDir: jail.ScratchEnvDir(),
		AgentDataDir:  agentRoot,
		RealHomeDir:   realHome,
		HostExec:      true,
		FullAccessEnv: true,
	})
	if err != nil {
		t.Fatalf("RunShell Full Access err = %v (stderr=%q)", err, string(res.Stderr))
	}
	out := string(res.Stdout)
	if !strings.Contains(out, "HOME="+canonicalHome+"\n") {
		t.Errorf("missing real HOME in output:\n%s", out)
	}
	if !strings.Contains(out, "XDG_CONFIG_HOME="+filepath.Join(canonicalHome, ".config")+"\n") {
		t.Errorf("missing real XDG_CONFIG_HOME in output:\n%s", out)
	}
	if !strings.Contains(out, "GH_TOKEN=ghp_full_access\n") {
		t.Errorf("missing GH_TOKEN in output:\n%s", out)
	}
	if strings.Contains(out, "GIT_CONFIG_GLOBAL=") {
		t.Errorf("GIT_CONFIG_GLOBAL must not be set in Full Access:\n%s", out)
	}
	if strings.Contains(out, "QWG_API_KEY=") || strings.Contains(out, "DYLD_INSERT_LIBRARIES=") {
		t.Errorf("harness/loader secrets leaked in Full Access:\n%s", out)
	}
}

func TestProcessManager_BackgroundSharesHostEnvProvider(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	agentRoot := filepath.Join(tmp, "qwg-root")
	scratchDir := filepath.Join(agentRoot, "agent", "scratch", smokeUUIDv7)
	blobsDir := filepath.Join(agentRoot, "agent", "blobs")
	realHome := filepath.Join(tmp, "real-home")
	for _, dir := range []string{wsDir, realHome} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	canonicalHome, err := filepath.EvalSymlinks(realHome)
	if err != nil {
		canonicalHome = realHome
	}
	jail, err := OpenWorkspaceJail(wsDir, scratchDir, blobsDir)
	if err != nil {
		t.Fatalf("OpenWorkspaceJail: %v", err)
	}
	t.Cleanup(func() { _ = jail.Close() })

	runner, err := NewSeatbeltRunner(WithHostEnvProvider(func(context.Context, string) map[string]string {
		return map[string]string{
			"XDG_CONFIG_HOME": filepath.Join(canonicalHome, ".config"),
			"GH_TOKEN":        "ghp_bg_token",
			"QWG_API_KEY":     "bg-secret-blocked",
		}
	}))
	if err != nil {
		t.Fatalf("NewSeatbeltRunner: %v", err)
	}
	pm := NewProcessManager(runner)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = pm.Close(ctx)
	})

	info, err := pm.Start(t.Context(), BackgroundRequest{
		SessionID:     "sess-bg-fa",
		Command:       "env",
		WorkspaceRoot: jail.WorkspacePath(),
		ScratchEnvDir: jail.ScratchEnvDir(),
		AgentDataDir:  agentRoot,
		RealHomeDir:   realHome,
		HostExec:      true,
		FullAccessEnv: true,
	})
	if err != nil {
		t.Fatalf("pm.Start: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	var out string
	for time.Now().Before(deadline) {
		readRes, err := pm.Read("sess-bg-fa", info.ID, 0, 16*1024)
		if err != nil {
			t.Fatalf("pm.Read: %v", err)
		}
		out = readRes.Output
		if !readRes.Info.Running {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !strings.Contains(out, "GH_TOKEN=ghp_bg_token") {
		t.Errorf("background Full Access missing GH_TOKEN, got:\n%s", out)
	}
	if !strings.Contains(out, "XDG_CONFIG_HOME="+filepath.Join(canonicalHome, ".config")) {
		t.Errorf("background Full Access missing real XDG_CONFIG_HOME, got:\n%s", out)
	}
	if strings.Contains(out, "QWG_API_KEY=") || strings.Contains(out, "GIT_CONFIG_GLOBAL=") {
		t.Errorf("background Full Access leaked QWG_API_KEY or set GIT_CONFIG_GLOBAL, got:\n%s", out)
	}
}

func envSliceToMap(entries []string) map[string]string {
	out := make(map[string]string, len(entries))
	for _, entry := range entries {
		if k, v, ok := strings.Cut(entry, "="); ok {
			out[k] = v
		}
	}
	return out
}
