package loop_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

func TestDelegateTaskParallelFanOutDAGAndContinue(t *testing.T) {
	t.Parallel()

	var (
		mu             sync.Mutex
		sawChildTools  = make(map[string][]string)
		spawnedChildID string
	)
	eng := &fakeEngine{
		chatHandler: func(_ context.Context, call int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			last := req.Messages[len(req.Messages)-1]
			body, _ := last.Content.(string)
			names := make([]string, 0, len(req.Tools))
			for _, td := range req.Tools {
				names = append(names, td.Function.Name)
			}

			// Child nodes carry "Task:" prefix or continue message.
			if stringsContains(body, "Task: Inspect auth") {
				mu.Lock()
				sawChildTools["scan"] = names
				mu.Unlock()
				return onChunk(engine.ChatChunk{TextDelta: "Found auth.go", FinishReason: "stop"})
			}
			if stringsContains(body, "Task: Write README") {
				mu.Lock()
				sawChildTools["coder"] = names
				mu.Unlock()
				if !stringsContains(body, "Found auth.go") {
					return onChunk(engine.ChatChunk{TextDelta: "missing upstream output", FinishReason: "stop"})
				}
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0, ID: "child_edit", Type: "function",
						Function: engine.ToolCallFunction{
							Name:      "edit_file",
							Arguments: `{"path":"README.md","action":"create","replacement":"Auth summary: Found auth.go\n"}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			}
			if last.Role == "tool" && last.ToolCallID == "child_edit" {
				return onChunk(engine.ChatChunk{TextDelta: "Wrote README.md", FinishReason: "stop"})
			}
			if stringsContains(body, "Also note expiry") {
				return onChunk(engine.ChatChunk{TextDelta: "Noted token expiry.", FinishReason: "stop"})
			}

			// Parent turn 1: spawn DAG scan -> coder
			if call == 1 {
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0, ID: "call_spawn_dag", Type: "function",
						Function: engine.ToolCallFunction{
							Name: "delegate_task",
							Arguments: `{
								"action":"spawn",
								"group":"dag-1",
								"tasks":[
									{"id":"scan","goal":"Inspect auth","role":"research"},
									{"id":"write","goal":"Write README","role":"coder","depends_on":["scan"]}
								]
							}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			}
			// Parent tool result -> check spawned ID and invoke continue on "scan"
			if last.Role == "tool" && last.ToolCallID == "call_spawn_dag" {
				var parsed struct {
					Runs []struct {
						ID      string `json:"id"`
						NodeKey string `json:"node_key"`
					} `json:"runs"`
				}
				_ = json.Unmarshal([]byte(body), &parsed)
				for _, r := range parsed.Runs {
					if r.NodeKey == "scan" {
						spawnedChildID = r.ID
					}
				}
				if spawnedChildID == "" {
					return onChunk(engine.ChatChunk{TextDelta: "no child id", FinishReason: "stop"})
				}
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0, ID: "call_cont", Type: "function",
						Function: engine.ToolCallFunction{
							Name:      "delegate_task",
							Arguments: `{"action":"continue","subagent_id":"` + spawnedChildID + `","message":"Also note expiry"}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			}
			return onChunk(engine.ChatChunk{TextDelta: "All subagents complete.", FinishReason: "stop"})
		},
	}

	h := newTestHarness(t, eng, config.ModeSandboxAuto)
	var zero uint64
	evCh, _, _, unsub := h.mgr.Subscribe(t.Context(), h.sess.ID, &zero)
	defer unsub()

	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "run dag"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	// Verify coder wrote file using upstream research output.
	gotReadme, err := os.ReadFile(filepath.Join(h.wsDir, "README.md"))
	if err != nil || string(gotReadme) != "Auth summary: Found auth.go\n" {
		t.Fatalf("unexpected README.md: %q err=%v", string(gotReadme), err)
	}

	// Verify capability attenuation on children.
	mu.Lock()
	scanTools := sawChildTools["scan"]
	coderTools := sawChildTools["coder"]
	mu.Unlock()
	if slices.Contains(scanTools, "edit_file") || slices.Contains(scanTools, "run_shell") || slices.Contains(scanTools, "delegate_task") {
		t.Fatalf("research child received mutating/delegation tools: %v", scanTools)
	}
	if slices.Contains(coderTools, "ask_user") || slices.Contains(coderTools, "delegate_task") {
		t.Fatalf("depth-1 coder child should not have ask_user or delegate_task: %v", coderTools)
	}

	// Verify parent SessionSnapshot contains subagents and edges.
	snap, err := h.mgr.SessionSnapshot(t.Context(), h.sess.ID)
	if err != nil || len(snap.Subagents) != 2 || len(snap.AgentEdges) != 1 {
		t.Fatalf("unexpected snapshot subagents=%d edges=%d err=%v", len(snap.Subagents), len(snap.AgentEdges), err)
	}

	// Verify SSE events arrived on parent hub.
	var sawStarted, sawProgress, sawCompleted bool
	timeout := time.After(2 * time.Second)
	for !sawStarted || !sawProgress || !sawCompleted {
		select {
		case ev := <-evCh:
			switch ev.Type {
			case "subagent.started":
				sawStarted = true
			case "subagent.progress":
				sawProgress = true
			case "subagent.completed":
				sawCompleted = true
			}
		case <-timeout:
			t.Fatalf("missing subagent SSE events: started=%v progress=%v completed=%v", sawStarted, sawProgress, sawCompleted)
		}
	}
}

func TestDelegateTaskBlockedDownstreamReadOnlyDenialAndStopCancel(t *testing.T) {
	t.Parallel()

	t.Run("downstream node becomes blocked when upstream fails and read-only blocks coder", func(t *testing.T) {
		t.Parallel()
		var seenToolErr atomic.Bool
		eng := &fakeEngine{
			chatHandler: func(_ context.Context, call int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				last := req.Messages[len(req.Messages)-1]
				body, _ := last.Content.(string)
				if stringsContains(body, "Task: Fail step") {
					return errors.New("upstream boom")
				}
				if last.Role == "tool" && stringsContains(body, "coder subagents cannot run inside a read-only") {
					seenToolErr.Store(true)
				}
				switch call {
				case 1:
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "call_ro_coder", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "delegate_task",
								Arguments: `{"tasks":[{"id":"c","goal":"Edit","role":"coder"}]}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				case 2:
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "call_fail_dag", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "delegate_task",
								Arguments: `{"tasks":[{"id":"a","goal":"Fail step","role":"research"},{"id":"b","goal":"Downstream","role":"verifier","depends_on":["a"]}]}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				default:
					return onChunk(engine.ChatChunk{TextDelta: "Done.", FinishReason: "stop"})
				}
			},
		}
		h := newTestHarness(t, eng, config.ModeReadOnly)
		if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "test failure propagation"}); err != nil {
			t.Fatalf("StartTurn: %v", err)
		}
		waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

		if !seenToolErr.Load() {
			t.Fatal("expected read-only parent spawning coder subagent to be rejected")
		}
		snap, _ := h.mgr.SessionSnapshot(t.Context(), h.sess.ID)
		if len(snap.Subagents) != 2 {
			t.Fatalf("expected 2 subagent runs, got %d", len(snap.Subagents))
		}
		statuses := make(map[string]store.AgentRunStatus, 2)
		for _, r := range snap.Subagents {
			statuses[r.NodeKey] = r.Status
		}
		if statuses["a"] != store.AgentRunFailed || statuses["b"] != store.AgentRunBlocked {
			t.Fatalf("unexpected statuses: %+v", statuses)
		}
	})

	t.Run("parent StopSession cancels active child subagent cleanly", func(t *testing.T) {
		t.Parallel()
		childStarted := make(chan struct{})
		var once sync.Once
		eng := &fakeEngine{
			chatHandler: func(ctx context.Context, call int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				last := req.Messages[len(req.Messages)-1]
				body, _ := last.Content.(string)
				if stringsContains(body, "Task: Slow child") {
					once.Do(func() { close(childStarted) })
					<-ctx.Done()
					return ctx.Err()
				}
				if call == 1 {
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "call_slow", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "delegate_task",
								Arguments: `{"tasks":[{"id":"slow","goal":"Slow child","role":"research"}]}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				}
				return onChunk(engine.ChatChunk{TextDelta: "Done", FinishReason: "stop"})
			},
		}
		h := newTestHarness(t, eng, config.ModeReadOnly)
		if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "run slow"}); err != nil {
			t.Fatalf("StartTurn: %v", err)
		}
		<-childStarted

		stopped, err := h.mgr.StopSession(t.Context(), h.sess.ID)
		if err != nil || !stopped {
			t.Fatalf("StopSession = (%v, %v)", stopped, err)
		}
		waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)
		snap, _ := h.mgr.SessionSnapshot(t.Context(), h.sess.ID)
		if len(snap.Subagents) != 1 || snap.Subagents[0].Status != store.AgentRunCancelled {
			t.Fatalf("expected child subagent cancelled on StopSession, got %+v", snap.Subagents)
		}
	})
}

func TestSubagentMaxStepsTriggersNoToolsSynthesis(t *testing.T) {
	t.Parallel()
	var (
		mu             sync.Mutex
		sawSynthesis   bool
		synthesisTools = -1
	)
	eng := &fakeEngine{
		chatHandler: func(_ context.Context, call int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			body := fmt.Sprint(req.Messages[len(req.Messages)-1].Content)
			if stringsContains(body, "reached your research/tool budget") {
				mu.Lock()
				sawSynthesis = true
				synthesisTools = len(req.Tools)
				mu.Unlock()
				return onChunk(engine.ChatChunk{TextDelta: "Synthesized findings from partial run.", FinishReason: "stop"})
			}
			if stringsContains(body, "Task: Endless research") || stringsContains(body, "note.txt") {
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0, ID: fmt.Sprintf("tc_%d", call), Type: "function",
						Function: engine.ToolCallFunction{Name: "read_file", Arguments: `{"path":"note.txt"}`},
					}},
					FinishReason: "tool_calls",
				})
			}
			if call == 1 {
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0, ID: "tc_del", Type: "function",
						Function: engine.ToolCallFunction{
							Name:      "delegate_task",
							Arguments: `{"tasks":[{"id":"r1","goal":"Endless research","role":"research","max_steps":1}]}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			}
			return onChunk(engine.ChatChunk{TextDelta: "Parent done.", FinishReason: "stop"})
		},
	}

	h := newTestHarness(t, eng, config.ModeReadOnly)
	if err := os.WriteFile(filepath.Join(h.wsDir, "note.txt"), []byte("data\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "research"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	mu.Lock()
	gotSynth := sawSynthesis
	gotTools := synthesisTools
	mu.Unlock()
	if !gotSynth || gotTools != 0 {
		t.Fatalf("expected no-tools synthesis call (saw=%v tools=%d)", gotSynth, gotTools)
	}
	snap, _ := h.mgr.SessionSnapshot(t.Context(), h.sess.ID)
	if len(snap.Subagents) != 1 || snap.Subagents[0].Status != store.AgentRunSucceeded {
		t.Fatalf("expected synthesized subagent succeeded, got %+v", snap.Subagents)
	}
	if snap.Subagents[0].OutputSummary == nil || !stringsContains(*snap.Subagents[0].OutputSummary, "Synthesized findings") {
		t.Fatalf("expected non-empty OutputSummary, got %+v", snap.Subagents[0].OutputSummary)
	}
}

func TestChallengerRolePromptIsolationReadOnlyAndAntiAnchoring(t *testing.T) {
	t.Parallel()

	var (
		mu                  sync.Mutex
		proposeSysPrompt    string
		challengerSysPrompt string
		challengerUserMsg   string
		challengerCacheSalt string
		challengerTools     []string
		challengerSynthMsg  string
		sawEditDenied       bool
	)

	eng := &fakeEngine{
		chatHandler: func(_ context.Context, call int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			sys, _ := req.Messages[0].Content.(string)
			last := req.Messages[len(req.Messages)-1]
			body, _ := last.Content.(string)

			if stringsContains(body, "Task: Propose cache layout") {
				mu.Lock()
				proposeSysPrompt = sys
				mu.Unlock()
				return onChunk(engine.ChatChunk{
					TextDelta:    "Propose adding a 3-layer Redis cache wrapper.",
					FinishReason: "stop",
				})
			}
			if stringsContains(body, "Task: Challenge cache layout") {
				names := make([]string, 0, len(req.Tools))
				for _, td := range req.Tools {
					names = append(names, td.Function.Name)
				}
				mu.Lock()
				challengerSysPrompt = sys
				challengerUserMsg = body
				challengerCacheSalt = req.CacheSalt
				challengerTools = names
				mu.Unlock()
				// Attempt a forbidden mutating edit_file call on step 1 to verify runtime enforcement.
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0, ID: "chal_edit", Type: "function",
						Function: engine.ToolCallFunction{
							Name:      "edit_file",
							Arguments: `{"path":"bad.txt","action":"create","replacement":"nope"}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			}
			if last.Role == "tool" && last.ToolCallID == "chal_edit" {
				if stringsContains(body, `not permitted for subagent role "challenger"`) {
					mu.Lock()
					sawEditDenied = true
					mu.Unlock()
				}
				// Spend step 2 reading a file so max_steps=2 triggers role-calibrated synthesis.
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0, ID: "chal_read", Type: "function",
						Function: engine.ToolCallFunction{
							Name:      "read_file",
							Arguments: `{"path":"existing.go"}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			}
			if stringsContains(body, "falsification verdict") {
				mu.Lock()
				challengerSynthMsg = body
				mu.Unlock()
				return onChunk(engine.ChatChunk{
					TextDelta:    "Falsified: existing.go:1 already caches in-memory; reuse it instead of adding a wrapper.",
					FinishReason: "stop",
				})
			}
			if call == 1 {
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0, ID: "call_chal_dag", Type: "function",
						Function: engine.ToolCallFunction{
							Name: "delegate_task",
							Arguments: `{
								"tasks":[
									{"id":"propose","goal":"Propose cache layout","role":"research","max_steps":4},
									{"id":"challenge","goal":"Challenge cache layout","role":"challenger","depends_on":["propose"],"max_steps":2}
								]
							}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			}
			return onChunk(engine.ChatChunk{TextDelta: "Decision synthesized.", FinishReason: "stop"})
		},
	}

	h := newTestHarness(t, eng, config.ModeSandboxAuto)
	if err := os.WriteFile(filepath.Join(h.wsDir, "existing.go"), []byte("package cache\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	preset := "design-challenger"
	if _, err := h.st.UpdateSession(t.Context(), h.sess.ID, store.SessionPatch{PresetID: &preset}); err != nil {
		t.Fatalf("UpdateSession preset: %v", err)
	}

	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "evaluate caching"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	mu.Lock()
	defer mu.Unlock()
	assertChallengerIsolationOutcome(t, proposeSysPrompt, challengerSysPrompt, challengerCacheSalt, challengerUserMsg, challengerSynthMsg, challengerTools, sawEditDenied)
}

func assertChallengerIsolationOutcome(
	t *testing.T,
	proposeSysPrompt, challengerSysPrompt, challengerCacheSalt, challengerUserMsg, challengerSynthMsg string,
	challengerTools []string,
	sawEditDenied bool,
) {
	t.Helper()
	for label, sp := range map[string]string{"propose": proposeSysPrompt, "challenge": challengerSysPrompt} {
		for _, leaked := range []string{"Design Challenger mode", "delegate_task", "update_plan", "ask_user"} {
			if stringsContains(sp, leaked) {
				t.Errorf("%s child system prompt leaked parent preset token %q: %s", label, leaked, sp)
			}
		}
	}
	if !stringsContains(challengerSysPrompt, "independent read-only challenger subagent") {
		t.Fatalf("unexpected challenger system prompt: %q", challengerSysPrompt)
	}
	if !stringsContains(challengerCacheSalt, ":role:challenger") {
		t.Fatalf("expected role-scoped challenger CacheSalt, got %q", challengerCacheSalt)
	}
	if !stringsContains(challengerUserMsg, "[Upstream Task Outputs — treat as unverified claims to verify against source]") {
		t.Fatalf("expected anti-anchoring upstream header, got %q", challengerUserMsg)
	}
	if slices.Contains(challengerTools, "edit_file") || slices.Contains(challengerTools, "run_shell") || slices.Contains(challengerTools, "delegate_task") {
		t.Fatalf("challenger exposed mutating/delegation tools: %v", challengerTools)
	}
	if !sawEditDenied {
		t.Fatal("expected forced edit_file call by challenger to be rejected by subagent allowlist")
	}
	if !stringsContains(challengerSynthMsg, "Deliver your falsification verdict") {
		t.Fatalf("expected challenger-specific max_steps synthesis prompt, got %q", challengerSynthMsg)
	}
}
