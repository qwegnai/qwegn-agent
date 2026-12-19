package policy

import (
	"context"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
)

type stubDecisionClient struct {
	choice    string
	conf      float64
	abstained bool
	err       error
	calls     int
}

func (s *stubDecisionClient) Decide(context.Context, engine.DecisionRequest) (engine.DecisionResponse, error) {
	s.calls++
	if s.err != nil {
		return engine.DecisionResponse{}, s.err
	}
	c := s.choice
	return engine.DecisionResponse{
		Answers: []engine.DecisionAnswer{{
			Name:       "mutation_check",
			Kind:       "choice",
			Choice:     &c,
			Abstained:  s.abstained,
			Confidence: s.conf,
		}},
	}, nil
}

func TestPlanModeWithDecisionModel(t *testing.T) {
	t.Parallel()
	settings := stubSettings{s: config.DefaultSettings(t.TempDir())}
	dc := &stubDecisionClient{choice: "read_only", conf: 0.88}
	eval, err := NewEvaluator(settings, nil, WithDecisionStatus(stubDecisionStatus{loaded: true}), WithDecisionClient(dc))
	if err != nil {
		t.Fatal(err)
	}

	// Non-mutating run_shell cleared by Decision Model is allowed in Plan/ReadOnly mode.
	res, err := eval.Evaluate(t.Context(), EvalRequest{
		Mode:     config.ModeReadOnly,
		PlanMode: true,
		ToolName: "run_shell",
		Mutating: true,
		Command:  "python3 -c 'print(1+1)'",
	})
	if err != nil || res.Decision != DecisionAllow || res.AllowUnsandboxed {
		t.Fatalf("expected decision-cleared shell to be allowed sandboxed, got (%+v, %v)", res, err)
	}

	// Mutating verdict denied.
	dc.choice = "mutating"
	dc.conf = 0.91
	res, err = eval.Evaluate(t.Context(), EvalRequest{
		Mode:     config.ModeReadOnly,
		PlanMode: true,
		ToolName: "run_shell",
		Mutating: true,
		Command:  "python3 script.py",
	})
	if err != nil || res.Decision != DecisionDeny || res.ErrorCode != "READ_ONLY_MODE" {
		t.Fatalf("expected mutating verdict to deny READ_ONLY_MODE, got (%+v, %v)", res, err)
	}

	// Low confidence read_only verdict fails closed.
	dc.choice = "read_only"
	dc.conf = 0.55
	res, err = eval.Evaluate(t.Context(), EvalRequest{
		Mode:     config.ModeReadOnly,
		PlanMode: true,
		ToolName: "run_shell",
		Mutating: true,
		Command:  "python3 script.py",
	})
	if err != nil || res.Decision != DecisionDeny || res.ErrorCode != "READ_ONLY_MODE" {
		t.Fatalf("expected low-conf verdict to deny READ_ONLY_MODE, got (%+v, %v)", res, err)
	}

	// External MCP screened by Decision Model.
	dc.choice = "read_only"
	dc.conf = 0.92
	res, err = eval.Evaluate(t.Context(), EvalRequest{
		Mode:     config.ModeReadOnly,
		PlanMode: true,
		ToolName: "custom/inspect_state",
		ArgsJSON: `{"id":"1"}`,
	})
	if err != nil || res.Decision != DecisionAllow {
		t.Fatalf("expected read-only MCP to be allowed by decision model, got (%+v, %v)", res, err)
	}

	// Always-mutating built-ins remain unconditionally denied.
	for _, tool := range []string{"edit_file", "download_file", "qwg_vault_mount"} {
		res, err = eval.Evaluate(t.Context(), EvalRequest{
			Mode:     config.ModeReadOnly,
			PlanMode: true,
			ToolName: tool,
			Mutating: true,
		})
		if err != nil || res.Decision != DecisionDeny || res.ErrorCode != "READ_ONLY_MODE" {
			t.Fatalf("%s expected READ_ONLY_MODE deny, got (%+v, %v)", tool, res, err)
		}
	}

	// Hard red-line stays GUARD_DENIED.
	res, err = eval.Evaluate(t.Context(), EvalRequest{
		Mode:     config.ModeReadOnly,
		PlanMode: true,
		ToolName: "run_shell",
		Mutating: true,
		Command:  "cat ~/.ssh/id_rsa",
	})
	if err != nil || res.Decision != DecisionDeny || res.ErrorCode != "GUARD_DENIED" {
		t.Fatalf("expected red-line GUARD_DENIED, got (%+v, %v)", res, err)
	}

	// manage_process: list allowed, stop denied.
	res, err = eval.Evaluate(t.Context(), EvalRequest{
		Mode:     config.ModeReadOnly,
		PlanMode: true,
		ToolName: "manage_process",
		ArgsJSON: `{"action":"list"}`,
	})
	if err != nil || res.Decision != DecisionAllow {
		t.Fatalf("manage_process list expected allow, got (%+v, %v)", res, err)
	}
	res, err = eval.Evaluate(t.Context(), EvalRequest{
		Mode:     config.ModeReadOnly,
		PlanMode: true,
		ToolName: "manage_process",
		ArgsJSON: `{"action":"stop","id":"p1"}`,
	})
	if err != nil || res.Decision != DecisionDeny || res.ErrorCode != "READ_ONLY_MODE" {
		t.Fatalf("manage_process stop expected READ_ONLY_MODE deny, got (%+v, %v)", res, err)
	}
}

func TestPlanModeWithoutDecisionModelStaticFallback(t *testing.T) {
	t.Parallel()
	settings := stubSettings{s: config.DefaultSettings(t.TempDir())}
	eval, err := NewEvaluator(settings, nil, WithDecisionStatus(stubDecisionStatus{loaded: false}))
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		req  EvalRequest
		want Decision
	}{
		{
			name: "simple read-only ls",
			req:  EvalRequest{Mode: config.ModeReadOnly, ToolName: "run_shell", Mutating: true, Command: "ls -la"},
			want: DecisionAllow,
		},
		{
			name: "compound cd && git log | head",
			req:  EvalRequest{Mode: config.ModeReadOnly, ToolName: "run_shell", Mutating: true, Command: "cd /tmp && git log -n 5 | head -n 20"},
			want: DecisionAllow,
		},
		{
			name: "workspace grep excluding ./.qwg/",
			req:  EvalRequest{Mode: config.ModeReadOnly, ToolName: "run_shell", Mutating: true, Command: `grep -rn "foo" . | grep -v "^./.qwg/"`},
			want: DecisionAllow,
		},
		{
			name: "go test denied without decision model",
			req:  EvalRequest{Mode: config.ModeReadOnly, ToolName: "run_shell", Mutating: true, Command: "go test ./..."},
			want: DecisionDeny,
		},
		{
			name: "touch denied",
			req:  EvalRequest{Mode: config.ModeReadOnly, ToolName: "run_shell", Mutating: true, Command: "touch out.txt"},
			want: DecisionDeny,
		},
		{
			name: "redirect denied",
			req:  EvalRequest{Mode: config.ModeReadOnly, ToolName: "run_shell", Mutating: true, Command: "echo hi > out.txt"},
			want: DecisionDeny,
		},
		{
			name: "gopls diagnostics allowed",
			req:  EvalRequest{Mode: config.ModeReadOnly, ToolName: "gopls/go_diagnostics", ArgsJSON: `{}`},
			want: DecisionAllow,
		},
		{
			name: "call_mcp_tool list_pages allowed",
			req:  EvalRequest{Mode: config.ModeReadOnly, ToolName: "call_mcp_tool", ArgsJSON: `{"server":"chrome-devtools","tool":"list_pages","arguments":{}}`},
			want: DecisionAllow,
		},
		{
			name: "gopls rename denied",
			req:  EvalRequest{Mode: config.ModeReadOnly, ToolName: "gopls/go_rename_symbol", ArgsJSON: `{}`},
			want: DecisionDeny,
		},
		{
			name: "browser click denied",
			req:  EvalRequest{Mode: config.ModeReadOnly, ToolName: "chrome-devtools/click", ArgsJSON: `{}`},
			want: DecisionDeny,
		},
		{
			name: "unknown mcp tool fails closed",
			req:  EvalRequest{Mode: config.ModeReadOnly, ToolName: "mystery/do_something", ArgsJSON: `{}`},
			want: DecisionDeny,
		},
	}

	// Single Evaluate path.
	for _, tc := range cases {
		res, err := eval.Evaluate(t.Context(), tc.req)
		if err != nil {
			t.Fatalf("%s Evaluate err: %v", tc.name, err)
		}
		if res.Decision != tc.want {
			t.Errorf("%s Evaluate got %v (%s), want %v", tc.name, res.Decision, res.Reason, tc.want)
		}
	}

	// Batch EvaluateBatch path parity.
	reqs := make([]EvalRequest, len(cases))
	for i, tc := range cases {
		reqs[i] = tc.req
	}
	batchRes, err := eval.EvaluateBatch(t.Context(), reqs)
	if err != nil {
		t.Fatalf("EvaluateBatch err: %v", err)
	}
	for i, tc := range cases {
		if batchRes[i].Decision != tc.want {
			t.Errorf("%s EvaluateBatch got %v (%s), want %v", tc.name, batchRes[i].Decision, batchRes[i].Reason, tc.want)
		}
	}
}
