package config

// MCPServerPreset describes a curated optional external MCP server configuration users can enable in agent-mcp.json.
type MCPServerPreset struct {
	ID           string                  `json:"id"`
	Name         string                  `json:"name"`
	Category     string                  `json:"category"`
	Description  string                  `json:"description"`
	Requires     string                  `json:"requires"`
	SecurityNote string                  `json:"security_note"`
	Config       ExternalMCPServerConfig `json:"config"`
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
