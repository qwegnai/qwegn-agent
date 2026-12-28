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
	if _, err := h.mgr.ResolveApproval(t.Context(), id1, store.ApprovalApprovedSession, store.ScopeSubcommand); err != nil {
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
	if _, err := h.mgr.ResolveApproval(t.Context(), id2, store.ApprovalApprovedSession, ""); err != nil {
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
	if _, err := h.mgr.ResolveApproval(t.Context(), id3, store.ApprovalApprovedSession, "bogus"); !errors.Is(err, loop.ErrInvalidTurnInput) {
		t.Fatalf("ResolveApproval bogus scope err = %v, want ErrInvalidTurnInput", err)
	}

	// 4. Subcommand scope on a command without one is rejected (fail closed).
	id4 := seedApproval(`{"command":"git"}`)
	if _, err := h.mgr.ResolveApproval(t.Context(), id4, store.ApprovalApprovedSession, store.ScopeSubcommand); !errors.Is(err, loop.ErrApproveSessionNotAllowed) {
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
		if _, err := h.mgr.ResolveApproval(t.Context(), id, store.ApprovalApprovedOnce, ""); err != nil {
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
	if _, err := h.mgr.ResolveApproval(t.Context(), compExactID, store.ApprovalApprovedSession, ""); err != nil {
		t.Fatalf("ResolveApproval compound exact: %v", err)
	}
	// Compound-simple subcommand persistence (single mutating subcommand).
	compSubID := seedApproval(`{"command":"git status && git push origin main"}`)
	if _, err := h.mgr.ResolveApproval(t.Context(), compSubID, store.ApprovalApprovedSession, store.ScopeSubcommand); err != nil {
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
