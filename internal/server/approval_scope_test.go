package server_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

// TestResolveApprovalRejectsInvalidScope verifies the route validates the
// optional scope field before touching the loop.
func TestResolveApprovalRejectsInvalidScope(t *testing.T) {
	t.Parallel()

	env := newServerTestEnv(t, 4)
	resp := env.doReq(t, http.MethodPost, "/v1/agent/approvals/ap_missing", `{"decision":"approve_session","scope":"bogus"}`, nil)
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	errObj, _ := body["error"].(map[string]any)
	if errObj["code"] != "INVALID_REQUEST" {
		t.Fatalf("error.code = %v, want INVALID_REQUEST", errObj["code"])
	}
}

// TestSessionAllowRulesListIncludesScopeLevel verifies the list endpoint
// surfaces the persisted scope_level for each rule.
func TestSessionAllowRulesListIncludesScopeLevel(t *testing.T) {
	t.Parallel()

	env := newServerTestEnv(t, 4)
	sess, err := env.st.CreateSession(t.Context(), store.Session{Title: "rules", ApprovalMode: config.ModeAsk})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := env.st.AddSessionAllowRule(t.Context(), store.SessionAllowRule{
		ID: "rule_sub", SessionID: sess.ID, ToolName: "run_shell", Pattern: "git push", ScopeLevel: store.ScopeSubcommand,
	}); err != nil {
		t.Fatalf("AddSessionAllowRule: %v", err)
	}

	resp := env.doReq(t, http.MethodGet, "/v1/agent/sessions/"+sess.ID+"/allow-rules", "", nil)
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var body struct {
		Rules []map[string]any `json:"rules"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode list body: %v", err)
	}
	if len(body.Rules) != 1 {
		t.Fatalf("rules = %+v, want 1", body.Rules)
	}
	if body.Rules[0]["scope_level"] != "subcommand" {
		t.Fatalf("scope_level = %v, want subcommand", body.Rules[0]["scope_level"])
	}
}

func TestResolveApprovalRejectsInvalidPersist(t *testing.T) {
	t.Parallel()

	env := newServerTestEnv(t, 4)
	resp := env.doReq(t, http.MethodPost, "/v1/agent/approvals/ap_missing", `{"decision":"approve_session","persist":"global"}`, nil)
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", resp.StatusCode)
	}
}

func TestWorkspaceAllowRulesListAndDelete(t *testing.T) {
	t.Parallel()

	env := newServerTestEnv(t, 4)
	repoA := t.TempDir()
	sess, err := env.st.CreateSession(t.Context(), store.Session{Title: "ws-rules", WorkspacePath: repoA, ApprovalMode: config.ModeAsk})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := env.st.AddWorkspaceAllowRule(t.Context(), store.WorkspaceAllowRule{
		ID: "ws_rule_1", WorkspacePath: repoA, ToolName: "run_shell", Pattern: "git push", ScopeLevel: store.ScopeSubcommand,
	}); err != nil {
		t.Fatalf("AddWorkspaceAllowRule: %v", err)
	}

	resp := env.doReq(t, http.MethodGet, "/v1/agent/sessions/"+sess.ID+"/workspace-allow-rules", "", nil)
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", resp.StatusCode)
	}
	var body struct {
		WorkspacePath string           `json:"workspace_path"`
		Rules         []map[string]any `json:"rules"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode list body: %v", err)
	}
	if len(body.Rules) != 1 || body.Rules[0]["id"] != "ws_rule_1" || body.Rules[0]["scope_level"] != "subcommand" {
		t.Fatalf("rules = %+v, want single ws_rule_1 subcommand rule", body.Rules)
	}

	delResp := env.doReq(t, http.MethodDelete, "/v1/agent/sessions/"+sess.ID+"/workspace-allow-rules/ws_rule_1", "", nil)
	defer func() { _ = delResp.Body.Close() }()
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE status = %d, want 200", delResp.StatusCode)
	}

	missResp := env.doReq(t, http.MethodDelete, "/v1/agent/sessions/"+sess.ID+"/workspace-allow-rules/ws_rule_1", "", nil)
	defer func() { _ = missResp.Body.Close() }()
	if missResp.StatusCode != http.StatusNotFound {
		t.Fatalf("second DELETE status = %d, want 404", missResp.StatusCode)
	}
}
