package loop

import (
	"context"
	"encoding/json"
)

// MCPServersToolHandler executes manage_mcp_servers tool calls originating from root interactive sessions.
type MCPServersToolHandler func(ctx context.Context, sessionID, workspacePath string, rawArgs json.RawMessage) (json.RawMessage, error)

// SetMCPServersHandler registers (or clears when nil) the post-prefix manage_mcp_servers tool handler.
func (m *Manager) SetMCPServersHandler(h MCPServersToolHandler) {
	if h == nil {
		m.mcpServersHandler.Store(nil)
		return
	}
	fn := h
	m.mcpServersHandler.Store(&fn)
}
