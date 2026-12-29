package loop

import (
	"context"
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

// usageEngine emits a single final chunk carrying explicit token usage.
type usageEngine struct {
	promptTokens     int
	completionTokens int
}

func (e *usageEngine) Info(_ context.Context) (engine.EngineInfo, error) {
	return engine.EngineInfo{ModelLoaded: true, ModelName: "test-model", ContextBudget: 32768}, nil
}

func (e *usageEngine) StreamChat(_ context.Context, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
	return onChunk(engine.ChatChunk{
		TextDelta:    "done",
		FinishReason: "stop",
		Usage: &engine.ChatUsage{
			PromptTokens:     e.promptTokens,
			CompletionTokens: e.completionTokens,
			TotalTokens:      e.promptTokens + e.completionTokens,
		},
	})
}

func (e *usageEngine) Compact(_ context.Context, _ engine.CompactRequest) (engine.CompactResponse, error) {
	return engine.CompactResponse{FallbackUsed: true}, nil
}

func TestAutomationTurnTokenDeltaCap(t *testing.T) {
	t.Parallel()
	mgr, st, _, sess := newWhiteboxHarness(t, &usageEngine{promptTokens: 500, completionTokens: 50})
	modelID := "test-model"
	autoSess, err := st.CreateSession(t.Context(), store.Session{
		Title:         "Auto Budget",
		Origin:        store.SessionOriginAutomation,
		WorkspacePath: sess.WorkspacePath,
		ApprovalMode:  config.ModeSandboxAuto,
		ModelID:       &modelID,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	// Pre-existing cumulative tokens must not count toward the delta cap:
	// session already carries 10,000 input tokens before the turn starts.
	if err := st.UpdateSessionTokens(t.Context(), autoSess.ID, 10000, 0, 0, 10000); err != nil {
		t.Fatalf("UpdateSessionTokens: %v", err)
	}

	resCh, err := mgr.StartAutomationTurn(t.Context(), AutomationTurnRequest{
		SessionID:    autoSess.ID,
		Prompt:       "Run check",
		MaxSteps:     5,
		MaxTokensIn:  100, // this turn's delta is 500 -> must abort
		MaxTokensOut: 1000,
	})
	if err != nil {
		t.Fatalf("StartAutomationTurn: %v", err)
	}
	select {
	case res := <-resCh:
		if res.ErrorCode != "TOKEN_BUDGET_EXCEEDED" {
			t.Fatalf("expected TOKEN_BUDGET_EXCEEDED, got %+v", res)
		}
		if res.Status != store.SessionError {
			t.Fatalf("expected SessionError, got %s", res.Status)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for automation turn")
	}

	// A generous cap on a fresh session lets the same usage complete.
	autoSess2, err := st.CreateSession(t.Context(), store.Session{
		Title:         "Auto Budget OK",
		Origin:        store.SessionOriginAutomation,
		WorkspacePath: sess.WorkspacePath,
		ApprovalMode:  config.ModeSandboxAuto,
		ModelID:       &modelID,
	})
	if err != nil {
		t.Fatalf("CreateSession 2: %v", err)
	}
	resCh, err = mgr.StartAutomationTurn(t.Context(), AutomationTurnRequest{
		SessionID:    autoSess2.ID,
		Prompt:       "Run check",
		MaxSteps:     5,
		MaxTokensIn:  1000,
		MaxTokensOut: 1000,
	})
	if err != nil {
		t.Fatalf("StartAutomationTurn 2: %v", err)
	}
	select {
	case res := <-resCh:
		if res.Status != store.SessionIdle || res.ErrorCode != "" {
			t.Fatalf("generous cap should complete, got %+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for second automation turn")
	}
}
