package loop_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/policy"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/tools"
)

type fakeSandboxRunner struct {
	mu       sync.Mutex
	timeouts []time.Duration
}

func (r *fakeSandboxRunner) RenderProfile(_ sandbox.ProfileOptions) (string, error) {
	return "", nil
}

func (r *fakeSandboxRunner) SmokeTest(_ context.Context, _ string) error { return nil }

func (r *fakeSandboxRunner) RunShell(_ context.Context, req sandbox.ShellRequest) (sandbox.ShellResult, error) {
	r.mu.Lock()
	r.timeouts = append(r.timeouts, req.Timeout)
	r.mu.Unlock()
	if strings.HasPrefix(strings.TrimSpace(req.Command), "false") {
		return sandbox.ShellResult{ExitCode: 1, Stderr: []byte("command failed\n")}, nil
	}
	return sandbox.ShellResult{ExitCode: 0, Stdout: []byte("ok\n")}, nil
}

type fakeSupervisedEngine struct {
	*fakeEngine
	supMu          sync.Mutex
	superviseFn    func(ctx context.Context, callNum int, req engine.SuperviseRequest) (engine.SuperviseResponse, error)
	superviseCalls int
}

func (f *fakeSupervisedEngine) Supervise(ctx context.Context, req engine.SuperviseRequest) (engine.SuperviseResponse, error) {
	f.supMu.Lock()
	f.superviseCalls++
	n := f.superviseCalls
	fn := f.superviseFn
	f.supMu.Unlock()
	if fn != nil {
		return fn(ctx, n, req)
	}
	return engine.SuperviseResponse{Verdict: "continue", Confidence: 0.9}, nil
}

func newAutopilotHarness(t *testing.T, eng loop.EngineClient, mode config.ApprovalMode, paramsJSON string, opts ...loop.Option) *testHarness {
	t.Helper()
	h, _ := newAutopilotHarnessRunner(t, eng, mode, paramsJSON, opts...)
	return h
}

func newAutopilotHarnessRunner(t *testing.T, eng loop.EngineClient, mode config.ApprovalMode, paramsJSON string, opts ...loop.Option) (*testHarness, *fakeSandboxRunner) {
	t.Helper()
	base := t.TempDir()
	dataDir := filepath.Join(base, "qwg", "agent")
	wsDir := filepath.Join(base, "workspace")
	homeDir := filepath.Join(base, "home")
	for _, d := range []string{wsDir, homeDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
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

	allow := "allow"
	eval, err := policy.NewEvaluator(cfgMgr, &fakeGuard{
		resp: engine.GuardResponse{Decision: "allow", Confidence: 0.95, ModelDecision: &allow},
	})
	if err != nil {
		t.Fatalf("policy.NewEvaluator: %v", err)
	}
	runner := &fakeSandboxRunner{}
	reg, err := tools.NewRegistry(tools.RegistryDeps{Runner: runner, Blobs: st, Plans: st})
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
	}, opts...)
	if err != nil {
		t.Fatalf("loop.NewManager: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = mgr.Shutdown(ctx)
	})

	sess, err := st.CreateSession(t.Context(), store.Session{
		Title:         "Autopilot Test",
		WorkspacePath: wsDir,
		ApprovalMode:  mode,
		ParamsJSON:    paramsJSON,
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
		mgr:     mgr,
		sess:    sess,
	}, runner
}

func TestResolveSessionAutopilotBounds(t *testing.T) {
	t.Parallel()

	def := loop.ResolveSessionAutopilot("")
	if def.Enabled || def.MaxSteps != 0 {
		t.Fatalf("unexpected default autopilot config (want unbounded): %+v", def)
	}

	clampedLow := loop.ResolveSessionAutopilot(`{"autopilot":true,"autopilot_max_steps":2}`)
	if !clampedLow.Enabled || clampedLow.MaxSteps != loop.MinAutopilotMaxSteps {
		t.Fatalf("unexpected clamped-low config: %+v", clampedLow)
	}

	unbounded := loop.ResolveSessionAutopilot(`{"autopilot":true,"autopilot_max_steps":0}`)
	if !unbounded.Enabled || unbounded.MaxSteps != 0 {
		t.Fatalf("expected explicit unbounded config, got: %+v", unbounded)
	}

	capped := loop.ResolveSessionAutopilot(`{"autopilot":true,"autopilot_max_steps":999}`)
	if capped.MaxSteps != 999 {
		t.Fatalf("expected explicit cap 999, got: %+v", capped)
	}

	cfg := config.DefaultSettings("")
	if got := loop.ResolveEffectiveMaxSteps(`{"autopilot":true}`, cfg); got != 0 {
		t.Fatalf("expected 0 (unbounded) effective max steps, got %d", got)
	}
	if got := loop.ResolveEffectiveMaxSteps(`{"autopilot":false}`, cfg); got != cfg.Ergonomic.MaxStepsPerTurn {
		t.Fatalf("expected %d default max steps, got %d", cfg.Ergonomic.MaxStepsPerTurn, got)
	}
}

func TestAutopilotVerificationContinuationAndSystemPrompt(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var sysPrompts []string
	var step4LastUser string

	eng := &fakeSupervisedEngine{
		fakeEngine: &fakeEngine{
			chatHandler: func(_ context.Context, callNum int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				mu.Lock()
				if len(req.Messages) > 0 {
					if s, ok := req.Messages[0].Content.(string); ok {
						sysPrompts = append(sysPrompts, s)
					}
					if callNum == 3 {
						if u, ok := req.Messages[len(req.Messages)-1].Content.(string); ok {
							step4LastUser = u
						}
					}
				}
				mu.Unlock()

				switch callNum {
				case 1:
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "tc_edit", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "edit_file",
								Arguments: `{"path":"note.txt","action":"create","replacement":"hello\n"}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				case 2:
					// Model attempts to stop right after edit without running checks.
					return onChunk(engine.ChatChunk{TextDelta: "Done editing.", FinishReason: "stop"})
				case 3:
					// Verification nudge pushes model to run a check command.
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "tc_sh", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "run_shell",
								Arguments: `{"command":"ls note.txt"}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				default:
					return onChunk(engine.ChatChunk{TextDelta: "Verified and complete.", FinishReason: "stop"})
				}
			},
		},
	}

	h := newAutopilotHarness(t, eng, config.ModeSandboxAuto, `{"autopilot":true}`)
	evCh, _, _, unsub := h.mgr.Subscribe(t.Context(), h.sess.ID, nil)
	defer unsub()

	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "Create note.txt and verify"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	sess := waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)
	if sess.PauseReason != store.PauseReasonNone {
		t.Fatalf("expected clean idle finish, got pause_reason=%q", sess.PauseReason)
	}
	if _, err := os.Stat(filepath.Join(h.wsDir, "note.txt")); err != nil {
		t.Fatalf("expected note.txt to exist: %v", err)
	}

	mu.Lock()
	if len(sysPrompts) == 0 || !strings.Contains(sysPrompts[0], "<autopilot_protocol>") {
		t.Fatalf("expected <autopilot_protocol> in system prompt, got: %q", sysPrompts)
	}
	if !strings.Contains(step4LastUser, "[Autopilot verification check]") {
		t.Fatalf("expected verification check nudge on step 3, got: %q", step4LastUser)
	}
	mu.Unlock()

	var verifyWarnings int
	dl := time.NewTimer(2 * time.Second)
	defer dl.Stop()
	for {
		select {
		case ev := <-evCh:
			if ev.Type == "warning" && strings.Contains(string(ev.Payload), "AUTOPILOT_VERIFY_CONTINUE") {
				verifyWarnings++
			}
			if ev.Type == "turn.completed" {
				goto doneEvents
			}
		case <-dl.C:
			t.Fatal("timed out waiting for turn events")
		}
	}
doneEvents:
	if verifyWarnings != 1 {
		t.Fatalf("expected exactly 1 AUTOPILOT_VERIFY_CONTINUE warning, got %d", verifyWarnings)
	}
	if eng.chatCalls != 4 {
		t.Fatalf("expected exactly 4 LLM calls (edit, early-stop, verify-shell, final-stop), got %d", eng.chatCalls)
	}

	// Ensure verification nudge was NOT persisted as a fake user message in SQLite.
	msgs, _, err := h.st.ListMessages(t.Context(), h.sess.ID)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	userCount := 0
	for _, m := range msgs {
		if m.Role == store.RoleUser {
			userCount++
		}
	}
	if userCount != 1 {
		t.Fatalf("expected exactly 1 persisted user message, got %d", userCount)
	}
}

func TestAutopilotIdenticalFailureStopsAndSuperviseEscalates(t *testing.T) {
	t.Parallel()

	// 1. Identical failing tool calls pause cleanly after 2 repeats.
	engIdent := &fakeSupervisedEngine{
		fakeEngine: &fakeEngine{
			chatHandler: func(_ context.Context, callNum int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0, ID: "tc_bad", Type: "function",
						Function: engine.ToolCallFunction{
							Name:      "edit_file",
							Arguments: `{"path":"missing.txt","action":"modify","target":"nope","replacement":"x"}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			},
		},
	}
	h1 := newAutopilotHarness(t, engIdent, config.ModeSandboxAuto, `{"autopilot":true}`)
	if _, err := h1.mgr.StartTurn(t.Context(), h1.sess.ID, loop.TurnRequest{Content: "fix missing"}); err != nil {
		t.Fatalf("StartTurn h1: %v", err)
	}
	paused1 := waitForSessionStatus(t, h1.st, h1.sess.ID, store.SessionPaused)
	if paused1.PauseReason != store.PauseReasonRepeatedToolErrors {
		t.Fatalf("expected repeated_tool_errors pause, got %q", paused1.PauseReason)
	}
	if engIdent.chatCalls != 2 {
		t.Fatalf("expected pause right after 2 identical failing calls, got %d LLM calls", engIdent.chatCalls)
	}

	// 2. Single tool non-zero exit lets the model fix it without calling Supervise;
	//    sustained consecutive failures call Supervise with ExitCode==nil, nudge on 1st concern,
	//    degrade gracefully on sidecar error, and pause on 2nd sustained escalation.
	engSingleFail := &fakeSupervisedEngine{
		fakeEngine: &fakeEngine{
			chatHandler: func(_ context.Context, callNum int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				switch callNum {
				case 1:
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "tc_fail1", Type: "function",
							Function: engine.ToolCallFunction{Name: "run_shell", Arguments: `{"command":"false"}`},
						}},
						FinishReason: "tool_calls",
					})
				case 2:
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "tc_fix", Type: "function",
							Function: engine.ToolCallFunction{Name: "run_shell", Arguments: `{"command":"echo fixed"}`},
						}},
						FinishReason: "tool_calls",
					})
				default:
					return onChunk(engine.ChatChunk{TextDelta: "Fixed after non-zero exit.", FinishReason: "stop"})
				}
			},
		},
	}
	hSingle := newAutopilotHarness(t, engSingleFail, config.ModeSandboxAuto, `{"autopilot":true}`)
	if _, err := hSingle.mgr.StartTurn(t.Context(), hSingle.sess.ID, loop.TurnRequest{Content: "run and fix"}); err != nil {
		t.Fatalf("StartTurn hSingle: %v", err)
	}
	doneSingle := waitForSessionStatus(t, hSingle.st, hSingle.sess.ID, store.SessionIdle)
	if doneSingle.PauseReason != store.PauseReasonNone || engSingleFail.superviseCalls != 0 {
		t.Fatalf("single failure should let model self-correct without Supervise (pause=%q supCalls=%d)", doneSingle.PauseReason, engSingleFail.superviseCalls)
	}

	loopTrue := true
	engSup := &fakeSupervisedEngine{
		fakeEngine: &fakeEngine{
			chatHandler: func(_ context.Context, callNum int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				cmd := "false"
				if callNum > 1 {
					cmd = "false #" + string(rune('a'+callNum))
				}
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0, ID: "tc_sh", Type: "function",
						Function: engine.ToolCallFunction{
							Name:      "run_shell",
							Arguments: `{"command":"` + cmd + `"}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			},
		},
		superviseFn: func(_ context.Context, callNum int, req engine.SuperviseRequest) (engine.SuperviseResponse, error) {
			if req.ExitCode != nil {
				t.Errorf("expected ExitCode==nil to avoid premature process-exit override, got %d", *req.ExitCode)
			}
			switch callNum {
			case 1:
				return engine.SuperviseResponse{Verdict: "alert", Reason: "build failed; try another approach", NextConsecutiveAlerts: 1}, nil
			case 2:
				// Simulate sidecar outage: must degrade gracefully.
				return engine.SuperviseResponse{}, errors.New("sidecar busy")
			default:
				return engine.SuperviseResponse{
					Verdict:               "escalate",
					Reason:                "loop detected by supervisor",
					IsLooping:             &loopTrue,
					NextConsecutiveAlerts: 2,
				}, nil
			}
		},
	}

	h2 := newAutopilotHarness(t, engSup, config.ModeSandboxAuto, `{"autopilot":true,"autopilot_max_steps":20}`)
	maxErrs5 := 5
	if _, err := h2.cfgMgr.PatchErgonomic(t.Context(), config.SettingsPatch{MaxConsecutiveToolErrors: &maxErrs5}); err != nil {
		t.Fatalf("patch max errors: %v", err)
	}
	evCh2, _, _, unsub2 := h2.mgr.Subscribe(t.Context(), h2.sess.ID, nil)
	defer unsub2()

	if _, err := h2.mgr.StartTurn(t.Context(), h2.sess.ID, loop.TurnRequest{Content: "iterate task"}); err != nil {
		t.Fatalf("StartTurn h2: %v", err)
	}
	paused2 := waitForSessionStatus(t, h2.st, h2.sess.ID, store.SessionPaused)
	if paused2.PauseReason != store.PauseReasonRepeatedToolErrors {
		t.Fatalf("expected repeated_tool_errors from supervise escalate, got %q", paused2.PauseReason)
	}

	var sawAlert, sawEscalate, sawDetail bool
	dl2 := time.NewTimer(2 * time.Second)
	defer dl2.Stop()
	for {
		select {
		case ev := <-evCh2:
			if ev.Type == "warning" && strings.Contains(string(ev.Payload), "AUTOPILOT_SUPERVISOR_ALERT") {
				sawAlert = true
			}
			if ev.Type == "warning" && strings.Contains(string(ev.Payload), "AUTOPILOT_ESCALATED") {
				sawEscalate = true
			}
			if ev.Type == "turn.completed" {
				var p map[string]any
				_ = json.Unmarshal(ev.Payload, &p)
				if detail, _ := p["pause_detail"].(string); strings.Contains(detail, "loop detected by supervisor") {
					sawDetail = true
				}
				goto checkSup
			}
		case <-dl2.C:
			t.Fatal("timed out waiting for supervise events")
		}
	}
checkSup:
	if !sawAlert || !sawEscalate || !sawDetail {
		t.Fatalf("expected alert=%v escalate=%v detail=%v", sawAlert, sawEscalate, sawDetail)
	}

	// ContinuePaused works cleanly under Autopilot effective budget.
	engSup.supMu.Lock()
	engSup.superviseFn = func(_ context.Context, _ int, _ engine.SuperviseRequest) (engine.SuperviseResponse, error) {
		return engine.SuperviseResponse{Verdict: "continue"}, nil
	}
	engSup.supMu.Unlock()
	engSup.mu.Lock()
	engSup.chatHandler = func(_ context.Context, _ int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
		return onChunk(engine.ChatChunk{TextDelta: "Resumed and finished.", FinishReason: "stop"})
	}
	engSup.mu.Unlock()
	if _, err := h2.mgr.ContinuePaused(t.Context(), h2.sess.ID, 0); err != nil {
		t.Fatalf("ContinuePaused: %v", err)
	}
	resumed := waitForSessionStatus(t, h2.st, h2.sess.ID, store.SessionIdle)
	if resumed.PauseReason != store.PauseReasonNone {
		t.Fatalf("expected clean idle after resume, got %q", resumed.PauseReason)
	}
}

func TestAutopilotNoTimeBudgetAndReadOnlySafetyInvariant(t *testing.T) {
	t.Parallel()

	var clockMu sync.Mutex
	curTime := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	engTime := &fakeSupervisedEngine{
		fakeEngine: &fakeEngine{
			chatHandler: func(_ context.Context, callNum int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				// Advance deterministic clock far beyond any former time budget:
				// Autopilot must never pause on wall-clock time, only finish on goal.
				clockMu.Lock()
				curTime = curTime.Add(60 * time.Minute)
				clockMu.Unlock()
				if callNum <= 2 {
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "tc_1", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "run_shell",
								Arguments: `{"command":"echo ok"}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				}
				return onChunk(engine.ChatChunk{TextDelta: "Finished after long run.", FinishReason: "stop"})
			},
		},
	}

	h := newAutopilotHarness(
		t,
		engTime,
		config.ModeSandboxAuto,
		`{"autopilot":true}`,
		loop.WithClock(func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return curTime
		}),
	)
	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "long task"}); err != nil {
		t.Fatalf("StartTurn unbounded: %v", err)
	}
	done := waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)
	if done.PauseReason != store.PauseReasonNone {
		t.Fatalf("expected no time-budget pause, got %q", done.PauseReason)
	}

	// Read-only mode must still deny edit_file even when autopilot=true.
	engRO := &fakeSupervisedEngine{
		fakeEngine: &fakeEngine{
			chatHandler: func(_ context.Context, callNum int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				if callNum == 1 {
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "tc_ro", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "edit_file",
								Arguments: `{"path":"blocked.txt","action":"create","replacement":"x"}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				}
				return onChunk(engine.ChatChunk{TextDelta: "Read-only blocked write.", FinishReason: "stop"})
			},
		},
	}
	hRO := newAutopilotHarness(t, engRO, config.ModeReadOnly, `{"autopilot":true}`)
	if _, err := hRO.mgr.StartTurn(t.Context(), hRO.sess.ID, loop.TurnRequest{Content: "try edit"}); err != nil {
		t.Fatalf("StartTurn read-only: %v", err)
	}
	waitForSessionStatus(t, hRO.st, hRO.sess.ID, store.SessionIdle)
	if _, err := os.Stat(filepath.Join(hRO.wsDir, "blocked.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected read-only mode to block file creation even with autopilot=true, stat err=%v", err)
	}
}

func TestPlanModeAndGoalModeContinuations(t *testing.T) {
	t.Parallel()

	// 1. /plan injects <plan_mode_protocol> and blocks mutating edits under read-only.
	var sawPlanPrompt, sawPlannerPersona bool
	engPlan := &fakeSupervisedEngine{
		fakeEngine: &fakeEngine{
			chatHandler: func(_ context.Context, _ int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				if len(req.Messages) > 0 {
					if s, ok := req.Messages[0].Content.(string); ok {
						if strings.Contains(s, "<plan_mode_protocol>") {
							sawPlanPrompt = true
						}
						if strings.Contains(s, "Architect & Planner mode") {
							sawPlannerPersona = true
						}
					}
				}
				return onChunk(engine.ChatChunk{TextDelta: "Plan drafted.", FinishReason: "stop"})
			},
		},
	}
	hPlan := newAutopilotHarness(t, engPlan, config.ModeReadOnly, `{"plan_mode":true,"plan_return_mode":"sandbox-auto"}`)
	if _, err := hPlan.mgr.StartTurn(t.Context(), hPlan.sess.ID, loop.TurnRequest{Content: "Design feature"}); err != nil {
		t.Fatalf("StartTurn plan: %v", err)
	}
	waitForSessionStatus(t, hPlan.st, hPlan.sess.ID, store.SessionIdle)
	if !sawPlanPrompt {
		t.Fatal("expected <plan_mode_protocol> in system prompt")
	}
	if !sawPlannerPersona {
		t.Fatal("expected plan_mode=true to automatically switch base preset to architect-planner")
	}

	// 2. /goal injects <goal_protocol>, allows StartTurn steps > 25, continues while plan items are pending,
	//    and exits cleanly once update_plan marks items done and verified.
	var sawGoalPrompt, sawGoalNudge bool
	engGoal := &fakeSupervisedEngine{
		fakeEngine: &fakeEngine{
			chatHandler: func(_ context.Context, callNum int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				if len(req.Messages) > 0 {
					if s, ok := req.Messages[0].Content.(string); ok && strings.Contains(s, "<goal_protocol>") {
						sawGoalPrompt = true
					}
					if u, ok := req.Messages[len(req.Messages)-1].Content.(string); ok && strings.Contains(u, "[Goal continuation]") {
						sawGoalNudge = true
					}
				}
				switch callNum {
				case 1:
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "tc_p1", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "update_plan",
								Arguments: `{"title":"Goal","items":[{"id":"1","title":"Create file","status":"in_progress"},{"id":"2","title":"Verify tests","status":"pending"}]}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				case 2:
					// Early stop with open checklist items -> must nudge via AUTOPILOT_GOAL_CONTINUE!
					return onChunk(engine.ChatChunk{TextDelta: "Step 1 done.", FinishReason: "stop"})
				case 3:
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "tc_p2", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "update_plan",
								Arguments: `{"title":"Goal","items":[{"id":"1","title":"Create file","status":"done"},{"id":"2","title":"Verify tests","status":"done"}]}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				default:
					return onChunk(engine.ChatChunk{TextDelta: "All goal items complete.", FinishReason: "stop"})
				}
			},
		},
	}

	hGoal := newAutopilotHarness(t, engGoal, config.ModeSandboxAuto, `{"goal_mode":true,"autopilot_max_steps":40}`)
	if got := loop.ResolveEffectiveMaxSteps(hGoal.sess.ParamsJSON, config.DefaultSettings("")); got != 40 {
		t.Fatalf("expected goal_mode effective max steps 40, got %d", got)
	}
	if _, err := hGoal.mgr.StartTurn(t.Context(), hGoal.sess.ID, loop.TurnRequest{Content: "Complete goal"}); err != nil {
		t.Fatalf("StartTurn goal: %v", err)
	}
	goalDone := waitForSessionStatus(t, hGoal.st, hGoal.sess.ID, store.SessionIdle)
	if goalDone.PauseReason != store.PauseReasonNone || !sawGoalPrompt || !sawGoalNudge {
		t.Fatalf("expected goal completion with prompt=%v nudge=%v, pause=%q", sawGoalPrompt, sawGoalNudge, goalDone.PauseReason)
	}
}

// TestAutopilotStalePlanNudgeFires verifies the mid-turn backstop: when the model
// keeps working through tool steps without calling update_plan while checklist
// items remain open, an ephemeral "[Plan status]" nudge is injected so the
// Session Plan panel never lags behind actual progress.
func TestAutopilotStalePlanNudgeFires(t *testing.T) {
	t.Parallel()

	var sawPlanNudge bool
	eng := &fakeSupervisedEngine{
		fakeEngine: &fakeEngine{
			chatHandler: func(_ context.Context, callNum int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				for _, msg := range req.Messages {
					if s, ok := msg.Content.(string); ok && strings.Contains(s, "[Plan status]") {
						sawPlanNudge = true
					}
				}
				switch callNum {
				case 1:
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "tc_p1", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "update_plan",
								Arguments: `{"title":"Task","items":[{"id":"1","title":"Edit file","status":"in_progress"},{"id":"2","title":"Verify","status":"pending"}]}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				case 2, 3, 4:
					// Tool work without update_plan -> stale counter reaches threshold.
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "tc_w", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "search_files",
								Arguments: `{"mode":"files"}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				case 5:
					// Model responds to the nudge by closing out the checklist.
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "tc_p5", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "update_plan",
								Arguments: `{"title":"Task","items":[{"id":"1","title":"Edit file","status":"done"},{"id":"2","title":"Verify","status":"done"}]}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				default:
					return onChunk(engine.ChatChunk{TextDelta: "Done.", FinishReason: "stop"})
				}
			},
		},
	}

	h := newAutopilotHarness(t, eng, config.ModeSandboxAuto, `{"goal_mode":true,"autopilot_max_steps":40}`)
	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "Do task"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	done := waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)
	if done.PauseReason != store.PauseReasonNone {
		t.Fatalf("expected clean completion, got pause=%q", done.PauseReason)
	}
	if !sawPlanNudge {
		t.Fatal("expected [Plan status] nudge after stale tool steps")
	}
}

// TestAutopilotStalePlanNudgeSuppressedWhenPlanUpdated verifies the backstop stays
// silent when the model updates the plan frequently enough that the stale counter
// never reaches the threshold.
func TestAutopilotStalePlanNudgeSuppressedWhenPlanUpdated(t *testing.T) {
	t.Parallel()

	var sawPlanNudge bool
	eng := &fakeSupervisedEngine{
		fakeEngine: &fakeEngine{
			chatHandler: func(_ context.Context, callNum int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				for _, msg := range req.Messages {
					if s, ok := msg.Content.(string); ok && strings.Contains(s, "[Plan status]") {
						sawPlanNudge = true
					}
				}
				switch callNum {
				case 1:
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "tc_p1", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "update_plan",
								Arguments: `{"title":"Task","items":[{"id":"1","title":"Edit file","status":"in_progress"},{"id":"2","title":"Verify","status":"pending"}]}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				case 2:
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "tc_w2", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "search_files",
								Arguments: `{"mode":"files"}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				case 3:
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "tc_p3", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "update_plan",
								Arguments: `{"title":"Task","items":[{"id":"1","title":"Edit file","status":"done"},{"id":"2","title":"Verify","status":"in_progress"}]}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				case 4:
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "tc_w4", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "search_files",
								Arguments: `{"mode":"files"}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				case 5:
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "tc_p5", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "update_plan",
								Arguments: `{"title":"Task","items":[{"id":"1","title":"Edit file","status":"done"},{"id":"2","title":"Verify","status":"done"}]}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				default:
					return onChunk(engine.ChatChunk{TextDelta: "Done.", FinishReason: "stop"})
				}
			},
		},
	}

	h := newAutopilotHarness(t, eng, config.ModeSandboxAuto, `{"goal_mode":true,"autopilot_max_steps":40}`)
	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "Do task"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	done := waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)
	if done.PauseReason != store.PauseReasonNone {
		t.Fatalf("expected clean completion, got pause=%q", done.PauseReason)
	}
	if sawPlanNudge {
		t.Fatal("expected no [Plan status] nudge when the model updates the plan regularly")
	}
}

func TestAutopilotStartTurnExceeds25ErgonomicCap(t *testing.T) {
	t.Parallel()

	stepCount := 0
	eng := &fakeSupervisedEngine{
		fakeEngine: &fakeEngine{
			chatHandler: func(_ context.Context, callNum int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				stepCount = callNum
				if callNum <= 27 {
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "tc_s", Type: "function",
							Function: engine.ToolCallFunction{Name: "search_files", Arguments: `{"mode":"files"}`},
						}},
						FinishReason: "tool_calls",
					})
				}
				return onChunk(engine.ChatChunk{TextDelta: "Finished at step 28.", FinishReason: "stop"})
			},
		},
	}

	h := newAutopilotHarness(t, eng, config.ModeSandboxAuto, `{"autopilot":true}`)
	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "28 steps"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	done := waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)
	if done.PauseReason != store.PauseReasonNone || stepCount != 28 {
		t.Fatalf("expected StartTurn to run past 25 ergonomic limit to step 28 cleanly, got stepCount=%d pause=%q", stepCount, done.PauseReason)
	}
}

func TestMidTurnSettingsPatchAppliesImmediatelyToTimeoutAndMaxSteps(t *testing.T) {
	t.Parallel()

	step2Entered := make(chan struct{})
	releaseStep2 := make(chan struct{})

	eng := &fakeSupervisedEngine{
		fakeEngine: &fakeEngine{
			chatHandler: func(_ context.Context, callNum int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				if callNum == 2 {
					close(step2Entered)
					<-releaseStep2
				}
				if callNum <= 4 {
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "tc_sh", Type: "function",
							Function: engine.ToolCallFunction{Name: "run_shell", Arguments: `{"command":"echo ok"}`},
						}},
						FinishReason: "tool_calls",
					})
				}
				return onChunk(engine.ChatChunk{TextDelta: "Finished at step 5.", FinishReason: "stop"})
			},
		},
	}

	// Start with max_steps=2, tool_timeout=60s; autop-disable so MaxStepsPerTurn governs turn cap.
	h, runner := newAutopilotHarnessRunner(t, eng, config.ModeSandboxAuto, `{"autopilot":false}`)
	initSteps, initTimeout := 2, 60
	if _, err := h.cfgMgr.PatchErgonomic(t.Context(), config.SettingsPatch{
		MaxStepsPerTurn:    &initSteps,
		ToolTimeoutSeconds: &initTimeout,
	}); err != nil {
		t.Fatalf("initial PatchErgonomic: %v", err)
	}

	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "run 4 shells"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	<-step2Entered

	// While step 2 is in flight (after step 1 ran at 60s), update max_steps=6 and timeout=300s!
	newSteps, newTimeout := 6, 300
	if _, err := h.cfgMgr.PatchErgonomic(t.Context(), config.SettingsPatch{
		MaxStepsPerTurn:    &newSteps,
		ToolTimeoutSeconds: &newTimeout,
	}); err != nil {
		t.Fatalf("mid-turn PatchErgonomic: %v", err)
	}
	close(releaseStep2)

	done := waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)
	if done.PauseReason != store.PauseReasonNone {
		t.Fatalf("expected clean completion after raising max_steps mid-turn, got pause=%q", done.PauseReason)
	}

	runner.mu.Lock()
	defer runner.mu.Unlock()
	if len(runner.timeouts) != 4 {
		t.Fatalf("expected 4 run_shell calls, got %d (%v)", len(runner.timeouts), runner.timeouts)
	}
	if runner.timeouts[0] != 60*time.Second || runner.timeouts[1] != 300*time.Second || runner.timeouts[3] != 300*time.Second {
		t.Fatalf("unexpected step timeouts: got %v, want [60s 300s 300s 300s]", runner.timeouts)
	}
}

func TestAutopilotSupervisorLoopVsGoalDriftNudges(t *testing.T) {
	t.Parallel()

	runCase := func(t *testing.T, drift bool, wantSubstr string) {
		t.Helper()
		var (
			mu       sync.Mutex
			nudgeMsg string
		)
		eng := &fakeSupervisedEngine{
			fakeEngine: &fakeEngine{
				chatHandler: func(_ context.Context, callNum int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
					if callNum <= 5 {
						return onChunk(engine.ChatChunk{
							ToolCallDeltas: []engine.ToolCallDelta{{
								Index: 0, ID: fmt.Sprintf("tc_%d", callNum), Type: "function",
								Function: engine.ToolCallFunction{Name: "run_shell", Arguments: `{"command":"echo ok"}`},
							}},
							FinishReason: "tool_calls",
						})
					}
					last, _ := req.Messages[len(req.Messages)-1].Content.(string)
					mu.Lock()
					nudgeMsg = last
					mu.Unlock()
					return onChunk(engine.ChatChunk{TextDelta: "Recovered cleanly.", FinishReason: "stop"})
				},
			},
			superviseFn: func(_ context.Context, _ int, _ engine.SuperviseRequest) (engine.SuperviseResponse, error) {
				tr := true
				fl := false
				if drift {
					return engine.SuperviseResponse{Verdict: "alert", Reason: "wandering off topic", IsLooping: &fl, GoalDrift: &tr, NextConsecutiveAlerts: 1}, nil
				}
				return engine.SuperviseResponse{Verdict: "alert", Reason: "repeating broken check", IsLooping: &tr, GoalDrift: &fl, NextConsecutiveAlerts: 1}, nil
			},
		}

		h := newAutopilotHarness(t, eng, config.ModeSandboxAuto, `{"autopilot":true,"autopilot_max_steps":20}`)
		if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "fix target"}); err != nil {
			t.Fatalf("StartTurn: %v", err)
		}
		waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

		mu.Lock()
		got := nudgeMsg
		mu.Unlock()
		if !strings.Contains(got, "[Autopilot supervisor alert]") || !strings.Contains(got, wantSubstr) {
			t.Fatalf("expected supervisor nudge containing %q, got %q", wantSubstr, got)
		}
	}

	t.Run("looping alert nudges falsification and pivot", func(t *testing.T) {
		t.Parallel()
		runCase(t, false, "Treat your last failing assumption or repeated action as falsified")
	})
	t.Run("goal drift alert nudges re-alignment", func(t *testing.T) {
		t.Parallel()
		runCase(t, true, "Stop tangential exploration and re-align")
	})
}
