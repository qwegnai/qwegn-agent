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
		`{"action":"retry_branch","subagent_id":"run-w2"}`,
		`{"action":"retry_branch","group":"impl-phase","node_key":"edit2"}`,
	} {
		if _, err := reg.Execute(t.Context(), env, "delegate_task", json.RawMessage(raw)); err != nil {
			t.Errorf("valid action %s failed: %v", raw, err)
		}
	}

	// 4. Phase 1 execution graph validation (code nodes, workspace_from, on_fail, verifier schema, retry_branch).
	graphBad := []string{
		`{"tasks":[{"id":"t1","goal":"Run tests","role":"code"}]}`,                                                                                                                                                                        // missing command
		`{"tasks":[{"id":"t1","goal":"Run tests","role":"code","command":"go test","fork":true}]}`,                                                                                                                                        // fork forbidden
		`{"tasks":[{"id":"t1","goal":"Run tests","role":"code","command":"go test","workspace":"worktree"}]}`,                                                                                                                             // worktree forbidden
		`{"tasks":[{"id":"t1","goal":"Run tests","role":"code","command":"go test","timeout_sec":999}]}`,                                                                                                                                  // timeout cap
		`{"tasks":[{"id":"r1","goal":"Scan","role":"research","command":"ls"}]}`,                                                                                                                                                          // command on non-code
		`{"tasks":[{"id":"c1","goal":"Edit","role":"coder","workspace":"worktree"},{"id":"c2","goal":"Mut","role":"code","command":"gofmt -w .","read_only":false}]}`,                                                                     // unserialized mutator
		`{"tasks":[{"id":"w1","goal":"Edit 1","role":"coder","workspace":"worktree"},{"id":"w2","goal":"Edit 2","role":"coder","workspace":"worktree"},{"id":"v","goal":"Verify","role":"verifier","depends_on":["w1","w2"]}]}`,           // ambiguous worktree ancestors
		`{"tasks":[{"id":"r1","goal":"Scan","role":"research"},{"id":"t1","goal":"Test","role":"code","command":"go test","depends_on":["r1"],"on_fail":{"retry_target":"r1"}}]}`,                                                         // retry_target must be coder
		`{"tasks":[{"id":"c1","goal":"Edit","role":"coder"},{"id":"t1","goal":"Test","role":"code","command":"go test","on_fail":{"retry_target":"c1"}}]}`,                                                                                // retry_target must be ancestor
		`{"tasks":[{"id":"c1","goal":"Edit","role":"coder"},{"id":"v1","goal":"Verify","role":"verifier","depends_on":["c1"],"output_schema":{"type":"object","properties":{"ok":{"type":"boolean"}}},"on_fail":{"retry_target":"c1"}}]}`, // verifier custom schema missing boolean passed
		`{"tasks":[{"id":"c1","goal":"Edit","role":"coder","max_attempts":4}]}`,                                                                                                                                                           // max_attempts cap
		`{"action":"retry_branch"}`,                                                // missing target
		`{"action":"retry_branch","group":"g1"}`,                                   // missing node_key
		`{"tasks":[{"id":"r1","goal":"Scan","role":"research","max_attempts":2}]}`, // max_attempts on non-coder
		`{"tasks":[{"id":"c1","goal":"Edit","role":"coder","workspace":"worktree"},{"id":"r1","goal":"Scan","role":"research","depends_on":["c1"],"workspace_from":"c1"}]}`,                                                                                                                                                                                              // disallowed role workspace_from
		`{"tasks":[{"id":"c1","goal":"Edit","role":"coder"},{"id":"t1","goal":"Test","role":"code","command":"go test","depends_on":["c1"],"workspace_from":"c1"}]}`,                                                                                                                                                                                                     // non-worktree workspace_from
		`{"tasks":[{"id":"c1","goal":"Edit","role":"coder","workspace":"worktree"},{"id":"t1","goal":"Test","role":"code","command":"go test","workspace_from":"c1"}]}`,                                                                                                                                                                                                  // non-ancestor workspace_from
		`{"tasks":[{"id":"w1","goal":"E1","role":"coder","workspace":"worktree"},{"id":"w2","goal":"E2","role":"coder","workspace":"worktree"},{"id":"t1","goal":"T1","role":"code","command":"true","depends_on":["w1"]},{"id":"t2","goal":"T2","role":"code","command":"true","depends_on":["w2"]},{"id":"v","goal":"V","role":"verifier","depends_on":["t1","t2"]}]}`, // transitive multi-worktree
		`{"tasks":[{"id":"c1","goal":"Edit","role":"coder","max_attempts":2},{"id":"t1","goal":"Test","role":"code","command":"true","depends_on":["c1"],"on_fail":{"retry_target":"c1","max_attempts":3}}]}`,                                                                                                                                                            // on_fail cap > coder cap
	}
	for _, raw := range graphBad {
		if _, err := reg.Execute(t.Context(), env, "delegate_task", json.RawMessage(raw)); !errors.Is(err, ErrInvalidArgs) {
			t.Errorf("expected ErrInvalidArgs for graph case %s, got %v", raw, err)
		}
	}

	// Valid 3-stage transitive auto-bind: coder(worktree) -> code -> verifier, plus on_fail promoting coder max_attempts.
	if _, err := reg.Execute(t.Context(), env, "delegate_task", json.RawMessage(`{
		"tasks": [
			{"id":"pkg_a","goal":"Implement pkg A","role":"coder","workspace":"worktree"},
			{"id":"test_a","goal":"Run tests","role":"code","command":"go test ./pkg/a","depends_on":["pkg_a"],"on_fail":{"retry_target":"pkg_a","max_attempts":3}},
			{"id":"verify_a","goal":"Audit diff","role":"verifier","depends_on":["test_a"]}
		]
	}`)); err != nil {
		t.Fatalf("valid 3-stage transitive auto-bind graph failed: %v", err)
	}
	if captured.Tasks[0].MaxAttempts != 3 {
		t.Fatalf("expected on_fail.max_attempts=3 promoted to coder; got %d", captured.Tasks[0].MaxAttempts)
	}
	if captured.Tasks[2].WorkspaceFrom != "pkg_a" {
		t.Fatalf("expected verifier transitive auto workspace_from='pkg_a'; got %q", captured.Tasks[2].WorkspaceFrom)
	}

	// Valid diamond: coder -> [code test gate (on_fail), verifier (auto-injected passed schema + on_fail)].
	if _, err := reg.Execute(t.Context(), env, "delegate_task", json.RawMessage(`{
		"tasks": [
			{"id":"pkg_a","goal":"Implement pkg A","role":"coder","workspace":"worktree","max_attempts":3},
			{"id":"test_a","goal":"Run tests","role":"code","command":"go test ./pkg/a","depends_on":["pkg_a"],"on_fail":{"retry_target":"pkg_a"}},
			{"id":"verify_a","goal":"Audit diff","role":"verifier","depends_on":["pkg_a","test_a"],"on_fail":{"retry_target":"pkg_a"}}
		]
	}`)); err != nil {
		t.Fatalf("valid diamond code+verifier graph failed: %v", err)
	}
	if captured.Tasks[1].WorkspaceFrom != "pkg_a" || !captured.Tasks[1].IsReadOnlyCode() || captured.Tasks[1].TimeoutSec != 120 {
		t.Fatalf("expected code node auto workspace_from='pkg_a', read_only=true, timeout=120; got %+v", captured.Tasks[1])
	}
	if captured.Tasks[2].WorkspaceFrom != "pkg_a" || len(captured.Tasks[2].OutputSchema) == 0 {
		t.Fatalf("expected verifier auto workspace_from='pkg_a' and injected passed schema; got %+v", captured.Tasks[2])
	}
}
