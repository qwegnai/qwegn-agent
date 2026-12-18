package loop_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/policy"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/tools"
)

type fakeSkillSelectorEngine struct {
	*fakeEngine
	mu          sync.Mutex
	selectCalls []engine.SkillSelectRequest
	selectResp  engine.SkillSelectResponse
}

func (f *fakeSkillSelectorEngine) SelectSkills(_ context.Context, req engine.SkillSelectRequest) (engine.SkillSelectResponse, error) {
	f.mu.Lock()
	f.selectCalls = append(f.selectCalls, req)
	f.mu.Unlock()
	return f.selectResp, nil
}

func writeTestSkill(t *testing.T, root, name, desc, body string) {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir skill %s: %v", name, err)
	}
	raw := fmt.Sprintf("---\nname: %s\ndescription: %s\n---\n%s\n", name, desc, body)
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(raw), 0o600); err != nil {
		t.Fatalf("write SKILL.md %s: %v", name, err)
	}
}

func TestAvailableSkillsCatalogAndLoadSkillTool(t *testing.T) {
	t.Parallel()

	var (
		mu          sync.Mutex
		capturedReq []engine.ChatRequest
	)
	eng := &fakeEngine{
		chatHandler: func(_ context.Context, call int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			mu.Lock()
			capturedReq = append(capturedReq, req)
			mu.Unlock()
			if call == 1 {
				return onChunk(engine.ChatChunk{
					ToolCallDeltas: []engine.ToolCallDelta{{
						Index: 0,
						ID:    "call_load_skill_1",
						Type:  "function",
						Function: engine.ToolCallFunction{
							Name:      "load_skill",
							Arguments: `{"name":"qwg-helper"}`,
						},
					}},
					FinishReason: "tool_calls",
				})
			}
			return onChunk(engine.ChatChunk{TextDelta: "Skill followed.", FinishReason: "stop"})
		},
	}
	h := newTestHarness(t, eng, config.ModeAsk)
	writeTestSkill(t, filepath.Join(h.wsDir, ".qwg", "skills"), "proj-lint", "Run project linter.", "Step A.")
	writeTestSkill(t, filepath.Join(h.homeDir, ".qwg", "skills"), "qwg-helper", "Helper workflow.", "Follow helper steps carefully.")

	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "Help with workflow"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	mu.Lock()
	defer mu.Unlock()
	if len(capturedReq) != 2 {
		t.Fatalf("expected 2 LLM calls (load_skill + final reply), got %d", len(capturedReq))
	}
	sysMsg := fmt.Sprint(capturedReq[0].Messages[0].Content)
	if !strings.Contains(sysMsg, "<available_skills>") ||
		!strings.Contains(sysMsg, "- proj-lint: Run project linter.") ||
		!strings.Contains(sysMsg, "- qwg-helper: Helper workflow.") {
		t.Fatalf("system prompt missing skill catalog: %s", sysMsg)
	}
	hasLoadSkill := false
	for _, td := range capturedReq[0].Tools {
		if td.Function.Name == "load_skill" {
			hasLoadSkill = true
			break
		}
	}
	if !hasLoadSkill {
		t.Fatalf("expected load_skill attached in turn tools")
	}
	toolReply := fmt.Sprint(capturedReq[1].Messages[len(capturedReq[1].Messages)-1].Content)
	if !strings.Contains(toolReply, "Follow helper steps carefully.") {
		t.Fatalf("expected loaded skill body in tool response, got: %s", toolReply)
	}
}

func TestLargeGlobalSkillsUsesSidecarShortlistWithoutSystemPromptBloat(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	dataDir := filepath.Join(base, "qwg", "agent")
	wsDir := filepath.Join(base, "workspace")
	homeDir := filepath.Join(base, "home")
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTestSkill(t, filepath.Join(wsDir, ".qwg", "skills"), "proj-core", "Project core rule.", "Core body.")
	globalRoot := filepath.Join(homeDir, ".agents", "skills")
	for i := range 30 {
		writeTestSkill(t, globalRoot, fmt.Sprintf("global-skill-%02d", i), fmt.Sprintf("Global desc %02d", i), "Global body.")
	}

	cfgMgr, err := config.NewManager(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.Context(), dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	allow := "allow"
	eval, err := policy.NewEvaluator(cfgMgr, &fakeGuard{resp: engine.GuardResponse{Decision: "allow", Confidence: 0.9, ModelDecision: &allow}})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := tools.NewRegistry(tools.RegistryDeps{Blobs: st})
	if err != nil {
		t.Fatal(err)
	}

	var seenReq engine.ChatRequest
	eng := &fakeSkillSelectorEngine{
		fakeEngine: &fakeEngine{
			chatHandler: func(_ context.Context, _ int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				seenReq = req
				return onChunk(engine.ChatChunk{TextDelta: "ok", FinishReason: "stop"})
			},
		},
		selectResp: engine.SkillSelectResponse{
			Selected:   []string{"global-skill-07"},
			NeedsSkill: true,
		},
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
		t.Fatal(err)
	}
	defer func() { _ = mgr.Shutdown(t.Context()) }()

	sess, err := st.CreateSession(t.Context(), store.Session{Title: "Skill Select", WorkspacePath: wsDir, ApprovalMode: config.ModeSandboxAuto})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.StartTurn(t.Context(), sess.ID, loop.TurnRequest{Content: "use skill 07"}); err != nil {
		t.Fatal(err)
	}
	waitForSessionStatus(t, st, sess.ID, store.SessionIdle)

	sysMsg := fmt.Sprint(seenReq.Messages[0].Content)
	if !strings.Contains(sysMsg, "proj-core") || strings.Contains(sysMsg, "global-skill-01") {
		t.Fatalf("system prompt should keep core skill and omit large global catalog: %s", sysMsg)
	}
	userMsg := fmt.Sprint(seenReq.Messages[1].Content)
	if !strings.Contains(userMsg, "<suggested_global_skills>") || !strings.Contains(userMsg, "global-skill-07") {
		t.Fatalf("expected sidecar shortlisted global skill in user message, got: %s", userMsg)
	}
}

func TestSkillReloadPreservesRadixKVAndAutoReloadsOnSkillEdit(t *testing.T) {
	t.Parallel()

	t.Run("explicit reload keeps system prompt identical and injects append-only delta", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		var captured []engine.ChatRequest
		eng := &fakeEngine{
			chatHandler: func(_ context.Context, callNum int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				mu.Lock()
				captured = append(captured, req)
				mu.Unlock()
				if callNum == 2 {
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "call_ls_new", Type: "function",
							Function: engine.ToolCallFunction{Name: "load_skill", Arguments: `{"name":"live-added"}`},
						}},
						FinishReason: "tool_calls",
					})
				}
				return onChunk(engine.ChatChunk{TextDelta: "ok", FinishReason: "stop"})
			},
		}
		h := newTestHarness(t, eng, config.ModeSandboxAuto)
		writeTestSkill(t, filepath.Join(h.wsDir, ".qwg", "skills"), "base-skill", "Base v1.", "Body v1.")

		evCh, _, _, unsub := h.mgr.Subscribe(t.Context(), h.sess.ID, nil)
		defer unsub()

		if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "turn 1"}); err != nil {
			t.Fatal(err)
		}
		waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

		// Add a new skill and edit the existing skill on disk, then reload.
		writeTestSkill(t, filepath.Join(h.wsDir, ".qwg", "skills"), "live-added", "Added mid-session.", "Fresh live instructions.")
		writeTestSkill(t, filepath.Join(h.wsDir, ".qwg", "skills"), "base-skill", "Base v2.", "Body v2.")
		sum := h.mgr.ReloadSkills(h.sess.ID, h.wsDir)
		if strings.Join(sum.Added, ",") != "live-added" || strings.Join(sum.Updated, ",") != "base-skill" {
			t.Fatalf("unexpected ReloadSkills summary: %+v", sum)
		}

		// Verify SSE skills.updated was published.
		sawSSE := false
		dl := time.NewTimer(2 * time.Second)
		defer dl.Stop()
		for !sawSSE {
			select {
			case ev := <-evCh:
				if ev.Type == "skills.updated" {
					sawSSE = true
				}
			case <-dl.C:
				t.Fatal("timed out waiting for skills.updated SSE event")
			}
		}

		if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "turn 2"}); err != nil {
			t.Fatal(err)
		}
		waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

		mu.Lock()
		reqs := append([]engine.ChatRequest(nil), captured...)
		mu.Unlock()
		if len(reqs) < 3 {
			t.Fatalf("expected >= 3 LLM calls, got %d", len(reqs))
		}
		sys1 := fmt.Sprint(reqs[0].Messages[0].Content)
		sys2 := fmt.Sprint(reqs[1].Messages[0].Content)
		if sys1 != sys2 {
			t.Fatalf("system prompt mutated after mid-session skill reload (breaks Radix KV):\nBEFORE:\n%s\nAFTER:\n%s", sys1, sys2)
		}
		lastUser := ""
		for _, m := range slices.Backward(reqs[1].Messages) {
			if m.Role == "user" {
				lastUser = fmt.Sprint(m.Content)
				break
			}
		}
		if !strings.Contains(lastUser, "<skills_reloaded>") || !strings.Contains(lastUser, "live-added") || !strings.Contains(lastUser, "base-skill") {
			t.Fatalf("turn 2 user message missing <skills_reloaded> delta: %s", lastUser)
		}
		lastTool := fmt.Sprint(reqs[2].Messages[len(reqs[2].Messages)-1].Content)
		if !strings.Contains(lastTool, "Fresh live instructions.") {
			t.Fatalf("load_skill did not return newly added skill body: %s", lastTool)
		}
	})

	t.Run("edit_file on SKILL.md auto-reloads and notifies next step in same turn", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		var captured []engine.ChatRequest
		eng := &fakeEngine{
			chatHandler: func(_ context.Context, callNum int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				mu.Lock()
				captured = append(captured, req)
				mu.Unlock()
				if callNum == 1 {
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{{
							Index: 0, ID: "call_edit_skill", Type: "function",
							Function: engine.ToolCallFunction{
								Name:      "edit_file",
								Arguments: `{"path":".qwg/skills/auto-skill/SKILL.md","action":"create","replacement":"---\nname: auto-skill\ndescription: Created by agent.\n---\nAuto body.\n"}`,
							},
						}},
						FinishReason: "tool_calls",
					})
				}
				return onChunk(engine.ChatChunk{TextDelta: "done", FinishReason: "stop"})
			},
		}
		h := newTestHarness(t, eng, config.ModeSandboxAuto)
		evCh, _, _, unsub := h.mgr.Subscribe(t.Context(), h.sess.ID, nil)
		defer unsub()

		if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "create auto skill"}); err != nil {
			t.Fatal(err)
		}
		waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

		sawSSE := false
		dl := time.NewTimer(2 * time.Second)
		defer dl.Stop()
		for !sawSSE {
			select {
			case ev := <-evCh:
				if ev.Type == "skills.updated" && strings.Contains(string(ev.Payload), "auto-skill") {
					sawSSE = true
				}
			case <-dl.C:
				t.Fatal("timed out waiting for auto skills.updated SSE event")
			}
		}

		mu.Lock()
		reqs := append([]engine.ChatRequest(nil), captured...)
		mu.Unlock()
		if len(reqs) != 2 {
			t.Fatalf("expected 2 LLM calls, got %d", len(reqs))
		}
		lastMsg := fmt.Sprint(reqs[1].Messages[len(reqs[1].Messages)-1].Content)
		if !strings.Contains(lastMsg, "<skills_reloaded>") || !strings.Contains(lastMsg, "auto-skill") {
			t.Fatalf("step 2 missing ephemeral <skills_reloaded> notice after SKILL.md edit: %s", lastMsg)
		}
	})
}

func TestSkillReloadInFlightAndCumulativeNotices(t *testing.T) {
	t.Parallel()

	t.Run("in-flight reload during final streaming step survives to next turn", func(t *testing.T) {
		t.Parallel()
		var (
			mu       sync.Mutex
			captured []engine.ChatRequest
			h        *testHarness
		)
		eng := &fakeEngine{
			chatHandler: func(_ context.Context, callNum int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				mu.Lock()
				captured = append(captured, req)
				mu.Unlock()
				if callNum == 1 {
					writeTestSkill(t, filepath.Join(h.wsDir, ".qwg", "skills"), "in-flight-skill", "Added while streaming.", "In-flight body.")
					sum := h.mgr.ReloadSkills(h.sess.ID, h.wsDir)
					if strings.Join(sum.Added, ",") != "in-flight-skill" {
						t.Errorf("expected in-flight-skill added, got %+v", sum)
					}
				}
				return onChunk(engine.ChatChunk{TextDelta: "ok", FinishReason: "stop"})
			},
		}
		h = newTestHarness(t, eng, config.ModeSandboxAuto)
		writeTestSkill(t, filepath.Join(h.wsDir, ".qwg", "skills"), "base-skill", "Base v1.", "Body v1.")

		if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "turn 1"}); err != nil {
			t.Fatal(err)
		}
		waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

		if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "turn 2"}); err != nil {
			t.Fatal(err)
		}
		waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

		mu.Lock()
		reqs := append([]engine.ChatRequest(nil), captured...)
		mu.Unlock()
		if len(reqs) != 2 {
			t.Fatalf("expected 2 LLM calls, got %d", len(reqs))
		}
		if fmt.Sprint(reqs[0].Messages[0].Content) != fmt.Sprint(reqs[1].Messages[0].Content) {
			t.Fatalf("system prompt mutated across turns (breaks Radix KV)")
		}
		lastUser := ""
		for _, m := range slices.Backward(reqs[1].Messages) {
			if m.Role == "user" {
				lastUser = fmt.Sprint(m.Content)
				break
			}
		}
		if !strings.Contains(lastUser, "<skills_reloaded>") || !strings.Contains(lastUser, "in-flight-skill") {
			t.Fatalf("turn 2 user message lost in-flight <skills_reloaded> delta: %s", lastUser)
		}
	})

	t.Run("two consecutive mid-turn reloads accumulate before next step", func(t *testing.T) {
		t.Parallel()
		var (
			mu       sync.Mutex
			captured []engine.ChatRequest
		)
		eng := &fakeEngine{
			chatHandler: func(_ context.Context, callNum int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
				mu.Lock()
				captured = append(captured, req)
				mu.Unlock()
				if callNum == 1 {
					return onChunk(engine.ChatChunk{
						ToolCallDeltas: []engine.ToolCallDelta{
							{
								Index: 0, ID: "call_edit_skill_a", Type: "function",
								Function: engine.ToolCallFunction{
									Name:      "edit_file",
									Arguments: `{"path":".qwg/skills/skill-a/SKILL.md","action":"create","replacement":"---\nname: skill-a\ndescription: First skill.\n---\nBody A.\n"}`,
								},
							},
							{
								Index: 1, ID: "call_edit_skill_b", Type: "function",
								Function: engine.ToolCallFunction{
									Name:      "edit_file",
									Arguments: `{"path":".qwg/skills/skill-b/SKILL.md","action":"create","replacement":"---\nname: skill-b\ndescription: Second skill.\n---\nBody B.\n"}`,
								},
							},
						},
						FinishReason: "tool_calls",
					})
				}
				return onChunk(engine.ChatChunk{TextDelta: "done", FinishReason: "stop"})
			},
		}
		h := newTestHarness(t, eng, config.ModeSandboxAuto)

		if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "create two skills"}); err != nil {
			t.Fatal(err)
		}
		waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

		mu.Lock()
		reqs := append([]engine.ChatRequest(nil), captured...)
		mu.Unlock()
		if len(reqs) != 2 {
			t.Fatalf("expected 2 LLM calls, got %d", len(reqs))
		}
		lastMsg := fmt.Sprint(reqs[1].Messages[len(reqs[1].Messages)-1].Content)
		if !strings.Contains(lastMsg, "<skills_reloaded>") || !strings.Contains(lastMsg, "skill-a") || !strings.Contains(lastMsg, "skill-b") {
			t.Fatalf("step 2 missing cumulative <skills_reloaded> notice for both skills: %s", lastMsg)
		}
	})
}
