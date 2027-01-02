package loop_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/policy"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

func TestCodeNodeAgentDataDirStopAndStartupError(t *testing.T) {
	t.Parallel()

	t.Run("agent_data_dir_is_parent_root", func(t *testing.T) {
		t.Parallel()
		runner := &fakeCodeRunner{}
		eng := &fakeEngine{
			chatHandler: func(_ context.Context, call int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				if call == 1 {
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "c1", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "delegate_task",
								Arguments: `{"group":"g-dir","tasks":[{"id":"t1","goal":"Check","role":"code","command":"true"}]}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				}
				return onChunk(engine.ChatChunk{TextDelta: "ok", FinishReason: "stop"})
			},
		}
		mgr, _, sessID, _ := newGraphTestManager(t, eng, runner, nil, config.ModeSandboxAuto)
		runParentTurn(t, mgr, sessID, "run")

		got := runner.lastReq().AgentDataDir
		if filepath.Base(got) == "data" {
			t.Fatalf("expected AgentDataDir to be parent ~/.qwg root, got dataDir %q", got)
		}
	})

	t.Run("stop_subagent_cancels_running_code_node", func(t *testing.T) {
		t.Parallel()
		started := make(chan struct{})
		runner := &fakeCodeRunner{
			runFn: func(ctx context.Context, _ sandbox.ShellRequest) (sandbox.ShellResult, error) {
				close(started)
				<-ctx.Done()
				return sandbox.ShellResult{ExitCode: -1, Sandboxed: true}, ctx.Err()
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
								Arguments: `{"group":"g-stop","wait":false,"tasks":[{"id":"long","goal":"Slow check","role":"code","command":"sleep 60"}]}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				}
				return onChunk(engine.ChatChunk{TextDelta: "launched", FinishReason: "stop"})
			},
		}
		mgr, st, sessID, _ := newGraphTestManager(t, eng, runner, nil, config.ModeSandboxAuto)
		runParentTurn(t, mgr, sessID, "spawn slow")

		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("code node did not start in time")
		}
		runs, _ := st.ListAgentRunsByGroup(t.Context(), sessID, "g-stop")
		if len(runs) != 1 {
			t.Fatalf("expected 1 run, got %d", len(runs))
		}
		if _, err := mgr.StopSubagent(t.Context(), runs[0].ID); err != nil {
			t.Fatalf("StopSubagent: %v", err)
		}
		after, _ := st.GetAgentRun(t.Context(), runs[0].ID)
		if after.Status != store.AgentRunCancelled || after.FailureClass != store.FailureClassNone {
			t.Fatalf("expected cancelled/empty failure_class after StopSubagent, got %+v", after)
		}
	})

	t.Run("startup_error_is_blocked_env_no_retry", func(t *testing.T) {
		t.Parallel()
		runner := &fakeCodeRunner{
			runFn: func(_ context.Context, _ sandbox.ShellRequest) (sandbox.ShellResult, error) {
				return sandbox.ShellResult{ExitCode: 0, Sandboxed: true}, errors.New("sandbox-exec: profile error")
			},
		}
		var coderCalls atomic.Int32
		eng := &fakeEngine{
			chatHandler: func(_ context.Context, call int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				body, _ := req.Messages[len(req.Messages)-1].Content.(string)
				if strings.Contains(body, "Task: Code") {
					coderCalls.Add(1)
					return onChunk(engine.ChatChunk{TextDelta: "coded", FinishReason: "stop"})
				}
				if call == 1 {
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "c1", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "delegate_task",
								Arguments: `{"group":"g-start-err","tasks":[{"id":"c","goal":"Code","role":"coder","max_attempts":3},{"id":"t","goal":"Check","role":"code","command":"true","depends_on":["c"],"on_fail":{"retry_target":"c"}}]}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				}
				return onChunk(engine.ChatChunk{TextDelta: "done", FinishReason: "stop"})
			},
		}
		mgr, st, sessID, _ := newGraphTestManager(t, eng, runner, nil, config.ModeSandboxAuto)
		runParentTurn(t, mgr, sessID, "run")

		if coderCalls.Load() != 1 {
			t.Fatalf("startup error must not retry coder; got %d calls", coderCalls.Load())
		}
		runs, _ := st.ListAgentRunsByGroup(t.Context(), sessID, "g-start-err")
		for _, r := range runs {
			if r.NodeKey == "t" && r.FailureClass != store.FailureClassBlockedEnv {
				t.Fatalf("expected blocked_env, got %+v", r)
			}
		}
	})
}

func TestDiamondExternalDepAndNoConcurrentMidLaunch(t *testing.T) {
	t.Parallel()

	var (
		codeACalls   atomic.Int32
		midBCalls    atomic.Int32
		coderAttempt atomic.Int32
		midSawAtt2   atomic.Bool
	)
	runner := &fakeCodeRunner{
		runFn: func(_ context.Context, req sandbox.ShellRequest) (sandbox.ShellResult, error) {
			if strings.Contains(req.Command, "check_a") {
				if codeACalls.Add(1) == 1 {
					return sandbox.ShellResult{Stderr: []byte("boom"), ExitCode: 1, Sandboxed: true}, nil
				}
			}
			return sandbox.ShellResult{Stdout: []byte("ok"), ExitCode: 0, Sandboxed: true}, nil
		},
	}
	eng := &fakeEngine{
		chatHandler: func(_ context.Context, call int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			body, _ := req.Messages[len(req.Messages)-1].Content.(string)
			switch {
			case strings.Contains(body, "Task: Ext"):
				return onChunk(engine.ChatChunk{TextDelta: "ext facts", FinishReason: "stop"})
			case strings.Contains(body, "Task: Code"):
				coderAttempt.Add(1)
				return onChunk(engine.ChatChunk{TextDelta: "attempt 1", FinishReason: "stop"})
			case strings.Contains(body, "[DefectPacket]"):
				coderAttempt.Add(1)
				return onChunk(engine.ChatChunk{TextDelta: "attempt 2", FinishReason: "stop"})
			case strings.Contains(body, "Task: MidB"):
				midBCalls.Add(1)
				if coderAttempt.Load() >= 2 {
					midSawAtt2.Store(true)
				}
				return onChunk(engine.ChatChunk{TextDelta: "mid ok", FinishReason: "stop"})
			case strings.Contains(body, "Task: Final"):
				return onChunk(engine.ChatChunk{TextDelta: "final ok", FinishReason: "stop"})
			case call == 1:
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0, ID: "s1", Type: "function",
						Function: engine.ToolCallFunction{
							Name: "delegate_task",
							Arguments: `{
								"group":"g-ext-dia",
								"tasks":[
									{"id":"ext","goal":"Ext","role":"research"},
									{"id":"c","goal":"Code","role":"coder","max_attempts":2},
									{"id":"ca","goal":"Check A","role":"code","command":"check_a","depends_on":["c"],"on_fail":{"retry_target":"c"}},
									{"id":"cb","goal":"Check B","role":"code","command":"check_b","depends_on":["c"]},
									{"id":"mid_b","goal":"MidB","role":"research","depends_on":["cb"]},
									{"id":"fin","goal":"Final","role":"verifier","depends_on":["ext","ca","mid_b"]}
								]
							}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			default:
				return onChunk(engine.ChatChunk{TextDelta: "done", FinishReason: "stop"})
			}
		},
	}

	mgr, st, sessID, _ := newGraphTestManager(t, eng, runner, nil, config.ModeSandboxAuto)
	runParentTurn(t, mgr, sessID, "diamond with external dep")

	runs, err := st.ListAgentRunsByGroup(t.Context(), sessID, "g-ext-dia")
	if err != nil {
		t.Fatalf("ListAgentRunsByGroup: %v", err)
	}
	for _, r := range runs {
		if r.Status != store.AgentRunSucceeded {
			t.Fatalf("node %s stalled/failed: status=%s failure=%s err=%v", r.NodeKey, r.Status, r.FailureClass, r.ErrorText)
		}
	}
	if coderAttempt.Load() != 2 || !midSawAtt2.Load() {
		t.Fatalf("expected coder attempt 2 and mid_b running after attempt 2; coder=%d midSawAtt2=%v midCalls=%d",
			coderAttempt.Load(), midSawAtt2.Load(), midBCalls.Load())
	}
}

func TestVerifierLargeJSONAndSchemaFailureTriggersOnFail(t *testing.T) {
	t.Parallel()

	var coderCalls atomic.Int32
	largeSummary := strings.Repeat("x", 9000)
	eng := &fakeEngine{
		chatHandler: func(_ context.Context, call int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			body, _ := req.Messages[len(req.Messages)-1].Content.(string)
			switch {
			case strings.Contains(body, "Task: Build"):
				coderCalls.Add(1)
				return onChunk(engine.ChatChunk{TextDelta: "built 1", FinishReason: "stop"})
			case strings.Contains(body, "[DefectPacket]"):
				coderCalls.Add(1)
				return onChunk(engine.ChatChunk{TextDelta: "built 2", FinishReason: "stop"})
			case strings.Contains(body, "Task: Verify") || strings.Contains(body, "did not match output_schema"):
				if coderCalls.Load() == 1 {
					return onChunk(engine.ChatChunk{TextDelta: `{"passed":"true"}`, FinishReason: "stop"})
				}
				return onChunk(engine.ChatChunk{TextDelta: `{"passed":true,"summary":"` + largeSummary + `"}`, FinishReason: "stop"})
			case call == 1:
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0, ID: "s1", Type: "function",
						Function: engine.ToolCallFunction{
							Name:      "delegate_task",
							Arguments: `{"group":"g-ver-big","tasks":[{"id":"b","goal":"Build","role":"coder","max_attempts":2},{"id":"v","goal":"Verify","role":"verifier","depends_on":["b"],"on_fail":{"retry_target":"b"}}]}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			default:
				return onChunk(engine.ChatChunk{TextDelta: "done", FinishReason: "stop"})
			}
		},
	}

	mgr, st, sessID, _ := newGraphTestManager(t, eng, &fakeCodeRunner{}, nil, config.ModeSandboxAuto)
	runParentTurn(t, mgr, sessID, "verify big JSON")

	if coderCalls.Load() != 2 {
		t.Fatalf("expected invalid verifier JSON ('passed':'true') to trigger on_fail retry; coderCalls=%d", coderCalls.Load())
	}
	runs, _ := st.ListAgentRunsByGroup(t.Context(), sessID, "g-ver-big")
	for _, r := range runs {
		if r.Status != store.AgentRunSucceeded {
			t.Fatalf("expected %s succeeded on valid >8KiB verifier verdict, got %s (%v)", r.NodeKey, r.Status, r.ErrorText)
		}
		if r.NodeKey == "v" && r.OutputBlobID == nil {
			t.Fatal("expected >8KiB verifier verdict spilled to OutputBlobID")
		}
	}
}

func TestRetryBranchReadOnlyGuardAndMergeActiveGroupBusy(t *testing.T) {
	t.Parallel()

	t.Run("retry_branch_blocked_after_switch_to_readonly", func(t *testing.T) {
		t.Parallel()
		var retryErr string
		eng := &fakeEngine{
			chatHandler: func(_ context.Context, call int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				body, _ := req.Messages[len(req.Messages)-1].Content.(string)
				if strings.Contains(body, "Task: Edit") {
					return onChunk(engine.ChatChunk{TextDelta: "edited", FinishReason: "stop"})
				}
				if call == 1 {
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "s1", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "delegate_task",
								Arguments: `{"group":"g-ro-rb","tasks":[{"id":"c","goal":"Edit","role":"coder"}]}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				}
				if strings.Contains(body, "retry now") {
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "s2", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "delegate_task",
								Arguments: `{"action":"retry_branch","group":"g-ro-rb","node_key":"c"}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				}
				for _, m := range req.Messages {
					if m.Role == "tool" && m.ToolCallID == "s2" {
						retryErr, _ = m.Content.(string)
					}
				}
				return onChunk(engine.ChatChunk{TextDelta: "ok", FinishReason: "stop"})
			},
		}
		mgr, st, sessID, _ := newGraphTestManager(t, eng, &fakeCodeRunner{}, nil, config.ModeSandboxAuto)
		runParentTurn(t, mgr, sessID, "spawn coder")
		ro := config.ModeReadOnly
		if _, err := st.UpdateSession(t.Context(), sessID, store.SessionPatch{ApprovalMode: &ro}); err != nil {
			t.Fatalf("switch to read-only: %v", err)
		}
		runParentTurn(t, mgr, sessID, "retry now")
		if !strings.Contains(retryErr, "read-only") {
			t.Fatalf("expected retry_branch rejected in read-only mode, got %q", retryErr)
		}
	})

	t.Run("merge_discard_busy_while_group_active", func(t *testing.T) {
		t.Parallel()
		started := make(chan struct{})
		release := make(chan struct{})
		runner := &fakeCodeRunner{
			runFn: func(ctx context.Context, _ sandbox.ShellRequest) (sandbox.ShellResult, error) {
				close(started)
				select {
				case <-release:
					return sandbox.ShellResult{Stdout: []byte("ok"), ExitCode: 0, Sandboxed: true}, nil
				case <-ctx.Done():
					return sandbox.ShellResult{ExitCode: -1}, ctx.Err()
				}
			},
		}
		eng := &fakeEngine{
			chatHandler: func(_ context.Context, call int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				body, _ := req.Messages[len(req.Messages)-1].Content.(string)
				if strings.Contains(body, "Task: Make") {
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "ed1", Type: "function",
							Function: engine.ToolCallFunction{Name: "edit_file", Arguments: `{"path":"f.txt","action":"create","replacement":"hi\n"}`},
						}},
						FinishReason: "tool_calls",
					})
				}
				if last := req.Messages[len(req.Messages)-1]; last.Role == "tool" && last.ToolCallID == "ed1" {
					return onChunk(engine.ChatChunk{TextDelta: "wrote f.txt", FinishReason: "stop"})
				}
				if call == 1 {
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "s1", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "delegate_task",
								Arguments: `{"group":"g-active","wait":false,"tasks":[{"id":"c","goal":"Make","role":"coder","workspace":"worktree"},{"id":"t","goal":"Hold","role":"code","command":"true","depends_on":["c"]}]}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				}
				return onChunk(engine.ChatChunk{TextDelta: "running", FinishReason: "stop"})
			},
		}
		mgr, st, sessID, _ := newGraphTestManager(t, eng, runner, &staticPolicyEval{
			evalFn: func(_ policy.EvalRequest) policy.EvalResult { return policy.EvalResult{Decision: policy.DecisionAllow} },
		}, config.ModeSandboxAuto)
		runParentTurn(t, mgr, sessID, "start")

		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("downstream code node did not start")
		}
		runs, _ := st.ListAgentRunsByGroup(t.Context(), sessID, "g-active")
		var coderID string
		for _, r := range runs {
			if r.NodeKey == "c" {
				coderID = r.ID
			}
		}
		if _, _, err := mgr.MergeSubagent(t.Context(), coderID, false); !errors.Is(err, loop.ErrSessionBusy) {
			t.Fatalf("MergeSubagent while group active err = %v, want ErrSessionBusy", err)
		}
		if _, err := mgr.DiscardSubagent(t.Context(), coderID); !errors.Is(err, loop.ErrSessionBusy) {
			t.Fatalf("DiscardSubagent while group active err = %v, want ErrSessionBusy", err)
		}
		close(release)
	})
}

func TestToAgentRunDTODecodesAttempts(t *testing.T) {
	t.Parallel()

	dto := loop.ToAgentRunDTO(store.AgentRun{
		ID:           "run-1",
		GroupID:      "g1",
		NodeKey:      "chk",
		Role:         store.AgentRoleCode,
		Status:       store.AgentRunSucceeded,
		Attempt:      2,
		MaxAttempts:  3,
		AttemptsJSON: `[{"attempt":1,"status":"failed","failure_class":"failed_verification","error_text":"exit 1","output_summary":"fail summary","output_blob_id":"abc123","steps_used":1,"tokens_input":10,"tokens_output":20,"finished_at_ms":1700000000000}]`,
	})
	if dto.AttemptsCount != 1 || len(dto.Attempts) != 1 {
		t.Fatalf("expected 1 decoded attempt, got count=%d len=%d", dto.AttemptsCount, len(dto.Attempts))
	}
	a := dto.Attempts[0]
	if a.Attempt != 1 || a.Status != "failed" || a.FailureClass != "failed_verification" || a.ErrorText != "exit 1" || a.OutputBlobID != "abc123" || a.TokensOutput != 20 {
		t.Fatalf("unexpected decoded attempt: %+v", a)
	}
}

func TestCodeNodeEmitsLiveOutputTail(t *testing.T) {
	t.Parallel()

	runner := &fakeCodeRunner{
		runFn: func(_ context.Context, req sandbox.ShellRequest) (sandbox.ShellResult, error) {
			if req.OnOutput != nil {
				req.OnOutput("stdout", []byte("running checks...\n"))
			}
			return sandbox.ShellResult{Stdout: []byte("running checks...\nok\n"), ExitCode: 0, Sandboxed: true}, nil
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
							Arguments: `{"group":"g-live","tasks":[{"id":"chk","goal":"Check","role":"code","command":"go test"}]}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			}
			return onChunk(engine.ChatChunk{TextDelta: "done", FinishReason: "stop"})
		},
	}
	mgr, _, sessID, _ := newGraphTestManager(t, eng, runner, nil, config.ModeSandboxAuto)
	evCh, _, _, unsub := mgr.Subscribe(t.Context(), sessID, nil)
	defer unsub()

	runParentTurn(t, mgr, sessID, "stream")

	foundTail := false
	drain := true
	for drain {
		select {
		case ev := <-evCh:
			if ev.Type != "subagent.progress" {
				continue
			}
			var payload struct {
				OutputTail string `json:"output_tail"`
			}
			if err := json.Unmarshal(ev.Payload, &payload); err == nil && strings.Contains(payload.OutputTail, "running checks...") {
				foundTail = true
			}
		default:
			drain = false
		}
	}
	if !foundTail {
		t.Fatal("expected subagent.progress event with live output_tail")
	}
}

func TestManagerRetrySubagentBranch(t *testing.T) {
	t.Parallel()

	var sibCalls, codeCalls atomic.Int32
	runner := &fakeCodeRunner{
		runFn: func(_ context.Context, req sandbox.ShellRequest) (sandbox.ShellResult, error) {
			if strings.Contains(req.Command, "sib") {
				sibCalls.Add(1)
				return sandbox.ShellResult{Stdout: []byte("sib ok\n"), ExitCode: 0, Sandboxed: true}, nil
			}
			if codeCalls.Add(1) == 1 {
				return sandbox.ShellResult{Stderr: []byte("transient\n"), ExitCode: 1, Sandboxed: true}, nil
			}
			return sandbox.ShellResult{Stdout: []byte("recovered\n"), ExitCode: 0, Sandboxed: true}, nil
		},
	}
	eng := &fakeEngine{
		chatHandler: func(_ context.Context, call int, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			if call == 1 {
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0, ID: "s1", Type: "function",
						Function: engine.ToolCallFunction{
							Name:      "delegate_task",
							Arguments: `{"group":"g-ui-rb","tasks":[{"id":"sib","goal":"Sibling","role":"code","command":"echo sib"},{"id":"chk","goal":"Check","role":"code","command":"echo chk"}]}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			}
			return onChunk(engine.ChatChunk{TextDelta: "done", FinishReason: "stop"})
		},
	}
	mgr, st, sessID, _ := newGraphTestManager(t, eng, runner, nil, config.ModeSandboxAuto)
	runParentTurn(t, mgr, sessID, "spawn")

	if _, err := mgr.RetrySubagentBranch(t.Context(), "nonexistent-id"); !errors.Is(err, loop.ErrSubagentNotFound) {
		t.Fatalf("unknown ID err = %v, want ErrSubagentNotFound", err)
	}

	runs, _ := st.ListAgentRunsByGroup(t.Context(), sessID, "g-ui-rb")
	var chkID string
	for _, r := range runs {
		if r.NodeKey == "chk" {
			chkID = r.ID
		}
	}
	if chkID == "" {
		t.Fatal("missing chk run")
	}

	if _, err := mgr.RetrySubagentBranch(t.Context(), chkID); err != nil {
		t.Fatalf("RetrySubagentBranch: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r, err := st.GetAgentRun(t.Context(), chkID)
		if err == nil && r.Status == store.AgentRunSucceeded {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	chk, _ := st.GetAgentRun(t.Context(), chkID)
	if chk.Status != store.AgentRunSucceeded {
		t.Fatalf("expected chk succeeded after RetrySubagentBranch, got %s (%v)", chk.Status, chk.ErrorText)
	}
	if sibCalls.Load() != 1 || codeCalls.Load() != 2 {
		t.Fatalf("sibCalls=%d codeCalls=%d, want 1 and 2", sibCalls.Load(), codeCalls.Load())
	}

	// Read-only session mode must reject mutating code branch retries.
	ro := config.ModeReadOnly
	if _, err := st.UpdateSession(t.Context(), sessID, store.SessionPatch{ApprovalMode: &ro}); err != nil {
		t.Fatalf("switch to read-only: %v", err)
	}
	mutRun, err := st.CreateAgentRun(t.Context(), store.AgentRun{
		ParentSessionID: sessID,
		GroupID:         "g-ro",
		NodeKey:         "mut",
		Role:            store.AgentRoleCode,
		Goal:            "Mutate",
		Status:          store.AgentRunFailed,
		WorkspaceMode:   "inherit",
		SpecJSON:        `{"node_key":"mut","role":"code","goal":"Mutate","command":"touch x","read_only":false,"timeout_sec":30,"workspace_mode":"inherit"}`,
	})
	if err != nil {
		t.Fatalf("create mut run: %v", err)
	}
	if _, err := mgr.RetrySubagentBranch(t.Context(), mutRun.ID); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("expected read-only rejection, got %v", err)
	}
}
