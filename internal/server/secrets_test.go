package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/vault"
)

type vaultTestLoop struct {
	LoopController
}

func (vaultTestLoop) ResolveSecretRequest(_ context.Context, _, _ string, _ loop.SecretRequestResolution) (store.SecretRequest, error) {
	return store.SecretRequest{}, store.ErrNotFound
}

func newSecretsTestServer(t *testing.T) (*Server, *store.Store, *vault.Manager, string, *bytes.Buffer) {
	t.Helper()
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	st, err := store.Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfgMgr, err := config.NewManager(dataDir)
	if err != nil {
		t.Fatalf("config.NewManager: %v", err)
	}
	kp := vault.NewKeyProvider(dataDir, vault.WithFileKeyOnly(true))
	vm, err := vault.NewManager(ctx, st, kp)
	if err != nil {
		t.Fatalf("vault.NewManager: %v", err)
	}
	t.Cleanup(func() { _ = vm.Close() })
	var logBuf bytes.Buffer
	const token = "test-vault-api-token"
	srv, err := New(Deps{
		Listen:   ListenConfig{Mode: ListenLoopbackTCP, Address: "127.0.0.1:0", AuthToken: token},
		Loop:     vaultTestLoop{},
		Store:    st,
		Vault:    vm,
		Settings: cfgMgr,
		DataDir:  dataDir,
		Logger:   NewRedactedLogger(&logBuf, -4, nil),
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	return srv, st, vm, token, &logBuf
}

func doVaultReq(t *testing.T, srv *Server, token, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var r io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		r = bytes.NewReader(raw)
	}
	req := httptest.NewRequestWithContext(context.Background(), method, "http://127.0.0.1:8081"+path, r)
	req.RemoteAddr = "127.0.0.1:54321"
	req.Host = "127.0.0.1:8081"
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	srv.handler.ServeHTTP(rec, req)
	return rec
}

func TestSecretsWriteOnlyAPIAndNoStore(t *testing.T) {
	t.Parallel()
	srv, st, _, token, logBuf := newSecretsTestServer(t)
	ctx := context.Background()
	const secretVal = "ghp_TopSecretNeverEcho123456"

	// Reserved env key rejected.
	bad := doVaultReq(t, srv, token, http.MethodPost, "/v1/agent/secrets", map[string]any{
		"name": "PATH", "value": secretVal, "exposure_mode": "env", "allowed_bins": []string{"gh"},
	})
	if bad.Code != http.StatusBadRequest || !strings.Contains(bad.Body.String(), "SECRET_KEY_RESERVED") {
		t.Fatalf("expected 400 SECRET_KEY_RESERVED, got %d %s", bad.Code, bad.Body.String())
	}
	if bad.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", bad.Header().Get("Cache-Control"))
	}

	// Blind create returns 201 metadata only (never value).
	created := doVaultReq(t, srv, token, http.MethodPost, "/v1/agent/secrets", map[string]any{
		"name": "GH_API_TOK", "value": secretVal, "exposure_mode": "http", "allowed_hosts": []string{"api.github.com"},
	})
	if created.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d %s", created.Code, created.Body.String())
	}
	if strings.Contains(created.Body.String(), secretVal) {
		t.Fatal("secret value echoed on create")
	}
	var meta vault.SecretMetadata
	if err := json.Unmarshal(created.Body.Bytes(), &meta); err != nil {
		t.Fatalf("unmarshal meta: %v", err)
	}

	// Duplicate returns 409 SECRET_EXISTS.
	dup := doVaultReq(t, srv, token, http.MethodPost, "/v1/agent/secrets", map[string]any{
		"name": "GH_API_TOK", "value": secretVal, "exposure_mode": "http", "allowed_hosts": []string{"api.github.com"},
	})
	if dup.Code != http.StatusConflict || !strings.Contains(dup.Body.String(), "SECRET_EXISTS") {
		t.Fatalf("expected 409 SECRET_EXISTS, got %d %s", dup.Code, dup.Body.String())
	}

	// Rotate with identical value increments key_version and exposes NO unchanged oracle.
	rot := doVaultReq(t, srv, token, http.MethodPost, "/v1/agent/secrets/"+meta.ID+"/rotate", map[string]any{"value": secretVal})
	if rot.Code != http.StatusOK {
		t.Fatalf("rotate expected 200, got %d %s", rot.Code, rot.Body.String())
	}
	if strings.Contains(rot.Body.String(), "unchanged") || strings.Contains(rot.Body.String(), secretVal) {
		t.Fatalf("rotate leaked oracle or secret: %s", rot.Body.String())
	}

	// List returns metadata only.
	list := doVaultReq(t, srv, token, http.MethodGet, "/v1/agent/secrets", nil)
	if list.Code != http.StatusOK || list.Header().Get("Cache-Control") != "no-store" || strings.Contains(list.Body.String(), secretVal) {
		t.Fatalf("list failed or leaked: %d %q %s", list.Code, list.Header().Get("Cache-Control"), list.Body.String())
	}

	// Automation referencing GH_API_TOK gets auto-disabled when allowed_hosts widens.
	auto, err := st.CreateAutomation(ctx, store.Automation{
		Name:               "TestAuto",
		TriggerType:        store.TriggerInterval,
		TriggerConfigJSON:  `{"every":"10m"}`,
		Prompt:             "hi",
		PolicyMode:         config.ModeSandboxAuto,
		SecretBindingsJSON: `["GH_API_TOK"]`,
	}, &store.SchedulerJob{ScheduleSpec: "10m", Timezone: "UTC", MisfirePolicy: "skip", State: "paused"})
	if err != nil {
		t.Fatalf("CreateAutomation: %v", err)
	}
	if _, err := st.EnableAutomation(ctx, auto.ID, auto.SpecSHA256, nil); err != nil {
		t.Fatalf("EnableAutomation: %v", err)
	}
	patched := doVaultReq(t, srv, token, http.MethodPatch, "/v1/agent/secrets/"+meta.ID, map[string]any{
		"allowed_hosts": []string{"api.github.com", "uploads.github.com"},
	})
	if patched.Code != http.StatusOK || !strings.Contains(patched.Body.String(), auto.ID) {
		t.Fatalf("expected PATCH widening to disable automation %s, got %d %s", auto.ID, patched.Code, patched.Body.String())
	}

	// Audit log returns sanitized entries.
	aud := doVaultReq(t, srv, token, http.MethodGet, "/v1/agent/secrets/"+meta.ID+"/audit", nil)
	if aud.Code != http.StatusOK || strings.Contains(aud.Body.String(), secretVal) {
		t.Fatalf("audit failed or leaked: %d %s", aud.Code, aud.Body.String())
	}

	// Cross-session secret-request resolve returns 404.
	sr := doVaultReq(t, srv, token, http.MethodPost, "/v1/agent/sessions/s1/secret-requests/missing", map[string]any{"action": "deny"})
	if sr.Code != http.StatusNotFound || sr.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected 404 + no-store on secret-requests, got %d %q", sr.Code, sr.Header().Get("Cache-Control"))
	}

	// Delete returns 204.
	del := doVaultReq(t, srv, token, http.MethodDelete, "/v1/agent/secrets/"+meta.ID, nil)
	if del.Code != http.StatusNoContent {
		t.Fatalf("expected 204 on delete, got %d", del.Code)
	}

	// Logs must never contain the secret value.
	if strings.Contains(logBuf.String(), secretVal) {
		t.Fatal("secret value appeared in server logs")
	}
}
