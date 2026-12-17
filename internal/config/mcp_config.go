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
	"strings"
)

var mcpServerNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// MCPStatusKind enumerates live MCP connection states shown in the Agent sidebar and / palette.
type MCPStatusKind string

const (
	MCPStatusConnected  MCPStatusKind = "connected"
	MCPStatusDegraded   MCPStatusKind = "degraded"
	MCPStatusConnecting MCPStatusKind = "connecting"
	MCPStatusOffline    MCPStatusKind = "offline"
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
}

// ExternalMCPServerConfig describes one user-configured external MCP server in ~/.qwg/agent-mcp.json.
type ExternalMCPServerConfig struct {
	Name      string            `json:"name"`
	Transport string            `json:"transport"`
	URL       string            `json:"url,omitempty"`
	Command   string            `json:"command,omitempty"`
	Args      []string          `json:"args,omitempty"`
	Env       map[string]string `json:"env,omitempty"`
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

// LoadExternalMCPConfig reads optional external MCP server entries from <qwgHome>/agent-mcp.json.
// Supports both {"servers": [...]} and {"mcpServers": {"name": {...}}} layouts.
func LoadExternalMCPConfig(qwgHome string) ([]ExternalMCPServerConfig, error) {
	home := strings.TrimSpace(qwgHome)
	if home == "" {
		userHome, err := os.UserHomeDir()
		if err != nil {
			return nil, nil //nolint:nilerr // unreadable home directory leaves external MCP list empty
		}
		home = filepath.Join(userHome, ".qwg")
	}
	path := filepath.Join(home, "agent-mcp.json")
	raw, err := os.ReadFile(path) //nolint:gosec // reading known config path under ~/.qwg
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("config: read %s: %w", path, err)
	}
	return ParseExternalMCPConfig(raw)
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
