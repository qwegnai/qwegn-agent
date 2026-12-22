package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func isSupportedDoctorHost() bool {
	if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
		return false
	}
	macOSVer, err := readMacOSProductVersion()
	if err != nil {
		return false
	}
	majorStr, _, _ := strings.Cut(strings.TrimSpace(macOSVer), ".")
	major, err := strconv.Atoi(majorStr)
	return err == nil && major >= 26
}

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

	var report doctorReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("unmarshal doctor JSON: %v (stdout=%s stderr=%s)", err, out.String(), errBuf.String())
	}
	if len(report.Checks) != 6 {
		t.Fatalf("expected 6 doctor checks, got %d: %+v", len(report.Checks), report.Checks)
	}
	gotByID := make(map[string]doctorCheck, len(report.Checks))
	for _, c := range report.Checks {
		gotByID[c.ID] = c
	}

	wantFail := make(map[string]bool)
	switch {
	case isSupportedDoctorHost():
		if code != exitOK || !report.OK {
			t.Fatalf("supported host: doctor code=%d ok=%v, want exitOK/true\nstdout=%s\nstderr=%s", code, report.OK, out.String(), errBuf.String())
		}
	case runtime.GOOS == "darwin":
		wantFail["runtime"] = true
		if code != exitError || report.OK {
			t.Fatalf("unsupported darwin host: doctor code=%d ok=%v, want exitError/false\nstdout=%s\nstderr=%s", code, report.OK, out.String(), errBuf.String())
		}
	default:
		wantFail["runtime"] = true
		wantFail["seatbelt"] = true
		if code != exitError || report.OK {
			t.Fatalf("non-darwin host: doctor code=%d ok=%v, want exitError/false\nstdout=%s\nstderr=%s", code, report.OK, out.String(), errBuf.String())
		}
	}

	for _, id := range []string{"runtime", "seatbelt", "storage", "engine", "mcp", "lock"} {
		chk, ok := gotByID[id]
		if !ok {
			t.Fatalf("missing doctor check %q in %+v", id, report.Checks)
		}
		wantStatus := "pass"
		if wantFail[id] {
			wantStatus = "fail"
		}
		if chk.Status != wantStatus {
			t.Errorf("check %q status = %q, want %q (summary=%q)", id, chk.Status, wantStatus, chk.Summary)
		}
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
