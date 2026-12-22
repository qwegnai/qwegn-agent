package config

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// IsAlwaysScrubbedHostEnvKey matches harness-private credentials, dynamic-loader, and
// shell-startup injection vectors stripped in Host Mode, Full Access, and external stdio
// MCP servers (without stripping normal user runtime vars like HOME, PATH, XDG_*, LANG).
func IsAlwaysScrubbedHostEnvKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	if upper == "" {
		return false
	}
	for _, pfx := range []string{"QWG_", "DYLD_", "LD_", "BASH_FUNC_"} {
		if strings.HasPrefix(upper, pfx) {
			return true
		}
	}
	switch upper {
	case "QWEN_API_KEY",
		"EXA_API_KEY",
		"TAVILY_API_KEY",
		"BRAVE_SEARCH_API_KEY",
		"SEARXNG_URL",
		"BASH_ENV",
		"ENV",
		"ZDOTDIR",
		"IFS",
		"SHELLOPTS",
		"NODE_OPTIONS",
		"PYTHONPATH",
		"PYTHONSTARTUP",
		"RUBYOPT",
		"PERL5OPT",
		"GIT_SSH_COMMAND":
		return true
	default:
		return false
	}
}

// IsForbiddenSecretEnvKey reports whether key is a harness-private, engine-credential,
// dynamic-loader, shell-startup, or sandbox-managed environment variable that must never
// be stored in the Secrets Vault or patched into ShellEnvVars. Comparison is case-insensitive.
func IsForbiddenSecretEnvKey(key string) bool {
	if IsAlwaysScrubbedHostEnvKey(key) {
		return true
	}
	switch strings.ToUpper(strings.TrimSpace(key)) {
	case "PYTHONDONTWRITEBYTECODE",
		"GIT_CONFIG_GLOBAL",
		"GIT_CONFIG_NOSYSTEM",
		"GIT_TERMINAL_PROMPT",
		"PATH",
		"HOME",
		"TMPDIR",
		"GOCACHE",
		"GOPATH",
		"GOMODCACHE",
		"XDG_CACHE_HOME",
		"XDG_CONFIG_HOME",
		"XDG_DATA_HOME",
		"GOFLAGS",
		"DEVELOPER_DIR",
		"SDKROOT",
		"TERM",
		"NO_COLOR",
		"LANG",
		"LC_ALL":
		return true
	default:
		return false
	}
}

// LoadOrCreateMasterKey loads a 32-byte base64url master key from keyPath or creates it
// atomically (0o600, O_CREATE|O_EXCL, O_NOFOLLOW). Validates regular-file type, current
// UID ownership, and that group/other permission bits are clear.
func LoadOrCreateMasterKey(keyPath string) ([]byte, error) {
	if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
		return nil, fmt.Errorf("config: mkdir key dir: %w", err)
	}
	if key, ok, err := readVerifiedMasterKey(keyPath); err != nil {
		return nil, err
	} else if ok {
		return key, nil
	}

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("config: generate master key: %w", err)
	}
	encoded := []byte(base64.RawURLEncoding.EncodeToString(key) + "\n")
	//nolint:gosec // G304: daemon-owned master key created atomically 0600 inside dataDir.
	f, err := os.OpenFile(keyPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		clear(key)
		if errors.Is(err, os.ErrExist) {
			return LoadOrCreateMasterKey(keyPath)
		}
		return nil, fmt.Errorf("config: create master key: %w", err)
	}
	if _, err := f.Write(encoded); err != nil {
		_ = f.Close()
		clear(key)
		return nil, fmt.Errorf("config: write master key: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		clear(key)
		return nil, fmt.Errorf("config: sync master key: %w", err)
	}
	if err := f.Close(); err != nil {
		clear(key)
		return nil, fmt.Errorf("config: close master key: %w", err)
	}
	return key, nil
}

func readVerifiedMasterKey(keyPath string) ([]byte, bool, error) {
	//nolint:gosec // G304: daemon-owned master key opened with O_NOFOLLOW inside canonical dataDir.
	f, err := os.OpenFile(keyPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("config: open master key: %w", err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return nil, false, fmt.Errorf("config: stat master key: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, false, errors.New("config: master key path is not a regular file")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, false, fmt.Errorf("config: master key permissions %#o too open (must be 0600)", info.Mode().Perm())
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && int(stat.Uid) != os.Getuid() {
		return nil, false, errors.New("config: master key is not owned by current user")
	}
	buf := make([]byte, 256)
	n, err := f.Read(buf)
	if err != nil {
		return nil, false, fmt.Errorf("config: read master key: %w", err)
	}
	decoded, decErr := base64.RawURLEncoding.DecodeString(strings.TrimSpace(string(buf[:n])))
	clear(buf)
	if decErr != nil || len(decoded) != 32 {
		clear(decoded)
		return nil, false, errors.New("config: existing master key is malformed")
	}
	return decoded, true, nil
}
