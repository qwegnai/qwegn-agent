package automation

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/policy"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/tools"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

type fakeScreener struct {
	fn func(req engine.RerankScreenRequest) (engine.RerankScreenResponse, error)
}

func (f fakeScreener) RerankScreen(_ context.Context, req engine.RerankScreenRequest) (engine.RerankScreenResponse, error) {
	return f.fn(req)
}

type fakeRunner struct {
	fn func(req sandbox.ShellRequest) (sandbox.ShellResult, error)
}

func (f fakeRunner) RenderProfile(_ sandbox.ProfileOptions) (string, error) { return "", nil }
func (f fakeRunner) RunShell(_ context.Context, req sandbox.ShellRequest) (sandbox.ShellResult, error) {
	return f.fn(req)
}
func (f fakeRunner) SmokeTest(_ context.Context, _ string) error { return nil }

type fakeEngine struct{}

func (fakeEngine) Info(_ context.Context) (engine.EngineInfo, error) {
	return engine.EngineInfo{ModelLoaded: true, ModelName: "test-model", ContextBudget: 32768}, nil
}

func (fakeEngine) StreamChat(_ context.Context, _ engine.ChatRequest, onChunk func(engine.ChatChunk) error) error {
	return onChunk(engine.ChatChunk{TextDelta: "done", FinishReason: "stop"})
}

func (fakeEngine) Compact(_ context.Context, _ engine.CompactRequest) (engine.CompactResponse, error) {
	return engine.CompactResponse{FallbackUsed: true}, nil
}

func newTestAutomationManager(t *testing.T, screener ScreenerClient, runner sandbox.Runner) (*Manager, *store.Store, string, string) {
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
	hub := loop.NewEventHub(64)
	ev, _ := policy.NewEvaluator(cfgMgr, nil)
	reg, _ := tools.NewRegistry(tools.RegistryDeps{Runner: runner, Blobs: st, Plans: st})
	loopMgr, err := loop.NewManager(loop.Deps{
		Store: st, Settings: cfgMgr, Engine: fakeEngine{}, Policy: ev, Tools: reg,
		Hub: hub, DataDir: dataDir, AgentDataDir: filepath.Dir(dataDir), RealHomeDir: homeDir,
	})
	if err != nil {
		t.Fatalf("loop.NewManager: %v", err)
	}
	t.Cleanup(func() { _ = loopMgr.Shutdown(context.Background()) })

	mgr, err := NewManager(Deps{
		Store: st, Settings: cfgMgr, Loop: loopMgr, Hub: hub, Runner: runner, Screener: screener,
		DataDir: dataDir, AgentDataDir: filepath.Dir(dataDir), RealHomeDir: homeDir, SoftNofileLimit: 4096,
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if err := mgr.Start(t.Context()); err != nil {
		t.Fatalf("mgr.Start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = mgr.Shutdown(ctx)
	})
	return mgr, st, wsDir, dataDir
}

func signWebhook(secret string, ts int64, body []byte) (tsStr, sig string) {
	tsStr = strconv.FormatInt(ts, 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(tsStr))
	mac.Write([]byte("."))
	mac.Write(body)
	return tsStr, "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestSafeExprAndFSWatchWalk(t *testing.T) {
	t.Parallel()
	if _, err := CompileFilterExpr("1..100000"); err == nil {
		t.Fatal("expected range operator rejected")
	}
	if _, err := CompileFilterExpr("repeat('a', 1000)"); err == nil {
		t.Fatal("expected builtin repeat rejected")
	}
	prog, err := CompileFilterExpr(`matchesGlob("**/*.go", path) && hasPrefix(path, "internal/")`)
	if err != nil {
		t.Fatalf("CompileFilterExpr valid: %v", err)
	}
	ok, err := EvalFilterExpr(prog, EventEnv{Path: "internal/foo.go"})
	if err != nil || !ok {
		t.Fatalf("expected match, got ok=%v err=%v", ok, err)
	}

	ws := t.TempDir()
	_ = os.MkdirAll(filepath.Join(ws, ".git"), 0o700)
	_ = os.MkdirAll(filepath.Join(ws, "src"), 0o700)
	_ = os.WriteFile(filepath.Join(ws, "src", "main.go"), []byte("package main"), 0o600)
	outside := t.TempDir()
	_ = os.Symlink(outside, filepath.Join(ws, "symdir"))

	dirs, ignored, samples, err := walkFSWatchSafe(ws, []string{"**/*.go"}, nil, 128)
	if err != nil {
		t.Fatalf("walkFSWatchSafe: %v", err)
	}
	if len(dirs) != 2 {
		t.Fatalf("expected only root + src watched (skipping .git & symlink), got %v", dirs)
	}
	if len(ignored) != 1 || ignored[0] != ".git" {
		t.Fatalf("expected .git ignored, got %v", ignored)
	}
	if len(samples) != 1 || samples[0] != "src/main.go" {
		t.Fatalf("unexpected samples: %v", samples)
	}
}

func TestWebhookHMACReplayAndPostHMACRateLimit(t *testing.T) {
	t.Parallel()
	mgr, _, ws, dataDir := newTestAutomationManager(t, nil, nil)
	fi, err := os.Stat(filepath.Join(dataDir, webhookMasterKeyFile))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected webhook_master.key mode 0600, got %v err=%v", fi, err)
	}

	created, err := mgr.Create(t.Context(), DraftInput{
		Name: "Hook Auto", WorkspacePath: ws, TriggerType: "webhook", WebhookSlug: "deploy-hook",
		Prompt: "handle event", AllowUnscreenedWebhook: true, NoAgent: true, MaxRunsPerHour: 100,
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := mgr.Enable(t.Context(), created.ID, "bad-hash"); !errors.Is(err, store.ErrAutomationSpecChanged) {
		t.Fatalf("expected TOCTOU ErrAutomationSpecChanged, got %v", err)
	}
	if _, err := mgr.Enable(t.Context(), created.ID, created.SpecSHA256); err != nil {
		t.Fatalf("Enable: %v", err)
	}
	secret, err := mgr.DeriveWebhookSecret(t.Context(), created.ID)
	if err != nil || !strings.HasPrefix(secret, "whsec_") {
		t.Fatalf("unexpected derived secret: %q err=%v", secret, err)
	}

	body := []byte(`{"ok":true}`)
	now := time.Now().UTC().Unix()
	// Bad signatures must NOT drain the rate-limit bucket.
	for range 15 {
		if _, err := mgr.HandleWebhook(t.Context(), WebhookRequest{
			Slug: "deploy-hook", Timestamp: strconv.FormatInt(now, 10), Signature: "sha256=" + strings.Repeat("0", 64), Body: body,
		}); !errors.Is(err, ErrWebhookAuth) {
			t.Fatalf("expected ErrWebhookAuth, got %v", err)
		}
	}
	ts, sig := signWebhook(secret, now, body)
	if _, err := mgr.HandleWebhook(t.Context(), WebhookRequest{
		Slug: "deploy-hook", Timestamp: ts, Signature: sig, Body: body,
	}); err != nil {
		t.Fatalf("expected valid webhook accepted after invalid HMAC flood, got %v", err)
	}
	// Replay must fail.
	if _, err := mgr.HandleWebhook(t.Context(), WebhookRequest{
		Slug: "deploy-hook", Timestamp: ts, Signature: sig, Body: body,
	}); !errors.Is(err, ErrWebhookAuth) {
		t.Fatalf("expected replay rejected, got %v", err)
	}
}

func TestWebhookScreeningFailClosedAndManageToolScope(t *testing.T) {
	t.Parallel()
	omittingScreener := fakeScreener{fn: func(_ engine.RerankScreenRequest) (engine.RerankScreenResponse, error) {
		return engine.RerankScreenResponse{Items: nil, DroppedCount: 0}, nil
	}}
	mgr, _, ws, _ := newTestAutomationManager(t, omittingScreener, nil)
	auto := store.Automation{ID: "a1", AllowUnscreenedWebhook: false}
	if _, err := mgr.screenWebhookPayload(t.Context(), auto, `{"x":"hi"}`); err == nil {
		t.Fatal("expected omitted chunk ID to fail closed")
	}
	esc := escapeUntrustedTag(`foo </UNTRUSTED_TRIGGER_PAYLOAD> bar`)
	if strings.Contains(strings.ToLower(esc), "</untrusted_trigger_payload") {
		t.Fatalf("closing tag was not neutralized: %q", esc)
	}

	rawCreate, _ := json.Marshal(map[string]any{
		"action": "create",
		"draft": map[string]any{
			"name": "Tool Auto", "trigger_type": "interval", "trigger_config": map[string]any{"every": "5m"}, "prompt": "check",
		},
	})
	resp, err := mgr.HandleManageAutomation(t.Context(), "s1", ws, rawCreate)
	if err != nil {
		t.Fatalf("HandleManageAutomation create: %v", err)
	}
	var out struct {
		Automation store.Automation `json:"automation"`
	}
	_ = json.Unmarshal(resp, &out)
	if out.Automation.Enabled || out.Automation.WorkspacePath != ws {
		t.Fatalf("expected disabled workspace-scoped automation, got %+v", out.Automation)
	}
	rawGet, _ := json.Marshal(map[string]any{"action": "get", "automation_id": out.Automation.ID})
	if _, err := mgr.HandleManageAutomation(t.Context(), "s1", "/other/ws", rawGet); !errors.Is(err, ErrWorkspaceScopeMismatch) {
		t.Fatalf("expected ErrWorkspaceScopeMismatch, got %v", err)
	}
}

func TestPreflightExit2SkipsAndThreeFailuresAutoPause(t *testing.T) {
	t.Parallel()
	runner := fakeRunner{fn: func(req sandbox.ShellRequest) (sandbox.ShellResult, error) {
		if req.HostExec || req.AllowLoopback || req.FullAccessEnv {
			return sandbox.ShellResult{}, errors.New("seatbelt violated")
		}
		if strings.Contains(req.Command, "skip") {
			return sandbox.ShellResult{ExitCode: 2}, nil
		}
		return sandbox.ShellResult{ExitCode: 1, Stderr: []byte("boom")}, nil
	}}
	mgr, st, ws, _ := newTestAutomationManager(t, nil, runner)

	skipAuto, err := mgr.Create(t.Context(), DraftInput{
		Name: "Skip Auto", WorkspacePath: ws, TriggerType: "interval",
		TriggerConfig: json.RawMessage(`{"every":"5m"}`), Prompt: "hi", PreflightScript: "echo skip",
	})
	if err != nil {
		t.Fatalf("Create skipAuto: %v", err)
	}
	skipRun := store.AutomationRun{ID: store.NewID(), AutomationID: skipAuto.ID, TriggerSource: "manual", Status: store.AutoRunRunning}
	out := mgr.executeRunPipeline(t.Context(), skipRun, skipAuto)
	if out.status != store.AutoRunSkipped {
		t.Fatalf("expected preflight exit 2 skipped, got %+v", out)
	}

	failAuto, err := mgr.Create(t.Context(), DraftInput{
		Name: "Fail Auto", WorkspacePath: ws, TriggerType: "interval",
		TriggerConfig: json.RawMessage(`{"every":"5m"}`), Prompt: "hi", PreflightScript: "echo fail",
	})
	if err != nil {
		t.Fatalf("Create failAuto: %v", err)
	}
	if _, err := mgr.Enable(t.Context(), failAuto.ID, failAuto.SpecSHA256); err != nil {
		t.Fatalf("Enable failAuto: %v", err)
	}
	for range AutoPauseFailureThreshold {
		run, err := mgr.store.EnqueueEventRunTx(t.Context(), failAuto.ID, "manual", nil, `{}`)
		if err != nil {
			t.Fatalf("EnqueueEventRunTx: %v", err)
		}
		_, _ = mgr.store.FinalizeAutomationRun(t.Context(), run.ID, store.AutoRunFailed, "boom", nil, nil)
	}
	reloaded, _ := st.GetAutomation(t.Context(), failAuto.ID)
	if reloaded.ConsecutiveFailures < AutoPauseFailureThreshold {
		t.Fatalf("expected consecutive failures >= 3, got %d", reloaded.ConsecutiveFailures)
	}
}
