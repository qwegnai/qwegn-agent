package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var mcpServerNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

var (
	// ErrMCPServerReserved indicates an attempt to modify or remove the built-in qwegn server.
	ErrMCPServerReserved = errors.New("config: built-in MCP server 'qwegn' cannot be modified")
	// ErrMCPServerNotFound indicates a named external MCP server does not exist in agent-mcp.json.
	ErrMCPServerNotFound = errors.New("config: external MCP server not found")
)

// MCPStatusKind enumerates live MCP connection states shown in the Agent sidebar and / palette.
type MCPStatusKind string

const (
	MCPStatusConnected  MCPStatusKind = "connected"
	MCPStatusDegraded   MCPStatusKind = "degraded"
	MCPStatusConnecting MCPStatusKind = "connecting"
	MCPStatusOffline    MCPStatusKind = "offline"
	MCPStatusDisabled   MCPStatusKind = "disabled"
)

// MCPToolSummary describes one tool exposed by an MCP server.
type MCPToolSummary struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Available   bool   `json:"available"`
}

// MCPServerStatus captures live availability and tool inventory for an MCP server.
type MCPServerStatus struct {
	ID         string           `json:"id"`
	Name       string           `json:"name"`
	Origin     string           `json:"origin"`
	Transport  string           `json:"transport"`
	Status     MCPStatusKind    `json:"status"`
	Note       string           `json:"note,omitempty"`
	Tools      []MCPToolSummary `json:"tools"`
	TotalTools int              `json:"total_tools"`
	LatencyMS  int64            `json:"latency_ms,omitempty"`
	Enabled    bool             `json:"enabled"`
	Removable  bool             `json:"removable"`
}

// ExternalMCPServerConfig describes one user-configured external MCP server in ~/.qwg/agent-mcp.json.
type ExternalMCPServerConfig struct {
	Name      string            `json:"name"`
	Transport string            `json:"transport"`
	URL       string            `json:"url,omitempty"`
	Command   string            `json:"command,omitempty"`
	Args      []string          `json:"args,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	Enabled   *bool             `json:"enabled,omitempty"`
	Allowlist []string          `json:"allowlist,omitempty"`
}

// IsEnabled reports whether the server configuration is enabled (defaults to true).
func (c ExternalMCPServerConfig) IsEnabled() bool {
	return c.Enabled == nil || *c.Enabled
}

type rawMCPDiskFile struct {
	Servers    []ExternalMCPServerConfig          `json:"servers"`
	MCPServers map[string]ExternalMCPServerConfig `json:"mcpServers"`
}

// ResolveMCPConfigPath returns the resolved <qwgHome>/agent-mcp.json path.
func ResolveMCPConfigPath(qwgHome string) (string, error) {
	home := strings.TrimSpace(qwgHome)
	if home == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("config: resolve home dir: %w", err)
		}
		home = filepath.Join(userHome, ".qwg")
	}
	return filepath.Join(home, "agent-mcp.json"), nil
}

// LoadExternalMCPConfig reads optional external MCP server entries from <qwgHome>/agent-mcp.json.
// Supports both {"servers": [...]} and {"mcpServers": {"name": {...}}} layouts.
func LoadExternalMCPConfig(qwgHome string) ([]ExternalMCPServerConfig, error) {
	path, err := ResolveMCPConfigPath(qwgHome)
	if err != nil {
		return nil, nil //nolint:nilerr // unreadable home directory leaves external MCP list empty
	}
	raw, err := os.ReadFile(path) //nolint:gosec // reading known config path under ~/.qwg
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("config: read %s: %w", path, err)
	}
	return ParseExternalMCPConfig(raw)
}

// UpsertExternalMCPServer merges cfg into <qwgHome>/agent-mcp.json atomically (0o600) and returns all entries sorted by name.
func UpsertExternalMCPServer(qwgHome string, cfg ExternalMCPServerConfig) ([]ExternalMCPServerConfig, error) {
	if strings.EqualFold(strings.TrimSpace(cfg.Name), "qwegn") {
		return nil, ErrMCPServerReserved
	}
	if err := validateExternalMCPConfig(&cfg); err != nil {
		return nil, err
	}
	existing, path, err := loadExternalMCPForWrite(qwgHome)
	if err != nil {
		return nil, err
	}
	replaced := false
	for i := range existing {
		if existing[i].Name == cfg.Name {
			existing[i] = cfg
			replaced = true
			break
		}
	}
	if !replaced {
		existing = append(existing, cfg)
	}
	if err := writeExternalMCPConfigAtomic(path, existing); err != nil {
		return nil, err
	}
	return existing, nil
}

// SetExternalMCPServerEnabled toggles the enabled flag for an existing external MCP server in <qwgHome>/agent-mcp.json.
func SetExternalMCPServerEnabled(qwgHome, name string, enabled bool) ([]ExternalMCPServerConfig, error) {
	norm := strings.ToLower(strings.TrimSpace(name))
	if norm == "qwegn" {
		return nil, ErrMCPServerReserved
	}
	existing, path, err := loadExternalMCPForWrite(qwgHome)
	if err != nil {
		return nil, err
	}
	found := false
	for i := range existing {
		if existing[i].Name == norm {
			v := enabled
			existing[i].Enabled = &v
			found = true
			break
		}
	}
	if !found {
		return nil, ErrMCPServerNotFound
	}
	if err := writeExternalMCPConfigAtomic(path, existing); err != nil {
		return nil, err
	}
	return existing, nil
}

// RemoveExternalMCPServer removes a named external MCP server from <qwgHome>/agent-mcp.json atomically.
func RemoveExternalMCPServer(qwgHome, name string) ([]ExternalMCPServerConfig, error) {
	norm := strings.ToLower(strings.TrimSpace(name))
	if norm == "qwegn" {
		return nil, ErrMCPServerReserved
	}
	existing, path, err := loadExternalMCPForWrite(qwgHome)
	if err != nil {
		return nil, err
	}
	next := make([]ExternalMCPServerConfig, 0, len(existing))
	found := false
	for _, item := range existing {
		if item.Name == norm {
			found = true
			continue
		}
		next = append(next, item)
	}
	if !found {
		return nil, ErrMCPServerNotFound
	}
	if err := writeExternalMCPConfigAtomic(path, next); err != nil {
		return nil, err
	}
	return next, nil
}

func loadExternalMCPForWrite(qwgHome string) ([]ExternalMCPServerConfig, string, error) {
	path, err := ResolveMCPConfigPath(qwgHome)
	if err != nil {
		return nil, "", err
	}
	raw, err := os.ReadFile(path) //nolint:gosec // known config path under ~/.qwg
	if errors.Is(err, os.ErrNotExist) {
		return nil, path, nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("config: read %s: %w", path, err)
	}
	cfgs, err := ParseExternalMCPConfig(raw)
	if err != nil {
		return nil, "", err
	}
	sort.Slice(cfgs, func(i, j int) bool { return cfgs[i].Name < cfgs[j].Name })
	return cfgs, path, nil
}

func writeExternalMCPConfigAtomic(path string, cfgs []ExternalMCPServerConfig) error {
	sort.Slice(cfgs, func(i, j int) bool { return cfgs[i].Name < cfgs[j].Name })
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("config: create mcp config dir: %w", err)
	}
	mcpMap := make(map[string]ExternalMCPServerConfig, len(cfgs))
	for _, item := range cfgs {
		entry := item
		entry.Name = ""
		mcpMap[item.Name] = entry
	}
	data, err := json.MarshalIndent(map[string]any{"mcpServers": mcpMap}, "", "  ")
	if err != nil {
		return fmt.Errorf("config: encode mcp config: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(filepath.Dir(path), ".agent-mcp-*.json.tmp")
	if err != nil {
		return fmt.Errorf("config: create temp mcp config: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() {
		if tmpPath != "" {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("config: chmod temp mcp config: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("config: write temp mcp config: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("config: sync temp mcp config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("config: close temp mcp config: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("config: replace mcp config: %w", err)
	}
	tmpPath = ""
	return nil
}

// ParseExternalMCPConfig validates external MCP server JSON definitions.
func ParseExternalMCPConfig(raw []byte) ([]ExternalMCPServerConfig, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, nil
	}
	var file rawMCPDiskFile
	if err := json.Unmarshal([]byte(trimmed), &file); err != nil {
		return nil, fmt.Errorf("config: parse agent-mcp.json: %w", err)
	}

	out := make([]ExternalMCPServerConfig, 0, len(file.Servers)+len(file.MCPServers))
	seen := make(map[string]struct{})
	appendValidated := func(cfg ExternalMCPServerConfig) error {
		if err := validateExternalMCPConfig(&cfg); err != nil {
			return err
		}
		if _, dup := seen[cfg.Name]; dup {
			return fmt.Errorf("config: duplicate external MCP server name %q", cfg.Name)
		}
		seen[cfg.Name] = struct{}{}
		out = append(out, cfg)
		return nil
	}

	for _, cfg := range file.Servers {
		if err := appendValidated(cfg); err != nil {
			return nil, err
		}
	}
	for name, cfg := range file.MCPServers {
		if strings.TrimSpace(cfg.Name) == "" {
			cfg.Name = name
		}
		if err := appendValidated(cfg); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func validateExternalMCPConfig(cfg *ExternalMCPServerConfig) error {
	cfg.Name = strings.ToLower(strings.TrimSpace(cfg.Name))
	if cfg.Name == "qwegn" {
		return errors.New("config: MCP server name 'qwegn' is reserved for built-in server")
	}
	if !mcpServerNameRE.MatchString(cfg.Name) {
		return fmt.Errorf("config: invalid MCP server name %q", cfg.Name)
	}
	cfg.Transport = strings.ToLower(strings.TrimSpace(cfg.Transport))
	if cfg.Transport == "" {
		if strings.TrimSpace(cfg.URL) != "" {
			cfg.Transport = "http"
		} else if strings.TrimSpace(cfg.Command) != "" {
			cfg.Transport = "stdio"
		}
	}
	for k := range cfg.Env {
		if IsForbiddenSecretEnvKey(k) {
			return fmt.Errorf("config: MCP server %q env key %q is reserved or forbidden", cfg.Name, k)
		}
	}
	if err := validateExternalMCPHeaders(cfg); err != nil {
		return err
	}
	switch cfg.Transport {
	case "http":
		return validateMCPHTTPURL(cfg.URL)
	case "stdio":
		if strings.TrimSpace(cfg.Command) == "" {
			return fmt.Errorf("config: stdio MCP server %q requires a command", cfg.Name)
		}
		return nil
	default:
		return fmt.Errorf("config: MCP server %q has unsupported transport %q", cfg.Name, cfg.Transport)
	}
}

func validateExternalMCPHeaders(cfg *ExternalMCPServerConfig) error {
	if len(cfg.Headers) == 0 {
		return nil
	}
	hasSecretRef := false
	for k, v := range cfg.Headers {
		if err := validateOneMCPHeader(cfg, k, v); err != nil {
			return err
		}
		if strings.Contains(v, "secret://") {
			hasSecretRef = true
		}
	}
	if hasSecretRef && cfg.Transport == "http" {
		return validateMCPHTTPSecretTransport(cfg.URL)
	}
	return nil
}

func validateOneMCPHeader(cfg *ExternalMCPServerConfig, k, v string) error {
	if !isValidHTTPHeaderToken(k) {
		return fmt.Errorf("config: MCP server %q has invalid header name %q", cfg.Name, k)
	}
	if isForbiddenMCPHeader(k) {
		return fmt.Errorf("config: MCP server %q cannot override header %q", cfg.Name, k)
	}
	if strings.ContainsAny(v, "\r\n\x00") {
		return fmt.Errorf("config: MCP server %q header %q contains forbidden control characters", cfg.Name, k)
	}
	return nil
}

// mcpSecretLiteralRE detects literal credential-shaped values (provider token prefixes,
// Bearer tokens, JWTs). Agent-origin MCP writes must express secrets via secret://
// vault references instead (spec 09 §3.3).
var mcpSecretLiteralRE = regexp.MustCompile(`(?i)(?:bearer\s+[A-Za-z0-9._~+/=-]{16,}|(?:sk|ghp|gho|ghu|ghs|ghr|github_pat|xox[abpr]|AKIA|ASIA|AIza|glpat|npm|ya29)[A-Za-z0-9._-]{12,}|eyJ[A-Za-z0-9_-]{20,}\.)`)

// ValidateExternalMCPServerForAgent applies the standard external-server validation plus
// the agent-origin strict secret gate: env/header values that look like literal
// credentials are rejected, keeping secret:// vault references the only accepted
// secret form for agent-proposed server configs.
func ValidateExternalMCPServerForAgent(cfg *ExternalMCPServerConfig) error {
	if cfg == nil {
		return errors.New("config: nil MCP server config")
	}
	normalized := *cfg
	if err := validateExternalMCPConfig(&normalized); err != nil {
		return err
	}
	for _, group := range []struct {
		kind string
		vals map[string]string
	}{
		{"env", normalized.Env},
		{"header", normalized.Headers},
	} {
		for k, v := range group.vals {
			if mcpSecretLiteralRE.MatchString(v) {
				return fmt.Errorf("config: MCP server %q %s %q contains a literal credential; use a secret:// vault reference instead", normalized.Name, group.kind, k)
			}
		}
	}
	return nil
}

func isForbiddenMCPHeader(name string) bool {
	switch strings.ToLower(name) {
	case "host", "connection", "content-length", "transfer-encoding", "te", "upgrade":
		return true
	default:
		return strings.HasPrefix(strings.ToLower(name), "proxy-")
	}
}

func validateMCPHTTPSecretTransport(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || !strings.EqualFold(u.Scheme, "http") {
		return nil //nolint:nilerr // URL syntax validated separately by validateMCPHTTPURL
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return fmt.Errorf("%w: MCP header secret:// ref requires https or loopback http", ErrNonLoopbackURL)
	}
	return nil
}

func isValidHTTPHeaderToken(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		default:
			return false
		}
	}
	return true
}

func validateMCPHTTPURL(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("config: invalid MCP URL: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "https" {
		if u.Host == "" {
			return errors.New("config: MCP https URL requires a host")
		}
		return nil
	}
	if scheme != "http" {
		return fmt.Errorf("config: MCP URL scheme must be http or https, got %q", u.Scheme)
	}
	host := u.Hostname()
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("%w: plain http MCP URL must target loopback, got %q", ErrNonLoopbackURL, u.Host)
	}
	return nil
}
