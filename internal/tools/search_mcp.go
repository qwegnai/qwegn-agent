package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/engine"
)

type searchMCPToolsArgs struct {
	Query      string `json:"query"`
	ServerName string `json:"server_name"`
	Limit      int    `json:"limit"`
}

func searchMCPToolsDef() engine.ToolDef {
	return engine.ToolDef{
		Type: "function",
		Function: engine.ToolFunction{
			Name:        "search_mcp_tools",
			Description: "Discover available tools from connected MCP servers by keyword or server name, then invoke them with call_mcp_tool.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","description":"Keyword query across tool names, descriptions, and schemas (omit to list tools)"},"server_name":{"type":"string","description":"Optional exact MCP server name filter"},"limit":{"type":"integer","minimum":1,"maximum":25}},"additionalProperties":false}`),
		},
	}
}

func newSearchMCPTool(searcher MCPSearcher) Tool {
	return &builtinTool{
		name:            "search_mcp_tools",
		mutating:        false,
		concurrencySafe: true,
		def:             searchMCPToolsDef(),
		fn: func(ctx context.Context, _ ExecEnv, args json.RawMessage) (Output, error) {
			return executeSearchMCPTools(ctx, searcher, args)
		},
	}
}

func executeSearchMCPTools(ctx context.Context, searcher MCPSearcher, rawArgs json.RawMessage) (Output, error) {
	if err := ctx.Err(); err != nil {
		return Output{}, err
	}
	if searcher == nil {
		return Output{}, errors.New("search_mcp_tools: MCP catalog unavailable")
	}

	var args searchMCPToolsArgs
	if len(rawArgs) > 0 && strings.TrimSpace(string(rawArgs)) != "" {
		if err := decodeStrictArgs(rawArgs, &args); err != nil {
			return Output{}, err
		}
	}

	limit := args.Limit
	if limit <= 0 {
		limit = 10
	} else if limit > 25 {
		limit = 25
	}

	query := strings.TrimSpace(args.Query)
	serverFilter := strings.TrimSpace(args.ServerName)
	found := searcher.SearchTools(ctx, query, serverFilter, limit)

	encoded, err := json.Marshal(map[string]any{
		"query": query,
		"count": len(found),
		"tools": found,
		"hint":  "Invoke a discovered tool via call_mcp_tool(server_name, tool_name, arguments).",
	})
	if err != nil {
		return Output{}, err
	}
	return Output{Raw: encoded, FromExternal: true}, nil
}
