package mcp_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/mcp"
)

func TestHelperMCPStdioServer(t *testing.T) {
	t.Parallel()
	if os.Getenv("QWG_TEST_STDIO_MCP") != "1" {
		return
	}
	if slowMS := os.Getenv("QWG_TEST_STDIO_SLOW_MS"); slowMS != "" {
		if d, err := time.ParseDuration(slowMS + "ms"); err == nil && d > 0 {
			time.Sleep(d)
		}
	}

	initialized := false
	gotInitializedNotif := false
	cache := map[string]string{}

	writeResp := func(id json.RawMessage, result any, rpcErr *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	},
	) {
		payload := map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
		}
		if rpcErr != nil {
			payload["error"] = rpcErr
		} else {
			payload["result"] = result
		}
		raw, _ := json.Marshal(payload)
		_, _ = os.Stdout.Write(append(raw, '\n'))
	}

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			continue
		}
		switch req.Method {
		case "initialize":
			if initialized {
				writeResp(req.ID, nil, &struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				}{Code: -32602, Message: "Invalid request parameters"})
				continue
			}
			initialized = true
			writeResp(req.ID, map[string]any{"protocolVersion": "2025-03-26"}, nil)
		case "notifications/initialized":
			gotInitializedNotif = true
		case "tools/list":
			if !initialized || !gotInitializedNotif {
				writeResp(req.ID, nil, &struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				}{Code: -32602, Message: "Invalid request parameters"})
				continue
			}
			writeResp(req.ID, map[string]any{
				"tools": []map[string]any{
					{"name": "slow_convert", "description": "Slow conversion", "inputSchema": map[string]any{"type": "object"}},
					{"name": "read_cached", "description": "Read cached doc", "inputSchema": map[string]any{"type": "object"}},
					{"name": "rpc_error_tool", "description": "Returns -32602", "inputSchema": map[string]any{"type": "object"}},
					{"name": "crash_now", "description": "Exits immediately", "inputSchema": map[string]any{"type": "object"}},
				},
			}, nil)
		case "tools/call":
			if !initialized || !gotInitializedNotif {
				writeResp(req.ID, nil, &struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				}{Code: -32602, Message: "Invalid request parameters"})
				continue
			}
			var p struct {
				Name string `json:"name"`
			}
			_ = json.Unmarshal(req.Params, &p)
			switch p.Name {
			case "slow_convert":
				time.Sleep(350 * time.Millisecond)
				cache["doc1"] = "converted"
				writeResp(req.ID, map[string]any{
					"content": []map[string]any{{"type": "text", "text": `{"document_key":"doc1"}`}},
					"isError": false,
				}, nil)
			case "read_cached":
				val, ok := cache["doc1"]
				if !ok {
					val = "missing"
				}
				writeResp(req.ID, map[string]any{
					"content": []map[string]any{{"type": "text", "text": val}},
					"isError": false,
				}, nil)
			case "rpc_error_tool":
				writeResp(req.ID, nil, &struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				}{Code: -32602, Message: "bad arguments"})
			case "crash_now":
				_, _ = os.Stderr.WriteString("fatal mock crash reason\n")
				os.Exit(1)
			default:
				writeResp(req.ID, nil, &struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				}{Code: -32601, Message: "unknown tool"})
			}
		}
	}
	os.Exit(0)
}

func newTestQwegnClientForStdio(t *testing.T) *mcp.Client {
	t.Helper()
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
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-03-26"}
		case "tools/list":
			result = map[string]any{
				"tools": []map[string]any{
					{"name": "qwg_vault_query", "description": "Query", "inputSchema": map[string]any{"type": "object"}},
				},
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	t.Cleanup(srv.Close)

	tr, err := mcp.NewHTTPTransport(srv.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	c, err := mcp.NewClient(tr, mcp.CuratedQwegnTools())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func newMockStdioServerConfig() config.ExternalMCPServerConfig {
	return config.ExternalMCPServerConfig{
		Name:      "mock-stdio",
		Transport: "stdio",
		Command:   os.Args[0],
		Args:      []string{"-test.run=^TestHelperMCPStdioServer$"},
		Env:       map[string]string{"QWG_TEST_STDIO_MCP": "1"},
	}
}

func TestStdioProbeDuringSlowCallPreservesSubprocessAndCache(t *testing.T) {
	t.Parallel()
	reg, err := mcp.NewRegistry(newTestQwegnClientForStdio(t), []config.ExternalMCPServerConfig{newMockStdioServerConfig()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })

	ctx := t.Context()
	initStatuses := reg.ServerStatuses(ctx)
	if len(initStatuses) != 2 || initStatuses[1].Status != config.MCPStatusConnected {
		t.Fatalf("expected mock-stdio connected initially, got %+v", initStatuses)
	}

	type callOut struct {
		res mcp.CallResult
		err error
	}
	slowDone := make(chan callOut, 1)
	go func() {
		res, callErr := reg.CallNamedTool(ctx, "s1", "r1", "mock-stdio", "slow_convert", json.RawMessage(`{}`))
		slowDone <- callOut{res: res, err: callErr}
	}()

	time.Sleep(60 * time.Millisecond)

	// Tight timeout probe while slow_convert holds the transport must preserve connected status
	// without queueing onto stdin or killing the busy subprocess.
	probeCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancel()
	during := reg.ServerStatuses(probeCtx)
	if len(during) != 2 || during[1].Status != config.MCPStatusConnected {
		t.Fatalf("expected mock-stdio to remain connected during slow call, got %+v", during)
	}

	out := <-slowDone
	if out.err != nil || !strings.Contains(string(out.res.Content), "doc1") {
		t.Fatalf("slow_convert = (%+v, %v), want doc1", out.res, out.err)
	}

	cached, err := reg.CallNamedTool(ctx, "s1", "r2", "mock-stdio", "read_cached", json.RawMessage(`{}`))
	if err != nil || string(cached.Content) != "converted" {
		t.Fatalf("read_cached after slow call + probe = (%+v, %v), want converted", cached, err)
	}
}

func TestStdioJSONRPCErrorDoesNotKillSubprocess(t *testing.T) {
	t.Parallel()
	reg, err := mcp.NewRegistry(newTestQwegnClientForStdio(t), []config.ExternalMCPServerConfig{newMockStdioServerConfig()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })

	ctx := t.Context()
	if st := reg.ServerStatuses(ctx); len(st) != 2 || st[1].Status != config.MCPStatusConnected {
		t.Fatalf("initial statuses = %+v", st)
	}
	if _, err := reg.CallNamedTool(ctx, "s1", "r1", "mock-stdio", "slow_convert", json.RawMessage(`{}`)); err != nil {
		t.Fatalf("slow_convert failed: %v", err)
	}

	if _, err := reg.CallNamedTool(ctx, "s1", "r2", "mock-stdio", "rpc_error_tool", json.RawMessage(`{}`)); err == nil || !strings.Contains(err.Error(), "-32602") {
		t.Fatalf("expected JSON-RPC -32602 error, got %v", err)
	}

	// Subprocess must remain alive and keep its in-memory document cache after JSON-RPC error.
	cached, err := reg.CallNamedTool(ctx, "s1", "r3", "mock-stdio", "read_cached", json.RawMessage(`{}`))
	if err != nil || string(cached.Content) != "converted" {
		t.Fatalf("read_cached after -32602 = (%+v, %v), want converted", cached, err)
	}
}

func TestStdioRespawnAndReconnectReinitializeCleanly(t *testing.T) {
	t.Parallel()
	reg, err := mcp.NewRegistry(newTestQwegnClientForStdio(t), []config.ExternalMCPServerConfig{newMockStdioServerConfig()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })

	ctx := t.Context()
	if st := reg.ServerStatuses(ctx); len(st) != 2 || st[1].Status != config.MCPStatusConnected {
		t.Fatalf("initial statuses = %+v", st)
	}

	if _, err := reg.CallNamedTool(ctx, "s1", "r1", "mock-stdio", "crash_now", json.RawMessage(`{}`)); err == nil {
		t.Fatal("expected crash_now to return transport error")
	} else if !strings.Contains(err.Error(), "fatal mock crash reason") {
		t.Fatalf("expected stderr tail in crash_now error, got %v", err)
	}

	// Next call after process exit must respawn and re-run initialize + notifications/initialized.
	res, err := reg.CallNamedTool(ctx, "s1", "r2", "mock-stdio", "slow_convert", json.RawMessage(`{}`))
	if err != nil || !strings.Contains(string(res.Content), "doc1") {
		t.Fatalf("slow_convert after respawn = (%+v, %v), want doc1", res, err)
	}

	reconn, err := reg.Reconnect(ctx, "mock-stdio")
	if err != nil || reconn.Status != config.MCPStatusConnected {
		t.Fatalf("Reconnect = (%+v, %v), want connected", reconn, err)
	}

	// Reconnect restarts the subprocess cleanly (fresh cache) and completes initialize handshake.
	cached, err := reg.CallNamedTool(ctx, "s1", "r3", "mock-stdio", "read_cached", json.RawMessage(`{}`))
	if err != nil || string(cached.Content) != "missing" {
		t.Fatalf("read_cached after Reconnect = (%+v, %v), want missing", cached, err)
	}
}

func TestStdioSlowStartupSurvivesShortPollContext(t *testing.T) {
	t.Parallel()
	cfg := newMockStdioServerConfig()
	cfg.Env["QWG_TEST_STDIO_SLOW_MS"] = "350"
	reg, err := mcp.NewRegistry(newTestQwegnClientForStdio(t), []config.ExternalMCPServerConfig{cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })

	shortCtx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()
	first := reg.ServerStatuses(shortCtx)
	if len(first) != 2 {
		t.Fatalf("expected 2 servers, got %+v", first)
	}
	if first[1].Status != config.MCPStatusConnecting {
		t.Fatalf("expected slow stdio server to stay connecting under short poll, got %+v", first[1])
	}

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		st := reg.ServerStatuses(t.Context())
		if len(st) == 2 && st[1].Status == config.MCPStatusConnected {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("slow stdio server did not reach connected state: %+v", reg.ServerStatuses(t.Context()))
}

func TestStdioTransportIsAliveTransitions(t *testing.T) {
	t.Parallel()
	tr, err := mcp.NewStdioTransport(os.Args[0], []string{"-test.run=^TestHelperMCPStdioServer$"}, map[string]string{"QWG_TEST_STDIO_MCP": "1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	if tr.IsAlive() {
		t.Fatal("expected IsAlive=false before first call")
	}
	if _, err := tr.Call(t.Context(), "s1", "r1", "initialize", map[string]any{"protocolVersion": "2025-03-26"}); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	if !tr.IsAlive() {
		t.Fatal("expected IsAlive=true while subprocess is running")
	}
	tr.Reset()
	if tr.IsAlive() {
		t.Fatal("expected IsAlive=false after Reset")
	}
}
