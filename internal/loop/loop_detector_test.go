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

func testLoopingReasoningText() string {
	var sb strings.Builder
	sb.WriteString("Let me inspect internal/loop/turn.go before editing.\n")
	variants := []string{
		"OK, I'll call edit_file now.\n",
		"Actually, let me double check the line numbers before calling edit_file.\n",
		"Wait, let me reconsider the exact diff first.\n",
		"OK, here goes, calling edit_file now.\n",
		"Making the call right now.\n",
		"Actually, wait a second, let me verify the context lines again.\n",
		"Alright, proceeding with edit_file now.\n",
		"Wait, let me double check one more time before making the call.\n",
	}
	for i := range 160 {
		sb.WriteString(variants[i%len(variants)])
	}
	return sb.String()
}

type eventCollector struct {
	mu       sync.Mutex
	events   []loop.Event
	done     chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
	unsub    func()
}

func startEventCollector(t *testing.T, mgr *loop.Manager, sessionID string) *eventCollector {
	t.Helper()
	evCh, _, _, unsub := mgr.Subscribe(t.Context(), sessionID, nil)
	done := make(chan struct{})
	c := &eventCollector{
		done:  done,
		unsub: unsub,
	}
	c.wg.Go(func() {
		for {
			select {
			case ev, ok := <-evCh:
				if !ok {
					return
				}
				c.mu.Lock()
				c.events = append(c.events, ev)
				c.mu.Unlock()
			case <-done:
				for {
					select {
					case ev, ok := <-evCh:
						if !ok {
							return
						}
						c.mu.Lock()
						c.events = append(c.events, ev)
						c.mu.Unlock()
					default:
						return
					}
				}
			}
		}
	})
	t.Cleanup(func() { c.stop() })
	return c
}

func (c *eventCollector) stop() []loop.Event {
	c.stopOnce.Do(func() {
		close(c.done)
		c.wg.Wait()
		c.unsub()
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]loop.Event(nil), c.events...)
}

// snapshot returns a copy of the events collected so far without stopping the
// collector, so tests can poll for an event that is published asynchronously
// after the session status change.
func (c *eventCollector) snapshot() []loop.Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]loop.Event(nil), c.events...)
}

func hasWarningCode(events []loop.Event, wantCode string) bool {
	for _, ev := range events {
		if ev.Type != "warning" {
			continue
		}
		var payload struct {
			Code string `json:"code"`
		}
		if json.Unmarshal(ev.Payload, &payload) == nil && payload.Code == wantCode {
			return true
		}
	}
	return false
}

func TestStreamingRepetitionLoopAbortRetryAndRecovery(t *testing.T) {
	t.Parallel()

	loopText := testLoopingReasoningText()
	var (
		mu             sync.Mutex
		streamAborted  bool
		abortedCtxErr  error
		bytesDelivered int
		call2Req       engine.ChatRequest
	)

	eng := &fakeEngine{
		chatHandler: func(ctx context.Context, callNum int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			if callNum == 1 {
				for off := 0; off < len(loopText); off += 64 {
					end := min(off+64, len(loopText))
					if err := onChunk(engine.ChatChunk{ReasoningDelta: loopText[off:end]}); err != nil {
						mu.Lock()
						streamAborted = true
						abortedCtxErr = ctx.Err()
						bytesDelivered = end
						mu.Unlock()
						return err
					}
				}
				return onChunk(engine.ChatChunk{TextDelta: "should never reach here", FinishReason: "stop"})
			}
			mu.Lock()
			call2Req = req
			mu.Unlock()
			return onChunk(engine.ChatChunk{
				ReasoningDelta: "Applying direct response.",
				TextDelta:      "Recovered cleanly.",
				FinishReason:   "stop",
			})
		},
	}

	h := newTestHarness(t, eng, config.ModeSandboxAuto)
	if _, err := h.st.UpdateSession(t.Context(), h.sess.ID, store.SessionPatch{
		ParamsJSON: new(`{"temperature":0.2,"reasoning_effort":"high"}`),
	}); err != nil {
		t.Fatalf("UpdateSession: %v", err)
	}

	events := startEventCollector(t, h.mgr, h.sess.ID)

	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "Fix the bug"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	sess := waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)
	if sess.PauseReason != store.PauseReasonNone {
		t.Fatalf("expected clean idle finish after recovery, got pause_reason=%q", sess.PauseReason)
	}

	mu.Lock()
	aborted := streamAborted
	ctxErr := abortedCtxErr
	delivered := bytesDelivered
	req2 := call2Req
	mu.Unlock()

	if !aborted || ctxErr == nil {
		t.Fatalf("expected call 1 stream to abort mid-flight with cancelled context, aborted=%v ctxErr=%v", aborted, ctxErr)
	}
	if delivered >= len(loopText) {
		t.Fatalf("expected abort before consuming full %d-byte loop, delivered=%d", len(loopText), delivered)
	}
	if req2.RepetitionPenalty == nil || *req2.RepetitionPenalty < 1.12 {
		t.Fatalf("expected retry repetition_penalty >= 1.12, got %v", req2.RepetitionPenalty)
	}
	if req2.Temperature == nil || *req2.Temperature < 0.6 {
		t.Fatalf("expected retry temperature raised to >= 0.6, got %v", req2.Temperature)
	}
	if req2.ReasoningEffort != "high" {
		t.Fatalf("expected reasoning_effort preserved for KV cache, got %q", req2.ReasoningEffort)
	}
	if len(req2.Messages) == 0 {
		t.Fatal("expected messages on call 2")
	}
	lastMsg, _ := req2.Messages[len(req2.Messages)-1].Content.(string)
	if !strings.Contains(lastMsg, "[Loop guard]") || !strings.Contains(lastMsg, "unpersisted draft generation") {
		t.Fatalf("expected ephemeral [Loop guard] unpersisted-draft nudge on retry, got %q", lastMsg)
	}

	if !hasWarningCode(events.stop(), "STEP_REPETITION_LOOP_ABORTED") {
		t.Fatal("expected STEP_REPETITION_LOOP_ABORTED warning event")
	}

	msgs, partsByMsg, err := h.st.ListMessages(t.Context(), h.sess.ID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(msgs) != 2 {
		t.Fatalf("expected only user + recovered assistant persisted (no aborted loop or ephemeral nudge), got %d messages", len(msgs))
	}
	for _, p := range partsByMsg[msgs[1].ID] {
		if p.TextBody != nil && strings.Contains(*p.TextBody, "Making the call right now.") {
			t.Fatalf("aborted looping reasoning leaked into persisted SQLite message: %q", *p.TextBody)
		}
	}
}

func TestStreamingRepetitionLoopExhaustedPausesSession(t *testing.T) {
	t.Parallel()

	periodicUnit := "This exact sentence keeps repeating without making any meaningful forward progress at all. "
	periodicLoop := strings.Repeat(periodicUnit, 80)

	var calls int
	var mu sync.Mutex
	eng := &fakeEngine{
		chatHandler: func(_ context.Context, _ int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			mu.Lock()
			calls++
			mu.Unlock()
			for off := 0; off < len(periodicLoop); off += 96 {
				end := min(off+96, len(periodicLoop))
				if err := onChunk(engine.ChatChunk{TextDelta: periodicLoop[off:end]}); err != nil {
					return err
				}
			}
			return onChunk(engine.ChatChunk{FinishReason: "stop"})
		},
	}

	h := newTestHarness(t, eng, config.ModeSandboxAuto)
	events := startEventCollector(t, h.mgr, h.sess.ID)

	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "Trigger persistent loop"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	sess := waitForSessionStatus(t, h.st, h.sess.ID, store.SessionPaused)
	if sess.PauseReason != store.PauseReasonRepeatedToolErrors {
		t.Fatalf("expected pause_reason=%q, got %q", store.PauseReasonRepeatedToolErrors, sess.PauseReason)
	}

	mu.Lock()
	gotCalls := calls
	mu.Unlock()
	if gotCalls != 3 {
		t.Fatalf("expected 3 total attempts (initial + 2 retries), got %d", gotCalls)
	}

	// finishPausedWithDetail updates the session status before publishing the
	// turn.completed event, so waitForSessionStatus can return before the event
	// is emitted. Poll for it instead of assuming it arrived with the status.
	var sawCompleted bool
	var payload struct {
		FinishReason string `json:"finish_reason"`
		PauseDetail  string `json:"pause_detail"`
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !sawCompleted {
		for _, ev := range events.snapshot() {
			if ev.Type != "turn.completed" {
				continue
			}
			if json.Unmarshal(ev.Payload, &payload) == nil {
				sawCompleted = true
				break
			}
		}
		if !sawCompleted {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if !sawCompleted {
		t.Fatal("expected turn.completed SSE event for repetition_loop pause")
	}
	if payload.FinishReason != "repetition_loop" || payload.PauseDetail == "" {
		t.Fatalf("unexpected turn.completed payload: %+v", payload)
	}

	msgs, _, err := h.st.ListMessages(t.Context(), h.sess.ID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("expected only original user message persisted when all assistant attempts aborted, got %d", len(msgs))
	}
}

func TestTruncatedLengthFinishContinuesInsteadOfIdle(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		call2Req engine.ChatRequest
		calls    int
	)
	eng := &fakeEngine{
		chatHandler: func(_ context.Context, callNum int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			mu.Lock()
			calls = callNum
			if callNum == 2 {
				call2Req = req
			}
			mu.Unlock()
			if callNum == 1 {
				return onChunk(engine.ChatChunk{
					ReasoningDelta: "Short preamble reasoning before hitting ceiling.",
					TextDelta:      "Inspecting the workspace now...",
					FinishReason:   "length",
					Usage:          &engine.ChatUsage{PromptTokens: 1200, CompletionTokens: 16384, ReasoningTokens: 16128},
				})
			}
			return onChunk(engine.ChatChunk{
				TextDelta:    "Completed after continuation.",
				FinishReason: "stop",
				Usage:        &engine.ChatUsage{PromptTokens: 1500, CompletionTokens: 42},
			})
		},
	}

	h := newTestHarness(t, eng, config.ModeSandboxAuto)
	events := startEventCollector(t, h.mgr, h.sess.ID)

	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "Run task"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	sess := waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)
	if sess.PauseReason != store.PauseReasonNone {
		t.Fatalf("expected clean idle finish, got pause_reason=%q", sess.PauseReason)
	}

	mu.Lock()
	gotCalls := calls
	req2 := call2Req
	mu.Unlock()
	if gotCalls != 2 {
		t.Fatalf("expected continuation call 2 after length finish, got %d calls", gotCalls)
	}
	if req2.RepetitionPenalty == nil || *req2.RepetitionPenalty < 1.12 {
		t.Fatalf("expected boosted repetition_penalty on length continuation, got %v", req2.RepetitionPenalty)
	}
	lastContent, _ := req2.Messages[len(req2.Messages)-1].Content.(string)
	if !strings.Contains(lastContent, "[Output limit reached]") {
		t.Fatalf("expected ephemeral [Output limit reached] nudge, got %q", lastContent)
	}
	if !hasWarningCode(events.stop(), "STEP_TRUNCATED_LENGTH") {
		t.Fatal("expected STEP_TRUNCATED_LENGTH warning event")
	}

	msgs, _, err := h.st.ListMessages(t.Context(), h.sess.ID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	for _, m := range msgs {
		if m.Role == store.RoleUser && m.Seq > 1 {
			t.Fatalf("ephemeral continuation nudge must not be persisted as user message (seq=%d)", m.Seq)
		}
	}
}

func TestDegenerateReasoningSanitizedOnReplayAndCompaction(t *testing.T) {
	t.Parallel()

	cleanReasoning := "Checked internal/loop/turn.go and verified handler registration."
	loopReasoning := testLoopingReasoningText()

	var (
		mu             sync.Mutex
		capturedChat   engine.ChatRequest
		capturedComp   engine.CompactRequest
		sawCompactCall bool
	)
	eng := &fakeEngine{
		chatHandler: func(_ context.Context, _ int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			mu.Lock()
			if len(capturedChat.Messages) == 0 {
				capturedChat = req
			}
			mu.Unlock()
			return onChunk(engine.ChatChunk{TextDelta: "All set.", FinishReason: "stop"})
		},
		compactFn: func(_ context.Context, _ int, req engine.CompactRequest) (engine.CompactResponse, error) {
			mu.Lock()
			capturedComp = req
			sawCompactCall = true
			mu.Unlock()
			return engine.CompactResponse{
				Decisions: []engine.CompactDecision{
					{Index: 1, Action: "summarize"},
					{Index: 2, Action: "summarize"},
				},
			}, nil
		},
	}

	h := newTestHarness(t, eng, config.ModeSandboxAuto)
	appendMsg := func(role store.MessageRole, reasoning, text string) {
		t.Helper()
		var parts []store.MessagePart
		seq := 1
		if reasoning != "" {
			r := reasoning
			parts = append(parts, store.MessagePart{ID: store.NewID(), Seq: seq, Kind: store.PartReasoning, TextBody: &r})
			seq++
		}
		if text != "" {
			txt := text
			parts = append(parts, store.MessagePart{ID: store.NewID(), Seq: seq, Kind: store.PartText, TextBody: &txt})
		}
		if _, err := h.st.AppendMessage(t.Context(), store.Message{SessionID: h.sess.ID, Role: role}, parts); err != nil {
			t.Fatalf("AppendMessage(%s): %v", role, err)
		}
	}

	appendMsg(store.RoleUser, "", "Step 1")
	appendMsg(store.RoleAssistant, cleanReasoning, "Done step 1.")
	appendMsg(store.RoleUser, "", "Step 2")
	appendMsg(store.RoleAssistant, loopReasoning, "Done step 2.")

	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "Step 3"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	mu.Lock()
	msgs := capturedChat.Messages
	mu.Unlock()

	var assistantReasons []string
	for _, cm := range msgs {
		if cm.Role == "assistant" {
			assistantReasons = append(assistantReasons, cm.ReasoningContent)
		}
	}
	if len(assistantReasons) != 2 {
		t.Fatalf("expected 2 historical assistant messages in replay, got %d", len(assistantReasons))
	}
	if assistantReasons[0] != cleanReasoning {
		t.Fatalf("clean reasoning must stay byte-identical for KV cache: got %q", assistantReasons[0])
	}
	if !strings.Contains(assistantReasons[1], "[Repetitive reasoning truncated]") {
		t.Fatalf("degenerate historical reasoning must be sanitized, got len=%d", len(assistantReasons[1]))
	}
	if len(assistantReasons[1]) >= 1200 {
		t.Fatalf("sanitized historical reasoning too large: %d bytes", len(assistantReasons[1]))
	}

	// Verify compaction previews also sanitize the looping reasoning instead of passing raw garbage.
	if _, _, err := h.mgr.CompactNow(t.Context(), h.sess.ID, 2); err != nil {
		t.Fatalf("CompactNow: %v", err)
	}
	mu.Lock()
	compCalled := sawCompactCall
	compReq := capturedComp
	mu.Unlock()
	if !compCalled {
		t.Fatal("expected Compact sidecar call")
	}
	var sawSanitizedPreview bool
	for _, turn := range compReq.Turns {
		if strings.Contains(turn.Text, "[Repetitive reasoning truncated]") {
			sawSanitizedPreview = true
		}
		if strings.Contains(turn.Text, "Making the call right now.\nActually, wait a second") && len(turn.Text) > 2000 {
			t.Fatalf("compaction preview leaked unsanitized looping reasoning (len=%d)", len(turn.Text))
		}
	}
	if !sawSanitizedPreview {
		t.Fatalf("expected sanitized reasoning preview in compaction payload: %+v", compReq.Turns)
	}
}

func TestAutopilotSuperviseTriggeredByConsecutiveHighReasoningAnomalies(t *testing.T) {
	t.Parallel()

	var (
		mu      sync.Mutex
		supReqs []engine.SuperviseRequest
	)
	eng := &fakeSupervisedEngine{
		fakeEngine: &fakeEngine{
			chatHandler: func(_ context.Context, callNum int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				switch callNum {
				case 1, 2:
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "tc_" + string(rune('0'+callNum)), Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "run_shell",
								Arguments: `{"command":"echo ok"}`,
							},
						}},
						FinishReason: "tool_calls",
						Usage:        &engine.ChatUsage{PromptTokens: 2000, CompletionTokens: 9600, ReasoningTokens: 9500},
					})
				default:
					return onChunk(engine.ChatChunk{
						TextDelta:    "Finished cleanly.",
						FinishReason: "stop",
						Usage:        &engine.ChatUsage{PromptTokens: 2200, CompletionTokens: 30, ReasoningTokens: 10},
					})
				}
			},
		},
		superviseFn: func(_ context.Context, _ int, req engine.SuperviseRequest) (engine.SuperviseResponse, error) {
			mu.Lock()
			supReqs = append(supReqs, req)
			mu.Unlock()
			return engine.SuperviseResponse{Verdict: "continue", Confidence: 0.9}, nil
		},
	}

	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	h := newAutopilotHarness(t, eng, config.ModeSandboxAuto, `{"autopilot":true}`, loop.WithClock(func() time.Time { return now }))

	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "Run two heavy-reasoning steps"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	mu.Lock()
	reqs := append([]engine.SuperviseRequest(nil), supReqs...)
	mu.Unlock()

	if len(reqs) == 0 {
		t.Fatal("expected Supervise to trigger on step 2 after 2 consecutive high-reasoning steps")
	}
	if reqs[0].ExitCode != nil {
		t.Fatalf("expected nil ExitCode on interactive Supervise request, got %v", *reqs[0].ExitCode)
	}
	if !strings.Contains(reqs[0].TailOutput, "[assistant:high_reasoning]") {
		t.Fatalf("expected [assistant:high_reasoning] in Supervise TailOutput, got %q", reqs[0].TailOutput)
	}
}
