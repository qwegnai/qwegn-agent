package loop_test

import (
	"context"
	"encoding/base64"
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

	"go.uber.org/goleak"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/mcp"
	"github.com/qwegnai/qwegn-agent/internal/policy"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/tools"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

type fakeEngine struct {
	mu            sync.Mutex
	contextBudget int
	chatHandler   func(ctx context.Context, callNum int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error
	compactFn     func(ctx context.Context, callNum int, req engine.CompactRequest) (engine.CompactResponse, error)
	chatCalls     int
	compactCalls  int
}

func (f *fakeEngine) Info(_ context.Context) (engine.EngineInfo, error) {
	b := f.contextBudget
	if b <= 0 {
		b = 32768
	}
	return engine.EngineInfo{
		Version:       "1.0.0",
		ModelLoaded:   true,
		ModelName:     "test-model",
		ContextBudget: b,
	}, nil
}

func (f *fakeEngine) StreamChat(ctx context.Context, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
	f.mu.Lock()
	f.chatCalls++
	n := f.chatCalls
	h := f.chatHandler
	f.mu.Unlock()
	if h != nil {
		return h(ctx, n, req, onChunk)
	}
	return onChunk(engine.ChatChunk{TextDelta: "ok", FinishReason: "stop"})
}

func (f *fakeEngine) Compact(ctx context.Context, req engine.CompactRequest) (engine.CompactResponse, error) {
	f.mu.Lock()
	f.compactCalls++
	n := f.compactCalls
	fn := f.compactFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, n, req)
	}
	return engine.CompactResponse{FallbackUsed: true}, nil
}

type fakeGuard struct {
	resp engine.GuardResponse
}

func (g *fakeGuard) Guard(_ context.Context, _ engine.GuardRequest) (engine.GuardResponse, error) {
	return g.resp, nil
}

type testHarness struct {
	dataDir string
	wsDir   string
	homeDir string
	st      *store.Store
	cfgMgr  *config.Manager
	eng     *fakeEngine
	mgr     *loop.Manager
	sess    store.Session
}

func newTestHarness(t *testing.T, eng *fakeEngine, mode config.ApprovalMode) *testHarness {
	t.Helper()
	base := t.TempDir()
	dataDir := filepath.Join(base, "qwg", "agent")
	wsDir := filepath.Join(base, "workspace")
	homeDir := filepath.Join(base, "home")
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}

	cfgMgr, err := config.NewManager(dataDir)
	if err != nil {
		t.Fatalf("config.NewManager: %v", err)
	}
	st, err := store.Open(t.Context(), dataDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	allowDecision := "allow"
	eval, err := policy.NewEvaluator(cfgMgr, &fakeGuard{
		resp: engine.GuardResponse{
			Decision:      "allow",
			Confidence:    0.95,
			ModelDecision: &allowDecision,
		},
	})
	if err != nil {
		t.Fatalf("policy.NewEvaluator: %v", err)
	}
	reg, err := tools.NewRegistry(tools.RegistryDeps{Blobs: st})
	if err != nil {
		t.Fatalf("tools.NewRegistry: %v", err)
	}

	mgr, err := loop.NewManager(loop.Deps{
		Store:        st,
		Settings:     cfgMgr,
		Engine:       eng,
		Policy:       eval,
		Tools:        reg,
		DataDir:      dataDir,
		AgentDataDir: filepath.Join(base, "qwg"),
		RealHomeDir:  homeDir,
	})
	if err != nil {
		t.Fatalf("loop.NewManager: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = mgr.Shutdown(ctx)
	})

	sess, err := st.CreateSession(t.Context(), store.Session{
		Title:         "Test Session",
		WorkspacePath: wsDir,
		ApprovalMode:  mode,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	return &testHarness{
		dataDir: dataDir,
		wsDir:   wsDir,
		homeDir: homeDir,
		st:      st,
		cfgMgr:  cfgMgr,
		eng:     eng,
		mgr:     mgr,
		sess:    sess,
	}
}

func waitForSessionStatus(t *testing.T, st *store.Store, sessID string, want ...store.SessionStatus) store.Session {
	t.Helper()
	// Generous deadline: multi-step autopilot tests (e.g. the 28-step
	// ergonomic-cap test) run many loop iterations; under -race and parallel
	// suite load each iteration can take hundreds of ms, so a tight 5s cap
	// was flaky. Turns still complete in ms normally; this only bounds hangs.
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		s, err := st.GetSession(t.Context(), sessID)
		if err == nil && slices.Contains(want, s.Status) {
			return s
		}
		time.Sleep(10 * time.Millisecond)
	}
	s, _ := st.GetSession(t.Context(), sessID)
	t.Fatalf("timed out waiting for session %s status in %v; current=%s", sessID, want, s.Status)
	return store.Session{}
}

func TestEventHubRingReplayOverflowAndWireFormat(t *testing.T) {
	t.Parallel()
	hub := loop.NewEventHub(4)

	for i := range 6 {
		p, _ := json.Marshal(map[string]any{"n": i})
		hub.Publish("s1", loop.Event{Type: "assistant.delta", TurnID: "t1", Payload: p})
	}
	if hub.SnapshotSeq("s1") != 6 || hub.RingOldestSeq("s1") != 3 {
		t.Fatalf("unexpected ring bounds: head=%d oldest=%d", hub.SnapshotSeq("s1"), hub.RingOldestSeq("s1"))
	}

	// nil afterSeq => live tail only, zero replay, not overflowed.
	liveCh, _, overflow, unsubLive := hub.Subscribe(t.Context(), "s1", nil)
	defer unsubLive()
	if overflow || len(liveCh) != 0 {
		t.Fatalf("nil afterSeq should live-tail only: overflow=%v len=%d", overflow, len(liveCh))
	}

	// Explicit *afterSeq == 0 when oldest==3 => overflowed.
	zero := uint64(0)
	_, oldest, overflowZero, unsubZero := hub.Subscribe(t.Context(), "s1", &zero)
	defer unsubZero()
	if !overflowZero || oldest != 3 {
		t.Fatalf("expected overflow for after=0 when oldest=3: overflow=%v oldest=%d", overflowZero, oldest)
	}

	// Cursor > head => daemon restart overflow.
	future := uint64(99)
	_, _, overflowFuture, unsubFuture := hub.Subscribe(t.Context(), "s1", &future)
	defer unsubFuture()
	if !overflowFuture {
		t.Fatal("expected overflow when cursor > headSeq")
	}

	// Valid replay cursor == 4 => replays seq 5 and 6.
	four := uint64(4)
	repCh, _, overflowFour, unsubFour := hub.Subscribe(t.Context(), "s1", &four)
	defer unsubFour()
	if overflowFour || len(repCh) != 2 {
		t.Fatalf("expected 2 replayed events without overflow, got overflow=%v len=%d", overflowFour, len(repCh))
	}
	ev5 := <-repCh
	wire, err := ev5.MarshalWireData()
	if err != nil {
		t.Fatalf("MarshalWireData: %v", err)
	}
	var flat map[string]any
	if err := json.Unmarshal(wire, &flat); err != nil {
		t.Fatalf("unmarshal flat wire json: %v", err)
	}
	if flat["seq"] != float64(5) || flat["session_id"] != "s1" || flat["turn_id"] != "t1" || flat["n"] != float64(4) {
		t.Fatalf("unexpected flattened wire event: %v", flat)
	}
}

func TestTurnEditFileUndoDriftAndIdempotency(t *testing.T) {
	t.Parallel()

	eng := &fakeEngine{
		contextBudget: 65536,
		chatHandler: func(_ context.Context, callNum int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			if callNum == 1 {
				return onChunk(engine.ChatChunk{
					ReasoningDelta: "creating hello.txt",
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0,
						ID:    "call_edit_1",
						Type:  "function",
						Function: engine.ToolCallFunction{
							Name:      "edit_file",
							Arguments: `{"path":"hello.txt","action":"create","replacement":"hello world\n"}`,
						},
					}},
					FinishReason: "tool_calls",
					Usage:        &engine.ChatUsage{PromptTokens: 200, CompletionTokens: 30, TotalTokens: 230},
				})
			}
			return onChunk(engine.ChatChunk{
				TextDelta:    "Done creating hello.txt.",
				FinishReason: "stop",
				Usage:        &engine.ChatUsage{PromptTokens: 260, CompletionTokens: 12, TotalTokens: 272},
			})
		},
	}
	h := newTestHarness(t, eng, config.ModeSandboxAuto)

	// Invalid attachment magic bytes rejected cleanly.
	_, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{
		Content: "bad img",
		Attachments: []loop.AttachmentInput{{
			MIME:       "image/png",
			Name:       "fake.png",
			DataBase64: base64.StdEncoding.EncodeToString([]byte("not a png")),
		}},
	})
	if !errors.Is(err, loop.ErrInvalidTurnInput) {
		t.Fatalf("expected ErrInvalidTurnInput on MIME mismatch, got %v", err)
	}

	// Start turn with idempotency_key.
	req := loop.TurnRequest{Content: "create hello.txt", IdempotencyKey: "k-1"}
	info1, err := h.mgr.StartTurn(t.Context(), h.sess.ID, req)
	if err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	// Identical replay returns cached TurnInfo without spawning a second turn.
	info2, err := h.mgr.StartTurn(t.Context(), h.sess.ID, req)
	if err != nil || info2.TurnID != info1.TurnID {
		t.Fatalf("expected idempotent replay hit, got info2=%+v err=%v", info2, err)
	}
	// Mismatched payload with same key returns ErrIdempotencyConflict.
	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "different", IdempotencyKey: "k-1"}); !errors.Is(err, loop.ErrIdempotencyConflict) {
		t.Fatalf("expected ErrIdempotencyConflict, got %v", err)
	}

	finalSess := waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)
	if finalSess.SummaryFiles != 1 {
		t.Fatalf("expected summary_files=1, got %d", finalSess.SummaryFiles)
	}

	data, err := os.ReadFile(filepath.Join(h.wsDir, "hello.txt"))
	if err != nil || string(data) != "hello world\n" {
		t.Fatalf("unexpected hello.txt content: %q err=%v", string(data), err)
	}

	snap, err := h.mgr.SessionSnapshot(t.Context(), h.sess.ID)
	if err != nil || len(snap.ToolRuns) != 1 || snap.SnapshotSeq == 0 {
		t.Fatalf("unexpected SessionSnapshot: runs=%d seq=%d err=%v", len(snap.ToolRuns), snap.SnapshotSeq, err)
	}
	editRunID := snap.ToolRuns[0].ID

	// Mutate file externally to trigger SHA-256 UndoDriftError.
	if err := os.WriteFile(filepath.Join(h.wsDir, "hello.txt"), []byte("drifted\n"), 0o600); err != nil {
		t.Fatalf("write drift: %v", err)
	}
	if _, err := h.mgr.UndoToolRun(t.Context(), editRunID, false); !errors.Is(err, loop.ErrUndoDrift) {
		t.Fatalf("expected ErrUndoDrift, got %v", err)
	}

	// Force undo deletes the created file and marks tool_run undone.
	undoRes, err := h.mgr.UndoToolRun(t.Context(), editRunID, true)
	if err != nil || !undoRes.Forced || undoRes.EditAction != store.EditActionCreate {
		t.Fatalf("UndoToolRun force: res=%+v err=%v", undoRes, err)
	}
	if _, err := os.Stat(filepath.Join(h.wsDir, "hello.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected hello.txt deleted on undo create, stat err=%v", err)
	}
	// Second undo rejected as ErrUndoUnsupported.
	if _, err := h.mgr.UndoToolRun(t.Context(), editRunID, true); !errors.Is(err, loop.ErrUndoUnsupported) {
		t.Fatalf("expected ErrUndoUnsupported on second undo, got %v", err)
	}
}

func TestPauseRailsAndContinuePaused(t *testing.T) {
	t.Parallel()

	var stepCalls atomic.Int32
	eng := &fakeEngine{
		chatHandler: func(_ context.Context, _ int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			n := stepCalls.Add(1)
			if n <= 2 {
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0,
						ID:    "call_r",
						Type:  "function",
						Function: engine.ToolCallFunction{
							Name:      "read_file",
							Arguments: `{"path":"README.md"}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			}
			return onChunk(engine.ChatChunk{TextDelta: "finished after continue", FinishReason: "stop"})
		},
	}
	h := newTestHarness(t, eng, config.ModeSandboxAuto)
	if err := os.WriteFile(filepath.Join(h.wsDir, "README.md"), []byte("hi\n"), 0o600); err != nil {
		t.Fatalf("write readme: %v", err)
	}
	maxSteps := 2
	if _, err := h.cfgMgr.PatchErgonomic(t.Context(), config.SettingsPatch{MaxStepsPerTurn: &maxSteps}); err != nil {
		t.Fatalf("patch max steps: %v", err)
	}

	evCh, _, _, unsub := h.mgr.Subscribe(t.Context(), h.sess.ID, nil)
	defer unsub()

	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "loop"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	paused := waitForSessionStatus(t, h.st, h.sess.ID, store.SessionPaused)
	if paused.PauseReason != store.PauseReasonMaxSteps {
		t.Fatalf("expected pause_reason=max_steps, got %q", paused.PauseReason)
	}

	if _, err := h.mgr.ContinuePaused(t.Context(), h.sess.ID, 2); err != nil {
		t.Fatalf("ContinuePaused: %v", err)
	}
	resumed := waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)
	if resumed.PauseReason != store.PauseReasonNone {
		t.Fatalf("expected cleared pause_reason, got %q", resumed.PauseReason)
	}

	var turnStartPayloads []map[string]any
drainLoop:
	for {
		select {
		case ev := <-evCh:
			if ev.Type == "turn.started" {
				var p map[string]any
				_ = json.Unmarshal(ev.Payload, &p)
				turnStartPayloads = append(turnStartPayloads, p)
			}
		default:
			break drainLoop
		}
	}
	if len(turnStartPayloads) != 2 {
		t.Fatalf("expected 2 turn.started events, got %d", len(turnStartPayloads))
	}
	if _, hasUM := turnStartPayloads[0]["user_message"]; !hasUM {
		t.Fatalf("expected initial turn.started to include user_message, got %v", turnStartPayloads[0])
	}
	if _, hasUM := turnStartPayloads[1]["user_message"]; hasUM {
		t.Fatalf("expected ContinuePaused turn.started to omit user_message, got %v", turnStartPayloads[1])
	}
}

func TestApprovalGateAndStopIsolation(t *testing.T) {
	t.Parallel()

	eng := &fakeEngine{
		contextBudget: 65536,
		chatHandler: func(_ context.Context, callNum int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			if callNum == 1 {
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0,
						ID:    "call_edit_ask",
						Type:  "function",
						Function: engine.ToolCallFunction{
							Name:      "edit_file",
							Arguments: `{"path":"approved.txt","action":"create","replacement":"yes\n"}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			}
			return onChunk(engine.ChatChunk{TextDelta: "all set", FinishReason: "stop"})
		},
	}
	h := newTestHarness(t, eng, config.ModeAsk)

	// Open SSE subscriber, then cancel it while turn awaits approval: must NOT stop the turn.
	subCtx, cancelSub := context.WithCancel(t.Context())
	zero := uint64(0)
	_, _, _, unsub := h.mgr.Subscribe(subCtx, h.sess.ID, &zero)

	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "create file"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionAwaitingApproval)

	// Disconnect SSE subscriber — turn MUST remain awaiting_approval!
	cancelSub()
	unsub()
	time.Sleep(30 * time.Millisecond)

	snap, err := h.mgr.SessionSnapshot(t.Context(), h.sess.ID)
	if err != nil || snap.Session.Status != store.SessionAwaitingApproval || len(snap.PendingApprovals) != 1 {
		t.Fatalf("SSE disconnect must not cancel turn: status=%s approvals=%d err=%v", snap.Session.Status, len(snap.PendingApprovals), err)
	}

	ap := snap.PendingApprovals[0]
	if !ap.CanApproveSession {
		t.Fatal("expected edit_file approval to allow approve_session")
	}
	if _, err := h.mgr.ResolveApproval(t.Context(), ap.ID, store.ApprovalApprovedOnce, "", ""); err != nil {
		t.Fatalf("ResolveApproval: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	if _, err := os.Stat(filepath.Join(h.wsDir, "approved.txt")); err != nil {
		t.Fatalf("expected approved.txt created after approval: %v", err)
	}

	// Verify SSE events emitted awaiting_approval -> running with real 65536 context_budget (M8 regression check).
	replayCh, _, _, unsubReplay := h.mgr.Subscribe(t.Context(), h.sess.ID, &zero)
	defer unsubReplay()
	var sawAwaiting65k, sawResumedRunning bool
	for len(replayCh) > 0 {
		ev := <-replayCh
		if ev.Type != "session.status" {
			continue
		}
		var body struct {
			Status        string `json:"status"`
			ContextBudget int    `json:"context_budget"`
		}
		if err := json.Unmarshal(ev.Payload, &body); err != nil {
			continue
		}
		if body.Status == "awaiting_approval" && body.ContextBudget == 65536 {
			sawAwaiting65k = true
		}
		if sawAwaiting65k && body.Status == "running" && body.ContextBudget == 65536 {
			sawResumedRunning = true
		}
	}
	if !sawAwaiting65k || !sawResumedRunning {
		t.Fatalf("expected awaiting_approval -> running session.status with context_budget=65536, got awaiting=%v resumed=%v", sawAwaiting65k, sawResumedRunning)
	}
}

func TestCompactionSummaryRetryOnTruncation(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var recorded []int
	eng := &fakeEngine{
		contextBudget: 4000,
		chatHandler: func(_ context.Context, callNum int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			mu.Lock()
			if req.MaxTokens != nil {
				recorded = append(recorded, *req.MaxTokens)
			}
			mu.Unlock()
			if callNum == 1 {
				// First attempt hits the token ceiling: the briefing is truncated.
				return onChunk(engine.ChatChunk{TextDelta: "partial summary", FinishReason: "length"})
			}
			return onChunk(engine.ChatChunk{TextDelta: "complete summary", FinishReason: "stop"})
		},
	}
	h := newTestHarness(t, eng, config.ModeSandboxAuto)
	for i := range 4 {
		u := "user prompt " + string(rune('A'+i))
		a := "assistant answer " + string(rune('A'+i))
		_, _ = h.st.AppendMessage(t.Context(), store.Message{SessionID: h.sess.ID, Role: store.RoleUser}, []store.MessagePart{{Kind: store.PartText, TextBody: &u}})
		_, _ = h.st.AppendMessage(t.Context(), store.Message{SessionID: h.sess.ID, Role: store.RoleAssistant}, []store.MessagePart{{Kind: store.PartText, TextBody: &a}})
	}

	comp, _, err := h.mgr.CompactNow(t.Context(), h.sess.ID, 2)
	if err != nil {
		t.Fatalf("CompactNow: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(recorded) < 2 {
		t.Fatalf("expected a retry with a larger budget, recorded chat budgets: %v", recorded)
	}
	if recorded[1] <= recorded[0] {
		t.Fatalf("expected retry budget > first budget, got %v", recorded)
	}
	if comp.SummaryText != "complete summary" {
		t.Fatalf("expected the retried (untruncated) summary, got %q", comp.SummaryText)
	}
}

func TestCompactionSummaryRejectsToolCallMarkup(t *testing.T) {
	t.Parallel()

	eng := &fakeEngine{
		contextBudget: 4000,
		chatHandler: func(_ context.Context, _ int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			// A primed summarizer echoes raw tool-call markup instead of prose.
			return onChunk(engine.ChatChunk{TextDelta: "<function=run_shell>\n  <parameter=command>\necho hi\n  </parameter>\n</function>", FinishReason: "stop"})
		},
	}
	h := newTestHarness(t, eng, config.ModeSandboxAuto)
	for i := range 4 {
		u := "user prompt " + string(rune('A'+i))
		a := strings.Repeat("assistant answer prose for the compaction savings guard ", 40) + string(rune('A'+i))
		_, _ = h.st.AppendMessage(t.Context(), store.Message{SessionID: h.sess.ID, Role: store.RoleUser}, []store.MessagePart{{Kind: store.PartText, TextBody: &u}})
		_, _ = h.st.AppendMessage(t.Context(), store.Message{SessionID: h.sess.ID, Role: store.RoleAssistant}, []store.MessagePart{{Kind: store.PartText, TextBody: &a}})
	}

	comp, _, err := h.mgr.CompactNow(t.Context(), h.sess.ID, 2)
	if err != nil {
		t.Fatalf("CompactNow: %v", err)
	}
	if strings.Contains(comp.SummaryText, "<function=run_shell>\n  <parameter=command>") {
		t.Fatalf("markup-dominated summary persisted as compaction briefing: %q", comp.SummaryText)
	}
	if !strings.Contains(comp.SummaryText, "- [seq ") {
		t.Fatalf("expected extractive fallback summary after markup rejection, got %q", comp.SummaryText)
	}
}

func TestCompactionShardRotationAndFallback(t *testing.T) {
	t.Parallel()

	var seenArchiveIDs []string
	var mu sync.Mutex
	eng := &fakeEngine{
		contextBudget: 4000,
		compactFn: func(_ context.Context, callNum int, req engine.CompactRequest) (engine.CompactResponse, error) {
			mu.Lock()
			if req.ArchiveSessionID == nil {
				seenArchiveIDs = append(seenArchiveIDs, "<nil>")
			} else {
				seenArchiveIDs = append(seenArchiveIDs, *req.ArchiveSessionID)
			}
			mu.Unlock()
			// First two calls simulate 16 MiB episodic cap rejection to test shard rotation + nil fallback.
			if callNum <= 2 {
				return engine.CompactResponse{EpisodicRejected400: true}, nil
			}
			return engine.CompactResponse{FallbackUsed: true}, nil
		},
		chatHandler: func(_ context.Context, _ int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			return onChunk(engine.ChatChunk{TextDelta: "Merged summary of prior turns.", FinishReason: "stop"})
		},
	}
	h := newTestHarness(t, eng, config.ModeSandboxAuto)

	// Seed 4 user+assistant turns (8 messages) so atomic grouping has unpinned history.
	for i := range 4 {
		u := "user prompt " + string(rune('A'+i))
		a := "assistant answer " + string(rune('A'+i))
		_, _ = h.st.AppendMessage(t.Context(), store.Message{SessionID: h.sess.ID, Role: store.RoleUser}, []store.MessagePart{{Kind: store.PartText, TextBody: &u}})
		_, _ = h.st.AppendMessage(t.Context(), store.Message{SessionID: h.sess.ID, Role: store.RoleAssistant}, []store.MessagePart{{Kind: store.PartText, TextBody: &a}})
	}

	comp, _, err := h.mgr.CompactNow(t.Context(), h.sess.ID, 2)
	if err != nil {
		t.Fatalf("CompactNow: %v", err)
	}
	if !comp.FallbackUsed || comp.SummaryText == "" {
		t.Fatalf("unexpected Compaction result: %+v", comp)
	}

	expectedShards := []string{h.sess.ID, h.sess.ID + "_e2", "<nil>"}
	mu.Lock()
	gotShards := slices.Clone(seenArchiveIDs)
	mu.Unlock()
	if !slices.Equal(gotShards, expectedShards) {
		t.Fatalf("expected shard rotation sequence %v, got %v", expectedShards, gotShards)
	}

	updatedSess, err := h.st.GetSession(t.Context(), h.sess.ID)
	if err != nil || updatedSess.QwgSessionID != h.sess.ID+"_e2" {
		t.Fatalf("expected persisted qwg_session_id=%s_e2, got %q err=%v", h.sess.ID, updatedSess.QwgSessionID, err)
	}
	shards := loop.EpisodicShardIDs(updatedSess.ID, updatedSess.QwgSessionID)
	if len(shards) != 2 || shards[0] != updatedSess.ID || shards[1] != updatedSess.ID+"_e2" {
		t.Fatalf("unexpected EpisodicShardIDs: %v", shards)
	}
}

// TestCompactNowNoopKeepsTranscriptIntact verifies that manual compaction on a session whose
// messages all fit inside the retained tail is a noop: nothing is persisted, tokens are unchanged,
// messages stay active, and CoversThroughSeq never claims new coverage (no false UI badges).
func TestCompactNowNoopKeepsTranscriptIntact(t *testing.T) {
	t.Parallel()

	eng := &fakeEngine{contextBudget: 4000}
	h := newTestHarness(t, eng, config.ModeSandboxAuto)

	u := "only message"
	if _, err := h.st.AppendMessage(t.Context(), store.Message{SessionID: h.sess.ID, Role: store.RoleUser}, []store.MessagePart{{Kind: store.PartText, TextBody: &u}}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}

	comp, noop, err := h.mgr.CompactNow(t.Context(), h.sess.ID, 6)
	if err != nil {
		t.Fatalf("CompactNow: %v", err)
	}
	if !noop {
		t.Fatalf("expected noop compaction for single-group session, got %+v", comp)
	}
	if comp.CoversThroughSeq != 0 {
		t.Fatalf("noop compaction must not claim new seq coverage, got %d", comp.CoversThroughSeq)
	}
	if comp.TokensBefore != comp.TokensAfter {
		t.Fatalf("noop tokens must be unchanged: before=%d after=%d", comp.TokensBefore, comp.TokensAfter)
	}
	rows, err := h.st.ListCompactions(t.Context(), h.sess.ID)
	if err != nil {
		t.Fatalf("ListCompactions: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("noop compaction must not persist a compactions row, got %d", len(rows))
	}
	msgs, _, err := h.st.ListMessages(t.Context(), h.sess.ID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	for _, m := range msgs {
		if m.CompactionState != store.CompactionActive {
			t.Fatalf("noop compaction must leave messages active, seq=%d state=%q", m.Seq, m.CompactionState)
		}
	}
}

func TestStopSessionCancelsPendingApprovalAndRepeatedErrorsPause(t *testing.T) {
	t.Parallel()

	// 1. Non-read-only compound shell command awaits approval (can_approve_session=false), rejects approve_session, then StopSession cancels cleanly.
	// (Ask mode auto-allows AST-proven read-only compounds like `echo a && echo b`, so the
	// file redirect below keeps this command on the approval path.)
	eng1 := &fakeEngine{
		chatHandler: func(_ context.Context, _ int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			return onChunk(engine.ChatChunk{
				ToolCallDeltas: []engine.ToolCallDelta{{
					Index: 0,
					ID:    "call_sh",
					Type:  "function",
					Function: engine.ToolCallFunction{
						Name:      "run_shell",
						Arguments: `{"command":"echo a > out.txt && cat out.txt"}`,
					},
				}},
				FinishReason: "tool_calls",
			})
		},
	}
	h1 := newTestHarness(t, eng1, config.ModeAsk)
	if _, err := h1.mgr.StartTurn(t.Context(), h1.sess.ID, loop.TurnRequest{Content: "run compound"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	waitForSessionStatus(t, h1.st, h1.sess.ID, store.SessionAwaitingApproval)

	snap, err := h1.mgr.SessionSnapshot(t.Context(), h1.sess.ID)
	if err != nil || len(snap.PendingApprovals) != 1 {
		t.Fatalf("expected 1 pending approval, got %d err=%v", len(snap.PendingApprovals), err)
	}
	if snap.PendingApprovals[0].CanApproveSession {
		t.Fatal("compound shell command must have can_approve_session=false")
	}
	if _, err := h1.mgr.ResolveApproval(t.Context(), snap.PendingApprovals[0].ID, store.ApprovalApprovedSession, "", ""); !errors.Is(err, loop.ErrApproveSessionNotAllowed) {
		t.Fatalf("expected ErrApproveSessionNotAllowed, got %v", err)
	}

	stopped, err := h1.mgr.StopSession(t.Context(), h1.sess.ID)
	if err != nil || !stopped {
		t.Fatalf("StopSession: stopped=%v err=%v", stopped, err)
	}
	waitForSessionStatus(t, h1.st, h1.sess.ID, store.SessionIdle)
	afterStop, err := h1.mgr.SessionSnapshot(t.Context(), h1.sess.ID)
	if err != nil || len(afterStop.PendingApprovals) != 0 || h1.mgr.ActiveRunCount() != 0 {
		t.Fatalf("StopSession must clear pending approvals and active runs: pending=%d active=%d", len(afterStop.PendingApprovals), h1.mgr.ActiveRunCount())
	}

	// 2. Repeated consecutive tool errors trigger PauseReasonRepeatedToolErrors.
	eng2 := &fakeEngine{
		chatHandler: func(_ context.Context, _ int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			return onChunk(engine.ChatChunk{
				ToolCallDeltas: []engine.ToolCallDelta{{
					Index: 0,
					ID:    "call_missing",
					Type:  "function",
					Function: engine.ToolCallFunction{
						Name:      "read_file",
						Arguments: `{"path":"does-not-exist.txt"}`,
					},
				}},
				FinishReason: "tool_calls",
			})
		},
	}
	h2 := newTestHarness(t, eng2, config.ModeSandboxAuto)
	maxErrs := 2
	if _, err := h2.cfgMgr.PatchErgonomic(t.Context(), config.SettingsPatch{MaxConsecutiveToolErrors: &maxErrs}); err != nil {
		t.Fatalf("patch max errors: %v", err)
	}
	if _, err := h2.mgr.StartTurn(t.Context(), h2.sess.ID, loop.TurnRequest{Content: "trigger errors"}); err != nil {
		t.Fatalf("StartTurn err rail: %v", err)
	}
	paused := waitForSessionStatus(t, h2.st, h2.sess.ID, store.SessionPaused)
	if paused.PauseReason != store.PauseReasonRepeatedToolErrors {
		t.Fatalf("expected pause_reason=repeated_tool_errors, got %q", paused.PauseReason)
	}
}

func TestAtomicCompactionNeverSplitsAssistantAndToolPair(t *testing.T) {
	t.Parallel()

	eng := &fakeEngine{
		contextBudget: 4000,
		compactFn: func(_ context.Context, _ int, req engine.CompactRequest) (engine.CompactResponse, error) {
			// Drop the assistant+tool atomic group by its firstSeq index.
			var decisions []engine.CompactDecision
			for _, turn := range req.Turns {
				if !turn.Pinned && turn.Role == "assistant" {
					decisions = append(decisions, engine.CompactDecision{Index: turn.Index, Action: "drop", Confidence: 0.95})
				}
			}
			return engine.CompactResponse{Decisions: decisions, FallbackUsed: false, ArchivedCount: len(decisions)}, nil
		},
	}
	h := newTestHarness(t, eng, config.ModeSandboxAuto)

	u1 := "step 1"
	_, _ = h.st.AppendMessage(t.Context(), store.Message{SessionID: h.sess.ID, Role: store.RoleUser}, []store.MessagePart{{Kind: store.PartText, TextBody: &u1}})
	tcJSON := `{"id":"c1","type":"function","function":{"name":"read_file","arguments":"{}"}}`
	_, _ = h.st.AppendMessage(t.Context(), store.Message{SessionID: h.sess.ID, Role: store.RoleAssistant}, []store.MessagePart{{Kind: store.PartToolCall, PayloadJSON: &tcJSON}})
	trBody := "file content"
	trMeta := `{"tool_call_id":"c1","tool_name":"read_file"}`
	_, _ = h.st.AppendMessage(t.Context(), store.Message{SessionID: h.sess.ID, Role: store.RoleTool}, []store.MessagePart{{Kind: store.PartToolResult, TextBody: &trBody, PayloadJSON: &trMeta}})
	// Tail 2 pinned groups.
	u2 := "step 2"
	a2 := "done 2"
	_, _ = h.st.AppendMessage(t.Context(), store.Message{SessionID: h.sess.ID, Role: store.RoleUser}, []store.MessagePart{{Kind: store.PartText, TextBody: &u2}})
	_, _ = h.st.AppendMessage(t.Context(), store.Message{SessionID: h.sess.ID, Role: store.RoleAssistant}, []store.MessagePart{{Kind: store.PartText, TextBody: &a2}})

	if _, _, err := h.mgr.CompactNow(t.Context(), h.sess.ID, 2); err != nil {
		t.Fatalf("CompactNow: %v", err)
	}
	msgs, _, err := h.st.ListMessages(t.Context(), h.sess.ID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	// Message seq 2 (assistant tool_call) and seq 3 (tool result) must share identical CompactionDropped state.
	if msgs[1].CompactionState != store.CompactionDropped || msgs[2].CompactionState != store.CompactionDropped {
		t.Fatalf("assistant+tool group split: assistant=%s tool=%s", msgs[1].CompactionState, msgs[2].CompactionState)
	}
}

func TestVideoAttachmentUsesVideoURLPart(t *testing.T) {
	t.Parallel()

	var seenContent any
	var mu sync.Mutex
	eng := &fakeEngine{
		chatHandler: func(_ context.Context, _ int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			mu.Lock()
			if len(req.Messages) >= 2 {
				seenContent = req.Messages[len(req.Messages)-1].Content
			}
			mu.Unlock()
			return onChunk(engine.ChatChunk{TextDelta: "saw video", FinishReason: "stop"})
		},
	}
	h := newTestHarness(t, eng, config.ModeSandboxAuto)

	// Minimal valid ISO-BMFF MP4 ftyp header.
	mp4Bytes := []byte{0x00, 0x00, 0x00, 0x14, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0x00, 0x00, 0x02, 0x00, 'i', 's', 'o', 'm'}
	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{
		Content: "describe clip",
		Attachments: []loop.AttachmentInput{{
			MIME:       "video/mp4",
			Name:       "clip.mp4",
			DataBase64: base64.StdEncoding.EncodeToString(mp4Bytes),
		}},
	}); err != nil {
		t.Fatalf("StartTurn video: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	mu.Lock()
	raw, _ := json.Marshal(seenContent)
	mu.Unlock()
	if !json.Valid(raw) || !slices.Contains([]string{string(raw)}, string(raw)) {
		t.Fatalf("invalid content json")
	}
	if !bytesContains(raw, `"type":"video_url"`) || !bytesContains(raw, `"video_url":{"url":"data:video/mp4;base64,`) {
		t.Fatalf("expected video_url multimodal part for video/mp4, got %s", string(raw))
	}
}

func TestCompactNowBlocksConcurrentStartTurnAndSendsTightEffTail(t *testing.T) {
	t.Parallel()

	inCompact := make(chan struct{})
	releaseCompact := make(chan struct{})
	var gotKeepTail atomic.Int64

	eng := &fakeEngine{
		contextBudget: 4000,
		compactFn: func(_ context.Context, _ int, req engine.CompactRequest) (engine.CompactResponse, error) {
			gotKeepTail.Store(int64(req.KeepTailCount))
			close(inCompact)
			<-releaseCompact
			return engine.CompactResponse{FallbackUsed: true}, nil
		},
	}
	h := newTestHarness(t, eng, config.ModeSandboxAuto)

	// 3 groups total with requested keepTail=6 -> manual compaction shrinks effTail to 2.
	for i := range 3 {
		u := "msg " + string(rune('1'+i))
		_, _ = h.st.AppendMessage(t.Context(), store.Message{SessionID: h.sess.ID, Role: store.RoleUser}, []store.MessagePart{{Kind: store.PartText, TextBody: &u}})
	}

	compactDone := make(chan error, 1)
	go func() {
		_, _, err := h.mgr.CompactNow(t.Context(), h.sess.ID, 6)
		compactDone <- err
	}()

	<-inCompact
	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "race"}); !errors.Is(err, loop.ErrSessionBusy) {
		t.Fatalf("expected ErrSessionBusy while CompactNow holds session reservation, got %v", err)
	}
	close(releaseCompact)
	if err := <-compactDone; err != nil {
		t.Fatalf("CompactNow failed: %v", err)
	}
	if gotKeepTail.Load() != 2 {
		t.Fatalf("expected tightened KeepTailCount=2 sent to sidecar, got %d", gotKeepTail.Load())
	}
}

func TestTurnMaxTokensDefaultClampedAndOverride(t *testing.T) {
	t.Parallel()

	var recorded []int
	var mu sync.Mutex
	eng := &fakeEngine{
		contextBudget: 65536,
		chatHandler: func(_ context.Context, _ int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			mu.Lock()
			if req.MaxTokens != nil {
				recorded = append(recorded, *req.MaxTokens)
			}
			mu.Unlock()
			return onChunk(engine.ChatChunk{TextDelta: "done", FinishReason: "stop"})
		},
	}
	h := newTestHarness(t, eng, config.ModeSandboxAuto)

	// 1. Large budget (65536): defaults to 16384.
	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "default"}); err != nil {
		t.Fatalf("StartTurn 1: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	// 2. Small budget (8192): clamped to budget/2 = 4096.
	eng.mu.Lock()
	eng.contextBudget = 8192
	eng.mu.Unlock()
	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "clamped"}); err != nil {
		t.Fatalf("StartTurn 2: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	// 3. Explicit params.max_tokens override (2048).
	eng.mu.Lock()
	eng.contextBudget = 65536
	eng.mu.Unlock()
	override := `{"max_tokens":2048}`
	if _, err := h.st.UpdateSession(t.Context(), h.sess.ID, store.SessionPatch{ParamsJSON: &override}); err != nil {
		t.Fatalf("UpdateSession: %v", err)
	}
	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "override"}); err != nil {
		t.Fatalf("StartTurn 3: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	mu.Lock()
	got := append([]int(nil), recorded...)
	mu.Unlock()
	want := []int{16384, 4096, 2048}
	if !slices.Equal(got, want) {
		t.Fatalf("recorded MaxTokens = %v, want %v", got, want)
	}
}

func TestWebToolsIncludedOnlyWhenEnabled(t *testing.T) {
	t.Parallel()

	var toolNames [][]string
	var mu sync.Mutex
	eng := &fakeEngine{
		chatHandler: func(_ context.Context, _ int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			names := make([]string, 0, len(req.Tools))
			for _, td := range req.Tools {
				names = append(names, td.Function.Name)
			}
			mu.Lock()
			toolNames = append(toolNames, names)
			mu.Unlock()
			return onChunk(engine.ChatChunk{TextDelta: "ok", FinishReason: "stop"})
		},
	}
	h := newTestHarness(t, eng, config.ModeSandboxAuto)

	// 1. Default (DefaultWebTools=false): frozen 8 tools only.
	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "turn 1"}); err != nil {
		t.Fatalf("StartTurn 1: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	// 2. Toggle per-session web_enabled=true: 8 + 3 = 11 tools.
	webOn := `{"web_enabled":true}`
	if _, err := h.st.UpdateSession(t.Context(), h.sess.ID, store.SessionPatch{ParamsJSON: &webOn}); err != nil {
		t.Fatalf("UpdateSession web_enabled=true: %v", err)
	}
	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "turn 2"}); err != nil {
		t.Fatalf("StartTurn 2: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	// 3. Disk-locked allow_web_tools=false overrides session web_enabled=true -> back to 8 tools.
	settingsPath := h.cfgMgr.Path()
	raw, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatalf("read settings: %v", err)
	}
	var disk map[string]any
	if err := json.Unmarshal(raw, &disk); err != nil {
		t.Fatalf("unmarshal settings: %v", err)
	}
	locked, _ := disk["locked"].(map[string]any)
	locked["allow_web_tools"] = false
	updated, _ := json.MarshalIndent(disk, "", "  ")
	if err := os.WriteFile(settingsPath, updated, 0o600); err != nil {
		t.Fatalf("write settings: %v", err)
	}
	if _, err := h.cfgMgr.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}

	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "turn 3"}); err != nil {
		t.Fatalf("StartTurn 3: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	mu.Lock()
	defer mu.Unlock()
	if len(toolNames) != 3 {
		t.Fatalf("expected 3 chat calls, got %d", len(toolNames))
	}
	if len(toolNames[0]) != 13 {
		t.Fatalf("disabled web tools count = %d, want 13: %v", len(toolNames[0]), toolNames[0])
	}
	wantEnabled := []string{
		"read_file", "search_files", "edit_file", "run_shell",
		"qwg_vault_query", "qwg_vault_status", "qwg_vault_mount", "qwg_episodic_recover",
		"update_plan", "ask_user", "manage_process", "delegate_task",
		"web_search", "web_fetch", "download_file", "manage_skills",
	}
	if !slices.Equal(toolNames[1], wantEnabled) {
		t.Fatalf("enabled web tools = %v, want %v", toolNames[1], wantEnabled)
	}
	if len(toolNames[2]) != 13 {
		t.Fatalf("disk-locked allow_web_tools=false count = %d, want 13: %v", len(toolNames[2]), toolNames[2])
	}
}

func bytesContains(b []byte, sub string) bool {
	return len(sub) == 0 || (len(b) >= len(sub) && indexString(string(b), sub) >= 0)
}

func indexString(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

func TestUndoLastTurnRevertsEditsDeletesMessagesAndRestoresPrompt(t *testing.T) {
	t.Parallel()

	eng := &fakeEngine{
		chatHandler: func(_ context.Context, call int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			switch call {
			case 1:
				return onChunk(engine.ChatChunk{TextDelta: "Turn one reply.", FinishReason: "stop"})
			case 2:
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0,
						ID:    "call_undo_turn",
						Type:  "function",
						Function: engine.ToolCallFunction{
							Name:      "edit_file",
							Arguments: `{"path":"note.txt","action":"create","replacement":"turn2\n"}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			default:
				return onChunk(engine.ChatChunk{TextDelta: "Turn two created note.txt.", FinishReason: "stop"})
			}
		},
	}
	h := newTestHarness(t, eng, config.ModeSandboxAuto)

	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "first question"}); err != nil {
		t.Fatalf("StartTurn 1: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{
		Content:     "create note.txt please",
		ContextRefs: []loop.ContextRef{{Kind: "skill", Label: "/test-skill", SkillName: "test-skill"}},
	}); err != nil {
		t.Fatalf("StartTurn 2: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)
	for range 100 {
		snapCheck, _ := h.mgr.SessionSnapshot(t.Context(), h.sess.ID)
		if snapCheck.LiveTurn == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	if _, err := os.Stat(filepath.Join(h.wsDir, "note.txt")); err != nil {
		t.Fatalf("expected note.txt before undo: %v", err)
	}

	res, err := h.mgr.UndoLastTurn(t.Context(), h.sess.ID, false)
	if err != nil {
		t.Fatalf("UndoLastTurn: %v", err)
	}
	if res.RestoredPrompt != "create note.txt please" || res.RemovedMessages < 2 || len(res.RevertedFiles) != 1 || res.RevertedFiles[0] != "note.txt" {
		t.Fatalf("unexpected UndoTurnResult: %+v", res)
	}
	if len(res.RestoredContextRefs) != 1 || res.RestoredContextRefs[0].Label != "/test-skill" {
		t.Fatalf("expected restored context ref, got %+v", res.RestoredContextRefs)
	}
	if _, statErr := os.Stat(filepath.Join(h.wsDir, "note.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("expected note.txt reverted/removed, stat err=%v", statErr)
	}

	snap, err := h.mgr.SessionSnapshot(t.Context(), h.sess.ID)
	if err != nil {
		t.Fatalf("SessionSnapshot: %v", err)
	}
	if len(snap.Messages) != 2 || len(snap.ToolRuns) != 0 {
		t.Fatalf("expected turn 1 only (2 msgs, 0 runs), got msgs=%d runs=%d", len(snap.Messages), len(snap.ToolRuns))
	}
}

func TestUpdatePlanToolPersistsAndEmitsSSE(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	dataDir := filepath.Join(base, "qwg", "agent")
	cfgMgr, err := config.NewManager(dataDir)
	if err != nil {
		t.Fatalf("config.NewManager: %v", err)
	}
	st, err := store.Open(t.Context(), dataDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	reg, err := tools.NewRegistry(tools.RegistryDeps{Blobs: st, Plans: st})
	if err != nil {
		t.Fatalf("tools.NewRegistry: %v", err)
	}
	eval, err := policy.NewEvaluator(cfgMgr, nil)
	if err != nil {
		t.Fatalf("policy.NewEvaluator: %v", err)
	}
	eng := &fakeEngine{
		chatHandler: func(_ context.Context, call int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			if call == 1 {
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0,
						ID:    "call_plan_1",
						Type:  "function",
						Function: engine.ToolCallFunction{
							Name:      "update_plan",
							Arguments: `{"title":"Feature Plan","items":[{"id":"1","title":"Step A","status":"done"},{"id":"2","title":"Step B","status":"in_progress"}]}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			}
			return onChunk(engine.ChatChunk{TextDelta: "Plan updated.", FinishReason: "stop"})
		},
	}
	mgr, err := loop.NewManager(loop.Deps{
		Store: st, Settings: cfgMgr, Engine: eng, Policy: eval, Tools: reg, DataDir: dataDir,
	})
	if err != nil {
		t.Fatalf("loop.NewManager: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = mgr.Shutdown(ctx)
	})

	sess, err := st.CreateSession(t.Context(), store.Session{Title: "Plan Test", ApprovalMode: config.ModeReadOnly})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	var zero uint64
	evCh, _, _, unsub := mgr.Subscribe(t.Context(), sess.ID, &zero)
	defer unsub()

	if _, err := mgr.StartTurn(t.Context(), sess.ID, loop.TurnRequest{Content: "make a plan"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	waitForSessionStatus(t, st, sess.ID, store.SessionIdle)

	var sawPlanEvent bool
	deadline := time.After(2 * time.Second)
	for !sawPlanEvent {
		select {
		case ev := <-evCh:
			if ev.Type == "plan.updated" && bytesContains(ev.Payload, "Feature Plan") {
				sawPlanEvent = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for plan.updated SSE event")
		}
	}

	snap, err := mgr.SessionSnapshot(t.Context(), sess.ID)
	if err != nil || snap.Plan == nil || snap.Plan.Title != "Feature Plan" || len(snap.Plan.Items) != 2 {
		t.Fatalf("unexpected SessionSnapshot plan: %+v err=%v", snap.Plan, err)
	}
}

func TestAskUserToolPausesAnswersAndResumesTurn(t *testing.T) {
	t.Parallel()

	t.Run("answer resumes turn and clears pending questions", func(t *testing.T) {
		t.Parallel()
		eng := &fakeEngine{
			chatHandler: func(_ context.Context, call int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				if call == 1 {
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0,
							ID:    "call_ask_1",
							Type:  "function",
							Function: engine.ToolCallFunction{
								Name:      "ask_user",
								Arguments: `{"question":"Pick environment","options":["staging","prod"],"allow_freeform":false}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				}
				lastMsg := req.Messages[len(req.Messages)-1]
				content, _ := lastMsg.Content.(string)
				if !stringsContains(content, `"selected_option":"staging"`) {
					return onChunk(engine.ChatChunk{TextDelta: "missing selection: " + content, FinishReason: "stop"})
				}
				return onChunk(engine.ChatChunk{TextDelta: "Deploying to staging.", FinishReason: "stop"})
			},
		}
		h := newTestHarness(t, eng, config.ModeReadOnly)

		var zero uint64
		evCh, _, _, unsub := h.mgr.Subscribe(t.Context(), h.sess.ID, &zero)
		defer unsub()

		if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "deploy"}); err != nil {
			t.Fatalf("StartTurn: %v", err)
		}
		waitForSessionStatus(t, h.st, h.sess.ID, store.SessionAwaitingApproval)

		snap, err := h.mgr.SessionSnapshot(t.Context(), h.sess.ID)
		if err != nil || len(snap.PendingQuestions) != 1 {
			t.Fatalf("expected 1 pending question, got %+v err=%v", snap.PendingQuestions, err)
		}
		qID := snap.PendingQuestions[0].ID

		if _, err := h.mgr.AnswerQuestion(t.Context(), qID, "not-an-option", ""); !errors.Is(err, loop.ErrInvalidQuestionAnswer) {
			t.Fatalf("expected ErrInvalidQuestionAnswer when allow_freeform=false, got %v", err)
		}

		if _, err := h.mgr.AnswerQuestion(t.Context(), qID, "", "staging"); err != nil {
			t.Fatalf("AnswerQuestion: %v", err)
		}
		waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

		var sawReq, sawRes bool
		deadline := time.After(2 * time.Second)
		for !sawReq || !sawRes {
			select {
			case ev := <-evCh:
				if ev.Type == "question.requested" {
					sawReq = true
				}
				if ev.Type == "question.resolved" {
					sawRes = true
				}
			case <-deadline:
				t.Fatalf("missing SSE question events: req=%v res=%v", sawReq, sawRes)
			}
		}

		snapAfter, _ := h.mgr.SessionSnapshot(t.Context(), h.sess.ID)
		if len(snapAfter.PendingQuestions) != 0 {
			t.Fatalf("expected 0 pending questions after answer, got %d", len(snapAfter.PendingQuestions))
		}
	})

	t.Run("stop cancels pending question and TTL expires cleanly", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		dataDir := filepath.Join(base, "qwg", "agent")
		cfgMgr, _ := config.NewManager(dataDir)
		st, _ := store.Open(t.Context(), dataDir)
		t.Cleanup(func() { _ = st.Close() })
		reg, _ := tools.NewRegistry(tools.RegistryDeps{Blobs: st, Plans: st})
		eval, _ := policy.NewEvaluator(cfgMgr, nil)

		eng := &fakeEngine{
			chatHandler: func(_ context.Context, call int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				if call == 1 {
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index:    0,
							ID:       "call_ask_exp",
							Type:     "function",
							Function: engine.ToolCallFunction{Name: "ask_user", Arguments: `{"question":"Wait forever?"}`},
						}},
						FinishReason: "tool_calls",
					})
				}
				return onChunk(engine.ChatChunk{TextDelta: "Done after timeout.", FinishReason: "stop"})
			},
		}
		mgr, err := loop.NewManager(loop.Deps{
			Store: st, Settings: cfgMgr, Engine: eng, Policy: eval, Tools: reg, DataDir: dataDir,
		}, loop.WithQuestionTTL(40*time.Millisecond))
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = mgr.Shutdown(ctx)
		})
		sess, _ := st.CreateSession(t.Context(), store.Session{Title: "ExpireQ", ApprovalMode: config.ModeReadOnly})
		if _, err := mgr.StartTurn(t.Context(), sess.ID, loop.TurnRequest{Content: "ask and expire"}); err != nil {
			t.Fatalf("StartTurn: %v", err)
		}
		waitForSessionStatus(t, st, sess.ID, store.SessionIdle)
	})
}

type fakeMCPWithSearch struct {
	called bool
}

func (f *fakeMCPWithSearch) CuratedDefinitions(_ context.Context) ([]mcp.ToolSchema, error) {
	return nil, nil
}

func (f *fakeMCPWithSearch) CallTool(_ context.Context, _, _, name string, _ json.RawMessage) (mcp.CallResult, error) {
	f.called = true
	return mcp.CallResult{Content: []byte(`{"ok":true,"tool":"` + name + `"}`)}, nil
}

func (f *fakeMCPWithSearch) SearchTools(_ context.Context, query, _ string, _ int) []mcp.CatalogTool {
	return []mcp.CatalogTool{{
		ServerName:  "github",
		ToolName:    "get_issue",
		Description: "Fetch GitHub issue for " + query,
		Status:      "connected",
	}}
}

func TestSearchMCPToolsDiscoveryAndBridge(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	dataDir := filepath.Join(base, "qwg", "agent")
	cfgMgr, _ := config.NewManager(dataDir)
	st, _ := store.Open(t.Context(), dataDir)
	t.Cleanup(func() { _ = st.Close() })

	mcpStub := &fakeMCPWithSearch{}
	reg, err := tools.NewRegistry(tools.RegistryDeps{Blobs: st, Plans: st, MCP: mcpStub, MCPSearch: mcpStub})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	eval, _ := policy.NewEvaluator(cfgMgr, nil)

	var seenTools []string
	eng := &fakeEngine{
		chatHandler: func(_ context.Context, call int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			if call == 1 {
				for _, td := range req.Tools {
					seenTools = append(seenTools, td.Function.Name)
				}
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index:    0,
						ID:       "call_srch",
						Type:     "function",
						Function: engine.ToolCallFunction{Name: "search_mcp_tools", Arguments: `{"query":"issue"}`},
					}},
					FinishReason: "tool_calls",
				})
			}
			if call == 2 {
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index:    0,
						ID:       "call_bridge",
						Type:     "function",
						Function: engine.ToolCallFunction{Name: "call_mcp_tool", Arguments: `{"server_name":"github","tool_name":"get_issue","arguments":{"number":42}}`},
					}},
					FinishReason: "tool_calls",
				})
			}
			return onChunk(engine.ChatChunk{TextDelta: "Fetched issue.", FinishReason: "stop"})
		},
	}

	mgr, err := loop.NewManager(loop.Deps{
		Store: st, Settings: cfgMgr, Engine: eng, Policy: eval, Tools: reg, DataDir: dataDir,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = mgr.Shutdown(ctx)
	})

	sess, _ := st.CreateSession(t.Context(), store.Session{Title: "MCP Search", ApprovalMode: config.ModeSandboxAuto})
	if err := st.AddSessionAllowRule(t.Context(), store.SessionAllowRule{SessionID: sess.ID, ToolName: "call_mcp_tool", Pattern: "call_mcp_tool:github/get_issue"}); err != nil {
		t.Fatalf("AddSessionAllowRule: %v", err)
	}

	if _, err := mgr.StartTurn(t.Context(), sess.ID, loop.TurnRequest{Content: "check issue 42"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	waitForSessionStatus(t, st, sess.ID, store.SessionIdle)

	if !mcpStub.called {
		t.Fatal("expected call_mcp_tool to invoke MCP after search_mcp_tools discovery")
	}
	if !slices.Contains(seenTools, "search_mcp_tools") || !slices.Contains(seenTools, "call_mcp_tool") {
		t.Fatalf("expected search_mcp_tools & call_mcp_tool in dynamic tool list, got %v", seenTools)
	}
}

func TestReasoningContentLatchedEffortEmptyRetryAndOrphanRepair(t *testing.T) {
	t.Parallel()

	var (
		mu            sync.Mutex
		seenReqs      []engine.ChatRequest
		callCount     int
		emptyRetries  int
		firstStepDone = make(chan struct{})
		releaseSecond = make(chan struct{})
	)
	_ = firstStepDone
	_ = releaseSecond

	eng := &fakeEngine{
		chatHandler: func(_ context.Context, _ int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			mu.Lock()
			callCount++
			c := callCount
			seenReqs = append(seenReqs, req)
			mu.Unlock()

			switch c {
			case 1:
				return onChunk(engine.ChatChunk{
					DecisionRoute:  "deep->xhigh (0.46, fallback)",
					ReasoningDelta: "thinking before tool",
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0, ID: "tc_1", Type: "function",
						Function: engine.ToolCallFunction{Name: "read_file", Arguments: `{"path":"note.txt"}`},
					}},
					FinishReason: "tool_calls",
				})
			case 2:
				// Empty reasoning-only step: should be retried without persisting a blank bubble.
				emptyRetries++
				return onChunk(engine.ChatChunk{
					ReasoningDelta: "oops no output",
					FinishReason:   "stop",
				})
			default:
				return onChunk(engine.ChatChunk{TextDelta: "Final answer.", FinishReason: "stop"})
			}
		},
	}

	h := newTestHarness(t, eng, config.ModeSandboxAuto)
	if err := os.WriteFile(filepath.Join(h.wsDir, "note.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sess, err := h.st.CreateSession(t.Context(), store.Session{
		Title:         "KVCacheAndUsability",
		WorkspacePath: h.wsDir,
		ApprovalMode:  config.ModeSandboxAuto,
		ParamsJSON:    `{"reasoning_effort":"auto"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.mgr.StartTurn(t.Context(), sess.ID, loop.TurnRequest{Content: "check note"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	waitForSessionStatus(t, h.st, sess.ID, store.SessionIdle)

	mu.Lock()
	reqs := slices.Clone(seenReqs)
	mu.Unlock()
	if len(reqs) < 3 {
		t.Fatalf("expected >= 3 LLM calls (tool + empty retry + final), got %d", len(reqs))
	}
	if reqs[0].ReasoningEffort != "auto" {
		t.Fatalf("step 1 effort = %q, want auto", reqs[0].ReasoningEffort)
	}
	if reqs[1].ReasoningEffort != "xhigh" {
		t.Fatalf("step 2 effort = %q, want latched xhigh", reqs[1].ReasoningEffort)
	}
	var sawReasoning bool
	for _, m := range reqs[1].Messages {
		if m.Role == "assistant" && m.ReasoningContent == "thinking before tool" {
			sawReasoning = true
		}
	}
	if !sawReasoning {
		t.Fatalf("expected step 2 assistant history to preserve ReasoningContent, got %+v", reqs[1].Messages)
	}
	if emptyRetries != 1 {
		t.Fatalf("expected 1 empty retry, got %d", emptyRetries)
	}
	msgs, partsByMsg, err := h.st.ListMessages(t.Context(), sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range msgs {
		if m.Role == store.RoleAssistant {
			parts := partsByMsg[m.ID]
			hasText := false
			hasTC := false
			for _, p := range parts {
				if p.Kind == store.PartText && p.TextBody != nil && strings.TrimSpace(*p.TextBody) != "" {
					hasText = true
				}
				if p.Kind == store.PartToolCall {
					hasTC = true
				}
			}
			if !hasText && !hasTC {
				t.Fatalf("expected empty reasoning-only assistant step not to be persisted: %+v", parts)
			}
		}
	}

	// Verify DropSession clears latched effort so the next turn re-sends "auto".
	h.mgr.DropSession(sess.ID)
	// Also seed an orphaned tool_call before a user message to verify repair.
	tcPayload := `{"id":"tc_orphan","type":"function","function":{"name":"read_file","arguments":"{}"}}`
	if _, err := h.st.AppendMessage(t.Context(), store.Message{SessionID: sess.ID, Role: store.RoleAssistant}, []store.MessagePart{
		{ID: store.NewID(), Seq: 1, Kind: store.PartToolCall, PayloadJSON: &tcPayload},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.mgr.StartTurn(t.Context(), sess.ID, loop.TurnRequest{Content: "resume"}); err != nil {
		t.Fatalf("StartTurn resume: %v", err)
	}
	waitForSessionStatus(t, h.st, sess.ID, store.SessionIdle)

	mu.Lock()
	resumeReq := seenReqs[len(seenReqs)-1]
	mu.Unlock()
	if resumeReq.ReasoningEffort != "auto" {
		t.Fatalf("after DropSession expected effort=auto, got %q", resumeReq.ReasoningEffort)
	}
	var sawOrphanRepair bool
	for _, m := range resumeReq.Messages {
		if m.Role == "tool" && m.ToolCallID == "tc_orphan" && stringsContains(fmt.Sprint(m.Content), "interrupted") {
			sawOrphanRepair = true
		}
	}
	if !sawOrphanRepair {
		t.Fatalf("expected orphaned tool_call repair message, got %+v", resumeReq.Messages)
	}
}

// TestCompactNowSurvivesCallerCancel verifies manual compaction is detached from the caller's
// request context: an HTTP client disconnect mid-compaction (qwegine proxy read timeout)
// must not abort the work — it runs to completion on the manager lifecycle context and commits.
func TestCompactNowSurvivesCallerCancel(t *testing.T) {
	t.Parallel()

	inCompact := make(chan struct{})
	release := make(chan struct{})
	eng := &fakeEngine{
		contextBudget: 4000,
		compactFn: func(_ context.Context, _ int, _ engine.CompactRequest) (engine.CompactResponse, error) {
			close(inCompact)
			<-release
			return engine.CompactResponse{FallbackUsed: true}, nil
		},
	}
	h := newTestHarness(t, eng, config.ModeSandboxAuto)

	for i := range 4 {
		u := "user prompt " + string(rune('A'+i))
		a := "assistant answer " + string(rune('A'+i))
		_, _ = h.st.AppendMessage(t.Context(), store.Message{SessionID: h.sess.ID, Role: store.RoleUser}, []store.MessagePart{{Kind: store.PartText, TextBody: &u}})
		_, _ = h.st.AppendMessage(t.Context(), store.Message{SessionID: h.sess.ID, Role: store.RoleAssistant}, []store.MessagePart{{Kind: store.PartText, TextBody: &a}})
	}

	callerCtx, cancelCaller := context.WithCancel(t.Context())
	defer cancelCaller()
	done := make(chan error, 1)
	go func() {
		_, _, err := h.mgr.CompactNow(callerCtx, h.sess.ID, 2)
		done <- err
	}()

	<-inCompact
	cancelCaller() // simulate the HTTP client / proxy disconnecting mid-compaction
	close(release)

	if err := <-done; err != nil {
		t.Fatalf("CompactNow failed after caller cancel: %v", err)
	}
	rows, err := h.st.ListCompactions(t.Context(), h.sess.ID)
	if err != nil {
		t.Fatalf("ListCompactions: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected detached compaction to commit exactly 1 row, got %d", len(rows))
	}
}

// TestCompactionSkipsWhenSummaryInflatesContext verifies the minimum-savings guard: when the
// summarized prompt estimate would not shrink (verbose summary vs tiny folded content),
// compaction reports a noop and persists nothing.
func TestCompactionSkipsWhenSummaryInflatesContext(t *testing.T) {
	t.Parallel()

	verbose := strings.Repeat("verbose summary filler. ", 400) // ~8800 B ≈ 2200 est. tokens
	eng := &fakeEngine{
		contextBudget: 100000,
		chatHandler: func(_ context.Context, _ int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			return onChunk(engine.ChatChunk{TextDelta: verbose, FinishReason: "stop"})
		},
	}
	h := newTestHarness(t, eng, config.ModeSandboxAuto)

	for i := range 3 {
		u := "tiny message " + string(rune('A'+i))
		_, _ = h.st.AppendMessage(t.Context(), store.Message{SessionID: h.sess.ID, Role: store.RoleUser}, []store.MessagePart{{Kind: store.PartText, TextBody: &u}})
	}

	comp, noop, err := h.mgr.CompactNow(t.Context(), h.sess.ID, 2)
	if err != nil {
		t.Fatalf("CompactNow: %v", err)
	}
	if !noop {
		t.Fatalf("expected noop (no savings) compaction, got %+v", comp)
	}
	if comp.TokensBefore != comp.TokensAfter {
		t.Fatalf("noop tokens must be unchanged: before=%d after=%d", comp.TokensBefore, comp.TokensAfter)
	}
	rows, err := h.st.ListCompactions(t.Context(), h.sess.ID)
	if err != nil {
		t.Fatalf("ListCompactions: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("no-savings compaction must not persist a row, got %d", len(rows))
	}
	msgs, _, err := h.st.ListMessages(t.Context(), h.sess.ID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	for _, m := range msgs {
		if m.CompactionState != store.CompactionActive {
			t.Fatalf("no-savings compaction must leave messages active, seq=%d state=%q", m.Seq, m.CompactionState)
		}
	}
}

// TestCompactTurnInputsCompressToolOutputs verifies the Decision Model compaction request
// receives tool-output-compressed previews (blob-pointer stubs instead of the full multi-KiB
// tool bodies) and that healthy sidecar decisions are applied.
func TestCompactTurnInputsCompressToolOutputs(t *testing.T) {
	t.Parallel()

	var captured engine.CompactRequest
	eng := &fakeEngine{
		contextBudget: 100000,
		compactFn: func(_ context.Context, _ int, req engine.CompactRequest) (engine.CompactResponse, error) {
			captured = req
			return engine.CompactResponse{
				Decisions:     []engine.CompactDecision{{Index: 2, Action: "summarize", Confidence: 0.9}},
				FallbackUsed:  false,
				ArchivedCount: 1,
			}, nil
		},
	}
	h := newTestHarness(t, eng, config.ModeSandboxAuto)

	u1 := "first question"
	_, _ = h.st.AppendMessage(t.Context(), store.Message{SessionID: h.sess.ID, Role: store.RoleUser}, []store.MessagePart{{Kind: store.PartText, TextBody: &u1}})
	tcJSON := `{"id":"c1","type":"function","function":{"name":"read_file","arguments":"{}"}}`
	_, _ = h.st.AppendMessage(t.Context(), store.Message{SessionID: h.sess.ID, Role: store.RoleAssistant}, []store.MessagePart{{Kind: store.PartToolCall, PayloadJSON: &tcJSON}})
	big := strings.Repeat("tool output bytes. ", 300) // ~6 KiB > tier1CollapseMinBytes
	trBody := big
	trMeta := `{"tool_call_id":"c1","tool_name":"read_file"}`
	_, _ = h.st.AppendMessage(t.Context(), store.Message{SessionID: h.sess.ID, Role: store.RoleTool}, []store.MessagePart{{Kind: store.PartToolResult, TextBody: &trBody, PayloadJSON: &trMeta}})
	// Six trailing messages: keepTail=6 leaves the u1 and assistant/tool groups unpinned.
	trailing := []struct {
		text string
		role store.MessageRole
	}{
		{"a1", store.RoleAssistant},
		{"u2", store.RoleUser},
		{"a2", store.RoleAssistant},
		{"u3", store.RoleUser},
		{"a3", store.RoleAssistant},
		{"a4", store.RoleAssistant},
	}
	for _, tm := range trailing {
		s := tm.text
		_, _ = h.st.AppendMessage(t.Context(), store.Message{SessionID: h.sess.ID, Role: tm.role}, []store.MessagePart{{Kind: store.PartText, TextBody: &s}})
	}

	comp, noop, err := h.mgr.CompactNow(t.Context(), h.sess.ID, 6)
	if err != nil || noop {
		t.Fatalf("CompactNow: comp=%+v noop=%v err=%v", comp, noop, err)
	}
	if len(captured.Turns) != 8 {
		t.Fatalf("expected 8 turn inputs (all groups incl. pinned), got %d", len(captured.Turns))
	}
	var toolTurn string
	for _, tn := range captured.Turns {
		if tn.Index == 2 {
			toolTurn = tn.Text
		}
	}
	if !strings.Contains(toolTurn, "[compacted tool_output: seq=3 tool=read_file") {
		t.Fatalf("sidecar turn preview not tool-compressed: %.120q", toolTurn)
	}
	if strings.Contains(toolTurn, "tool output bytes") {
		t.Fatal("sidecar turn preview leaked the full tool body")
	}
	if comp.FallbackUsed || comp.ArchivedCount != 1 {
		t.Fatalf("expected sidecar decisions applied (fallback_used=false, archived=1), got %+v", comp)
	}
	if comp.TokensAfter >= comp.TokensBefore {
		t.Fatalf("expected token savings: before=%d after=%d", comp.TokensBefore, comp.TokensAfter)
	}
	msgs, _, err := h.st.ListMessages(t.Context(), h.sess.ID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if msgs[1].CompactionState != store.CompactionSummarized || msgs[2].CompactionState != store.CompactionSummarized {
		t.Fatalf("expected assistant+tool group summarized, got %q/%q", msgs[1].CompactionState, msgs[2].CompactionState)
	}
}

// TestCompactPayloadCapBounded verifies huge sessions cannot blow up the Decision Model
// request: total turn text stays within the payload cap plus the per-turn floor.
func TestCompactPayloadCapBounded(t *testing.T) {
	t.Parallel()

	var captured engine.CompactRequest
	eng := &fakeEngine{
		contextBudget: 100000,
		compactFn: func(_ context.Context, _ int, req engine.CompactRequest) (engine.CompactResponse, error) {
			captured = req
			return engine.CompactResponse{FallbackUsed: true}, nil
		},
	}
	h := newTestHarness(t, eng, config.ModeSandboxAuto)

	big := strings.Repeat("x", 4096)
	for i := range 120 {
		s := fmt.Sprintf("msg %d: %s", i, big)
		role := store.RoleUser
		if i%2 == 1 {
			role = store.RoleAssistant
		}
		_, _ = h.st.AppendMessage(t.Context(), store.Message{SessionID: h.sess.ID, Role: role}, []store.MessagePart{{Kind: store.PartText, TextBody: &s}})
	}

	_, _, err := h.mgr.CompactNow(t.Context(), h.sess.ID, 6)
	if err != nil {
		t.Fatalf("CompactNow: %v", err)
	}
	total := 0
	for _, tn := range captured.Turns {
		total += len(tn.Text)
	}
	bound := 256*1024 + len(captured.Turns)*256
	if total > bound {
		t.Fatalf("compact payload unbounded: total=%d bound=%d", total, bound)
	}
}

// TestSidecarFailureEmitsWarning verifies Decision Model compaction failures are surfaced
// via a warning event instead of silently falling back, while the deterministic fallback
// still commits real savings.
func TestSidecarFailureEmitsWarning(t *testing.T) {
	t.Parallel()

	eng := &fakeEngine{
		contextBudget: 100000,
		compactFn: func(_ context.Context, _ int, _ engine.CompactRequest) (engine.CompactResponse, error) {
			return engine.CompactResponse{FallbackUsed: true}, errors.New("sidecar timeout")
		},
	}
	h := newTestHarness(t, eng, config.ModeSandboxAuto)

	u1 := "question"
	_, _ = h.st.AppendMessage(t.Context(), store.Message{SessionID: h.sess.ID, Role: store.RoleUser}, []store.MessagePart{{Kind: store.PartText, TextBody: &u1}})
	tcJSON := `{"id":"c1","type":"function","function":{"name":"read_file","arguments":"{}"}}`
	_, _ = h.st.AppendMessage(t.Context(), store.Message{SessionID: h.sess.ID, Role: store.RoleAssistant}, []store.MessagePart{{Kind: store.PartToolCall, PayloadJSON: &tcJSON}})
	big := strings.Repeat("tool output bytes. ", 300)
	trBody := big
	trMeta := `{"tool_call_id":"c1","tool_name":"read_file"}`
	_, _ = h.st.AppendMessage(t.Context(), store.Message{SessionID: h.sess.ID, Role: store.RoleTool}, []store.MessagePart{{Kind: store.PartToolResult, TextBody: &trBody, PayloadJSON: &trMeta}})
	trailing := []struct {
		text string
		role store.MessageRole
	}{
		{"a1", store.RoleAssistant},
		{"u2", store.RoleUser},
		{"a2", store.RoleAssistant},
		{"u3", store.RoleUser},
		{"a3", store.RoleAssistant},
		{"a4", store.RoleAssistant},
	}
	for _, tm := range trailing {
		s := tm.text
		_, _ = h.st.AppendMessage(t.Context(), store.Message{SessionID: h.sess.ID, Role: tm.role}, []store.MessagePart{{Kind: store.PartText, TextBody: &s}})
	}

	events, _, _, unsub := h.mgr.Subscribe(t.Context(), h.sess.ID, nil)
	defer unsub()

	comp, noop, err := h.mgr.CompactNow(t.Context(), h.sess.ID, 6)
	if err != nil || noop {
		t.Fatalf("CompactNow: comp=%+v noop=%v err=%v", comp, noop, err)
	}
	if !comp.FallbackUsed {
		t.Fatalf("expected deterministic fallback after sidecar failure, got %+v", comp)
	}

	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-events:
			if ev.Type == "warning" {
				var p struct {
					Code string `json:"code"`
				}
				if json.Unmarshal(ev.Payload, &p) == nil && p.Code == "SIDECAR_COMPACT_FAILED" {
					return
				}
			}
		case <-deadline:
			t.Fatal("no SIDECAR_COMPACT_FAILED warning event received")
		}
	}
}

func stringsContains(s, sub string) bool {
	return indexString(s, sub) >= 0
}
