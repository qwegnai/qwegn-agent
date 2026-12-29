package policy

import (
	"context"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
)

func TestEvaluateSessionArtifactsModesAndDenyPrecedence(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	def := config.DefaultSettings("/tmp/settings.json")
	ev, err := NewEvaluator(stubSettings{s: def}, nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, mode := range []config.ApprovalMode{config.ModeReadOnly, config.ModeAsk, config.ModeSandboxAuto} {
		t.Run("allow_"+string(mode), func(t *testing.T) {
			t.Parallel()
			res, err := ev.Evaluate(ctx, EvalRequest{
				SessionID:   "s1",
				Mode:        mode,
				ToolName:    "edit_file",
				Mutating:    true,
				EditedPath:  "@artifacts/plan.md",
				TargetScope: config.VirtualArtifacts,
			})
			if err != nil || res.Decision != DecisionAllow {
				t.Fatalf("mode %s edit_file @artifacts = (%+v, %v), want Allow", mode, res, err)
			}
		})
	}

	// Workspace edit in read-only mode remains denied.
	res, err := ev.Evaluate(ctx, EvalRequest{
		SessionID:  "s1",
		Mode:       config.ModeReadOnly,
		ToolName:   "edit_file",
		Mutating:   true,
		EditedPath: "main.go",
	})
	if err != nil || res.Decision != DecisionDeny {
		t.Fatalf("read-only workspace edit = (%+v, %v), want Deny", res, err)
	}

	// Explicit disk deny rule still wins over @artifacts convenience allow.
	denied := def
	denied.Locked.ToolRules.Deny = []string{"edit_file:@artifacts/*"}
	evDeny, err := NewEvaluator(stubSettings{s: denied}, nil)
	if err != nil {
		t.Fatal(err)
	}
	resDeny, err := evDeny.Evaluate(ctx, EvalRequest{
		SessionID:   "s1",
		Mode:        config.ModeReadOnly,
		ToolName:    "edit_file",
		Mutating:    true,
		EditedPath:  "@artifacts/plan.md",
		TargetScope: config.VirtualArtifacts,
	})
	if err != nil || resDeny.Decision != DecisionDeny {
		t.Fatalf("deny rule must override artifact allow, got (%+v, %v)", resDeny, err)
	}

	// EvaluateBatch parity: allow in ModeReadOnly, deny when matching deny rule.
	batchReqs := []EvalRequest{
		{SessionID: "s1", Mode: config.ModeReadOnly, ToolName: "edit_file", Mutating: true, EditedPath: "@artifacts/plan.md", TargetScope: config.VirtualArtifacts},
		{SessionID: "s1", Mode: config.ModeReadOnly, ToolName: "edit_file", Mutating: true, EditedPath: "main.go"},
	}
	batchAllow, err := ev.EvaluateBatch(ctx, batchReqs)
	if err != nil || len(batchAllow) != 2 || batchAllow[0].Decision != DecisionAllow || batchAllow[1].Decision != DecisionDeny {
		t.Fatalf("EvaluateBatch allow parity mismatch: (%+v, %v)", batchAllow, err)
	}
	batchDeny, err := evDeny.EvaluateBatch(ctx, batchReqs[:1])
	if err != nil || len(batchDeny) != 1 || batchDeny[0].Decision != DecisionDeny {
		t.Fatalf("EvaluateBatch deny parity mismatch: (%+v, %v)", batchDeny, err)
	}
}
