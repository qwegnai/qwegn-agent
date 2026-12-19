package loop_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

func TestDelegateTaskWorktreeParallelMergeConflictAndDiscard(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		runByKey = make(map[string]string)
	)
	eng := &fakeEngine{
		chatHandler: func(_ context.Context, call int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			last := req.Messages[len(req.Messages)-1]
			body, _ := last.Content.(string)

			switch {
			case strings.Contains(body, "Task: Edit seed"):
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0, ID: "tc_w1", Type: "function",
						Function: engine.ToolCallFunction{
							Name:      "edit_file",
							Arguments: `{"path":"seed.txt","action":"modify","target":"base\n","replacement":"from_w1\n"}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			case last.Role == "tool" && last.ToolCallID == "tc_w1":
				return onChunk(engine.ChatChunk{TextDelta: "Edited seed.txt", FinishReason: "stop"})

			case strings.Contains(body, "Task: Edit conflict and add w2"):
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{
						{
							Index: 0, ID: "tc_w2a", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "edit_file",
								Arguments: `{"path":"conflict.txt","action":"modify","target":"v0\n","replacement":"from_w2\n"}`,
							},
						},
						{
							Index: 1, ID: "tc_w2b", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "edit_file",
								Arguments: `{"path":"w2_file.txt","action":"create","replacement":"hello_w2\n"}`,
							},
						},
					},
					FinishReason: "tool_calls",
				})
			case last.Role == "tool" && (last.ToolCallID == "tc_w2a" || last.ToolCallID == "tc_w2b"):
				return onChunk(engine.ChatChunk{TextDelta: "Edited w2 files", FinishReason: "stop"})

			case strings.Contains(body, "Task: Create discardable"):
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0, ID: "tc_w3", Type: "function",
						Function: engine.ToolCallFunction{
							Name:      "edit_file",
							Arguments: `{"path":"discard_me.txt","action":"create","replacement":"temp\n"}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			case last.Role == "tool" && last.ToolCallID == "tc_w3":
				return onChunk(engine.ChatChunk{TextDelta: "Created discard_me.txt", FinishReason: "stop"})

			case call == 1:
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0, ID: "call_spawn_wt", Type: "function",
						Function: engine.ToolCallFunction{
							Name: "delegate_task",
							Arguments: `{
								"action":"spawn",
								"group":"wt-batch",
								"tasks":[
									{"id":"w1","goal":"Edit seed","role":"coder","workspace":"worktree"},
									{"id":"w2","goal":"Edit conflict and add w2","role":"coder","workspace":"worktree"},
									{"id":"w3","goal":"Create discardable","role":"coder","workspace":"worktree"}
								]
							}`,
						},
					}},
					FinishReason: "tool_calls",
				})

			case last.Role == "tool" && last.ToolCallID == "call_spawn_wt":
				var parsed struct {
					Runs []struct {
						ID          string `json:"id"`
						NodeKey     string `json:"node_key"`
						HasWorktree bool   `json:"has_worktree"`
					} `json:"runs"`
				}
				_ = json.Unmarshal([]byte(body), &parsed)
				mu.Lock()
				for _, r := range parsed.Runs {
					runByKey[r.NodeKey] = r.ID
				}
				w1ID := runByKey["w1"]
				w3ID := runByKey["w3"]
				mu.Unlock()
				// Parent merges w1 and discards w3 via tool actions before finishing turn.
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{
						{
							Index: 0, ID: "call_merge_w1", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "delegate_task",
								Arguments: fmt.Sprintf(`{"action":"merge","subagent_id":%q}`, w1ID),
							},
						},
						{
							Index: 1, ID: "call_discard_w3", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "delegate_task",
								Arguments: fmt.Sprintf(`{"action":"discard","subagent_id":%q}`, w3ID),
							},
						},
					},
					FinishReason: "tool_calls",
				})

			default:
				return onChunk(engine.ChatChunk{TextDelta: "Worktrees processed.", FinishReason: "stop"})
			}
		},
	}

	h := newTestHarness(t, eng, config.ModeSandboxAuto)
	if err := os.WriteFile(filepath.Join(h.wsDir, "seed.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatalf("seed write: %v", err)
	}
	if err := os.WriteFile(filepath.Join(h.wsDir, "conflict.txt"), []byte("v0\n"), 0o644); err != nil {
		t.Fatalf("conflict write: %v", err)
	}

	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "run parallel worktree coders"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	// w1 merged cleanly into parent; w3 discarded without touching parent; w2 still pending merge.
	if got, err := os.ReadFile(filepath.Join(h.wsDir, "seed.txt")); err != nil || string(got) != "from_w1\n" {
		t.Fatalf("expected merged seed.txt = from_w1, got %q err=%v", string(got), err)
	}
	if _, err := os.Stat(filepath.Join(h.wsDir, "discard_me.txt")); !os.IsNotExist(err) {
		t.Fatalf("discard_me.txt should not exist in parent workspace, stat err=%v", err)
	}

	mu.Lock()
	w2ID := runByKey["w2"]
	mu.Unlock()
	diffDTO, err := h.mgr.SubagentDiff(t.Context(), w2ID)
	if err != nil {
		t.Fatalf("SubagentDiff(w2): %v", err)
	}
	if !slices.Equal(diffDTO.Created, []string{"w2_file.txt"}) || !slices.Equal(diffDTO.Modified, []string{"conflict.txt"}) {
		t.Fatalf("unexpected diffDTO: %+v", diffDTO)
	}
	if !strings.Contains(diffDTO.DiffUnified, "+from_w2") {
		t.Fatalf("expected +from_w2 in unified diff, got:\n%s", diffDTO.DiffUnified)
	}

	// Simulate parent conflicting edit on conflict.txt -> non-force merge rejects -> force merge succeeds.
	if err := os.WriteFile(filepath.Join(h.wsDir, "conflict.txt"), []byte("from_parent\n"), 0o644); err != nil {
		t.Fatalf("parent overwrite conflict.txt: %v", err)
	}
	if _, _, err := h.mgr.MergeSubagent(t.Context(), w2ID, false); !errors.Is(err, sandbox.ErrWorktreeConflict) {
		t.Fatalf("expected ErrWorktreeConflict on w2 non-force merge, got %v", err)
	}
	if _, _, err := h.mgr.MergeSubagent(t.Context(), w2ID, true); err != nil {
		t.Fatalf("expected force MergeSubagent(w2) to succeed, got %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(h.wsDir, "conflict.txt")); string(got) != "from_w2\n" {
		t.Fatalf("expected force-merged conflict.txt=from_w2, got %q", string(got))
	}
	if got, _ := os.ReadFile(filepath.Join(h.wsDir, "w2_file.txt")); string(got) != "hello_w2\n" {
		t.Fatalf("expected created w2_file.txt=hello_w2, got %q", string(got))
	}

	// DropSession cleans any remaining worktrees cleanly.
	h.mgr.DropSession(h.sess.ID)
}

func TestDelegateTaskForkPrefixAndOutputSchema(t *testing.T) {
	t.Parallel()

	var (
		mu              sync.Mutex
		childSalt       string
		childHadPrior   bool
		childToolsCount int
		extractAttempts atomic.Int32
		blockedEditErr  atomic.Bool
	)

	eng := &fakeEngine{
		chatHandler: func(_ context.Context, call int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			last := req.Messages[len(req.Messages)-1]
			body, _ := last.Content.(string)

			if strings.Contains(body, "Task: Extract answer") {
				n := extractAttempts.Add(1)
				mu.Lock()
				childSalt = req.CacheSalt
				childToolsCount = len(req.Tools)
				for _, m := range req.Messages {
					if c, _ := m.Content.(string); strings.Contains(c, "prior history fact") {
						childHadPrior = true
					}
				}
				mu.Unlock()
				if n == 1 {
					// First attempt violates runtime tool allowlist AND returns non-JSON prose.
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "bad_edit", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "edit_file",
								Arguments: `{"path":"x.txt","action":"create","replacement":"nope"}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				}
				return onChunk(engine.ChatChunk{TextDelta: "The answer is 42", FinishReason: "stop"})
			}
			if last.Role == "tool" && last.ToolCallID == "bad_edit" {
				if strings.Contains(body, "not permitted for subagent role") {
					blockedEditErr.Store(true)
				}
				return onChunk(engine.ChatChunk{TextDelta: "Answer is 42 (not JSON yet)", FinishReason: "stop"})
			}
			if strings.Contains(body, "did not match output_schema") {
				return onChunk(engine.ChatChunk{TextDelta: "```json\n{\"answer\":\"42\"}\n```", FinishReason: "stop"})
			}
			if strings.Contains(body, "Task: Fail schema twice") {
				return onChunk(engine.ChatChunk{TextDelta: "never json", FinishReason: "stop"})
			}

			// Parent conversation:
			if strings.Contains(body, "Remember prior history fact") {
				return onChunk(engine.ChatChunk{TextDelta: "Remembered prior history fact.", FinishReason: "stop"})
			}
			if strings.Contains(body, "spawn forked schema dag") {
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0, ID: "call_fork_schema", Type: "function",
						Function: engine.ToolCallFunction{
							Name: "delegate_task",
							Arguments: `{
								"tasks": [
									{
										"id": "extract",
										"goal": "Extract answer",
										"role": "research",
										"fork": true,
										"output_schema": {"type":"object","required":["answer"],"properties":{"answer":{"type":"string"}}}
									},
									{
										"id": "bad_leaf",
										"goal": "Fail schema twice",
										"role": "research",
										"output_schema": {"type":"object","required":["ok"]}
									},
									{
										"id": "blocked_down",
										"goal": "Downstream after bad_leaf",
										"role": "verifier",
										"depends_on": ["bad_leaf"]
									}
								]
							}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			}
			_ = call
			return onChunk(engine.ChatChunk{TextDelta: "All done.", FinishReason: "stop"})
		},
	}

	h := newTestHarness(t, eng, config.ModeSandboxAuto)
	// Turn 1: seed history.
	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "Remember prior history fact"}); err != nil {
		t.Fatalf("StartTurn 1: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	// Turn 2: spawn forked + schema-enforced batch.
	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "spawn forked schema dag"}); err != nil {
		t.Fatalf("StartTurn 2: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	mu.Lock()
	gotSalt := childSalt
	gotPrior := childHadPrior
	gotTools := childToolsCount
	mu.Unlock()

	if gotSalt != h.sess.CacheSalt {
		t.Fatalf("expected forked child CacheSalt=%q, got %q", h.sess.CacheSalt, gotSalt)
	}
	if !gotPrior {
		t.Fatal("expected forked child to receive cloned active parent history")
	}
	if gotTools < 10 {
		t.Fatalf("expected forked child to retain full tool schema prefix (>=10 tools), got %d", gotTools)
	}
	if !blockedEditErr.Load() {
		t.Fatal("expected runtime enforceSubagentToolAllowlist to block edit_file on forked research child")
	}

	snap, _ := h.mgr.SessionSnapshot(t.Context(), h.sess.ID)
	byKey := make(map[string]store.AgentRun, len(snap.Subagents))
	for _, r := range snap.Subagents {
		byKey[r.NodeKey] = r
	}
	if byKey["extract"].Status != store.AgentRunSucceeded || byKey["extract"].OutputSummary == nil || *byKey["extract"].OutputSummary != `{"answer":"42"}` {
		t.Fatalf("expected extract succeeded with normalized JSON, got %+v", byKey["extract"])
	}
	if byKey["bad_leaf"].Status != store.AgentRunFailed {
		t.Fatalf("expected bad_leaf failed on invalid retry schema, got %+v", byKey["bad_leaf"])
	}
	if byKey["blocked_down"].Status != store.AgentRunBlocked {
		t.Fatalf("expected blocked_down blocked after failed bad_leaf, got %+v", byKey["blocked_down"])
	}
}

func TestDelegateTaskLiveSteer(t *testing.T) {
	t.Parallel()

	childReady := make(chan struct{})
	releaseChildTool := make(chan struct{})
	var once sync.Once
	var steeredObserved atomic.Bool

	eng := &fakeEngine{
		chatHandler: func(_ context.Context, call int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			last := req.Messages[len(req.Messages)-1]
			body, _ := last.Content.(string)

			if strings.Contains(body, "Task: Long research") {
				once.Do(func() { close(childReady) })
				<-releaseChildTool
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0, ID: "child_read", Type: "function",
						Function: engine.ToolCallFunction{Name: "search_files", Arguments: `{"pattern":"README"}`},
					}},
					FinishReason: "tool_calls",
				})
			}
			if last.Role == "user" && strings.Contains(body, "[Parent Steering] Use stdlib only") {
				steeredObserved.Store(true)
				return onChunk(engine.ChatChunk{TextDelta: "Followed steering.", FinishReason: "stop"})
			}
			if last.Role == "tool" && last.ToolCallID == "child_read" {
				return onChunk(engine.ChatChunk{TextDelta: "Finished without steer.", FinishReason: "stop"})
			}

			if call == 1 {
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0, ID: "call_async_spawn", Type: "function",
						Function: engine.ToolCallFunction{
							Name:      "delegate_task",
							Arguments: `{"action":"spawn","wait":false,"tasks":[{"id":"r1","goal":"Long research","role":"research"}]}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			}
			if last.Role == "tool" && last.ToolCallID == "call_async_spawn" {
				<-childReady
				var parsed struct {
					Runs []struct {
						ID string `json:"id"`
					} `json:"runs"`
				}
				_ = json.Unmarshal([]byte(body), &parsed)
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0, ID: "call_steer", Type: "function",
						Function: engine.ToolCallFunction{
							Name:      "delegate_task",
							Arguments: fmt.Sprintf(`{"action":"steer","subagent_id":%q,"message":"Use stdlib only"}`, parsed.Runs[0].ID),
						},
					}},
					FinishReason: "tool_calls",
				})
			}
			if last.Role == "tool" && last.ToolCallID == "call_steer" {
				close(releaseChildTool)
				return onChunk(engine.ChatChunk{TextDelta: "Steered running child.", FinishReason: "stop"})
			}
			return onChunk(engine.ChatChunk{TextDelta: "Done", FinishReason: "stop"})
		},
	}

	h := newTestHarness(t, eng, config.ModeReadOnly)
	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "spawn and steer"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	// Wait for the async child to complete its steered turn cleanly.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		snap, _ := h.mgr.SessionSnapshot(t.Context(), h.sess.ID)
		if len(snap.Subagents) == 1 && snap.Subagents[0].Status == store.AgentRunSucceeded {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !steeredObserved.Load() {
		t.Fatal("expected running child's next LLM request to receive [Parent Steering] message")
	}
	if err := h.mgr.Shutdown(t.Context()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

func TestNonForkedSiblingSubagentsShareRoleCacheSalt(t *testing.T) {
	t.Parallel()
	var (
		mu    sync.Mutex
		salts = map[string]string{}
	)
	eng := &fakeEngine{
		chatHandler: func(_ context.Context, call int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			body := fmt.Sprint(req.Messages[len(req.Messages)-1].Content)
			switch {
			case stringsContains(body, "Task: R1"):
				mu.Lock()
				salts["r1"] = req.CacheSalt
				mu.Unlock()
				return onChunk(engine.ChatChunk{TextDelta: "R1 done", FinishReason: "stop"})
			case stringsContains(body, "Task: R2"):
				mu.Lock()
				salts["r2"] = req.CacheSalt
				mu.Unlock()
				return onChunk(engine.ChatChunk{TextDelta: "R2 done", FinishReason: "stop"})
			case stringsContains(body, "Task: V1"):
				mu.Lock()
				salts["v1"] = req.CacheSalt
				mu.Unlock()
				return onChunk(engine.ChatChunk{TextDelta: "V1 done", FinishReason: "stop"})
			}
			if call == 1 {
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0, ID: "tc_siblings", Type: "function",
						Function: engine.ToolCallFunction{
							Name: "delegate_task",
							Arguments: `{"tasks":[
								{"id":"r1","goal":"R1","role":"research"},
								{"id":"r2","goal":"R2","role":"research"},
								{"id":"v1","goal":"V1","role":"verifier"}
							]}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			}
			return onChunk(engine.ChatChunk{TextDelta: "All done", FinishReason: "stop"})
		},
	}

	h := newTestHarness(t, eng, config.ModeReadOnly)
	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "fan out"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	mu.Lock()
	r1, r2, v1 := salts["r1"], salts["r2"], salts["v1"]
	mu.Unlock()
	if r1 == "" || r1 != r2 {
		t.Fatalf("expected research siblings to share CacheSalt, got r1=%q r2=%q", r1, r2)
	}
	if r1 == h.sess.CacheSalt {
		t.Fatalf("expected non-forked sibling CacheSalt to differ from parent %q", h.sess.CacheSalt)
	}
	if v1 == "" || v1 == r1 {
		t.Fatalf("expected verifier CacheSalt to differ from research, got r1=%q v1=%q", r1, v1)
	}
}
