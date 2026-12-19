package server_test

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

// writeLockedSettings rewrites settings.json on disk with a mutated locked block;
// config.Manager.Get() auto-reloads when the file stat changes.
func writeLockedSettings(t *testing.T, env *serverTestEnv, mutate func(map[string]any)) {
	t.Helper()
	current := env.cfg.Get()
	raw, err := json.Marshal(map[string]any{
		"version":   current.Version,
		"ergonomic": current.Ergonomic,
		"locked":    current.Locked,
	})
	if err != nil {
		t.Fatalf("marshal settings: %v", err)
	}
	var disk map[string]any
	if err := json.Unmarshal(raw, &disk); err != nil {
		t.Fatalf("unmarshal settings: %v", err)
	}
	locked, _ := disk["locked"].(map[string]any)
	if locked == nil {
		t.Fatal("settings.json missing locked block")
	}
	mutate(locked)
	encoded, err := json.MarshalIndent(disk, "", "  ")
	if err != nil {
		t.Fatalf("marshal settings: %v", err)
	}
	if err := os.WriteFile(env.cfg.Path(), append(encoded, '\n'), 0o600); err != nil {
		t.Fatalf("write settings.json: %v", err)
	}
}

func TestHostModeExecutionScopeSessionValidation(t *testing.T) {
	t.Parallel()

	env := newServerTestEnv(t, 4)
	sess, err := env.st.CreateSession(t.Context(), store.Session{
		Title:         "Host Scope Test",
		WorkspacePath: env.wsDir,
		ApprovalMode:  config.ModeSandboxAuto,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	patchPath := "/v1/agent/sessions/" + sess.ID

	// Unknown execution_scope values fail closed with 400.
	badResp := env.doReq(t, http.MethodPatch, patchPath, `{"params":{"execution_scope":"turbo"}}`, nil)
	rawBad, _ := io.ReadAll(badResp.Body)
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid execution_scope status = %d, want 400; body=%s", badResp.StatusCode, rawBad)
	}

	// Host Mode is allowed with the disk opt-in and a loaded Decision Model.
	okResp := env.doReq(t, http.MethodPatch, patchPath, `{"params":{"execution_scope":"host"}}`, nil)
	rawOK, _ := io.ReadAll(okResp.Body)
	_ = okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("host scope status = %d, want 200; body=%s", okResp.StatusCode, rawOK)
	}
	var okBody struct {
		Session struct {
			Params map[string]any `json:"params"`
		} `json:"session"`
	}
	if err := json.Unmarshal(rawOK, &okBody); err != nil {
		t.Fatalf("decode PATCH response: %v", err)
	}
	if scope, _ := okBody.Session.Params["execution_scope"].(string); scope != "host" {
		t.Fatalf("params.execution_scope = %v, want host", okBody.Session.Params["execution_scope"])
	}

	// Disk-locked Host Mode is rejected with 403 HOST_SCOPE_LOCKED.
	writeLockedSettings(t, env, func(locked map[string]any) { locked["allow_unsandboxed_exec"] = false })
	lockedResp := env.doReq(t, http.MethodPatch, patchPath, `{"params":{"execution_scope":"host"}}`, nil)
	rawLocked, _ := io.ReadAll(lockedResp.Body)
	_ = lockedResp.Body.Close()
	if lockedResp.StatusCode != http.StatusForbidden {
		t.Fatalf("disk-locked host scope status = %d, want 403; body=%s", lockedResp.StatusCode, rawLocked)
	}
	var lockedBody map[string]any
	_ = json.Unmarshal(rawLocked, &lockedBody)
	errObj, _ := lockedBody["error"].(map[string]any)
	if code, _ := errObj["code"].(string); code != config.ErrCodeHostScopeLocked {
		t.Fatalf("error.code = %v, want %s", errObj["code"], config.ErrCodeHostScopeLocked)
	}

	// Sandbox scope stays allowed while Host Mode is disk-locked.
	sandboxResp := env.doReq(t, http.MethodPatch, patchPath, `{"params":{"execution_scope":"sandbox"}}`, nil)
	rawSandbox, _ := io.ReadAll(sandboxResp.Body)
	_ = sandboxResp.Body.Close()
	if sandboxResp.StatusCode != http.StatusOK {
		t.Fatalf("sandbox scope status = %d, want 200; body=%s", sandboxResp.StatusCode, rawSandbox)
	}
}

func TestHostModeAdditionalRootsValidation(t *testing.T) {
	t.Parallel()

	env := newServerTestEnv(t, 4)
	sess, err := env.st.CreateSession(t.Context(), store.Session{
		Title:         "Attached Roots Test",
		WorkspacePath: env.wsDir,
		ApprovalMode:  config.ModeSandboxAuto,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	patchPath := "/v1/agent/sessions/" + sess.ID

	extraDir := filepath.Join(t.TempDir(), "extra")
	if err := os.MkdirAll(extraDir, 0o700); err != nil {
		t.Fatalf("mkdir extra: %v", err)
	}

	okResp := env.doReq(t, http.MethodPatch, patchPath,
		`{"params":{"additional_roots":["`+filepath.ToSlash(extraDir)+`"]}}`, nil)
	rawOK, _ := io.ReadAll(okResp.Body)
	_ = okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("attach folder status = %d, want 200; body=%s", okResp.StatusCode, rawOK)
	}
	var okBody struct {
		Session struct {
			Params map[string]any `json:"params"`
		} `json:"session"`
	}
	if err := json.Unmarshal(rawOK, &okBody); err != nil {
		t.Fatalf("decode PATCH response: %v", err)
	}
	roots, _ := okBody.Session.Params["additional_roots"].([]any)
	if len(roots) != 1 {
		t.Fatalf("additional_roots = %v, want 1 entry", okBody.Session.Params["additional_roots"])
	}

	// A nonexistent folder is rejected with 400 EXTERNAL_PATH_DENIED.
	missing := filepath.Join(t.TempDir(), "missing")
	badResp := env.doReq(t, http.MethodPatch, patchPath,
		`{"params":{"additional_roots":["`+filepath.ToSlash(missing)+`"]}}`, nil)
	rawBad, _ := io.ReadAll(badResp.Body)
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing folder status = %d, want 400; body=%s", badResp.StatusCode, rawBad)
	}
	var badBody map[string]any
	_ = json.Unmarshal(rawBad, &badBody)
	errObj, _ := badBody["error"].(map[string]any)
	if code, _ := errObj["code"].(string); code != config.ErrCodeExternalPathDenied {
		t.Fatalf("error.code = %v, want %s", errObj["code"], config.ErrCodeExternalPathDenied)
	}
}
