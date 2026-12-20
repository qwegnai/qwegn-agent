package loop_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

func writeLoopInstrFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestInstructionsInjectedInPrecedenceOrderAndNonCoupled(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		captured []engine.ChatRequest
	)
	eng := &fakeEngine{
		chatHandler: func(_ context.Context, _ int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			mu.Lock()
			captured = append(captured, req)
			mu.Unlock()
			return onChunk(engine.ChatChunk{TextDelta: "done", FinishReason: "stop"})
		},
	}

	h := newTestHarness(t, eng, config.ModeSandboxAuto)
	agentDataDir := filepath.Join(filepath.Dir(h.homeDir), "qwg")

	writeLoopInstrFile(t, filepath.Join(h.homeDir, ".agents", "AGENTS.md"), "RULE_GLOBAL_COMMON")
	writeLoopInstrFile(t, filepath.Join(agentDataDir, "AGENTS.md"), "RULE_GLOBAL_QWG")
	writeLoopInstrFile(t, filepath.Join(h.wsDir, "AGENTS.md"), "RULE_PROJECT_COMMON")
	writeLoopInstrFile(t, filepath.Join(h.wsDir, ".qwg", "AGENTS.md"), "RULE_PROJECT_QWG")

	// Other-agent files must be ignored.
	writeLoopInstrFile(t, filepath.Join(h.wsDir, "CLAUDE.md"), "MUST_NOT_LOAD_CLAUDE")
	writeLoopInstrFile(t, filepath.Join(h.wsDir, ".cursorrules"), "MUST_NOT_LOAD_CURSOR")

	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "hello"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 1 {
		t.Fatalf("expected 1 LLM call, got %d", len(captured))
	}
	sysMsg := fmt.Sprint(captured[0].Messages[0].Content)
	if !strings.Contains(sysMsg, "<agent_instructions>") {
		t.Fatalf("system prompt missing <agent_instructions>:\n%s", sysMsg)
	}
	if strings.Contains(sysMsg, "MUST_NOT_LOAD_") {
		t.Fatalf("system prompt leaked other-agent file:\n%s", sysMsg)
	}

	iGlobal := strings.Index(sysMsg, "RULE_GLOBAL_COMMON")
	iQwgGlobal := strings.Index(sysMsg, "RULE_GLOBAL_QWG")
	iProj := strings.Index(sysMsg, "RULE_PROJECT_COMMON")
	iQwgProj := strings.Index(sysMsg, "RULE_PROJECT_QWG")
	if iGlobal < 0 || iQwgGlobal <= iGlobal || iProj <= iQwgGlobal || iQwgProj <= iProj {
		t.Fatalf("instruction precedence order wrong (indices %d, %d, %d, %d):\n%s",
			iGlobal, iQwgGlobal, iProj, iQwgProj, sysMsg)
	}
}

func TestInstructionsLatchedPerSessionAndReloadAfterDrop(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		captured []engine.ChatRequest
	)
	eng := &fakeEngine{
		chatHandler: func(_ context.Context, _ int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			mu.Lock()
			captured = append(captured, req)
			mu.Unlock()
			return onChunk(engine.ChatChunk{TextDelta: "ok", FinishReason: "stop"})
		},
	}

	h := newTestHarness(t, eng, config.ModeSandboxAuto)
	instrPath := filepath.Join(h.wsDir, "AGENTS.md")
	writeLoopInstrFile(t, instrPath, "VERSION_ONE")

	// Turn 1 latches VERSION_ONE.
	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "turn 1"}); err != nil {
		t.Fatalf("StartTurn 1: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	// Edit AGENTS.md on disk; Turn 2 must keep VERSION_ONE for Radix KV prefix stability.
	writeLoopInstrFile(t, instrPath, "VERSION_TWO")
	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "turn 2"}); err != nil {
		t.Fatalf("StartTurn 2: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	// DropSession clears the latched entry; Turn 3 must pick up VERSION_TWO.
	h.mgr.DropSession(h.sess.ID)
	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "turn 3"}); err != nil {
		t.Fatalf("StartTurn 3: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 3 {
		t.Fatalf("expected 3 LLM calls, got %d", len(captured))
	}
	sys1 := fmt.Sprint(captured[0].Messages[0].Content)
	sys2 := fmt.Sprint(captured[1].Messages[0].Content)
	sys3 := fmt.Sprint(captured[2].Messages[0].Content)

	if !strings.Contains(sys1, "VERSION_ONE") {
		t.Fatalf("turn 1 missing VERSION_ONE:\n%s", sys1)
	}
	if sys2 != sys1 {
		t.Fatalf("turn 2 drifted from latched system prompt:\nturn1:\n%s\n\nturn2:\n%s", sys1, sys2)
	}
	if !strings.Contains(sys3, "VERSION_TWO") || strings.Contains(sys3, "VERSION_ONE") {
		t.Fatalf("turn 3 after DropSession expected VERSION_TWO only:\n%s", sys3)
	}
}

func TestInstructionsAbsentWhenNoFilesExist(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		captured []engine.ChatRequest
	)
	eng := &fakeEngine{
		chatHandler: func(_ context.Context, _ int, req engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
			mu.Lock()
			captured = append(captured, req)
			mu.Unlock()
			return onChunk(engine.ChatChunk{TextDelta: "ok", FinishReason: "stop"})
		},
	}

	h := newTestHarness(t, eng, config.ModeSandboxAuto)
	if _, err := h.mgr.StartTurn(t.Context(), h.sess.ID, loop.TurnRequest{Content: "hi"}); err != nil {
		t.Fatalf("StartTurn: %v", err)
	}
	waitForSessionStatus(t, h.st, h.sess.ID, store.SessionIdle)

	mu.Lock()
	defer mu.Unlock()
	sysMsg := fmt.Sprint(captured[0].Messages[0].Content)
	if strings.Contains(sysMsg, "<agent_instructions>") {
		t.Fatalf("unexpected <agent_instructions> when no AGENTS.md files exist:\n%s", sysMsg)
	}
}
