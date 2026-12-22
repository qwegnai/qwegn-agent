package loop

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/engine"
	"github.com/qwegnai/qwegn-agent/internal/policy"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/tools"
)

type srTestEngine struct{}

func (srTestEngine) Info(context.Context) (engine.EngineInfo, error) { return engine.EngineInfo{}, nil }

func (srTestEngine) StreamChat(context.Context, engine.ChatRequest, func(engine.ChatChunk) error) error {
	return nil
}

func (srTestEngine) Compact(context.Context, engine.CompactRequest) (engine.CompactResponse, error) {
	return engine.CompactResponse{}, nil
}

type srTestTools struct{}

func (srTestTools) FrozenDefinitions() []engine.ToolDef { return nil }
func (srTestTools) Get(string) (tools.Tool, bool)       { return nil, false }
func (srTestTools) Execute(context.Context, tools.ExecEnv, string, json.RawMessage) (tools.BudgetedOutput, error) {
	return tools.BudgetedOutput{}, nil
}

func newSecretReqTestManager(t *testing.T, ttl time.Duration) (*Manager, *store.Store, store.Session) {
	t.Helper()
	dataDir := filepath.Join(t.TempDir(), "data")
	st, err := store.Open(context.Background(), dataDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfgMgr, err := config.NewManager(dataDir)
	if err != nil {
		t.Fatalf("config.NewManager: %v", err)
	}
	eval, err := policy.NewEvaluator(cfgMgr, nil)
	if err != nil {
		t.Fatalf("policy.NewEvaluator: %v", err)
	}
	mgr, err := NewManager(Deps{
		Store:    st,
		Settings: cfgMgr,
		Engine:   srTestEngine{},
		Policy:   eval,
		Tools:    srTestTools{},
		DataDir:  dataDir,
	}, WithSecretRequestTTL(ttl))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	sess, err := st.CreateSession(context.Background(), store.Session{
		Title:        "Secret Req Test",
		ApprovalMode: config.ModeSandboxAuto,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	return mgr, st, sess
}

func TestSecretRequestGrantSessionAndCrossSessionIsolation(t *testing.T) {
	t.Parallel()
	mgr, st, sess := newSecretReqTestManager(t, 120*time.Second)
	ctx := context.Background()

	otherSess, err := st.CreateSession(ctx, store.Session{Title: "Other", ApprovalMode: config.ModeSandboxAuto})
	if err != nil {
		t.Fatalf("CreateSession other: %v", err)
	}
	msg, err := st.AppendMessage(ctx, store.Message{SessionID: sess.ID, Role: store.RoleAssistant}, nil)
	if err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	tr, err := st.CreateToolRun(ctx, store.ToolRun{
		SessionID:    sess.ID,
		MessageID:    msg.ID,
		ToolCallID:   "c1",
		Source:       store.ToolSourceBuiltin,
		ServerName:   "builtin",
		ToolName:     "request_secret",
		ArgsJSON:     `{"name":"GH_TOKEN"}`,
		GuardVerdict: store.GuardVerdictSkipped,
		Status:       store.ToolRunRunning,
	})
	if err != nil {
		t.Fatalf("CreateToolRun: %v", err)
	}

	run := &activeRun{turnID: store.NewID(), sessionID: sess.ID, step: 1}
	resCh := make(chan tools.SecretRequestResult, 1)
	errCh := make(chan error, 1)
	go func() {
		res, aErr := mgr.awaitSecretRequest(ctx, run, sess, tr, 10, 32768, tools.SecretRequestPayload{
			Name:         "GH_TOKEN",
			ExposureMode: "http",
			AllowedHosts: []string{"api.github.com"},
			Reason:       "Need token\n\n\n\n\x1b[31mhidden",
		})
		resCh <- res
		errCh <- aErr
	}()

	var reqID string
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		pending, pErr := st.ListPendingSecretRequests(ctx, sess.ID)
		if pErr == nil && len(pending) == 1 {
			reqID = pending[0].ID
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if reqID == "" {
		t.Fatal("secret request row never appeared")
	}

	// Cross-session resolution must return ErrNotFound.
	if _, xErr := mgr.ResolveSecretRequest(ctx, otherSess.ID, reqID, SecretRequestResolution{Action: "grant_session"}); !errors.Is(xErr, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound on cross-session resolve, got %v", xErr)
	}

	// Single-active-request guard rejects a second concurrent request in same session.
	if _, dupErr := mgr.awaitSecretRequest(ctx, run, sess, tr, 10, 32768, tools.SecretRequestPayload{Name: "SECOND_TOK"}); dupErr == nil {
		t.Fatal("expected duplicate active secret request error")
	}

	if _, rErr := mgr.ResolveSecretRequest(ctx, sess.ID, reqID, SecretRequestResolution{Action: "grant_session", SecretName: "GH_TOKEN"}); rErr != nil {
		t.Fatalf("ResolveSecretRequest: %v", rErr)
	}
	if aErr := <-errCh; aErr != nil {
		t.Fatalf("awaitSecretRequest err: %v", aErr)
	}
	got := <-resCh
	if got.Status != string(store.SecretRequestGrantedSession) || got.SecretName != "GH_TOKEN" {
		t.Fatalf("unexpected result: %+v", got)
	}
	grants := mgr.snapshotSessionSecretGrants(sess.ID)
	if len(grants) != 1 || grants[0] != "GH_TOKEN" {
		t.Fatalf("expected GH_TOKEN in session grants, got %v", grants)
	}
}

func TestSecretRequestBlocksSubagentAndUnattended(t *testing.T) {
	t.Parallel()
	mgr, _, sess := newSecretReqTestManager(t, 120*time.Second)
	ctx := context.Background()

	_, err := mgr.awaitSecretRequest(ctx, &activeRun{unattended: true}, sess, store.ToolRun{}, 1, 1, tools.SecretRequestPayload{Name: "GH_TOKEN"})
	if err == nil || !strings.Contains(err.Error(), ErrCodeUnattendedNoUserPresent) {
		t.Fatalf("expected %s, got %v", ErrCodeUnattendedNoUserPresent, err)
	}
	_, err = mgr.awaitSecretRequest(ctx, &activeRun{subagentDepth: 1}, sess, store.ToolRun{}, 1, 1, tools.SecretRequestPayload{Name: "GH_TOKEN"})
	if err == nil || !strings.Contains(err.Error(), ErrCodeSubagentNoUserPresent) {
		t.Fatalf("expected %s, got %v", ErrCodeSubagentNoUserPresent, err)
	}
}

func TestSecretRequestBrokerTimeoutWithSynctest(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		b := newSecretRequestBroker()
		ch, err := b.Register("req-1", "sess-1", 120*time.Second)
		if err != nil {
			t.Fatalf("Register: %v", err)
		}
		time.Sleep(119 * time.Second)
		synctest.Wait()
		select {
		case out := <-ch:
			t.Fatalf("expired too early: %+v", out)
		default:
		}
		time.Sleep(1 * time.Second)
		synctest.Wait()
		out := <-ch
		if out.status != store.SecretRequestExpired {
			t.Fatalf("expected expired status, got %q", out.status)
		}
	})
}
