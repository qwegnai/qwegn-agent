package tools

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

func TestDelegateTaskValidationDAGAndRoles(t *testing.T) {
	t.Parallel()

	reg, err := NewRegistry(RegistryDeps{Blobs: newMemBlobStore()})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	if len(reg.FrozenDefinitions()) != 8 {
		t.Fatalf("FrozenDefinitions len = %d, want 8", len(reg.FrozenDefinitions()))
	}

	var captured DelegateTaskRequest
	env := ExecEnv{
		SessionID: "sess-1",
		DelegateTask: func(_ context.Context, req DelegateTaskRequest) (DelegateTaskResult, error) {
			captured = req
			runs := make([]DelegateRunSummary, 0, len(req.Tasks))
			for _, tk := range req.Tasks {
				runs = append(runs, DelegateRunSummary{
					ID:      "run-" + tk.NodeKey,
					NodeKey: tk.NodeKey,
					Role:    string(tk.Role),
					Goal:    tk.Goal,
					Status:  "succeeded",
				})
			}
			return DelegateTaskResult{Action: req.Action, GroupID: req.GroupID, Runs: runs}, nil
		},
	}

	// 1. Self-dependency, cycle, unknown dependency, unchained inherit coders, bad workspace, missing IDs, invalid schema fail with ErrInvalidArgs.
	badInputs := []string{
		`{"tasks":[{"id":"a","goal":"x","depends_on":["a"]}]}`,
		`{"tasks":[{"id":"a","goal":"x","depends_on":["b"]},{"id":"b","goal":"y","depends_on":["a"]}]}`,
		`{"tasks":[{"id":"a","goal":"x","depends_on":["missing"]}]}`,
		`{"tasks":[{"id":"c1","goal":"edit 1","role":"coder"},{"id":"c2","goal":"edit 2","role":"coder"}]}`,
		`{"tasks":[{"id":"c1","goal":"edit 1","role":"coder","workspace":"inherit"},{"id":"c2","goal":"edit 2","role":"coder","workspace":"worktree"}]}`,
		`{"tasks":[{"id":"w","goal":"bad","workspace":"bogus"}]}`,
		`{"tasks":[{"id":"s","goal":"bad schema","output_schema":{"type":"unknown_type"}}]}`,
		`{"action":"stop"}`,
		`{"action":"continue","subagent_id":"r1"}`,
		`{"action":"steer","subagent_id":"r1"}`,
		`{"action":"merge"}`,
		`{"action":"discard"}`,
	}
	for _, raw := range badInputs {
		if _, err := reg.Execute(t.Context(), env, "delegate_task", json.RawMessage(raw)); !errors.Is(err, ErrInvalidArgs) {
			t.Errorf("expected ErrInvalidArgs for %s, got %v", raw, err)
		}
	}

	// 2. Chained coder tasks AND parallel worktree coder tasks with fork + output_schema are valid.
	res, err := reg.Execute(t.Context(), env, "delegate_task", json.RawMessage(`{
		"action": "spawn",
		"group": "impl-phase",
		"tasks": [
			{"id":"scan","goal":"Find callers","role":"research","fork":true,"output_schema":{"type":"object","required":["files"]}},
			{"id":"edit1","goal":"Refactor A","role":"coder","depends_on":["scan"]},
			{"id":"edit2","goal":"Refactor B","role":"coder","depends_on":["edit1"]}
		]
	}`))
	if err != nil {
		t.Fatalf("valid chained delegate_task failed: %v", err)
	}
	if captured.Action != "spawn" || captured.GroupID != "impl-phase" || !captured.Wait || len(captured.Tasks) != 3 {
		t.Fatalf("unexpected captured request: %+v", captured)
	}
	if !captured.Tasks[0].Fork || len(captured.Tasks[0].OutputSchema) == 0 {
		t.Fatalf("expected Fork=true and OutputSchema preserved, got %+v", captured.Tasks[0])
	}
	if res.OutputInline == "" {
		t.Fatal("expected non-empty output JSON")
	}

	if _, err := reg.Execute(t.Context(), env, "delegate_task", json.RawMessage(`{
		"tasks": [
			{"id":"w1","goal":"Parallel feature 1","role":"coder","workspace":"worktree"},
			{"id":"w2","goal":"Parallel feature 2","role":"coder","workspace":"worktree"}
		]
	}`)); err != nil {
		t.Fatalf("parallel worktree coder tasks should succeed: %v", err)
	}

	if _, err := reg.Execute(t.Context(), env, "delegate_task", json.RawMessage(`{
		"tasks": [
			{"id":"propose","goal":"Draft baseline design","role":"research","max_steps":6},
			{"id":"challenge","goal":"Falsify baseline design","role":"challenger","depends_on":["propose"],"max_steps":6}
		]
	}`)); err != nil {
		t.Fatalf("propose -> challenger DAG should succeed: %v", err)
	}
	if len(captured.Tasks) != 2 || captured.Tasks[1].Role != "challenger" {
		t.Fatalf("expected challenger role captured, got %+v", captured.Tasks)
	}

	// 3. list / stop / continue / steer / merge / discard actions pass cleanly.
	for _, raw := range []string{
		`{"action":"list","group":"impl-phase"}`,
		`{"action":"stop","subagent_id":"run-scan"}`,
		`{"action":"continue","subagent_id":"run-scan","message":"Check tests too"}`,
		`{"action":"steer","subagent_id":"run-w1","message":"Focus on error handling"}`,
		`{"action":"merge","subagent_id":"run-w1","force":true}`,
		`{"action":"discard","subagent_id":"run-w2"}`,
	} {
		if _, err := reg.Execute(t.Context(), env, "delegate_task", json.RawMessage(raw)); err != nil {
			t.Errorf("valid action %s failed: %v", raw, err)
		}
	}
}
