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
