package mcp

import (
	"context"
	"encoding/json"
)

// ToolSchema describes an MCP tool discovered via tools/list.
type ToolSchema struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

// CallResult carries the text content and error status returned by tools/call.
type CallResult struct {
	Content []byte
	IsError bool
}

// Transport abstracts JSON-RPC 2.0 MCP communication (HTTP POST in v1.0; extensible to stdio Seatbelt in v1.1).
type Transport interface {
	Call(ctx context.Context, sessionID, requestID, method string, params any) (json.RawMessage, error)
	Close() error
}
