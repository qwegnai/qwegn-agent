package config

import (
	"encoding/json"
	"errors"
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

func TestExternalMCPServerUpsertToggleAndRemove(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()

	// Seed legacy {"servers": [...]} entry to verify migration & preservation.
	legacy := `{"servers":[{"name":"custom-http","url":"https://mcp.example.com/mcp"}]}`
	cfgPath := filepath.Join(tmp, "agent-mcp.json")
	if err := os.WriteFile(cfgPath, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := UpsertExternalMCPServer(tmp, ExternalMCPServerConfig{Name: "qwegn", Transport: "http", URL: "http://127.0.0.1:8080/mcp"}); !errors.Is(err, ErrMCPServerReserved) {
		t.Fatalf("expected ErrMCPServerReserved, got %v", err)
	}

	preset, ok := FindCuratedMCPPreset("PLAYWRIGHT")
	if !ok || preset.ID != "playwright" {
		t.Fatalf("FindCuratedMCPPreset failed: %+v ok=%v", preset, ok)
	}
	enabled := true
	presetCfg := preset.Config
	presetCfg.Enabled = &enabled
	cfgs, err := UpsertExternalMCPServer(tmp, presetCfg)
	if err != nil || len(cfgs) != 2 {
		t.Fatalf("UpsertExternalMCPServer = (%+v, %v), want 2 entries", cfgs, err)
	}
	info, err := os.Stat(cfgPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0o600 config file, got mode=%v err=%v", info.Mode().Perm(), err)
	}

	if _, err := SetExternalMCPServerEnabled(tmp, "missing", false); !errors.Is(err, ErrMCPServerNotFound) {
		t.Fatalf("expected ErrMCPServerNotFound, got %v", err)
	}
	if _, err := SetExternalMCPServerEnabled(tmp, "qwegn", false); !errors.Is(err, ErrMCPServerReserved) {
		t.Fatalf("expected ErrMCPServerReserved on toggle, got %v", err)
	}

	cfgs, err = SetExternalMCPServerEnabled(tmp, "playwright", false)
	if err != nil {
		t.Fatalf("SetExternalMCPServerEnabled(false): %v", err)
	}
	if cfgs[1].Name != "playwright" || cfgs[1].IsEnabled() {
		t.Fatalf("expected playwright disabled, got %+v", cfgs)
	}

	cfgs, err = SetExternalMCPServerEnabled(tmp, "playwright", true)
	if err != nil || !cfgs[1].IsEnabled() {
		t.Fatalf("SetExternalMCPServerEnabled(true) = (%+v, %v)", cfgs, err)
	}

	if _, err := RemoveExternalMCPServer(tmp, "missing"); !errors.Is(err, ErrMCPServerNotFound) {
		t.Fatalf("expected ErrMCPServerNotFound on remove, got %v", err)
	}
	if _, err := RemoveExternalMCPServer(tmp, "qwegn"); !errors.Is(err, ErrMCPServerReserved) {
		t.Fatalf("expected ErrMCPServerReserved on remove, got %v", err)
	}

	cfgs, err = RemoveExternalMCPServer(tmp, "playwright")
	if err != nil || len(cfgs) != 1 || cfgs[0].Name != "custom-http" {
		t.Fatalf("RemoveExternalMCPServer = (%+v, %v), want [custom-http]", cfgs, err)
	}

	statuses := CuratedMCPPresetsWithStatus()
	if len(statuses) < 2 {
		t.Fatalf("CuratedMCPPresetsWithStatus len = %d", len(statuses))
	}
}
