package policy

import (
	"strings"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
)

func TestSubcommandAllowScopeDerivation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		cmd    string
		want   string
		wantOK bool
	}{
		{"git push origin main", "git push", true},
		{"git status", "git status", true},
		{"git --no-pager status", "git status", true},
		{"gh pr view 123", "gh pr view", true},
		{"gh pr merge 5", "gh pr merge", true},
		{"gh secret set FOO", "gh secret set", true},
		{"kubectl get pods -n prod", "kubectl get", true},
		{"kubectl delete pod web", "kubectl delete", true},
		{"go test ./...", "go test", true},
		{"make ci", "make ci", true},
		{"git push origin main && echo done", "", false}, // compound
		{"rm -rf /", "", false},                          // hard red-line
		{"git", "", false},                               // no positional subcommand
	}
	for _, tc := range cases {
		parsed, err := ParseShellCommand(tc.cmd)
		if err != nil {
			t.Fatalf("ParseShellCommand(%q): %v", tc.cmd, err)
		}
		got, ok := SubcommandAllowScope(parsed)
		if ok != tc.wantOK || got != tc.want {
			t.Errorf("SubcommandAllowScope(%q) = (%q, %v), want (%q, %v)", tc.cmd, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestMatchSubcommandAllow(t *testing.T) {
	t.Parallel()
	match := func(pattern, cmd string) string {
		parsed, err := ParseShellCommand(cmd)
		if err != nil {
			return ""
		}
		return MatchSubcommandAllow([]string{pattern}, parsed)
	}
	if got := match("git push", "git push origin main"); got != "git push" {
		t.Errorf("match(git push, git push origin main) = %q, want git push", got)
	}
	if got := match("git push", "git pull origin main"); got != "" {
		t.Errorf("match(git push, git pull origin main) = %q, want empty", got)
	}
	if got := match("gh pr view", "gh pr viewer 1"); got != "" {
		t.Errorf("match(gh pr view, gh pr viewer 1) = %q, want empty (token boundary)", got)
	}
	if got := match("gh pr view", "gh pr view 123"); got != "gh pr view" {
		t.Errorf("match(gh pr view, gh pr view 123) = %q, want gh pr view", got)
	}
	if got := match("git", "git push origin main"); got != "" {
		t.Errorf("program-only pattern must never auto-allow, got %q", got)
	}
	if got := match("git push", "git push origin main && echo done"); got != "" {
		t.Errorf("compound commands must not match, got %q", got)
	}
}

func TestEvaluatorAskModeSubcommandScopes(t *testing.T) {
	t.Parallel()

	// newEval builds an isolated Evaluator + stubGuard per subtest: sharing one
	// guard across parallel subtests races on stubGuard.calls/lastReq.
	newEval := func(t *testing.T) (*Evaluator, *stubGuard) {
		t.Helper()
		g := &stubGuard{resp: engine.GuardResponse{Decision: "confirm", Confidence: 0.9}}
		eval, err := NewEvaluator(stubSettings{s: config.DefaultSettings("/tmp/settings.json")}, g)
		if err != nil {
			t.Fatalf("NewEvaluator: %v", err)
		}
		return eval, g
	}

	t.Run("subcommand allow rule permits sibling invocation", func(t *testing.T) {
		t.Parallel()
		eval, g := newEval(t)
		res, err := eval.Evaluate(t.Context(), EvalRequest{
			Mode:                    config.ModeAsk,
			ToolName:                "run_shell",
			Mutating:                true,
			Command:                 "git push origin main",
			SessionAllowSubcommands: []string{"git push"},
		})
		if err != nil || res.Decision != DecisionAllow || g.calls != 1 {
			t.Fatalf("subcommand allow got (%+v, %v, guardCalls=%d), want allow after 1 guard call", res, err, g.calls)
		}
		if !strings.Contains(res.Reason, "session allow rule") {
			t.Fatalf("reason = %q, want session allow rule mention", res.Reason)
		}
	})

	t.Run("ask card exposes exact and subcommand scopes", func(t *testing.T) {
		t.Parallel()
		eval, _ := newEval(t)
		res, err := eval.Evaluate(t.Context(), EvalRequest{
			Mode:     config.ModeAsk,
			ToolName: "run_shell",
			Mutating: true,
			Command:  "git push origin main",
		})
		if err != nil || res.Decision != DecisionAsk {
			t.Fatalf("expected ask card, got (%+v, %v)", res, err)
		}
		if len(res.ApprovalScopes) != 2 {
			t.Fatalf("ApprovalScopes = %+v, want exact + subcommand", res.ApprovalScopes)
		}
		if res.ApprovalScopes[0].Level != "exact" || res.ApprovalScopes[0].Pattern != "git push origin main" {
			t.Fatalf("exact scope = %+v, want git push origin main", res.ApprovalScopes[0])
		}
		if res.ApprovalScopes[1].Level != "subcommand" || res.ApprovalScopes[1].Pattern != "git push" {
			t.Fatalf("subcommand scope = %+v, want git push", res.ApprovalScopes[1])
		}
	})

	t.Run("compound command with mutating part gets no scopes", func(t *testing.T) {
		t.Parallel()
		eval, _ := newEval(t)
		res, err := eval.Evaluate(t.Context(), EvalRequest{
			Mode:     config.ModeAsk,
			ToolName: "run_shell",
			Mutating: true,
			Command:  "git status && git push origin main",
		})
		if err != nil {
			t.Fatalf("Evaluate: %v", err)
		}
		if res.Decision != DecisionAsk {
			t.Fatalf("mutating compound command got %+v, want ask", res)
		}
		if len(res.ApprovalScopes) != 0 {
			t.Fatalf("compound command must not offer session scopes, got %+v", res.ApprovalScopes)
		}
	})
}
