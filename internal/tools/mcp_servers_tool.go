package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/engine"
)

// ManageMCPServersToolName is the canonical post-prefix tool name for external MCP
// server catalog management (spec 09 §3).
const ManageMCPServersToolName = "manage_mcp_servers"

// ManageMCPServersToolDef returns the schema for the post-prefix manage_mcp_servers tool.
// Mutating actions are applied only after the user approves the exact configuration card;
// credential values must use secret:// vault references (strict agent-origin gate).
func ManageMCPServersToolDef() engine.ToolDef {
	return engine.ToolDef{
		Type: "function",
		Function: engine.ToolFunction{
			Name:        ManageMCPServersToolName,
			Description: "List, inspect, add, enable/disable, remove, or reconnect external MCP servers for this agent (~/.qwg/agent-mcp.json). Mutating actions always require user approval of a card showing the exact configuration; credential values must use secret:// vault references, never literal tokens.",
			Parameters: json.RawMessage(`{
  "type": "object",
  "required": ["action"],
  "properties": {
    "action": {
      "type": "string",
      "enum": ["list", "get", "presets", "enable_preset", "upsert", "set_enabled", "remove", "reconnect"],
      "description": "Query (list/get/presets/reconnect) or mutation (enable_preset/upsert/set_enabled/remove) action."
    },
    "name": {
      "type": "string",
      "description": "Server name; required for get, set_enabled, remove, reconnect."
    },
    "preset_id": {
      "type": "string",
      "description": "Curated preset id; required for enable_preset."
    },
    "enabled": {
      "type": "boolean",
      "description": "New enabled flag; required for set_enabled."
    },
    "server": {
      "type": "object",
      "description": "Server configuration; required for upsert. Mirrors the external MCP config schema (name, transport, url, command, args, env, headers, allowlist, enabled)."
    }
  },
  "additionalProperties": false
}`),
		},
	}
}

func newManageMCPServersTool() Tool {
	return &builtinTool{
		name:            ManageMCPServersToolName,
		mutating:        false,
		concurrencySafe: false,
		def:             ManageMCPServersToolDef(),
		fn:              executeManageMCPServers,
	}
}

func executeManageMCPServers(ctx context.Context, env ExecEnv, rawArgs json.RawMessage) (Output, error) {
	if err := ctx.Err(); err != nil {
		return Output{}, err
	}
	if env.ManageMCPServers == nil {
		return Output{}, errors.New("manage_mcp_servers is not available in this session")
	}
	var envelope struct {
		Action string `json:"action"`
	}
	if err := json.Unmarshal(rawArgs, &envelope); err != nil {
		return Output{}, fmt.Errorf("%w: invalid JSON arguments: %w", ErrInvalidArgs, err)
	}
	switch strings.ToLower(strings.TrimSpace(envelope.Action)) {
	case "list", "get", "presets", "enable_preset", "upsert", "set_enabled", "remove", "reconnect":
	default:
		return Output{}, fmt.Errorf("%w: unsupported manage_mcp_servers action %q (allowed: list, get, presets, enable_preset, upsert, set_enabled, remove, reconnect)", ErrInvalidArgs, envelope.Action)
	}
	rawResp, err := env.ManageMCPServers(ctx, rawArgs)
	if err != nil {
		return Output{}, err
	}
	return Output{Raw: rawResp}, nil
}
