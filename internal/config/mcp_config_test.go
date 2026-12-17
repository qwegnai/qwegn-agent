package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestParseAndLoadExternalMCPConfig(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	// Missing file is non-fatal
	cfgs, err := LoadExternalMCPConfig(tmp)
	if err != nil || len(cfgs) != 0 {
		t.Fatalf("LoadExternalMCPConfig(missing) = (%+v, %v), want nil, nil", cfgs, err)
	}

	raw := `{
	  "mcpServers": {
	    "context7": { "url": "https://mcp.context7.com/mcp" },
	    "local-docs": { "command": "npx", "args": ["-y", "docs-mcp"], "allowlist": ["search_specs"] }
	  }
	}`
	if err := os.WriteFile(filepath.Join(tmp, "agent-mcp.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgs, err = LoadExternalMCPConfig(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfgs) != 2 {
		t.Fatalf("expected 2 servers, got %d", len(cfgs))
	}

	// Reject reserved "qwegn" name and non-loopback plain http
	if _, err := ParseExternalMCPConfig([]byte(`{"servers":[{"name":"qwegn","url":"http://127.0.0.1:8080/mcp"}]}`)); err == nil {
		t.Fatal("expected reserved server name rejection")
	}
	if _, err := ParseExternalMCPConfig([]byte(`{"servers":[{"name":"remote","url":"http://example.com/mcp"}]}`)); err == nil {
		t.Fatal("expected non-loopback plain http rejection")
	}
}

func TestCuratedMCPPresetsValid(t *testing.T) {
	t.Parallel()
	presets := CuratedMCPPresets()
	if len(presets) < 2 {
		t.Fatalf("expected >= 2 curated MCP presets, got %d", len(presets))
	}
	configs := make([]ExternalMCPServerConfig, 0, len(presets))
	for _, p := range presets {
		if p.ID == "" || p.Name == "" || p.Category == "" || p.SecurityNote == "" {
			t.Fatalf("incomplete curated preset metadata: %+v", p)
		}
		configs = append(configs, p.Config)
	}
	raw, err := json.Marshal(map[string]any{"servers": configs})
	if err != nil {
		t.Fatalf("marshal presets: %v", err)
	}
	parsed, err := ParseExternalMCPConfig(raw)
	if err != nil || len(parsed) != len(presets) {
		t.Fatalf("ParseExternalMCPConfig(presets) = (%+v, %v)", parsed, err)
	}
}
