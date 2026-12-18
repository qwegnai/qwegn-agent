package config

import (
	"os"
	"os/exec"
	"strings"
)

// MCPServerPreset describes a curated optional external MCP server configuration users can enable in agent-mcp.json.
type MCPServerPreset struct {
	ID           string                  `json:"id"`
	Name         string                  `json:"name"`
	Category     string                  `json:"category"`
	Description  string                  `json:"description"`
	Requires     string                  `json:"requires"`
	SecurityNote string                  `json:"security_note"`
	Config       ExternalMCPServerConfig `json:"config"`
	PrereqOK     bool                    `json:"prereq_ok"`
	PrereqHint   string                  `json:"prereq_hint,omitempty"`
	InstallHint  string                  `json:"install_hint,omitempty"`
}

// CuratedMCPPresets returns vetted external MCP presets (including browser automation servers kept out of the static binary).
func CuratedMCPPresets() []MCPServerPreset {
	return []MCPServerPreset{
		{
			ID:           "playwright",
			Name:         "Playwright Browser MCP",
			Category:     "browser",
			Description:  "Headless Chromium navigation, clicks, form input, console capture, screenshots, and DOM inspection.",
			Requires:     "Node.js / npx and Playwright browser binaries",
			SecurityNote: "All tool outputs run through qwg_rerank_screen; browser actions default to approval in ask/sandbox-auto modes.",
			Config: ExternalMCPServerConfig{
				Name:      "playwright",
				Transport: "stdio",
				Command:   "npx",
				Args:      []string{"-y", "@playwright/mcp@latest", "--headless"},
			},
		},
		{
			ID:           "chrome-devtools",
			Name:         "Chrome DevTools MCP",
			Category:     "browser",
			Description:  "Live Chrome DevTools performance tracing, network inspection, accessibility audit, and heap/console diagnostics.",
			Requires:     "Node.js / npx and local Google Chrome / Chromium",
			SecurityNote: "All DevTools outputs run through qwg_rerank_screen; mutating inspection tools require explicit approval.",
			Config: ExternalMCPServerConfig{
				Name:      "chrome-devtools",
				Transport: "stdio",
				Command:   "npx",
				Args:      []string{"-y", "chrome-devtools-mcp@latest"},
			},
		},
	}
}

// FindCuratedMCPPreset resolves a curated MCP preset by ID (case-insensitive).
func FindCuratedMCPPreset(id string) (MCPServerPreset, bool) {
	want := strings.ToLower(strings.TrimSpace(id))
	for _, p := range CuratedMCPPresets() {
		if strings.ToLower(p.ID) == want {
			return p, true
		}
	}
	return MCPServerPreset{}, false
}

// CuratedMCPPresetsWithStatus returns curated MCP presets annotated with local host prerequisite checks.
func CuratedMCPPresetsWithStatus() []MCPServerPreset {
	presets := CuratedMCPPresets()
	for i := range presets {
		annotatePresetPrereq(&presets[i])
	}
	return presets
}

func annotatePresetPrereq(p *MCPServerPreset) {
	if strings.EqualFold(p.Config.Transport, "http") {
		p.PrereqOK = true
		return
	}
	cmd := strings.TrimSpace(p.Config.Command)
	if cmd == "" {
		return
	}
	if _, err := exec.LookPath(cmd); err != nil {
		p.PrereqOK = false
		p.PrereqHint = cmd + " not found on PATH"
		if cmd == "npx" {
			p.InstallHint = "Install Node.js (e.g. brew install node)"
		} else {
			p.InstallHint = "Install " + cmd + " and ensure it is on PATH"
		}
		return
	}
	switch strings.ToLower(p.ID) {
	case "playwright":
		p.PrereqOK = true
		p.PrereqHint = "npx detected (browser binaries auto-managed by @playwright/mcp)"
	case "chrome-devtools":
		p.PrereqOK = true
		if hasLocalChromeOrChromium() {
			p.PrereqHint = "npx and Chrome/Chromium detected"
		} else {
			p.PrereqHint = "npx detected; ensure Google Chrome or Chromium is installed"
		}
	default:
		p.PrereqOK = true
		p.PrereqHint = cmd + " detected"
	}
}

func hasLocalChromeOrChromium() bool {
	for _, appPath := range []string{"/Applications/Google Chrome.app", "/Applications/Chromium.app"} {
		if _, err := os.Stat(appPath); err == nil {
			return true
		}
	}
	for _, bin := range []string{"google-chrome", "chromium"} {
		if _, err := exec.LookPath(bin); err == nil {
			return true
		}
	}
	return false
}
