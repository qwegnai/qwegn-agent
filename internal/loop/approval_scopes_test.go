package loop_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

// TestResolveApprovalPersistsScopeLevels verifies approve_session with an
// explicit scope persists the matching session_allow_rules row: subcommand
// scope generalizes to sibling invocations, the default persists the exact
// canonical pattern, and unknown scopes are rejected.
func TestResolveApprovalPersistsScopeLevels(t *testing.T) {
	t.Parallel()

	eng := &fakeEngine{chatHandler: func(_ context.Context, _ int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
		return onChunk(engine.ChatChunk{TextDelta: "done", FinishReason: "stop"})
	}}
	h := newTestHarness(t, eng, config.ModeAsk)

	seedApproval := func(args string) string {
		t.Helper()
		msg, err := h.st.AppendMessage(t.Context(), store.Message{SessionID: h.sess.ID, Role: store.RoleAssistant}, nil)
		if err != nil {
			t.Fatalf("AppendMessage: %v", err)
		}
		tr, err := h.st.CreateToolRun(t.Context(), store.ToolRun{
			SessionID: h.sess.ID, MessageID: msg.ID, ToolCallID: store.NewID(),
			ToolName: "run_shell", ArgsJSON: args, Status: store.ToolRunSucceeded,
		})
		if err != nil {
			t.Fatalf("CreateToolRun: %v", err)
		}
		now := time.Now().UTC()
		ap, err := h.st.CreateApproval(t.Context(), store.Approval{
			SessionID: h.sess.ID, ToolRunID: tr.ID, Decision: store.ApprovalPending,
			ExpiresAt: now.Add(time.Minute),
		})
		if err != nil {
			t.Fatalf("CreateApproval: %v", err)
		}
		return ap.ID
	}

	// 1. Subcommand scope persists the generalized pattern.
	id1 := seedApproval(`{"command":"git push origin main"}`)
	if _, err := h.mgr.ResolveApproval(t.Context(), id1, store.ApprovalApprovedSession, store.ScopeSubcommand, ""); err != nil {
		t.Fatalf("ResolveApproval subcommand: %v", err)
	}
	rules, err := h.st.ListSessionAllowRules(t.Context(), h.sess.ID)
	if err != nil {
		t.Fatalf("ListSessionAllowRules: %v", err)
	}
	if len(rules) != 1 || rules[0].Pattern != "git push" || rules[0].ScopeLevel != store.ScopeSubcommand {
		t.Fatalf("rules after subcommand approve = %+v, want single subcommand rule git push", rules)
	}

	// 2. Default scope persists the exact canonical pattern.
	id2 := seedApproval(`{"command":"git status"}`)
	if _, err := h.mgr.ResolveApproval(t.Context(), id2, store.ApprovalApprovedSession, "", ""); err != nil {
		t.Fatalf("ResolveApproval exact: %v", err)
	}
	rules, err = h.st.ListSessionAllowRules(t.Context(), h.sess.ID)
	if err != nil {
		t.Fatalf("ListSessionAllowRules: %v", err)
	}
	var foundExact bool
	for _, r := range rules {
		if r.Pattern == "git status" && r.ScopeLevel == store.ScopeExact {
			foundExact = true
		}
	}
	if !foundExact {
		t.Fatalf("rules = %+v, want an exact git status rule", rules)
	}

	// 3. Unknown scope is rejected before any state change.
	id3 := seedApproval(`{"command":"git log -1"}`)
	if _, err := h.mgr.ResolveApproval(t.Context(), id3, store.ApprovalApprovedSession, "bogus", ""); !errors.Is(err, loop.ErrInvalidTurnInput) {
		t.Fatalf("ResolveApproval bogus scope err = %v, want ErrInvalidTurnInput", err)
	}

	// 4. Subcommand scope on a command without one is rejected (fail closed).
	id4 := seedApproval(`{"command":"git"}`)
	if _, err := h.mgr.ResolveApproval(t.Context(), id4, store.ApprovalApprovedSession, store.ScopeSubcommand, ""); !errors.Is(err, loop.ErrApproveSessionNotAllowed) {
		t.Fatalf("ResolveApproval subcommand without scope err = %v, want ErrApproveSessionNotAllowed", err)
	}
}

// TestPriorApprovalsAndCompoundScopes verifies repeat-approval counting
// surfaces on SessionSnapshot/ApprovalDTO after approved_once decisions, and
// compound-simple commands persist either the exact chain or single mutating
// subcommand rule.
func TestPriorApprovalsAndCompoundScopes(t *testing.T) {
	t.Parallel()

	eng := &fakeEngine{chatHandler: func(_ context.Context, _ int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
		return onChunk(engine.ChatChunk{TextDelta: "done", FinishReason: "stop"})
	}}
	h := newTestHarness(t, eng, config.ModeAsk)

	seedApproval := func(args string) string {
		t.Helper()
		msg, err := h.st.AppendMessage(t.Context(), store.Message{SessionID: h.sess.ID, Role: store.RoleAssistant}, nil)
		if err != nil {
			t.Fatalf("AppendMessage: %v", err)
		}
		tr, err := h.st.CreateToolRun(t.Context(), store.ToolRun{
			SessionID: h.sess.ID, MessageID: msg.ID, ToolCallID: store.NewID(),
			ToolName: "run_shell", ArgsJSON: args, Status: store.ToolRunSucceeded,
		})
		if err != nil {
			t.Fatalf("CreateToolRun: %v", err)
		}
		now := time.Now().UTC()
		ap, err := h.st.CreateApproval(t.Context(), store.Approval{
			SessionID: h.sess.ID, ToolRunID: tr.ID, Decision: store.ApprovalPending,
			ExpiresAt: now.Add(time.Minute),
		})
		if err != nil {
			t.Fatalf("CreateApproval: %v", err)
		}
		return ap.ID
	}

	// Two prior approved_once decisions for the same command.
	for range 2 {
		id := seedApproval(`{"command":"git commit -m fix"}`)
		if _, err := h.mgr.ResolveApproval(t.Context(), id, store.ApprovalApprovedOnce, "", ""); err != nil {
			t.Fatalf("ResolveApproval once: %v", err)
		}
	}
	pendingID := seedApproval(`{"command":"git commit -m fix"}`)
	snap, err := h.mgr.SessionSnapshot(t.Context(), h.sess.ID)
	if err != nil {
		t.Fatalf("SessionSnapshot: %v", err)
	}
	var found *store.ApprovalView
	for i := range snap.PendingApprovals {
		if snap.PendingApprovals[i].ID == pendingID {
			found = &snap.PendingApprovals[i]
		}
	}
	if found == nil || found.PriorApprovals != 2 {
		t.Fatalf("pending approval PriorApprovals = %+v, want 2", found)
	}
	if dto := loop.ToApprovalDTO(*found); dto.PriorApprovals != 2 {
		t.Fatalf("DTO PriorApprovals = %d, want 2", dto.PriorApprovals)
	}

	// Compound-simple exact persistence.
	compExactID := seedApproval(`{"command":"make ci && git push origin main"}`)
	if _, err := h.mgr.ResolveApproval(t.Context(), compExactID, store.ApprovalApprovedSession, "", ""); err != nil {
		t.Fatalf("ResolveApproval compound exact: %v", err)
	}
	// Compound-simple subcommand persistence (single mutating subcommand).
	compSubID := seedApproval(`{"command":"git status && git push origin main"}`)
	if _, err := h.mgr.ResolveApproval(t.Context(), compSubID, store.ApprovalApprovedSession, store.ScopeSubcommand, ""); err != nil {
		t.Fatalf("ResolveApproval compound subcommand: %v", err)
	}

	rules, err := h.st.ListSessionAllowRules(t.Context(), h.sess.ID)
	if err != nil {
		t.Fatalf("ListSessionAllowRules: %v", err)
	}
	var hasExact, hasSub bool
	for _, r := range rules {
		if r.Pattern == "make ci && git push origin main" && r.ScopeLevel == store.ScopeExact {
			hasExact = true
		}
		if r.Pattern == "git push" && r.ScopeLevel == store.ScopeSubcommand {
			hasSub = true
		}
	}
	if !hasExact || !hasSub {
		t.Fatalf("rules = %+v, want exact compound and subcommand git push", rules)
	}
}

func TestWorkspacePersistGrantSurvivesNewSessionAndSkipsAutomation(t *testing.T) {
	t.Parallel()

	eng := &fakeEngine{chatHandler: func(_ context.Context, _ int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
		return onChunk(engine.ChatChunk{TextDelta: "done", FinishReason: "stop"})
	}}
	h := newTestHarness(t, eng, config.ModeAsk)
	repoA := h.sess.WorkspacePath
	repoB := t.TempDir()

	seedApproval := func(sessionID, args string) string {
		t.Helper()
		msg, err := h.st.AppendMessage(t.Context(), store.Message{SessionID: sessionID, Role: store.RoleAssistant}, nil)
		if err != nil {
			t.Fatalf("AppendMessage: %v", err)
		}
		tr, err := h.st.CreateToolRun(t.Context(), store.ToolRun{
			SessionID: sessionID, MessageID: msg.ID, ToolCallID: store.NewID(),
			ToolName: "run_shell", ArgsJSON: args, Status: store.ToolRunSucceeded,
		})
		if err != nil {
			t.Fatalf("CreateToolRun: %v", err)
		}
		ap, err := h.st.CreateApproval(t.Context(), store.Approval{
			SessionID: sessionID, ToolRunID: tr.ID, Decision: store.ApprovalPending,
			ExpiresAt: time.Now().UTC().Add(time.Minute),
		})
		if err != nil {
			t.Fatalf("CreateApproval: %v", err)
		}
		return ap.ID
	}

	// Unknown persist rejected.
	badID := seedApproval(h.sess.ID, `{"command":"git push origin main"}`)
	if _, err := h.mgr.ResolveApproval(t.Context(), badID, store.ApprovalApprovedSession, store.ScopeSubcommand, "global"); !errors.Is(err, loop.ErrInvalidTurnInput) {
		t.Fatalf("invalid persist err = %v, want ErrInvalidTurnInput", err)
	}

	// Automation session rejects persist=workspace.
	autoSess, err := h.st.CreateSession(t.Context(), store.Session{
		Title: "auto", WorkspacePath: repoA, ApprovalMode: config.ModeAsk, Origin: store.SessionOriginAutomation,
	})
	if err != nil {
		t.Fatalf("CreateSession auto: %v", err)
	}
	autoApID := seedApproval(autoSess.ID, `{"command":"git push origin main"}`)
	if _, err := h.mgr.ResolveApproval(t.Context(), autoApID, store.ApprovalApprovedSession, store.ScopeSubcommand, store.PersistWorkspace); !errors.Is(err, loop.ErrInvalidTurnInput) {
		t.Fatalf("automation persist=workspace err = %v, want ErrInvalidTurnInput", err)
	}

	// Interactive session saves both session and workspace rule.
	apID := seedApproval(h.sess.ID, `{"command":"git push origin main"}`)
	if _, err := h.mgr.ResolveApproval(t.Context(), apID, store.ApprovalApprovedSession, store.ScopeSubcommand, store.PersistWorkspace); err != nil {
		t.Fatalf("ResolveApproval persist=workspace: %v", err)
	}
	wsRulesA, err := h.st.ListWorkspaceAllowRules(t.Context(), repoA)
	if err != nil || len(wsRulesA) != 1 || wsRulesA[0].Pattern != "git push" || wsRulesA[0].ScopeLevel != store.ScopeSubcommand {
		t.Fatalf("repoA workspace rules = (%+v, %v), want single subcommand git push", wsRulesA, err)
	}
	if wsRulesB, err := h.st.ListWorkspaceAllowRules(t.Context(), repoB); err != nil || len(wsRulesB) != 0 {
		t.Fatalf("repoB workspace rules = (%+v, %v), want empty", wsRulesB, err)
	}

	// A brand-new session on repoA auto-allows `git push origin feat` without prompting.
	var stepCount int
	eng2 := &fakeEngine{chatHandler: func(_ context.Context, _ int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
		stepCount++
		if stepCount == 1 {
			return onChunk(engine.ChatChunk{
				ToolCallDeltas: []engine.ToolCallDelta{{
					Index: 0, ID: "call_push", Type: "function",
					Function: engine.ToolCallFunction{Name: "run_shell", Arguments: `{"command":"git push origin feat"}`},
				}},
				FinishReason: "tool_calls",
			})
		}
		return onChunk(engine.ChatChunk{TextDelta: "pushed", FinishReason: "stop"})
	}}
	h2 := newTestHarness(t, eng2, config.ModeAsk)
	// Point h2's new session to repoA and copy the workspace rule into h2's isolated store.
	if err := h2.st.AddWorkspaceAllowRule(t.Context(), store.WorkspaceAllowRule{
		WorkspacePath: h2.sess.WorkspacePath, ToolName: "run_shell", Pattern: "git push", ScopeLevel: store.ScopeSubcommand,
	}); err != nil {
		t.Fatalf("seed h2 workspace rule: %v", err)
	}
	if _, err := h2.mgr.StartTurn(t.Context(), h2.sess.ID, loop.TurnRequest{Content: "push"}); err != nil {
		t.Fatalf("StartTurn h2: %v", err)
	}
	waitForSessionStatus(t, h2.st, h2.sess.ID, store.SessionIdle)
	snap, err := h2.mgr.SessionSnapshot(t.Context(), h2.sess.ID)
	if err != nil {
		t.Fatalf("SessionSnapshot h2: %v", err)
	}
	if len(snap.PendingApprovals) != 0 {
		t.Fatalf("expected workspace rule to auto-allow without pending approvals, got %+v", snap.PendingApprovals)
	}
	if len(snap.ToolRuns) == 0 || snap.ToolRuns[0].Status == store.ToolRunPendingApproval || snap.ToolRuns[0].Status == store.ToolRunDenied {
		t.Fatalf("expected tool run to proceed past approval gate, got %+v", snap.ToolRuns)
	}
}
