package loop

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/policy"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/tools"
)

type whiteboxEngine struct {
	text string
	reas string
}

func (e *whiteboxEngine) Info(_ context.Context) (engine.EngineInfo, error) {
	return engine.EngineInfo{ModelLoaded: true, ModelName: "test-model", ContextBudget: 32768}, nil
}

func (e *whiteboxEngine) StreamChat(_ context.Context, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
	return onChunk(engine.ChatChunk{
		ReasoningDelta: e.reas,
		TextDelta:      e.text,
		FinishReason:   "stop",
	})
}

func (e *whiteboxEngine) Compact(_ context.Context, _ engine.CompactRequest) (engine.CompactResponse, error) {
	return engine.CompactResponse{FallbackUsed: true}, nil
}

func newWhiteboxHarness(t *testing.T, eng EngineClient) (*Manager, *store.Store, *config.Manager, store.Session) {
	t.Helper()
	base := t.TempDir()
	dataDir := filepath.Join(base, "qwg", "agent")
	wsDir := filepath.Join(base, "ws")
	homeDir := filepath.Join(base, "home")
	for _, dir := range []string{dataDir, wsDir, homeDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	st, err := store.Open(t.Context(), dataDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfgMgr, err := config.NewManager(dataDir)
	if err != nil {
		t.Fatalf("config.NewManager: %v", err)
	}
	ev, err := policy.NewEvaluator(cfgMgr, nil)
	if err != nil {
		t.Fatalf("policy.NewEvaluator: %v", err)
	}
	reg, err := tools.NewRegistry(tools.RegistryDeps{Blobs: st, Plans: st})
	if err != nil {
		t.Fatalf("tools.NewRegistry: %v", err)
	}
	mgr, err := NewManager(Deps{
		Store:        st,
		Settings:     cfgMgr,
		Engine:       eng,
		Policy:       ev,
		Tools:        reg,
		DataDir:      dataDir,
		AgentDataDir: filepath.Dir(dataDir),
		RealHomeDir:  homeDir,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Shutdown(context.Background()) })

	modelID := "test-model"
	sess, err := st.CreateSession(t.Context(), store.Session{
		Title:         "Root",
		WorkspacePath: wsDir,
		ApprovalMode:  config.ModeSandboxAuto,
		ModelID:       &modelID,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	return mgr, st, cfgMgr, sess
}

func TestGlobalEventHubAndWireMarshal(t *testing.T) {
	t.Parallel()
	hub := NewEventHub(8)
	var zero uint64
	seq := hub.PublishGlobal(Event{
		Type:    "automation.updated",
		Payload: json.RawMessage(`{"automation_id":"auto_1","session_id":"sess_payload"}`),
	})
	if seq != 1 || hub.GlobalSnapshotSeq() != 1 {
		t.Fatalf("unexpected global seq=%d head=%d", seq, hub.GlobalSnapshotSeq())
	}

	evCh, _, overflow, unsub := hub.SubscribeGlobal(t.Context(), &zero)
	defer unsub()
	if overflow {
		t.Fatal("unexpected overflow")
	}
	ev := <-evCh
	raw, err := ev.MarshalWireData()
	if err != nil {
		t.Fatalf("MarshalWireData: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal wire: %v", err)
	}
	if m["session_id"] != "sess_payload" {
		t.Fatalf("expected payload session_id preserved, got %#v", m["session_id"])
	}

	noSessRaw, err := (Event{Seq: 2, Type: "notification.alert", Payload: json.RawMessage(`{"title":"ok"}`)}).MarshalWireData()
	if err != nil {
		t.Fatalf("MarshalWireData no session: %v", err)
	}
	var m2 map[string]any
	_ = json.Unmarshal(noSessRaw, &m2)
	if _, exists := m2["session_id"]; exists {
		t.Fatalf("expected session_id omitted when empty, got %#v", m2)
	}
}

func TestUnattendedToolDefsAndFastDenies(t *testing.T) {
	t.Parallel()
	mgr, _, cfgMgr, sess := newWhiteboxHarness(t, &whiteboxEngine{text: "ok"})
	mgr.SetAutomationHandler(func(_ context.Context, _, _ string, _ json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{"ok":true}`), nil
	})

	settings := cfgMgr.Get()
	rootDefs := mgr.resolveTurnTools(&activeRun{subagentDepth: 0}, sess, settings, turnPromptFlags{})
	if !hasToolDef(rootDefs, "ask_user") || !hasToolDef(rootDefs, tools.ManageAutomationToolName) {
		t.Fatalf("expected ask_user and manage_automation on interactive root turn")
	}

	autoDefs := mgr.resolveTurnTools(&activeRun{unattended: true}, sess, settings, turnPromptFlags{})
	if hasToolDef(autoDefs, "ask_user") || hasToolDef(autoDefs, tools.ManageAutomationToolName) {
		t.Fatalf("expected ask_user and manage_automation omitted on unattended turn")
	}
	if !hasToolDef(autoDefs, "update_plan") {
		t.Fatalf("expected update_plan kept on unattended turn")
	}

	run := &activeRun{turnID: store.NewID(), sessionID: sess.ID, unattended: true, cancel: func() {}, done: make(chan struct{})}
	if _, err := mgr.awaitUserQuestion(t.Context(), run, sess, store.ToolRun{ID: "tr_1"}, 10, 1000, tools.AskUserRequest{Question: "hi"}); err == nil || !strings.Contains(err.Error(), "UNATTENDED_NO_USER_PRESENT") {
		t.Fatalf("expected UNATTENDED_NO_USER_PRESENT, got %v", err)
	}

	editTool, _ := mgr.tools.Get("edit_file")
	req := mgr.buildPolicyEvalRequestWithRules(&activeRun{
		unattended: true,
		grants:     []store.SessionAllowRule{{ToolName: "edit_file", Pattern: "edit_file:.env"}},
	}, sess, editTool, engine.ToolCall{ID: "tc1", Function: engine.ToolCallFunction{Name: "edit_file", Arguments: `{"path":".env"}`}}, nil, "goal")
	if !req.Unattended || !req.Autopilot || len(req.SessionAllowRules) != 1 || req.SessionAllowRules[0] != "edit_file:.env" {
		t.Fatalf("unexpected eval request: %+v", req)
	}
}

func TestStartAutomationTurnAndHarvestGrants(t *testing.T) {
	t.Parallel()
	mgr, st, _, sess := newWhiteboxHarness(t, &whiteboxEngine{reas: "thinking", text: "automation complete"})
	modelID := "test-model"
	autoSess, err := st.CreateSession(t.Context(), store.Session{
		Title:         "Auto Run",
		Origin:        store.SessionOriginAutomation,
		WorkspacePath: sess.WorkspacePath,
		ApprovalMode:  config.ModeSandboxAuto,
		ModelID:       &modelID,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	var acts atomic.Int64
	resCh, err := mgr.StartAutomationTurn(t.Context(), AutomationTurnRequest{
		SessionID:  autoSess.ID,
		Prompt:     "Run check",
		MaxSteps:   5,
		OnActivity: func() { acts.Add(1) },
	})
	if err != nil {
		t.Fatalf("StartAutomationTurn: %v", err)
	}
	if mgr.HasInteractiveActiveRun() {
		t.Fatal("unattended automation run must not count as interactive")
	}

	select {
	case res := <-resCh:
		if res.Status != store.SessionIdle || !strings.Contains(res.AssistantText, "automation complete") {
			t.Fatalf("unexpected automation outcome: %+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for automation turn")
	}
	if acts.Load() == 0 {
		t.Fatal("expected OnActivity invoked on stream deltas")
	}

	if err := st.AddSessionAllowRule(t.Context(), store.SessionAllowRule{
		SessionID: autoSess.ID,
		ToolName:  "edit_file",
		Pattern:   "edit_file",
	}); err != nil {
		t.Fatalf("AddSessionAllowRule: %v", err)
	}
	msg, err := st.AppendMessage(t.Context(), store.Message{SessionID: autoSess.ID, Role: store.RoleAssistant}, nil)
	if err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	seedApproval := func(toolName, args string, dec store.ApprovalStatus) {
		tr, err := st.CreateToolRun(t.Context(), store.ToolRun{
			SessionID: autoSess.ID, MessageID: msg.ID, ToolCallID: store.NewID(), ToolName: toolName, ArgsJSON: args, Status: store.ToolRunSucceeded,
		})
		if err != nil {
			t.Fatalf("CreateToolRun: %v", err)
		}
		now := time.Now().UTC()
		ap, err := st.CreateApproval(t.Context(), store.Approval{
			SessionID: autoSess.ID, ToolRunID: tr.ID, Decision: store.ApprovalPending, ExpiresAt: now.Add(time.Minute),
		})
		if err != nil {
			t.Fatalf("CreateApproval: %v", err)
		}
		if _, err := st.ResolveApproval(t.Context(), ap.ID, dec, now); err != nil {
			t.Fatalf("ResolveApproval: %v", err)
		}
	}
	seedApproval("call_mcp_tool", `{"server_name":"github","tool_name":"create_issue"}`, store.ApprovalApprovedOnce)
	seedApproval("run_shell", `{"command":"git push origin main"}`, store.ApprovalApprovedOnce)

	harvested := mgr.HarvestDryRunGrants(t.Context(), autoSess.ID)
	var foundEdit, foundMCP, foundPushWarn bool
	for _, g := range harvested {
		if g.Pattern == "edit_file" && g.Source == "approved_session" {
			foundEdit = true
		}
		if g.Pattern == "call_mcp_tool:github/create_issue" && g.Source == "approved_once" {
			foundMCP = true
		}
		if g.ToolName == "run_shell" && strings.Contains(g.Pattern, "git push") && g.Warning != "" {
			foundPushWarn = true
		}
	}
	if !foundEdit || !foundMCP || !foundPushWarn {
		t.Fatalf("unexpected harvested grants: %+v", harvested)
	}
}

func hasToolDef(defs []engine.ToolDef, name string) bool {
	for _, d := range defs {
		if d.Function.Name == name {
			return true
		}
	}
	return false
}
