package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunDoctor_JSONWithFakeEngine(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/engine/info":
			_, _ = w.Write([]byte(`{"status":"ready","version":"0.48.2","parameters":{"modelName":"Qwen3-32B-Q4","contextBudget":32768,"isLoaded":true},"capabilities":[]}`))
		case "/v1/decisions/status":
			_, _ = w.Write([]byte(`{"loaded":true,"status":"ready","model_name":"Qwegn-Decision-0.5B","backend_kind":"coreml","mean_latency_ms":12.0}`))
		case "/mcp":
			var rpc struct {
				ID     any    `json:"id"`
				Method string `json:"method"`
			}
			_ = json.NewDecoder(r.Body).Decode(&rpc)
			switch rpc.Method {
			case "initialize":
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-03-26","capabilities":{}}}`))
			case "notifications/initialized":
				w.WriteHeader(http.StatusAccepted)
			case "tools/list":
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"qwg_vault_query"},{"name":"qwg_vault_status"},{"name":"qwg_vault_mount"},{"name":"qwg_episodic_recover"}]}}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	dataDir := filepath.Join(t.TempDir(), "agent")
	var out, errBuf bytes.Buffer
	code := run(t.Context(), []string{"doctor", "--json", "--data-dir", dataDir, "--engine-url", ts.URL}, strings.NewReader(""), &out, &errBuf)
	if code != exitOK {
		t.Fatalf("doctor code = %d, want %d\nstdout=%s\nstderr=%s", code, exitOK, out.String(), errBuf.String())
	}

	var report doctorReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("unmarshal doctor JSON: %v", err)
	}
	if !report.OK {
		t.Fatalf("expected report.OK == true, got %+v", report)
	}
	if len(report.Checks) != 6 {
		t.Fatalf("expected 6 doctor checks, got %d: %+v", len(report.Checks), report.Checks)
	}
}

func TestCheckStorage_WarnsOnLoosePreexistingDirPerms(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "agent-loose")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.Chmod(dataDir, 0o755); err != nil {
		t.Fatalf("Chmod: %v", err)
	}

	chk, _ := checkStorage(t.Context(), dataDir)
	if chk.Status != "warn" || !strings.Contains(chk.Summary, "loose dir perms") {
		t.Fatalf("checkStorage loose dir got %+v, want warn mentioning loose dir perms", chk)
	}
}
