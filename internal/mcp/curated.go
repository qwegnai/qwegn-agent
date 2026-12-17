package mcp

// CuratedQwegnTools returns a defensive copy of the 4 frozen v1.0 Qwegn MCP tool names.
func CuratedQwegnTools() []string {
	return []string{
		"qwg_vault_query",
		"qwg_vault_status",
		"qwg_vault_mount",
		"qwg_episodic_recover",
	}
}
