package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIsForbiddenSecretEnvKey(t *testing.T) {
	t.Parallel()
	blocked := []string{
		"QWG_API_KEY", "qwg_agent_token", "QWG_CUSTOM",
		"DYLD_INSERT_LIBRARIES", "dyld_library_path",
		"LD_PRELOAD", "ld_library_path",
		"BASH_FUNC_foo%%", "bash_func_bar%%",
		"QWEN_API_KEY", "EXA_API_KEY", "TAVILY_API_KEY", "BRAVE_SEARCH_API_KEY", "SEARXNG_URL",
		"BASH_ENV", "ENV", "ZDOTDIR", "IFS", "SHELLOPTS",
		"NODE_OPTIONS", "PYTHONPATH", "PYTHONSTARTUP", "PYTHONDONTWRITEBYTECODE",
		"RUBYOPT", "PERL5OPT", "GIT_SSH_COMMAND", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_NOSYSTEM",
		"GIT_TERMINAL_PROMPT", "PATH", "HOME", "TMPDIR", "GOCACHE", "GOPATH", "GOMODCACHE",
		"XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "GOFLAGS", "DEVELOPER_DIR",
		"SDKROOT", "TERM", "NO_COLOR", "LANG", "LC_ALL",
		" qwg_api_key ",
	}
	for _, k := range blocked {
		if !IsForbiddenSecretEnvKey(k) {
			t.Errorf("IsForbiddenSecretEnvKey(%q) = false, want true", k)
		}
	}

	allowed := []string{"GITHUB_TOKEN", "OPENAI_API_KEY", "PGPASSWORD", "STRIPE_SECRET_KEY", "MY_APP_TOKEN", ""}
	for _, k := range allowed {
		if IsForbiddenSecretEnvKey(k) {
			t.Errorf("IsForbiddenSecretEnvKey(%q) = true, want false", k)
		}
	}
}

func TestLoadOrCreateMasterKey(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "master.key")

	k1, err := LoadOrCreateMasterKey(keyPath)
	if err != nil {
		t.Fatalf("create key: %v", err)
	}
	if len(k1) != 32 {
		t.Fatalf("key len = %d, want 32", len(k1))
	}
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat key: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("key mode = %#o, want 0600", info.Mode().Perm())
	}

	k2, err := LoadOrCreateMasterKey(keyPath)
	if err != nil {
		t.Fatalf("reload key: %v", err)
	}
	if string(k1) != string(k2) {
		t.Fatal("reloaded key does not match created key")
	}

	// Reject symlinks.
	sym := filepath.Join(dir, "sym.key")
	if err := os.Symlink(keyPath, sym); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := LoadOrCreateMasterKey(sym); err == nil {
		t.Fatal("expected symlink rejection")
	}

	// Reject overly permissive file.
	openKey := filepath.Join(dir, "open.key")
	if _, err := LoadOrCreateMasterKey(openKey); err != nil {
		t.Fatalf("create openKey: %v", err)
	}
	if err := os.Chmod(openKey, 0o644); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	if _, err := LoadOrCreateMasterKey(openKey); err == nil {
		t.Fatal("expected overly open mode rejection")
	}
}
