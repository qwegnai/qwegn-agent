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
