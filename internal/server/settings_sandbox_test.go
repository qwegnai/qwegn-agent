package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/server"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/ui"
)

type toggleDecisionEngine struct {
	loaded atomic.Bool
}

func (f *toggleDecisionEngine) Info(_ context.Context) (engine.EngineInfo, error) {
	return engine.EngineInfo{Version: "1.9.0", ModelLoaded: true, ModelName: "test", ContextBudget: 32768}, nil
}

func (f *toggleDecisionEngine) DecisionStatus(_ context.Context) (engine.DecisionStatus, error) {
	return engine.DecisionStatus{Loaded: f.loaded.Load(), Status: "ok"}, nil
}

func (f *toggleDecisionEngine) EngineSettings(_ context.Context) (engine.EngineSettingsSnapshot, error) {
	return engine.EngineSettingsSnapshot{}, nil
}

func TestSettingsSandboxGateEnvMaskingAndAllowRules(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	st, err := store.Open(t.Context(), tmp)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfgMgr, err := config.NewManager(tmp)
	if err != nil {
		t.Fatalf("config.NewManager: %v", err)
	}
	eng := &toggleDecisionEngine{}
	hub := loop.NewEventHub(32)
	srv, err := server.New(server.Deps{
		Listen:   server.ListenConfig{Mode: server.ListenLoopbackTCP, Address: "127.0.0.1:0", AuthToken: testToken},
		Loop:     &fakeLoop{st: st, hub: hub},
		Store:    st,
		Settings: cfgMgr,
		Engine:   eng,
		MCPProbe: &fakeMCPHealth{},
		UI:       ui.Handler(),
		DataDir:  tmp,
		HomeDir:  tmp,
		Version:  "test",
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })

	env := &serverTestEnv{srv: srv, st: st, cfg: cfgMgr, wsDir: tmp, ts: ts}

	// Decision Model unloaded: disabling sandbox must return 409 DECISION_MODEL_REQUIRED.
	conflictResp := env.doReq(t, http.MethodPatch, "/v1/agent/settings", `{"sandbox_enabled":false}`, nil)
	var conflictBody map[string]any
	_ = json.NewDecoder(conflictResp.Body).Decode(&conflictBody)
	_ = conflictResp.Body.Close()
	if conflictResp.StatusCode != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body=%v", conflictResp.StatusCode, conflictBody)
	}
	errObj, _ := conflictBody["error"].(map[string]any)
	if errObj["code"] != "DECISION_MODEL_REQUIRED" {
		t.Fatalf("error.code = %v, want DECISION_MODEL_REQUIRED", errObj["code"])
	}

	// Locked new keys return 403 SETTING_LOCKED.
	lockedResp := env.doReq(t, http.MethodPatch, "/v1/agent/settings", `{"allow_unsandboxed_exec":false}`, nil)
	_ = lockedResp.Body.Close()
	if lockedResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on allow_unsandboxed_exec patch, got %d", lockedResp.StatusCode)
	}

	// Setting env var succeeds and GET/PATCH mask plaintext value.
	envResp := env.doReq(t, http.MethodPatch, "/v1/agent/settings", `{"shell_env_vars_set":{"MY_SECRET_KEY":"top-secret-value"}}`, nil)
	var envBody rawJSONBytes
	_ = json.NewDecoder(envResp.Body).Decode(&envBody)
	_ = envResp.Body.Close()
	if envResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 setting env var, got %d", envResp.StatusCode)
	}
	if strings.Contains(string(envBody), "top-secret-value") {
		t.Fatalf("PATCH response leaked plaintext env var value")
	}

	// Decision Model loaded: disabling sandbox succeeds.
	eng.loaded.Store(true)
	okResp := env.doReq(t, http.MethodPatch, "/v1/agent/settings", `{"sandbox_enabled":false}`, nil)
	_ = okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 disabling sandbox with loaded decision model, got %d", okResp.StatusCode)
	}

	// Session allow-rules list and revoke endpoints.
	sess, err := st.CreateSession(t.Context(), store.Session{Title: "rules", ApprovalMode: config.ModeAsk})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := st.AddSessionAllowRule(t.Context(), store.SessionAllowRule{ID: "rule_1", SessionID: sess.ID, ToolName: "run_shell", Pattern: "git status"}); err != nil {
		t.Fatalf("AddSessionAllowRule: %v", err)
	}
	listResp := env.doReq(t, http.MethodGet, "/v1/agent/sessions/"+sess.ID+"/allow-rules", "", nil)
	var listBody map[string]any
	_ = json.NewDecoder(listResp.Body).Decode(&listBody)
	_ = listResp.Body.Close()
	rules, ok := listBody["rules"].([]any)
	if listResp.StatusCode != http.StatusOK || !ok || len(rules) != 1 {
		t.Fatalf("unexpected allow rules list: status=%d body=%v", listResp.StatusCode, listBody)
	}
	delResp := env.doReq(t, http.MethodDelete, "/v1/agent/sessions/"+sess.ID+"/allow-rules/rule_1", "", nil)
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 deleting allow rule, got %d", delResp.StatusCode)
	}
}

type rawJSONBytes []byte

func (b *rawJSONBytes) UnmarshalJSON(data []byte) error {
	*b = append((*b)[:0], data...)
	return nil
}
