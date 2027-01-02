package loop_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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

type fakeCodeRunner struct {
	mu       sync.Mutex
	requests []sandbox.ShellRequest
	runFn    func(ctx context.Context, req sandbox.ShellRequest) (sandbox.ShellResult, error)
}

func (f *fakeCodeRunner) RenderProfile(_ sandbox.ProfileOptions) (string, error) { return "", nil }
func (f *fakeCodeRunner) SmokeTest(_ context.Context, _ string) error            { return nil }
func (f *fakeCodeRunner) RunShell(ctx context.Context, req sandbox.ShellRequest) (sandbox.ShellResult, error) {
	f.mu.Lock()
	f.requests = append(f.requests, req)
	f.mu.Unlock()
	if f.runFn != nil {
		return f.runFn(ctx, req)
	}
	return sandbox.ShellResult{Stdout: []byte("ok\n"), ExitCode: 0, Sandboxed: !req.HostExec}, nil
}

func (f *fakeCodeRunner) lastReq() sandbox.ShellRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[len(f.requests)-1]
}

type staticPolicyEval struct {
	mu     sync.Mutex
	reqs   []policy.EvalRequest
	evalFn func(req policy.EvalRequest) policy.EvalResult
}

func (p *staticPolicyEval) Evaluate(_ context.Context, req policy.EvalRequest) (policy.EvalResult, error) {
	p.mu.Lock()
	p.reqs = append(p.reqs, req)
	p.mu.Unlock()
	if p.evalFn != nil {
		return p.evalFn(req), nil
	}
	return policy.EvalResult{Decision: policy.DecisionAllow}, nil
}

func newGraphTestManager(t *testing.T, eng *fakeEngine, runner sandbox.Runner, pol *staticPolicyEval, mode config.ApprovalMode) (*loop.Manager, *store.Store, string, string) {
	t.Helper()
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	wsDir := filepath.Join(base, "ws")
	homeDir := filepath.Join(base, "home")
	for _, d := range []string{dataDir, wsDir, homeDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	st, err := store.Open(t.Context(), dataDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfgMgr, err := config.NewManager(filepath.Join(dataDir, "settings.json"))
	if err != nil {
		t.Fatalf("config.NewManager: %v", err)
	}
	reg, err := tools.NewRegistry(tools.RegistryDeps{
		Runner: runner,
		Blobs:  st,
		Plans:  st,
	})
	if err != nil {
		t.Fatalf("tools.NewRegistry: %v", err)
	}
	polEval := &staticPolicyEval{}
	if pol != nil {
		polEval = pol
	}
	mgr, err := loop.NewManager(loop.Deps{
		Store:       st,
		Settings:    cfgMgr,
		Engine:      eng,
		Policy:      polEval,
		Tools:       reg,
		Hub:         loop.NewEventHub(64),
		DataDir:     dataDir,
		RealHomeDir: homeDir,
	})
	if err != nil {
		t.Fatalf("loop.NewManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Shutdown(context.Background()) })

	modelID := "test-model"
	sess, err := st.CreateSession(t.Context(), store.Session{
		Title:         "graph-test",
		WorkspacePath: wsDir,
		ApprovalMode:  mode,
		ModelID:       &modelID,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	return mgr, st, sess.ID, wsDir
}

func runParentTurn(t *testing.T, mgr *loop.Manager, sessID, prompt string) {
	t.Helper()
	if _, err := mgr.StartTurn(t.Context(), sessID, loop.TurnRequest{Content: prompt}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		snap, err := mgr.SessionSnapshot(t.Context(), sessID)
		if err != nil {
			t.Fatalf("SessionSnapshot: %v", err)
		}
		if snap.Session.Status != store.SessionRunning && snap.Session.Status != store.SessionAwaitingApproval {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("turn in session %s did not finish in time", sessID)
}

func TestCodeNodePolicyClampFailClosedAndOutcomes(t *testing.T) {
	t.Parallel()

	t.Run("full_access_clamped_to_readonly_seatbelt", func(t *testing.T) {
		t.Parallel()
		runner := &fakeCodeRunner{}
		pol := &staticPolicyEval{}
		eng := &fakeEngine{
			chatHandler: func(_ context.Context, call int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				if call == 1 {
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "c1", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "delegate_task",
								Arguments: `{"group":"g-ro","tasks":[{"id":"t1","goal":"Run unit tests","role":"code","command":"go test ./..."}]}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				}
				return onChunk(engine.ChatChunk{TextDelta: "done", FinishReason: "stop"})
			},
		}
		mgr, st, sessID, _ := newGraphTestManager(t, eng, runner, pol, config.ModeFullAccess)
		runParentTurn(t, mgr, sessID, "run code gate")

		runs, err := st.ListAgentRunsByGroup(t.Context(), sessID, "g-ro")
		if err != nil || len(runs) != 1 {
			t.Fatalf("ListAgentRunsByGroup = (%d, %v), want 1", len(runs), err)
		}
		r := runs[0]
		if r.Status != store.AgentRunSucceeded || r.ChildSessionID != "" || r.FailureClass != store.FailureClassNone {
			t.Fatalf("unexpected code run state: %+v", r)
		}
		req := runner.lastReq()
		if req.HostExec || req.FullAccessEnv || !req.ReadOnlyWorkspace {
			t.Fatalf("expected HostExec=false, FullAccessEnv=false, ReadOnlyWorkspace=true; got %+v", req)
		}
		pol.mu.Lock()
		var pReq policy.EvalRequest
		for _, r := range pol.reqs {
			if r.ToolName == "run_shell" {
				pReq = r
				break
			}
		}
		pol.mu.Unlock()
		if pReq.ToolName != "run_shell" || pReq.Mode != config.ModeSandboxAuto || pReq.ExecutionScope != config.ScopeSandbox {
			t.Fatalf("expected run_shell ModeFullAccess clamped to sandbox-auto/sandbox; got tool=%s mode=%s scope=%s", pReq.ToolName, pReq.Mode, pReq.ExecutionScope)
		}
	})

	t.Run("decision_ask_fails_closed_blocked_policy", func(t *testing.T) {
		t.Parallel()
		runner := &fakeCodeRunner{}
		pol := &staticPolicyEval{
			evalFn: func(req policy.EvalRequest) policy.EvalResult {
				if req.ToolName == "run_shell" {
					return policy.EvalResult{Decision: policy.DecisionAsk, Reason: "needs confirm"}
				}
				return policy.EvalResult{Decision: policy.DecisionAllow}
			},
		}
		eng := &fakeEngine{
			chatHandler: func(_ context.Context, call int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				if call == 1 {
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "c1", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "delegate_task",
								Arguments: `{"group":"g-ask","tasks":[{"id":"t1","goal":"Risky check","role":"code","command":"curl https://example.com"}]}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				}
				return onChunk(engine.ChatChunk{TextDelta: "done", FinishReason: "stop"})
			},
		}
		mgr, st, sessID, _ := newGraphTestManager(t, eng, runner, pol, config.ModeAsk)
		runParentTurn(t, mgr, sessID, "run risky code gate")

		runs, _ := st.ListAgentRunsByGroup(t.Context(), sessID, "g-ask")
		if len(runs) != 1 || runs[0].Status != store.AgentRunFailed || runs[0].FailureClass != store.FailureClassBlockedPolicy {
			t.Fatalf("expected failed/blocked_policy on DecisionAsk, got %+v", runs)
		}
		if len(runner.requests) != 0 {
			t.Fatalf("expected command not to execute on DecisionAsk")
		}
	})

	t.Run("blocked_env_on_exit_127_no_retry", func(t *testing.T) {
		t.Parallel()
		runner := &fakeCodeRunner{
			runFn: func(_ context.Context, req sandbox.ShellRequest) (sandbox.ShellResult, error) {
				return sandbox.ShellResult{Stderr: []byte("command not found"), ExitCode: 127, Sandboxed: true}, nil
			},
		}
		var coderCalls atomic.Int32
		eng := &fakeEngine{
			chatHandler: func(_ context.Context, call int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				last := req.Messages[len(req.Messages)-1]
				body, _ := last.Content.(string)
				if strings.Contains(body, "Task: Write code") {
					coderCalls.Add(1)
					return onChunk(engine.ChatChunk{TextDelta: "coded", FinishReason: "stop"})
				}
				if call == 1 {
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "c1", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "delegate_task",
								Arguments: `{"group":"g-env","tasks":[{"id":"c","goal":"Write code","role":"coder","max_attempts":3},{"id":"t","goal":"Run missing bin","role":"code","command":"nope","depends_on":["c"],"on_fail":{"retry_target":"c"}}]}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				}
				return onChunk(engine.ChatChunk{TextDelta: "done", FinishReason: "stop"})
			},
		}
		mgr, st, sessID, _ := newGraphTestManager(t, eng, runner, nil, config.ModeSandboxAuto)
		runParentTurn(t, mgr, sessID, "run env fail")

		runs, _ := st.ListAgentRunsByGroup(t.Context(), sessID, "g-env")
		if len(runs) != 2 {
			t.Fatalf("expected 2 runs, got %d", len(runs))
		}
		if coderCalls.Load() != 1 {
			t.Fatalf("blocked_env must not trigger on_fail retry; coderCalls=%d", coderCalls.Load())
		}
		for _, r := range runs {
			if r.NodeKey == "t" && r.FailureClass != store.FailureClassBlockedEnv {
				t.Fatalf("expected blocked_env on t, got %+v", r)
			}
		}
	})
}

func TestDiamondOnFailCoalescedRetryAndWorktreeVisibility(t *testing.T) {
	t.Parallel()

	var (
		coderAttempt atomic.Int32
		testCalls    atomic.Int32
		siblingCalls atomic.Int32
		sawDefect    atomic.Bool
		sawCodeWT    atomic.Bool
		parentWS     string
	)
	runner := &fakeCodeRunner{
		runFn: func(_ context.Context, req sandbox.ShellRequest) (sandbox.ShellResult, error) {
			if req.WorkspaceRoot != "" && req.WorkspaceRoot != parentWS {
				sawCodeWT.Store(true)
			}
			n := testCalls.Add(1)
			if n == 1 {
				return sandbox.ShellResult{Stderr: []byte("FAIL: TestPkgA\n"), ExitCode: 1, Sandboxed: true}, nil
			}
			return sandbox.ShellResult{Stdout: []byte("PASS\n"), ExitCode: 0, Sandboxed: true}, nil
		},
	}

	eng := &fakeEngine{
		chatHandler: func(_ context.Context, call int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			last := req.Messages[len(req.Messages)-1]
			body, _ := last.Content.(string)

			if strings.Contains(body, "Task: Sibling scan") {
				siblingCalls.Add(1)
				return onChunk(engine.ChatChunk{TextDelta: "sibling ok", FinishReason: "stop"})
			}
			if strings.Contains(body, "Task: Implement pkg A") {
				coderAttempt.Add(1)
				return onChunk(engine.ChatChunk{TextDelta: "attempt 1 done", FinishReason: "stop"})
			}
			if strings.Contains(body, "[DefectPacket]") {
				sawDefect.Store(true)
				coderAttempt.Add(1)
				return onChunk(engine.ChatChunk{TextDelta: "attempt 2 fixed", FinishReason: "stop"})
			}
			if strings.Contains(body, "Task: Verify pkg A") {
				if coderAttempt.Load() == 1 {
					return onChunk(engine.ChatChunk{TextDelta: `{"passed":false,"defects":["missing guard"]}`, FinishReason: "stop"})
				}
				return onChunk(engine.ChatChunk{TextDelta: `{"passed":true,"summary":"looks good"}`, FinishReason: "stop"})
			}
			if call == 1 {
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0, ID: "spawn_diamond", Type: "function",
						Function: engine.ToolCallFunction{
							Name: "delegate_task",
							Arguments: `{
								"group":"g-diamond",
								"tasks":[
									{"id":"sib","goal":"Sibling scan","role":"research"},
									{"id":"pkg_a","goal":"Implement pkg A","role":"coder","workspace":"worktree","max_attempts":2},
									{"id":"test_a","goal":"Run tests","role":"code","command":"go test ./...","depends_on":["pkg_a"],"on_fail":{"retry_target":"pkg_a"}},
									{"id":"verify_a","goal":"Verify pkg A","role":"verifier","depends_on":["pkg_a"],"on_fail":{"retry_target":"pkg_a"}}
								]
							}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			}
			return onChunk(engine.ChatChunk{TextDelta: "all green", FinishReason: "stop"})
		},
	}

	mgr, st, sessID, ws := newGraphTestManager(t, eng, runner, nil, config.ModeSandboxAuto)
	parentWS = ws
	evCh, _, _, unsub := mgr.Subscribe(t.Context(), sessID, nil)
	defer unsub()
	runParentTurn(t, mgr, sessID, "run diamond")

	var sawRetryStarted bool
	for drain := true; drain; {
		select {
		case ev := <-evCh:
			if ev.Type != "subagent.started" {
				continue
			}
			var payload struct {
				Runs []loop.AgentRunDTO `json:"runs"`
			}
			if err := json.Unmarshal(ev.Payload, &payload); err == nil {
				for _, dto := range payload.Runs {
					if dto.NodeKey == "pkg_a" && dto.Attempt == 2 && dto.AttemptsCount >= 1 {
						sawRetryStarted = true
					}
				}
			}
		default:
			drain = false
		}
	}
	if !sawRetryStarted {
		t.Fatal("expected subagent.started SSE on coalesced on_fail retry with pkg_a attempt=2 and archived attempt")
	}

	if coderAttempt.Load() != 2 {
		t.Fatalf("coderAttempt = %d, want 2 (coalesced retry from test_a + verify_a)", coderAttempt.Load())
	}
	if siblingCalls.Load() != 1 {
		t.Fatalf("unrelated sibling ran %d times, want 1", siblingCalls.Load())
	}
	if !sawDefect.Load() {
		t.Fatal("expected coder attempt 2 to receive [DefectPacket]")
	}
	if !sawCodeWT.Load() {
		t.Fatal("expected code node to execute inside upstream coder worktree, not parent workspace")
	}

	runs, err := st.ListAgentRunsByGroup(t.Context(), sessID, "g-diamond")
	if err != nil {
		t.Fatalf("ListAgentRunsByGroup: %v", err)
	}
	for _, r := range runs {
		if r.Status != store.AgentRunSucceeded {
			t.Errorf("node %s status = %s (err=%v), want succeeded", r.NodeKey, r.Status, r.ErrorText)
		}
		if r.NodeKey == "pkg_a" && (r.Attempt != 2 || r.AttemptsJSON == "[]") {
			t.Errorf("expected pkg_a attempt=2 with archived attempts_json, got %+v", r)
		}
	}
}

func TestRetryBranchPreservesSiblingsAndGroupTokenBudgetRace(t *testing.T) {
	t.Parallel()

	var (
		codeCalls atomic.Int32
		sibCalls  atomic.Int32
	)
	runner := &fakeCodeRunner{
		runFn: func(_ context.Context, _ sandbox.ShellRequest) (sandbox.ShellResult, error) {
			if codeCalls.Add(1) == 1 {
				return sandbox.ShellResult{Stderr: []byte("transient check fail"), ExitCode: 1, Sandboxed: true}, nil
			}
			return sandbox.ShellResult{Stdout: []byte("ok"), ExitCode: 0, Sandboxed: true}, nil
		},
	}

	eng := &fakeEngine{
		chatHandler: func(_ context.Context, call int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			last := req.Messages[len(req.Messages)-1]
			body, _ := last.Content.(string)
			if strings.Contains(body, "Task: Sibling") {
				sibCalls.Add(1)
				return onChunk(engine.ChatChunk{TextDelta: "sib ok", FinishReason: "stop"})
			}
			if call == 1 {
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0, ID: "s1", Type: "function",
						Function: engine.ToolCallFunction{
							Name:      "delegate_task",
							Arguments: `{"group":"g-rb","tasks":[{"id":"sib","goal":"Sibling","role":"research"},{"id":"chk","goal":"Check","role":"code","command":"go vet"}]}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			}
			if last.Role == "tool" && last.ToolCallID == "s1" {
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0, ID: "s2", Type: "function",
						Function: engine.ToolCallFunction{
							Name:      "delegate_task",
							Arguments: `{"action":"retry_branch","group":"g-rb","node_key":"chk"}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			}
			return onChunk(engine.ChatChunk{TextDelta: "recovered", FinishReason: "stop"})
		},
	}

	mgr, st, sessID, _ := newGraphTestManager(t, eng, runner, nil, config.ModeSandboxAuto)
	runParentTurn(t, mgr, sessID, "spawn and retry branch")

	if sibCalls.Load() != 1 {
		t.Fatalf("sibCalls = %d, want 1 (retry_branch must preserve sibling)", sibCalls.Load())
	}
	if codeCalls.Load() != 2 {
		t.Fatalf("codeCalls = %d, want 2", codeCalls.Load())
	}
	runs, _ := st.ListAgentRunsByGroup(t.Context(), sessID, "g-rb")
	for _, r := range runs {
		if r.Status != store.AgentRunSucceeded {
			t.Fatalf("expected %s succeeded after retry_branch, got %s", r.NodeKey, r.Status)
		}
		if r.NodeKey == "chk" && (r.Attempt != 1 || r.AttemptsJSON == "[]") {
			t.Fatalf("expected chk attempt=1 with archived failure, got %+v", r)
		}
	}
}

func TestContinueAndSteerRejectedOnCodeNode(t *testing.T) {
	t.Parallel()

	var continueErr, steerErr string
	runner := &fakeCodeRunner{}
	eng := &fakeEngine{
		chatHandler: func(_ context.Context, call int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			last := req.Messages[len(req.Messages)-1]
			body, _ := last.Content.(string)
			if call == 1 {
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0, ID: "s1", Type: "function",
						Function: engine.ToolCallFunction{
							Name:      "delegate_task",
							Arguments: `{"group":"g-cs","tasks":[{"id":"chk","goal":"Check","role":"code","command":"true"}]}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			}
			if last.Role == "tool" && last.ToolCallID == "s1" {
				var parsed struct {
					Runs []struct{ ID string } `json:"runs"`
				}
				_ = json.Unmarshal([]byte(body), &parsed)
				id := parsed.Runs[0].ID
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{
						{Index: 0, ID: "c1", Type: "function", Function: engine.ToolCallFunction{Name: "delegate_task", Arguments: `{"action":"continue","subagent_id":"` + id + `","message":"hi"}`}},
						{Index: 1, ID: "c2", Type: "function", Function: engine.ToolCallFunction{Name: "delegate_task", Arguments: `{"action":"steer","subagent_id":"` + id + `","message":"hi"}`}},
					},
					FinishReason: "tool_calls",
				})
			}
			for _, m := range req.Messages {
				if m.Role == "tool" && m.ToolCallID == "c1" {
					continueErr, _ = m.Content.(string)
				}
				if m.Role == "tool" && m.ToolCallID == "c2" {
					steerErr, _ = m.Content.(string)
				}
			}
			return onChunk(engine.ChatChunk{TextDelta: "done", FinishReason: "stop"})
		},
	}

	mgr, _, sessID, _ := newGraphTestManager(t, eng, runner, nil, config.ModeSandboxAuto)
	runParentTurn(t, mgr, sessID, "test continue/steer on code node")

	if !strings.Contains(continueErr, "no LLM session") || !strings.Contains(steerErr, "no LLM session") {
		t.Fatalf("expected continue/steer rejected on code node; continue=%q steer=%q", continueErr, steerErr)
	}
}
