package server_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/server"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

func TestMCPServerUpsertEndpointAndAgentToolGate(t *testing.T) {
	t.Parallel()
	cat := &fakeReloadMCPCatalog{
		servers: []config.MCPServerStatus{{ID: "qwegn", Name: "qwegn", Origin: "built-in /mcp", Transport: "http", Status: config.MCPStatusConnected}},
	}
	base := t.TempDir()
	dataDir := filepath.Join(base, "agent")
	wsDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgMgr, err := config.NewManager(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), dataDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub := loop.NewEventHub(4)
	srv, err := server.New(server.Deps{
		Listen: server.ListenConfig{
			Mode:        server.ListenLoopbackTCP,
			Address:     "127.0.0.1:0",
			AuthToken:   testToken,
			MaxSSEConns: 4,
		},
		Loop:         &fakeLoop{st: st, hub: hub},
		Store:        st,
		Settings:     cfgMgr,
		Engine:       &fakeEngineHealth{vaultRoots: []string{wsDir}},
		MCPProbe:     cat,
		MCPCatalog:   cat,
		MCPConfigDir: base,
		DataDir:      dataDir,
		Version:      "0.1.0-test",
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		ts.Close()
	})

	doReq := func(method, path, body string) int {
		t.Helper()
		var reader *strings.Reader
		if body != "" {
			reader = strings.NewReader(body)
		} else {
			reader = strings.NewReader("")
		}
		req, _ := http.NewRequestWithContext(context.Background(), method, ts.URL+path, reader)
		req.Header.Set("Authorization", "Bearer "+testToken)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer func() { _ = resp.Body.Close() }()
		_, _ = io.ReadAll(resp.Body)
		return resp.StatusCode
	}

	mcpPath := filepath.Join(base, "agent-mcp.json")

	// UI upsert endpoint: valid stdio config -> 200, atomic 0o600 write, catalog reload.
	if code := doReq(http.MethodPost, "/v1/agent/mcp/servers", `{"name":"demo","transport":"stdio","command":"npx","args":["-y","demo-server"]}`); code != http.StatusOK {
		t.Fatalf("upsert status = %d, want 200", code)
	}
	info, err := os.Stat(mcpPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("agent-mcp.json stat = (%v, %v), want 0o600", err, info)
	}
	if servers := cat.ServerStatuses(context.Background()); len(servers) != 2 || servers[1].Name != "demo" {
		t.Fatalf("statuses after upsert = %+v", servers)
	}

	// Reserved name rejected with 400.
	if code := doReq(http.MethodPost, "/v1/agent/mcp/servers", `{"name":"qwegn","transport":"http","url":"http://localhost:9/mcp"}`); code != http.StatusBadRequest {
		t.Fatalf("reserved upsert status = %d, want 400", code)
	}

	// Agent tool path: strict secret gate rejects literal credentials in headers.
	_, err = srv.HandleManageMCPServersTool(context.Background(), "sess-1", wsDir,
		json.RawMessage(`{"action":"upsert","server":{"name":"leaky","transport":"http","url":"https://example.com/mcp","headers":{"X-API-Key":"Bearer ghp_0123456789abcdef"}}}`))
	if err == nil || !strings.Contains(err.Error(), "secret://") {
		t.Fatalf("literal secret upsert = (%v), want error guiding to secret:// refs", err)
	}

	// Agent tool path: secret:// references accepted and persisted; list/get/remove/set_enabled round-trip.
	out, err := srv.HandleManageMCPServersTool(context.Background(), "sess-1", wsDir,
		json.RawMessage(`{"action":"upsert","server":{"name":"secure","transport":"http","url":"https://example.com/mcp","headers":{"X-API-Key":"secret://gh-token"}}}`))
	if err != nil {
		t.Fatalf("secret:// upsert: %v", err)
	}
	var toolOut struct {
		OK     bool   `json:"ok"`
		Action string `json:"action"`
	}
	if err := json.Unmarshal(out, &toolOut); err != nil || !toolOut.OK || toolOut.Action != "upsert" {
		t.Fatalf("tool upsert out = (%v, %s)", err, out)
	}
	listOut, err := srv.HandleManageMCPServersTool(context.Background(), "sess-1", wsDir, json.RawMessage(`{"action":"list"}`))
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if !strings.Contains(string(listOut), `"secure"`) {
		t.Fatalf("list output missing secure entry: %s", listOut)
	}
	getOut, err := srv.HandleManageMCPServersTool(context.Background(), "sess-1", wsDir, json.RawMessage(`{"action":"get","name":"secure"}`))
	if err != nil || !strings.Contains(string(getOut), `"secret://gh-token"`) {
		t.Fatalf("get out = (%v, %s)", err, getOut)
	}
	if _, err := srv.HandleManageMCPServersTool(context.Background(), "sess-1", wsDir, json.RawMessage(`{"action":"remove","name":"secure"}`)); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, err := srv.HandleManageMCPServersTool(context.Background(), "sess-1", wsDir, json.RawMessage(`{"action":"set_enabled","name":"demo","enabled":false}`)); err != nil {
		t.Fatalf("set_enabled: %v", err)
	}
}
