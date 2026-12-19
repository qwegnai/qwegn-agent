package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/mcp"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

type stubPlanStore struct {
	plans map[string]store.SessionPlan
}

func (s *stubPlanStore) UpsertSessionPlan(_ context.Context, plan store.SessionPlan) (store.SessionPlan, error) {
	if s.plans == nil {
		s.plans = make(map[string]store.SessionPlan)
	}
	s.plans[plan.SessionID] = plan
	return plan, nil
}

func (s *stubPlanStore) GetSessionPlan(_ context.Context, sessionID string) (store.SessionPlan, bool, error) {
	p, ok := s.plans[sessionID]
	return p, ok, nil
}

type stubMCPSearcher struct {
	tools []mcp.CatalogTool
}

func (s *stubMCPSearcher) SearchTools(_ context.Context, query, serverFilter string, limit int) []mcp.CatalogTool {
	var out []mcp.CatalogTool
	for _, t := range s.tools {
		if serverFilter != "" && !strings.EqualFold(t.ServerName, serverFilter) {
			continue
		}
		if query == "" || strings.Contains(strings.ToLower(t.ToolName+" "+t.Description), strings.ToLower(query)) {
			out = append(out, t)
		}
		if len(out) >= limit {
			break
		}
	}
	return out
}

// End of stub helpers.

func TestUpdatePlanValidationPersistenceAndCallback(t *testing.T) {
	t.Parallel()

	plans := &stubPlanStore{}
	reg, err := NewRegistry(RegistryDeps{Plans: plans, Blobs: newMemBlobStore()})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	// Frozen 8-tool prefix must remain untouched.
	if len(reg.FrozenDefinitions()) != 8 {
		t.Fatalf("FrozenDefinitions len = %d, want 8", len(reg.FrozenDefinitions()))
	}

	var gotEvent store.SessionPlan
	env := ExecEnv{
		SessionID: "sess-1",
		OnPlanUpdated: func(p store.SessionPlan) {
			gotEvent = p
		},
	}

	res, err := reg.Execute(t.Context(), env, "update_plan", json.RawMessage(`{
		"title": "  Ship Plan  ",
		"items": [
			{"id": "1", "title": "Schema", "status": "done"},
			{"id": "2", "title": "Tools", "status": "in_progress", "note": "wiring"}
		]
	}`))
	if err != nil {
		t.Fatalf("update_plan Execute: %v", err)
	}
	if !strings.Contains(res.LLMExcerpt, `"done":1`) || !strings.Contains(res.LLMExcerpt, `"in_progress":1`) {
		t.Fatalf("unexpected update_plan excerpt: %s", res.LLMExcerpt)
	}
	if gotEvent.Title != "Ship Plan" || len(gotEvent.Items) != 2 {
		t.Fatalf("unexpected OnPlanUpdated payload: %+v", gotEvent)
	}
	saved, ok, _ := plans.GetSessionPlan(t.Context(), "sess-1")
	if !ok || saved.Title != "Ship Plan" {
		t.Fatalf("plan not persisted: ok=%v saved=%+v", ok, saved)
	}

	// Duplicate IDs and invalid status must fail with ErrInvalidArgs.
	for _, bad := range []string{
		`{"items":[{"id":"1","title":"A","status":"done"},{"id":"1","title":"B","status":"pending"}]}`,
		`{"items":[{"id":"1","title":"A","status":"unknown"}]}`,
		`{"items":[{"id":"","title":"A","status":"pending"}]}`,
	} {
		if _, err := reg.Execute(t.Context(), env, "update_plan", json.RawMessage(bad)); !errors.Is(err, ErrInvalidArgs) {
			t.Errorf("bad args %s expected ErrInvalidArgs, got %v", bad, err)
		}
	}
}

func TestAskUserToolValidationAndCallback(t *testing.T) {
	t.Parallel()

	reg, err := NewRegistry(RegistryDeps{Blobs: newMemBlobStore()})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	var seen AskUserRequest
	env := ExecEnv{
		SessionID: "sess-1",
		AskUser: func(_ context.Context, req AskUserRequest) (AskUserResponse, error) {
			seen = req
			return AskUserResponse{Answer: "Yes, proceed", SelectedOption: "Yes"}, nil
		},
	}

	res, err := reg.Execute(t.Context(), env, "ask_user", json.RawMessage(`{
		"question": "  Proceed with migration? ",
		"options": ["Yes", " ", "Yes", "No"],
		"allow_freeform": false
	}`))
	if err != nil {
		t.Fatalf("ask_user Execute: %v", err)
	}
	if seen.Question != "Proceed with migration?" || len(seen.Options) != 2 || seen.AllowFreeform {
		t.Fatalf("unexpected AskUserRequest: %+v", seen)
	}
	if !strings.Contains(res.LLMExcerpt, `"selected_option":"Yes"`) {
		t.Fatalf("unexpected ask_user excerpt: %s", res.LLMExcerpt)
	}

	// Missing options forces allow_freeform=true even if false was passed.
	_, err = reg.Execute(t.Context(), env, "ask_user", json.RawMessage(`{"question":"Notes?","allow_freeform":false}`))
	if err != nil {
		t.Fatalf("ask_user empty options: %v", err)
	}
	if !seen.AllowFreeform {
		t.Fatalf("expected AllowFreeform=true when options are empty")
	}

	if _, err := reg.Execute(t.Context(), env, "ask_user", json.RawMessage(`{"question":"   "}`)); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("expected ErrInvalidArgs for blank question, got %v", err)
	}

	// Recommended options are stably promoted to index 0 (A) without mutating option strings.
	_, err = reg.Execute(t.Context(), env, "ask_user", json.RawMessage(`{
		"question": "Which option?",
		"options": [
			"Skip (not recommended)",
			"Follow the recommended guide",
			"Run full suite (Recommended)",
			"Run unit tests"
		]
	}`))
	if err != nil {
		t.Fatalf("ask_user sort recommended: %v", err)
	}
	wantSorted := []string{
		"Run full suite (Recommended)",
		"Skip (not recommended)",
		"Follow the recommended guide",
		"Run unit tests",
	}
	if len(seen.Options) != len(wantSorted) {
		t.Fatalf("sorted options len = %d, want %d: %+v", len(seen.Options), len(wantSorted), seen.Options)
	}
	for i, want := range wantSorted {
		if seen.Options[i] != want {
			t.Errorf("seen.Options[%d] = %q, want %q", i, seen.Options[i], want)
		}
	}

	for _, tc := range []struct {
		opt  string
		want bool
	}{
		{"(Recommended) Safe default", true},
		{"Safe default (recommended, fastest)", true},
		{"[Recommended] Safe default", true},
		{"Safe default [recommended]", true},
		{"Recommended: Safe default", true},
		{"Recommended — Safe default", true},
		{"Recommended - Safe default", true},
		{"Skip (not recommended)", false},
		{"Not recommended: wipe", false},
		{"Follow the recommended guide", false},
		{"Recommended-action", false},
	} {
		if got := isRecommendedOption(tc.opt); got != tc.want {
			t.Errorf("isRecommendedOption(%q) = %v, want %v", tc.opt, got, tc.want)
		}
	}
}

func TestSearchMCPToolsAndRerankScreening(t *testing.T) {
	t.Parallel()

	searcher := &stubMCPSearcher{
		tools: []mcp.CatalogTool{
			{ServerName: "browser", ToolName: "navigate", Description: "Open a URL", Status: "connected"},
			{ServerName: "qwegn", ToolName: "qwg_decide", Description: "Decision scoring", Status: "connected"},
		},
	}
	reg, err := NewRegistry(RegistryDeps{
		Blobs:     newMemBlobStore(),
		MCPSearch: searcher,
		Screener:  fakeScreener{dropChunk0: true},
	})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	if !reg.HasMCPSearch() {
		t.Fatal("expected HasMCPSearch() == true")
	}

	out, err := reg.Execute(t.Context(), ExecEnv{UserGoal: "open web page"}, "search_mcp_tools", json.RawMessage(`{"query":"navigate"}`))
	if err != nil {
		t.Fatalf("search_mcp_tools Execute: %v", err)
	}
	if !out.InjectionScreened || !strings.Contains(out.LLMExcerpt, quarantinedMarker) {
		t.Fatalf("expected untrusted MCP catalog metadata to be screened by RerankScreen, got screened=%v excerpt=%s", out.InjectionScreened, out.LLMExcerpt)
	}

	// Verify unscreened raw search contains expected server_name & tool_name.
	regClean, err := NewRegistry(RegistryDeps{Blobs: newMemBlobStore(), MCPSearch: searcher})
	if err != nil {
		t.Fatalf("NewRegistry clean: %v", err)
	}
	outClean, err := regClean.Execute(t.Context(), ExecEnv{}, "search_mcp_tools", json.RawMessage(`{"server_name":"browser"}`))
	if err != nil {
		t.Fatalf("search_mcp_tools clean: %v", err)
	}
	if !strings.Contains(outClean.LLMExcerpt, `"tool_name":"navigate"`) || !strings.Contains(outClean.LLMExcerpt, `call_mcp_tool`) {
		t.Fatalf("unexpected clean search output: %s", outClean.LLMExcerpt)
	}
}

func TestAskUserLongOptionAndVaultDefaultWorkspaceNormalization(t *testing.T) {
	t.Parallel()
	longOpt := strings.Repeat("a", 250)
	var gotOpts []string
	env := ExecEnv{
		AskUser: func(_ context.Context, req AskUserRequest) (AskUserResponse, error) {
			gotOpts = req.Options
			return AskUserResponse{Answer: req.Options[0]}, nil
		},
	}
	rawArgs, _ := json.Marshal(map[string]any{"question": "Pick one", "options": []string{longOpt}})
	if _, err := executeAskUser(t.Context(), env, rawArgs); err != nil {
		t.Fatalf("expected 250-char ask_user option to pass (limit 400), got %v", err)
	}
	if len(gotOpts) != 1 || len(gotOpts[0]) != 250 {
		t.Fatalf("unexpected options forwarded: %+v", gotOpts)
	}

	ws := "/tmp/example-workspace"
	for _, raw := range []string{`{}`, `{"workspace_path":""}`, `{"workspace_path":"."}`, `{"workspace_path":"/"}`} {
		encoded, _, err := prepareCuratedMCPArgs("qwg_vault_query", ws, json.RawMessage(raw))
		if err != nil {
			t.Fatalf("prepareCuratedMCPArgs(%s): %v", raw, err)
		}
		var parsed map[string]any
		if err := json.Unmarshal(encoded, &parsed); err != nil {
			t.Fatalf("unmarshal normalized args: %v", err)
		}
		if parsed["workspace_path"] != ws {
			t.Fatalf("prepareCuratedMCPArgs(%s) workspace_path=%v, want %q", raw, parsed["workspace_path"], ws)
		}
	}
}
