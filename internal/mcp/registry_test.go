package mcp_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/mcp"
)

func TestRegistryStatusesAndReconnect(t *testing.T) {
	t.Parallel()
	qwegnOnline := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "notifications/initialized" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if !qwegnOnline {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-03-26"}
		case "tools/list":
			result = map[string]any{
				"tools": []map[string]any{
					{"name": "qwg_vault_query", "description": "Query vault", "inputSchema": map[string]any{"type": "object"}},
					{"name": "qwg_vault_status", "description": "Vault status", "inputSchema": map[string]any{"type": "object"}},
					{"name": "qwg_vault_mount", "description": "Mount vault", "inputSchema": map[string]any{"type": "object"}},
					{"name": "qwg_episodic_recover", "description": "Episodic", "inputSchema": map[string]any{"type": "object"}},
					{"name": "qwg_decide", "description": "Decision eval", "inputSchema": map[string]any{"type": "object"}},
				},
			}
		case "tools/call":
			result = map[string]any{
				"content": []map[string]any{{"type": "text", "text": `{"answer":"yes"}`}},
				"isError": false,
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result":  result,
		})
	}))
	defer srv.Close()

	tr, err := mcp.NewHTTPTransport(srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	qwegnClient, err := mcp.NewClient(tr, mcp.CuratedQwegnTools())
	if err != nil {
		t.Fatal(err)
	}
	reg, err := mcp.NewRegistry(qwegnClient, []config.ExternalMCPServerConfig{
		{Name: "broken", Transport: "http", URL: "http://127.0.0.1:1/mcp"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reg.Close() }()

	ctx := context.Background()
	statuses := reg.ServerStatuses(ctx)
	if len(statuses) != 2 {
		t.Fatalf("expected 2 server statuses, got %d", len(statuses))
	}
	if statuses[0].Name != "qwegn" || statuses[0].Status != config.MCPStatusConnected || statuses[0].TotalTools != 5 {
		t.Fatalf("unexpected qwegn status: %+v", statuses[0])
	}
	if statuses[1].Name != "broken" || statuses[1].Status != config.MCPStatusOffline {
		t.Fatalf("unexpected broken status: %+v", statuses[1])
	}

	// CuratedDefinitions still keeps strictly the 4 frozen curated tools
	curated, err := reg.CuratedDefinitions(ctx)
	if err != nil || len(curated) != 4 {
		t.Fatalf("CuratedDefinitions = (%d, %v), want 4", len(curated), err)
	}

	// Explicit CallNamedTool works for non-curated qwg_decide
	callRes, err := reg.CallNamedTool(ctx, "s1", "r1", "qwegn", "qwg_decide", json.RawMessage(`{}`))
	if err != nil || string(callRes.Content) != `{"answer":"yes"}` {
		t.Fatalf("CallNamedTool = (%+v, %v)", callRes, err)
	}

	// Simulate disconnect -> offline -> reconnect -> connected
	qwegnOnline = false
	stDown, err := reg.Reconnect(ctx, "qwegn")
	if err != nil || stDown.Status != config.MCPStatusOffline {
		t.Fatalf("expected offline on failed reconnect, got (%+v, %v)", stDown, err)
	}
	qwegnOnline = true
	stUp, err := reg.Reconnect(ctx, "qwegn")
	if err != nil || stUp.Status != config.MCPStatusConnected {
		t.Fatalf("expected connected after recovery, got (%+v, %v)", stUp, err)
	}
}

func TestRegistrySearchToolsLazyProbeRankingAndAllowlist(t *testing.T) {
	t.Parallel()

	newMockMCP := func(tools []map[string]any) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Method == "notifications/initialized" {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			var result any
			switch req.Method {
			case "initialize":
				result = map[string]any{"protocolVersion": "2025-03-26"}
			case "tools/list":
				result = map[string]any{"tools": tools}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		}))
	}

	qwgSrv := newMockMCP([]map[string]any{
		{"name": "qwg_decide", "description": "Fast decision rubric scoring", "inputSchema": map[string]any{"type": "object"}},
		{"name": "qwg_guard", "description": "Safety guard check", "inputSchema": map[string]any{"type": "object"}},
	})
	defer qwgSrv.Close()

	extSrv := newMockMCP([]map[string]any{
		{"name": "navigate_page", "description": "Navigate browser tab to a URL", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"url": map[string]any{"type": "string"}}}},
		{"name": "take_screenshot", "description": "Capture DOM screenshot", "inputSchema": map[string]any{"type": "object"}},
		{"name": "secret_admin", "description": "Should be filtered by allowlist", "inputSchema": map[string]any{"type": "object"}},
	})
	defer extSrv.Close()

	tr, err := mcp.NewHTTPTransport(qwgSrv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	qwgClient, err := mcp.NewClient(tr, mcp.CuratedQwegnTools())
	if err != nil {
		t.Fatal(err)
	}
	reg, err := mcp.NewRegistry(qwgClient, []config.ExternalMCPServerConfig{
		{
			Name:      "playwright",
			Transport: "http",
			URL:       extSrv.URL,
			Allowlist: []string{"navigate_page", "take_screenshot"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reg.Close() }()

	// Lazy probe triggers automatically on first SearchTools call.
	ctx := t.Context()
	hits := reg.SearchTools(ctx, "navigate", "", 10)
	if len(hits) != 1 || hits[0].ServerName != "playwright" || hits[0].ToolName != "navigate_page" {
		t.Fatalf("unexpected navigate search hits: %+v", hits)
	}

	// Allowlist blocks secret_admin even when queried directly.
	blocked := reg.SearchTools(ctx, "secret_admin", "", 10)
	if len(blocked) != 0 {
		t.Fatalf("expected allowlist to filter secret_admin, got %+v", blocked)
	}

	// Description + schema matching ranks appropriately and respects server filter.
	allPlaywright := reg.SearchTools(ctx, "", "playwright", 10)
	if len(allPlaywright) != 2 || allPlaywright[0].ToolName != "navigate_page" || allPlaywright[1].ToolName != "take_screenshot" {
		t.Fatalf("unexpected server-filtered listing: %+v", allPlaywright)
	}

	// Exact name match outranks description match.
	exactHits := reg.SearchTools(ctx, "qwg_decide", "", 10)
	if len(exactHits) != 1 || exactHits[0].ToolName != "qwg_decide" {
		t.Fatalf("unexpected exact match: %+v", exactHits)
	}
}
