package mcp_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"go.uber.org/goleak"

	"github.com/qwegnai/qwegn-agent/internal/mcp"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func TestCuratedQwegnToolsDefensiveCopy(t *testing.T) {
	t.Parallel()
	first := mcp.CuratedQwegnTools()
	first[0] = "mutated"
	second := mcp.CuratedQwegnTools()
	expected := []string{
		"qwg_vault_query",
		"qwg_vault_status",
		"qwg_vault_mount",
		"qwg_episodic_recover",
	}
	if !slices.Equal(second, expected) {
		t.Fatalf("expected %v, got %v", expected, second)
	}
}

func TestHTTPTransportRejectsNonLoopback(t *testing.T) {
	t.Parallel()
	if _, err := mcp.NewHTTPTransport("http://10.0.0.5:8080/mcp", "key"); err == nil {
		t.Fatal("expected non-loopback MCP endpoint to be rejected")
	}
}

func TestStatelessPOST405SafeAndCuratedFiltering(t *testing.T) {
	t.Parallel()

	var initCalls atomic.Int32
	var notifyCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Mirror live QWHttpServer+MCP.swift: GET and DELETE return 405 Method Not Allowed.
		if r.Method != http.MethodPost {
			t.Errorf("forbidden non-POST MCP request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.ContentLength <= 0 || len(r.TransferEncoding) > 0 {
			t.Errorf("expected explicit Content-Length and no Transfer-Encoding, len=%d te=%v", r.ContentLength, r.TransferEncoding)
			w.WriteHeader(http.StatusNotImplemented)
			return
		}
		if r.Header.Get("X-Qwegn-Client") != "qwg-agent" || r.Header.Get("Authorization") != "Bearer mcp-key" {
			t.Errorf("unexpected headers: client=%q auth=%q", r.Header.Get("X-Qwegn-Client"), r.Header.Get("Authorization"))
		}

		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		switch req.Method {
		case "initialize":
			initCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(req.ID)+`,"result":{"protocolVersion":"2025-03-26","capabilities":{"tools":{}},"serverInfo":{"name":"qwg","version":"1.0"}}}`)
		case "notifications/initialized":
			notifyCalls.Add(1)
			// Live server responds 202 Accepted with empty body.
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			w.Header().Set("Content-Type", "application/json")
			// Intentionally scrambled order + extra non-curated Qwegn tools.
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(req.ID)+`,"result":{"tools":[
				{"name":"qwg_guard","description":"internal","inputSchema":{"type":"object"}},
				{"name":"qwg_episodic_recover","description":"recover","inputSchema":{"type":"object"}},
				{"name":"qwg_vault_mount","description":"mount","inputSchema":{"type":"object"}},
				{"name":"qwg_vault_query","description":"query","inputSchema":{"type":"object"}},
				{"name":"qwg_vault_status","description":"status","inputSchema":{"type":"object"}},
				{"name":"qwg_supervise","description":"internal","inputSchema":{"type":"object"}}
			]}}`)
		case "tools/call":
			if r.Header.Get("X-Session-ID") != "sess-9" || r.Header.Get("X-Request-ID") != "req-9" {
				t.Errorf("missing correlation headers on tools/call: session=%q req=%q", r.Header.Get("X-Session-ID"), r.Header.Get("X-Request-ID"))
			}
			var params struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			if err := json.Unmarshal(req.Params, &params); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if params.Name == "qwg_vault_mount" {
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(req.ID)+`,"result":{"content":[{"type":"text","text":"unauthorized workspace"}],"isError":true}}`)
				return
			}
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(req.ID)+`,"result":{"content":[{"type":"text","text":"line1"},{"type":"text","text":"line2"}],"isError":false}}`)
		default:
			http.Error(w, "unknown method", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	transport, err := mcp.NewHTTPTransport(srv.URL+"/mcp", "mcp-key", mcp.WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewHTTPTransport: %v", err)
	}
	client, err := mcp.NewClient(transport, nil)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = client.Close() }()

	// CuratedDefinitions returns exactly the 4 curated tools in canonical order.
	defs, err := client.CuratedDefinitions(t.Context())
	if err != nil {
		t.Fatalf("CuratedDefinitions: %v", err)
	}
	gotNames := make([]string, len(defs))
	for i, d := range defs {
		gotNames[i] = d.Name
	}
	if !slices.Equal(gotNames, mcp.CuratedQwegnTools()) {
		t.Fatalf("expected canonical curated order %v, got %v", mcp.CuratedQwegnTools(), gotNames)
	}
	if initCalls.Load() != 1 || notifyCalls.Load() != 1 {
		t.Fatalf("expected 1 initialize + 1 notification, got %d / %d", initCalls.Load(), notifyCalls.Load())
	}

	// Non-allowlisted tool rejected locally before any network call.
	_, err = client.CallTool(t.Context(), "sess-9", "req-9", "qwg_guard", json.RawMessage(`{}`))
	if !errors.Is(err, mcp.ErrToolNotAllowed) {
		t.Fatalf("expected ErrToolNotAllowed, got %v", err)
	}

	// Allowed tool call succeeds and joins text parts.
	res, err := client.CallTool(t.Context(), "sess-9", "req-9", "qwg_vault_query", json.RawMessage(`{"query":"main"}`))
	if err != nil {
		t.Fatalf("CallTool qwg_vault_query: %v", err)
	}
	if res.IsError || string(res.Content) != "line1\nline2" {
		t.Fatalf("unexpected CallResult: %+v", res)
	}

	// isError propagation.
	errRes, err := client.CallTool(t.Context(), "sess-9", "req-9", "qwg_vault_mount", json.RawMessage(`{"path":"/tmp"}`))
	if err != nil {
		t.Fatalf("CallTool qwg_vault_mount: %v", err)
	}
	if !errRes.IsError || string(errRes.Content) != "unauthorized workspace" {
		t.Fatalf("unexpected error CallResult: %+v", errRes)
	}

	// Health probe reports live status and canonical tool list.
	ok, names := client.Health(t.Context())
	if !ok || !slices.Equal(names, mcp.CuratedQwegnTools()) {
		t.Fatalf("unexpected Health: ok=%v names=%v", ok, names)
	}

	// Once server closes, Health must report false and nil tool list (never fabricated curated tools).
	srv.Close()
	okAfter, namesAfter := client.Health(t.Context())
	if okAfter || len(namesAfter) != 0 {
		t.Fatalf("expected Health(false, nil) when server closed, got ok=%v names=%v", okAfter, namesAfter)
	}
}
