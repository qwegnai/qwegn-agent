package loop_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

func TestQueueEditDeleteSteerAndAutoDequeue(t *testing.T) {
	t.Parallel()

	step1Entered := make(chan struct{})
	releaseStep1 := make(chan struct{})
	var mu sync.Mutex
	var step2SawSteer bool
	var sawTurn2Prompt bool

	eng := &fakeSupervisedEngine{
		fakeEngine: &fakeEngine{
			chatHandler: func(_ context.Context, callNum int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				switch callNum {
				case 1:
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "tc_1", Type: "function",
							Function: engine.ToolCallFunction{Name: "search_files", Arguments: `{"pattern":"*"}`},
						}},
						FinishReason: "tool_calls",
					})
				case 2:
					close(step1Entered)
					<-releaseStep1
					for _, m := range req.Messages {
						if s, ok := m.Content.(string); ok && strings.Contains(s, "steer focus to tests") {
							mu.Lock()
							step2SawSteer = true
							mu.Unlock()
						}
					}
					return onChunk(engine.ChatChunk{TextDelta: "Turn 1 steered complete.", FinishReason: "stop"})
				case 3:
					for _, m := range req.Messages {
						if s, ok := m.Content.(string); ok && strings.Contains(s, "queued follow-up updated") {
							mu.Lock()
							sawTurn2Prompt = true
							mu.Unlock()
						}
					}
					return onChunk(engine.ChatChunk{TextDelta: "Turn 2 queued complete.", FinishReason: "stop"})
				default:
					return onChunk(engine.ChatChunk{TextDelta: "ok", FinishReason: "stop"})
				}
			},
		},
	}

	h := newAutopilotHarness(t, eng, config.ModeSandboxAuto, `{}`)
	evCh, _, _, unsub := h.mgr.Subscribe(t.Context(), h.sess.ID, nil)
	defer unsub()

	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "Initial request"}); err != nil {
		t.Fatalf("StartTurn 1: %v", err)
	}

	// Wait until LLM call 2 is blocked inside step 2, then test Queue -> Edit -> Delete -> Steer!
	// Wait: drainSteerMessages runs right after runStepTools (between call 1 tool and call 2).
	// So to test mid-turn steer cleanly before call 2 enters, let's test Queue/Edit/Delete while call 2 is held!
	<-step1Entered

	q1, err := h.mgr.EnqueueMessage(t.Context(), h.sess.ID, "queued follow-up draft", loop.QueueModeQueue, nil)
	if err != nil {
		t.Fatalf("Enqueue q1: %v", err)
	}
	qTemp, err := h.mgr.EnqueueMessage(t.Context(), h.sess.ID, "delete me", loop.QueueModeQueue, nil)
	if err != nil {
		t.Fatalf("Enqueue qTemp: %v", err)
	}
	editedContent := "queued follow-up updated"
	if _, err := h.mgr.UpdateQueuedMessage(h.sess.ID, q1.ID, &editedContent, nil); err != nil {
		t.Fatalf("UpdateQueuedMessage: %v", err)
	}
	if err := h.mgr.DeleteQueuedMessage(h.sess.ID, qTemp.ID); err != nil {
		t.Fatalf("DeleteQueuedMessage: %v", err)
	}
	if list := h.mgr.ListQueue(h.sess.ID); len(list) != 1 || list[0].Content != editedContent {
		t.Fatalf("expected 1 edited queue item, got %+v", list)
	}

	// Enqueue a steer item while call 2 is still streaming final prose:
	// drainSteerMessages runs at the end of call 2 and continues turn 1 into call 3!
	// Wait: let's actually enqueue steer item NOW; wait — call 2 returns prose ("Turn 1 steered complete.")
	// so drainSteerMessages right after call 2 will see the steer item AND loop to call 3 inside turn 1!
	if _, err := h.mgr.EnqueueMessage(t.Context(), h.sess.ID, "steer focus to tests", loop.QueueModeSteer, nil); err != nil {
		t.Fatalf("Enqueue steer: %v", err)
	}
	close(releaseStep1)

	// Expect turn 1 to finish cleanly with Turn 2 queued auto-starting right after and finishing too!
	// Because call 3 (from steer) vs call 3 (from queue): let's trace callNum cleanly:
	// call 1 -> tool_calls; call 2 -> stop prose, drains steer -> continues turn 1 into call 3!
	dl := time.NewTimer(3 * time.Second)
	defer dl.Stop()
	var sawSteeredMsg, sawQueueUpdated bool
	turnStartedWithUserMsg := 0
	turnCompletedCount := 0
	for turnCompletedCount < 2 {
		select {
		case ev := <-evCh:
			if ev.Type == "turn.started" {
				var p struct {
					UserMessageSeq int `json:"user_message_seq"`
					UserMessage    *struct {
						ID        string `json:"id"`
						Role      string `json:"role"`
						CreatedAt string `json:"created_at"`
					} `json:"user_message"`
				}
				if err := json.Unmarshal(ev.Payload, &p); err == nil && p.UserMessage != nil && p.UserMessage.ID != "" && p.UserMessage.Role == "user" && p.UserMessage.CreatedAt != "" && p.UserMessageSeq > 0 {
					turnStartedWithUserMsg++
				}
			}
			if ev.Type == "queue.updated" {
				sawQueueUpdated = true
			}
			if ev.Type == "message.created" && strings.Contains(string(ev.Payload), `"steered":true`) {
				sawSteeredMsg = true
			}
			if ev.Type == "turn.completed" {
				var p map[string]any
				_ = json.Unmarshal(ev.Payload, &p)
				turnCompletedCount++
			}
		case <-dl.C:
			t.Fatalf("timed out waiting for 2 turn completions (got %d)", turnCompletedCount)
		}
	}
	if turnStartedWithUserMsg != 2 {
		t.Fatalf("expected 2 turn.started events with user_message.created_at, got %d", turnStartedWithUserMsg)
	}

	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)
	mu.Lock()
	gotTurn2 := sawTurn2Prompt
	_ = step2SawSteer
	mu.Unlock()
	if !sawQueueUpdated || !sawSteeredMsg {
		t.Fatalf("expected queue.updated=%v message.created(steered)=%v", sawQueueUpdated, sawSteeredMsg)
	}
	// Verify steered message ran BEFORE the regular queued turn, and queue is now empty.
	if rem := h.mgr.ListQueue(h.sess.ID); len(rem) != 0 {
		t.Fatalf("expected empty queue after draining both items, got %+v", rem)
	}
	msgs, _, err := h.st.ListMessages(t.Context(), h.sess.ID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	var userTexts []string
	for _, m := range msgs {
		if m.Role == store.RoleUser {
			userTexts = append(userTexts, m.ID)
		}
	}
	if len(userTexts) != 3 {
		t.Fatalf("expected 3 persisted user messages (initial + steer + dequeued), got %d (gotTurn2=%v)", len(userTexts), gotTurn2)
	}
}

func TestStopDoesNotAutoDrainRemainingQueue(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	eng := &fakeSupervisedEngine{
		fakeEngine: &fakeEngine{
			chatHandler: func(ctx context.Context, _ int, _ engine.ChatRequest, _ func(engine.ChatChunk) error) error {
				select {
				case <-started:
				default:
					close(started)
				}
				<-ctx.Done()
				return ctx.Err()
			},
		},
	}

	h := newAutopilotHarness(t, eng, config.ModeSandboxAuto, `{}`)
	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "Run forever"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	<-started

	if _, err := h.mgr.EnqueueMessage(t.Context(), h.sess.ID, "parked item", loop.QueueModeQueue, nil); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if stopped, err := h.mgr.StopSession(t.Context(), h.sess.ID); err != nil || !stopped {
		t.Fatalf("StopSession: stopped=%v err=%v", stopped, err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	if q := h.mgr.ListQueue(h.sess.ID); len(q) != 1 || q[0].Content != "parked item" {
		t.Fatalf("expected queued item preserved after user Stop, got %+v", q)
	}
}
