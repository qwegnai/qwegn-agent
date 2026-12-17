package server_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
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
	"github.com/qwegnai/qwegn-agent/internal/server"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

const testToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

type fakeEngineHealth struct {
	vaultRoots []string
}

func (f *fakeEngineHealth) Info(_ context.Context) (engine.EngineInfo, error) {
	return engine.EngineInfo{
		Version:       "1.9.0",
		ModelLoaded:   true,
		ModelName:     "Qwen3-32B-Q4",
		ContextBudget: 32768,
	}, nil
}

func (f *fakeEngineHealth) DecisionStatus(_ context.Context) (engine.DecisionStatus, error) {
	name := "laya-270m"
	return engine.DecisionStatus{Loaded: true, Status: "ready", ModelName: &name}, nil
}

func (f *fakeEngineHealth) EngineSettings(_ context.Context) (engine.EngineSettingsSnapshot, error) {
	return engine.EngineSettingsSnapshot{AllowedWorkspaceRoots: f.vaultRoots}, nil
}

type fakeMCPHealth struct{}

func (f *fakeMCPHealth) Health(_ context.Context) (bool, []string) {
	return true, []string{"qwg_vault_query", "qwg_vault_status", "qwg_vault_mount", "qwg_episodic_recover"}
}

type fakeLoop struct {
	st  *store.Store
	hub *loop.EventHub

	mu                 sync.Mutex
	undoDrift          bool
	undoErr            error
	approvalErr        error
	continueErr        error
	startTurnErr       error
	stopped            bool
	releasedWorkspaces []string
}

func (f *fakeLoop) StartTurn(ctx context.Context, sessionID string, req loop.TurnRequest) (loop.TurnInfo, error) {
	if f.startTurnErr != nil {
		return loop.TurnInfo{}, f.startTurnErr
	}
	if strings.TrimSpace(req.Content) == "" && len(req.Attachments) == 0 {
		return loop.TurnInfo{}, loop.ErrInvalidTurnInput
	}
	if _, err := f.st.GetSession(ctx, sessionID); err != nil {
		return loop.TurnInfo{}, err
	}
	txt := req.Content
	part := store.MessagePart{ID: store.NewID(), Seq: 1, Kind: store.PartText, TextBody: &txt}
	msg, err := f.st.AppendMessage(ctx, store.Message{SessionID: sessionID, Role: store.RoleUser}, []store.MessagePart{part})
	if err != nil {
		return loop.TurnInfo{}, err
	}
	part.MessageID = msg.ID
	seq := f.hub.Publish(sessionID, loop.Event{
		TurnID:  "turn_1",
		Type:    "turn.started",
		Payload: json.RawMessage(`{"turn_id":"turn_1","user_message_seq":1,"step":1}`),
	})
	return loop.TurnInfo{
		TurnID:      "turn_1",
		SessionID:   sessionID,
		UserMessage: msg,
		UserParts:   []store.MessagePart{part},
		SnapshotSeq: seq,
	}, nil
}

func (f *fakeLoop) ContinuePaused(ctx context.Context, sessionID string, _ int) (loop.TurnInfo, error) {
	if f.continueErr != nil {
		return loop.TurnInfo{}, f.continueErr
	}
	sess, err := f.st.GetSession(ctx, sessionID)
	if err != nil {
		return loop.TurnInfo{}, err
	}
	if sess.Status != store.SessionPaused {
		return loop.TurnInfo{}, loop.ErrSessionNotPaused
	}
	return loop.TurnInfo{TurnID: "turn_cont", SessionID: sessionID, SnapshotSeq: f.hub.SnapshotSeq(sessionID)}, nil
}

func (f *fakeLoop) StopSession(ctx context.Context, sessionID string) (bool, error) {
	if _, err := f.st.GetSession(ctx, sessionID); err != nil {
		return false, err
	}
	f.mu.Lock()
	f.stopped = true
	f.mu.Unlock()
	return true, nil
}

func (f *fakeLoop) CompactNow(ctx context.Context, sessionID string, _ int) (store.Compaction, error) {
	if _, err := f.st.GetSession(ctx, sessionID); err != nil {
		return store.Compaction{}, err
	}
	return store.Compaction{
		ID:               store.NewID(),
		SessionID:        sessionID,
		CoversThroughSeq: 1,
		SummaryText:      "compact summary",
		TokensBefore:     2000,
		TokensAfter:      600,
		CreatedAt:        time.Now().UTC(),
	}, nil
}

func (f *fakeLoop) ResolveApproval(ctx context.Context, approvalID string, decision store.ApprovalStatus) (store.ApprovalView, error) {
	if f.approvalErr != nil {
		return store.ApprovalView{}, f.approvalErr
	}
	return f.st.ResolveApproval(ctx, approvalID, decision, time.Now().UTC())
}

func (f *fakeLoop) UndoToolRun(_ context.Context, toolRunID string, force bool) (loop.UndoResult, error) {
	if f.undoErr != nil {
		return loop.UndoResult{}, f.undoErr
	}
	if f.undoDrift && !force {
		return loop.UndoResult{}, &loop.UndoDriftError{
			RelPath:        "a.go",
			ExpectedSHA256: "aaaa",
			ActualSHA256:   "bbbb",
		}
	}
	return loop.UndoResult{
		ToolRunID:      toolRunID,
		RelPath:        "a.go",
		EditAction:     store.EditActionModify,
		RestoredBlobID: strings.Repeat("a", 64),
		UndoneAt:       time.Now().UTC(),
		Forced:         force,
	}, nil
}

func (f *fakeLoop) UndoLastTurn(ctx context.Context, sessionID string, force bool) (loop.UndoTurnResult, error) {
	if f.undoErr != nil {
		return loop.UndoTurnResult{}, f.undoErr
	}
	if f.undoDrift && !force {
		return loop.UndoTurnResult{}, &loop.UndoDriftError{
			RelPath:        "a.go",
			ExpectedSHA256: "aaaa",
			ActualSHA256:   "bbbb",
		}
	}
	msgs, partsByMsg, err := f.st.ListMessages(ctx, sessionID)
	if err != nil {
		return loop.UndoTurnResult{}, err
	}
	lastIdx := -1
	for i, m := range slices.Backward(msgs) {
		if m.Role == store.RoleUser {
			lastIdx = i
			break
		}
	}
	if lastIdx < 0 {
		return loop.UndoTurnResult{}, loop.ErrUndoUnsupported
	}
	prompt := ""
	for _, p := range partsByMsg[msgs[lastIdx].ID] {
		if p.Kind == store.PartText && p.TextBody != nil {
			prompt = *p.TextBody
			break
		}
	}
	removed, err := f.st.DeleteMessagesFromSeq(ctx, sessionID, msgs[lastIdx].Seq)
	if err != nil {
		return loop.UndoTurnResult{}, err
	}
	return loop.UndoTurnResult{
		RemovedMessages:     removed,
		UndoneUserMessageID: msgs[lastIdx].ID,
		RestoredPrompt:      prompt,
		RestoredContextRefs: []loop.ContextRef{},
		RevertedFiles:       []string{},
	}, nil
}

func (f *fakeLoop) SessionSnapshot(ctx context.Context, sessionID string) (loop.SessionSnapshot, error) {
	snapSeq := f.hub.SnapshotSeq(sessionID)
	oldest := f.hub.RingOldestSeq(sessionID)
	sess, err := f.st.GetSession(ctx, sessionID)
	if err != nil {
		return loop.SessionSnapshot{}, err
	}
	msgs, parts, err := f.st.ListMessages(ctx, sessionID)
	if err != nil {
		return loop.SessionSnapshot{}, err
	}
	runs, err := f.st.ListToolRuns(ctx, sessionID)
	if err != nil {
		return loop.SessionSnapshot{}, err
	}
	aps, err := f.st.ListPendingApprovals(ctx, sessionID)
	if err != nil {
		return loop.SessionSnapshot{}, err
	}
	comps, err := f.st.ListCompactions(ctx, sessionID)
	if err != nil {
		return loop.SessionSnapshot{}, err
	}
	return loop.SessionSnapshot{
		Session:          sess,
		Messages:         msgs,
		PartsByMessage:   parts,
		ToolRuns:         runs,
		PendingApprovals: aps,
		Compactions:      comps,
		SnapshotSeq:      snapSeq,
		RingOldestSeq:    oldest,
		ContextTokens:    sess.LastPromptTokens,
		ContextBudget:    32768,
	}, nil
}

func (f *fakeLoop) ActiveRunCount() int       { return 1 }
func (f *fakeLoop) PendingApprovalCount() int { return 0 }
func (f *fakeLoop) Subscribe(ctx context.Context, sessionID string, afterSeq *uint64) (<-chan loop.Event, uint64, bool, func()) {
	return f.hub.Subscribe(ctx, sessionID, afterSeq)
}
func (f *fakeLoop) SnapshotSeq(sessionID string) uint64 { return f.hub.SnapshotSeq(sessionID) }
func (f *fakeLoop) DropSession(sessionID string)        { f.hub.DropSession(sessionID) }
func (f *fakeLoop) ReleaseWorkspaceLock(workspacePath string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releasedWorkspaces = append(f.releasedWorkspaces, workspacePath)
}

type serverTestEnv struct {
	dataDir string
	wsDir   string
	st      *store.Store
	cfg     *config.Manager
	hub     *loop.EventHub
	lp      *fakeLoop
	eng     *fakeEngineHealth
	srv     *server.Server
	ts      *httptest.Server
}

func newServerTestEnv(t *testing.T, maxSSE int, extraOpts ...server.Option) *serverTestEnv {
	t.Helper()
	base := t.TempDir()
	dataDir := filepath.Join(base, "agent")
	wsDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}
	canonWS, _ := filepath.EvalSymlinks(wsDir)

	cfgMgr, err := config.NewManager(dataDir)
	if err != nil {
		t.Fatalf("config.NewManager: %v", err)
	}
	st, err := store.Open(t.Context(), dataDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	hub := loop.NewEventHub(8)
	lp := &fakeLoop{st: st, hub: hub}

	eng := &fakeEngineHealth{vaultRoots: []string{canonWS}}
	opts := append([]server.Option{server.WithSSEKeepalive(50 * time.Millisecond)}, extraOpts...)
	srv, err := server.New(server.Deps{
		Listen: server.ListenConfig{
			Mode:        server.ListenLoopbackTCP,
			Address:     "127.0.0.1:0",
			AuthToken:   testToken,
			MaxSSEConns: maxSSE,
		},
		Loop:     lp,
		Store:    st,
		Settings: cfgMgr,
		Engine:   eng,
		MCPProbe: &fakeMCPHealth{},
		DataDir:  dataDir,
		Version:  "0.1.0-test",
	}, opts...)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		ts.Close()
	})

	return &serverTestEnv{
		dataDir: dataDir,
		wsDir:   canonWS,
		st:      st,
		cfg:     cfgMgr,
		hub:     hub,
		lp:      lp,
		eng:     eng,
		srv:     srv,
		ts:      ts,
	}
}

func (e *serverTestEnv) doReq(t *testing.T, method, path, body string, headers map[string]string) *http.Response {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, e.ts.URL+path, r)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+testToken)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	resp, err := e.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("Do %s %s: %v", method, path, err)
	}
	return resp
}

func TestInstanceLockContention(t *testing.T) {
	t.Parallel()
	lockPath := filepath.Join(t.TempDir(), "agent.lock")
	l1, err := server.AcquireInstanceLock(lockPath)
	if err != nil {
		t.Fatalf("AcquireInstanceLock 1: %v", err)
	}
	info, err := os.Stat(lockPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0o600 lock file, got %v err=%v", info.Mode().Perm(), err)
	}
	if _, err := server.AcquireInstanceLock(lockPath); !errors.Is(err, server.ErrAlreadyRunning) {
		t.Fatalf("expected ErrAlreadyRunning on second lock, got %v", err)
	}
	if err := l1.Close(); err != nil {
		t.Fatalf("close lock 1: %v", err)
	}
	l2, err := server.AcquireInstanceLock(lockPath)
	if err != nil {
		t.Fatalf("AcquireInstanceLock after release: %v", err)
	}
	_ = l2.Close()
}

func TestWatchParentPipeEOF(t *testing.T) {
	t.Parallel()
	pr, pw := io.Pipe()
	var exited atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		server.WatchParent(t.Context(), 0, pr, func() { exited.Store(true) })
	}()
	_ = pw.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("WatchParent did not exit after control pipe EOF")
	}
	if !exited.Load() {
		t.Fatal("expected onParentExit callback to fire on pipe EOF")
	}
	_ = pr.Close()
}

func TestRedactedLoggerScrubsSecretsSingleLine(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	secret := "supersecret_token_9876543210"
	logger := server.NewRedactedLogger(&buf, slog.LevelInfo, []string{secret})
	logger.Info("line1\nline2",
		"authorization", "Bearer "+secret,
		"detail", "agent_token="+secret+" data_base64=QUJDREVGRw==",
	)
	out := buf.String()
	if strings.Contains(out, secret) || strings.Contains(out, "QUJDREVGRw==") {
		t.Fatalf("secret leaked in redacted log output: %q", out)
	}
	if strings.Count(out, "\n") != 1 {
		t.Fatalf("expected single-line log output, got %q", out)
	}
}

func TestAuthSecurityHeadersAndOriginGates(t *testing.T) {
	t.Parallel()
	env := newServerTestEnv(t, 8)

	// 1. Missing Authorization -> 401 UNAUTHORIZED, zero CORS, explicit Content-Length.
	resp := env.doReq(t, http.MethodGet, "/v1/agent/health", "", map[string]string{"Authorization": ""})
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", resp.StatusCode)
	}
	if resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("CORS header must never be emitted")
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" || resp.Header.Get("Content-Length") == "" {
		t.Fatalf("missing nosniff or explicit Content-Length: %v", resp.Header)
	}

	// 2. Cross-origin Origin rejected with 403 ORIGIN_FORBIDDEN.
	resp2 := env.doReq(t, http.MethodGet, "/v1/agent/health", "", map[string]string{"Origin": "http://127.0.0.1:3000"})
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-port Origin, got %d", resp2.StatusCode)
	}

	// 3. Cross-site Sec-Fetch-Site rejected with 403 ORIGIN_FORBIDDEN.
	resp3 := env.doReq(t, http.MethodGet, "/v1/agent/health", "", map[string]string{"Sec-Fetch-Site": "cross-site"})
	_ = resp3.Body.Close()
	if resp3.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-site Sec-Fetch-Site, got %d", resp3.StatusCode)
	}

	// 3b. Cross-origin Referer rejected when Sec-Fetch-Site is absent (Spec 02 §2.2 Gate 4).
	resp3b := env.doReq(t, http.MethodGet, "/v1/agent/health", "", map[string]string{"Referer": "http://evil.example/page"})
	_ = resp3b.Body.Close()
	if resp3b.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on cross-origin Referer, got %d", resp3b.StatusCode)
	}

	// 4. Non-JSON mutation body rejected with 415 UNSUPPORTED_MEDIA_TYPE.
	resp4 := env.doReq(t, http.MethodPost, "/v1/agent/sessions", `{"title":"x"}`, map[string]string{"Content-Type": "text/plain"})
	_ = resp4.Body.Close()
	if resp4.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 on text/plain POST, got %d", resp4.StatusCode)
	}

	// 5. OPTIONS includes PATCH and emits zero CORS headers.
	resp5 := env.doReq(t, http.MethodOptions, "/v1/agent/settings", "", nil)
	_ = resp5.Body.Close()
	if resp5.StatusCode != http.StatusNoContent || !strings.Contains(resp5.Header.Get("Allow"), "PATCH") || resp5.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("unexpected OPTIONS response: status=%d headers=%v", resp5.StatusCode, resp5.Header)
	}

	// 6. Embedded UI asset served under /ui/agent/manifest.json with zero CORS.
	resp6 := env.doReq(t, http.MethodGet, "/ui/agent/manifest.json", "", map[string]string{"Authorization": ""})
	_ = resp6.Body.Close()
	if resp6.StatusCode != http.StatusOK || resp6.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("unexpected /ui/agent/manifest.json: status=%d headers=%v", resp6.StatusCode, resp6.Header)
	}
}

func TestHealthSettingsWorkspaceAndImportBlobs(t *testing.T) {
	t.Parallel()
	env := newServerTestEnv(t, 8)

	// Health
	hResp := env.doReq(t, http.MethodGet, "/v1/agent/health", "", nil)
	var health map[string]any
	_ = json.NewDecoder(hResp.Body).Decode(&health)
	_ = hResp.Body.Close()
	if hResp.StatusCode != http.StatusOK || health["status"] != "ok" || health["schema_version"] != float64(store.CurrentSchemaVersion) {
		t.Fatalf("unexpected health response: status=%d body=%v", hResp.StatusCode, health)
	}

	// Settings PATCH: locked key -> 403 SETTING_LOCKED; auto mode -> 403 SETTING_LOCKED; valid ergonomic + tri-state temperature -> 200.
	lockedResp := env.doReq(t, http.MethodPatch, "/v1/agent/settings", `{"engine_url":"http://127.0.0.1:9999"}`, nil)
	_ = lockedResp.Body.Close()
	if lockedResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on locked key patch, got %d", lockedResp.StatusCode)
	}
	autoResp := env.doReq(t, http.MethodPatch, "/v1/agent/settings", `{"default_approval_mode":"auto"}`, nil)
	_ = autoResp.Body.Close()
	if autoResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on auto mode patch, got %d", autoResp.StatusCode)
	}
	okPatch := env.doReq(t, http.MethodPatch, "/v1/agent/settings", `{"max_steps_per_turn":30,"default_temperature":0.4}`, nil)
	_ = okPatch.Body.Close()
	if okPatch.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on ergonomic patch, got %d", okPatch.StatusCode)
	}
	clearTemp := env.doReq(t, http.MethodPatch, "/v1/agent/settings", `{"default_temperature":null}`, nil)
	var settingsAfter map[string]any
	_ = json.NewDecoder(clearTemp.Body).Decode(&settingsAfter)
	_ = clearTemp.Body.Close()
	erg, ok := settingsAfter["ergonomic"].(map[string]any)
	if !ok || clearTemp.StatusCode != http.StatusOK || erg["default_temperature"] != nil {
		t.Fatalf("expected tri-state temperature reset to null, got %v", settingsAfter)
	}

	// Workspace validate (authorized vault root)
	wsBody, _ := json.Marshal(map[string]string{"path": env.wsDir})
	wsResp := env.doReq(t, http.MethodPost, "/v1/agent/workspaces/validate", string(wsBody), nil)
	var wsOut map[string]any
	_ = json.NewDecoder(wsResp.Body).Decode(&wsOut)
	_ = wsResp.Body.Close()
	if wsResp.StatusCode != http.StatusOK || wsOut["agent_allowed"] != true || wsOut["vault_authorized"] != true {
		t.Fatalf("unexpected workspace validate: %v", wsOut)
	}

	// Legacy import with unknown UI fields, denied workspacePath, valid 1x1 PNG dataUrl, and idempotent skip on retry.
	png1x1 := []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
		0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53,
		0xde, 0x00, 0x00, 0x00, 0x0c, 0x49, 0x44, 0x41,
		0x54, 0x08, 0xd7, 0x63, 0xf8, 0xcf, 0xc0, 0x00,
		0x00, 0x03, 0x01, 0x01, 0x00, 0x18, 0xdd, 0x8d,
		0xb0, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4e,
		0x44, 0xae, 0x42, 0x60, 0x82,
	}
	importPayload, _ := json.Marshal(map[string]any{
		"source":        "qwg.webui.chats.v1",
		"skip_existing": true,
		"sessions": []map[string]any{{
			"id":             "chat-legacy-1",
			"title":          "Imported Chat",
			"workspacePath":  "/etc", // Denied -> warning, imported without workspace
			"presetId":       "default",
			"harnessEnabled": true,
			"messages": []map[string]any{{
				"id":          "m1",
				"role":        "user",
				"content":     "hello",
				"isStreaming": false,
				"images": []map[string]string{{
					"name":    "tiny.png",
					"dataUrl": "data:image/png;base64," + base64.StdEncoding.EncodeToString(png1x1),
				}},
			}},
		}},
	})
	impResp := env.doReq(t, http.MethodPost, "/v1/agent/sessions/import", string(importPayload), nil)
	var impOut map[string]any
	_ = json.NewDecoder(impResp.Body).Decode(&impOut)
	_ = impResp.Body.Close()
	importedSlice, okImp := impOut["imported"].([]any)
	warningsSlice, okWarn := impOut["warnings"].([]any)
	if impResp.StatusCode != http.StatusOK || !okImp || !okWarn || len(importedSlice) != 1 || len(warningsSlice) != 1 {
		t.Fatalf("unexpected import response: status=%d body=%v", impResp.StatusCode, impOut)
	}
	impResp2 := env.doReq(t, http.MethodPost, "/v1/agent/sessions/import", string(importPayload), nil)
	var impOut2 map[string]any
	_ = json.NewDecoder(impResp2.Body).Decode(&impOut2)
	_ = impResp2.Body.Close()
	skippedSlice, okSkip := impOut2["skipped"].([]any)
	if impResp2.StatusCode != http.StatusOK || !okSkip || len(skippedSlice) != 1 {
		t.Fatalf("expected second import skipped: %v", impOut2)
	}

	// Blob viewer slice, download, and HTML forced-attachment CSP check.
	htmlBlob, err := env.st.PutBlob(t.Context(), store.BlobPurposeToolOutput, "text/html", "evil<script>.html", []byte("<html>alert(1)</html>"))
	if err != nil {
		t.Fatalf("PutBlob html: %v", err)
	}
	bResp := env.doReq(t, http.MethodGet, "/v1/agent/blobs/"+htmlBlob.SHA256+"?offset=0&limit=6", "", nil)
	sliceBytes, _ := io.ReadAll(bResp.Body)
	_ = bResp.Body.Close()
	if bResp.StatusCode != http.StatusOK || string(sliceBytes) != "<html>" || bResp.Header.Get("X-Blob-Has-More") != "true" {
		t.Fatalf("unexpected blob slice: status=%d body=%q headers=%v", bResp.StatusCode, string(sliceBytes), bResp.Header)
	}
	if !strings.HasPrefix(bResp.Header.Get("Content-Disposition"), "attachment;") ||
		bResp.Header.Get("Content-Security-Policy") != "default-src 'none'; sandbox" {
		t.Fatalf("text/html blob must force attachment + sandbox CSP: %v", bResp.Header)
	}
}

func TestSessionLifecycleUndoDriftAndSSEQuotaAndReplay(t *testing.T) {
	t.Parallel()
	env := newServerTestEnv(t, 2) // 2-stream SSE quota for testing 429

	// Create session
	cBody, _ := json.Marshal(map[string]any{"title": "Live Run", "workspace_root": env.wsDir})
	cResp := env.doReq(t, http.MethodPost, "/v1/agent/sessions", string(cBody), nil)
	var created map[string]any
	_ = json.NewDecoder(cResp.Body).Decode(&created)
	_ = cResp.Body.Close()
	if cResp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 create session, got %d", cResp.StatusCode)
	}
	sessObj, okSess := created["session"].(map[string]any)
	sessID, okID := sessObj["id"].(string)
	if !okSess || !okID || sessID == "" {
		t.Fatalf("unexpected created session payload: %v", created)
	}

	// Start turn -> 202 Accepted
	tResp := env.doReq(t, http.MethodPost, "/v1/agent/sessions/"+sessID+"/turns", `{"content":"run tests"}`, nil)
	_ = tResp.Body.Close()
	if tResp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 turn start, got %d", tResp.StatusCode)
	}

	// Undo drift -> 409 UNDO_DRIFT_CONFLICT with details, then force=true -> 200.
	env.lp.undoDrift = true
	uResp := env.doReq(t, http.MethodPost, "/v1/agent/tool-runs/tr-1/undo", `{"force":false}`, nil)
	var driftErr map[string]any
	_ = json.NewDecoder(uResp.Body).Decode(&driftErr)
	_ = uResp.Body.Close()
	errObj, okErr := driftErr["error"].(map[string]any)
	if uResp.StatusCode != http.StatusConflict || !okErr || errObj["code"] != "UNDO_DRIFT_CONFLICT" {
		t.Fatalf("expected 409 UNDO_DRIFT_CONFLICT, got status=%d body=%v", uResp.StatusCode, driftErr)
	}
	uForce := env.doReq(t, http.MethodPost, "/v1/agent/tool-runs/tr-1/undo", `{"force":true}`, nil)
	_ = uForce.Body.Close()
	if uForce.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on force undo, got %d", uForce.StatusCode)
	}

	// SSE replay with ?after=0 receives turn.started (seq 1), and 3rd concurrent stream hits 429 SSE_QUOTA_EXCEEDED.
	ctx1, cancel1 := context.WithCancel(t.Context())
	defer cancel1()
	req1, _ := http.NewRequestWithContext(ctx1, http.MethodGet, env.ts.URL+"/v1/agent/sessions/"+sessID+"/events?after=0", nil)
	req1.Header.Set("Authorization", "Bearer "+testToken)
	sse1, err := env.ts.Client().Do(req1)
	if err != nil || sse1.StatusCode != http.StatusOK {
		t.Fatalf("open sse1: status=%v err=%v", sse1, err)
	}
	defer func() { _ = sse1.Body.Close() }()

	// Verify replayed frame id: 1 / event: turn.started.
	reader := bufio.NewReader(sse1.Body)
	line1, _ := reader.ReadString('\n')
	line2, _ := reader.ReadString('\n')
	if !strings.HasPrefix(line1, "id: 1") || !strings.HasPrefix(line2, "event: turn.started") {
		t.Fatalf("unexpected SSE replay frame: %q %q", line1, line2)
	}

	// Open 2nd stream with Last-Event-ID: 999 (> head=1) -> emits sync.required (daemon_restarted).
	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()
	req2, _ := http.NewRequestWithContext(ctx2, http.MethodGet, env.ts.URL+"/v1/agent/sessions/"+sessID+"/events?after=0", nil)
	req2.Header.Set("Authorization", "Bearer "+testToken)
	req2.Header.Set("Last-Event-ID", "999")
	sse2, err := env.ts.Client().Do(req2)
	if err != nil || sse2.StatusCode != http.StatusOK {
		t.Fatalf("open sse2: err=%v", err)
	}
	defer func() { _ = sse2.Body.Close() }()
	r2 := bufio.NewReader(sse2.Body)
	evLine, _ := r2.ReadString('\n')
	dataLine, _ := r2.ReadString('\n')
	if !strings.Contains(evLine, "sync.required") || !strings.Contains(dataLine, "daemon_restarted") {
		t.Fatalf("expected Last-Event-ID>head sync.required daemon_restarted, got %q %q", evLine, dataLine)
	}

	// 3rd stream exceeds MaxSSEConns=2 -> 429 SSE_QUOTA_EXCEEDED + Retry-After: 2.
	sse3 := env.doReq(t, http.MethodGet, "/v1/agent/sessions/"+sessID+"/events", "", nil)
	_ = sse3.Body.Close()
	if sse3.StatusCode != http.StatusTooManyRequests || sse3.Header.Get("Retry-After") != "2" {
		t.Fatalf("expected 429 + Retry-After: 2, got status=%d headers=%v", sse3.StatusCode, sse3.Header)
	}

	cancel1()
	cancel2()

	// Stop & Delete session (requires explicit ?confirm=true, preserves working directory)
	stopResp := env.doReq(t, http.MethodPost, "/v1/agent/sessions/"+sessID+"/stop", "", map[string]string{"Content-Type": ""})
	_ = stopResp.Body.Close()
	if stopResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on empty-body stop, got %d", stopResp.StatusCode)
	}
	keepFile := filepath.Join(env.wsDir, "keep.txt")
	if err := os.WriteFile(keepFile, []byte("untouchable\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sessScratch := filepath.Join(env.dataDir, "scratch", sessID, "env", "tmp")
	sessManagedWS := filepath.Join(env.dataDir, "workspaces", sessID)
	for _, d := range []string{sessScratch, sessManagedWS} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	unconfResp := env.doReq(t, http.MethodDelete, "/v1/agent/sessions/"+sessID, "", nil)
	_ = unconfResp.Body.Close()
	if unconfResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 CONFIRMATION_REQUIRED without ?confirm=true, got %d", unconfResp.StatusCode)
	}

	delResp := env.doReq(t, http.MethodDelete, "/v1/agent/sessions/"+sessID+"?confirm=true", "", nil)
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on confirmed delete session, got %d", delResp.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(env.dataDir, "scratch", sessID)); !os.IsNotExist(err) {
		t.Errorf("expected session scratch removed, stat err = %v", err)
	}
	if _, err := os.Stat(sessManagedWS); !os.IsNotExist(err) {
		t.Errorf("expected session managed workspace removed, stat err = %v", err)
	}
	if got, err := os.ReadFile(keepFile); err != nil || string(got) != "untouchable\n" {
		t.Fatalf("working directory file modified or missing: %q err=%v", string(got), err)
	}
}

func TestUnixSocketListenModeAndPermissions(t *testing.T) {
	t.Parallel()
	// Use /tmp short directory because macOS sun_path is capped at 104 bytes (t.TempDir() can exceed it).
	//nolint:usetesting // macOS Unix domain socket sun_path limit (104 bytes) requires a short /tmp path.
	sockDir, err := os.MkdirTemp("/tmp", "qwg-uds-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	defer func() { _ = os.RemoveAll(sockDir) }()
	sockPath := filepath.Join(sockDir, "agent.sock")

	dataDir := t.TempDir()
	cfgMgr, err := config.NewManager(dataDir)
	if err != nil {
		t.Fatalf("config.NewManager: %v", err)
	}
	st, err := store.Open(t.Context(), dataDir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	srv, err := server.New(server.Deps{
		Listen: server.ListenConfig{
			Mode:      server.ListenUnixSocket,
			Address:   sockPath,
			AuthToken: testToken,
		},
		Loop:     &fakeLoop{st: st, hub: loop.NewEventHub(8)},
		Store:    st,
		Settings: cfgMgr,
		DataDir:  dataDir,
	})
	if err != nil {
		t.Fatalf("server.New UDS: %v", err)
	}

	serveCtx, cancelServe := context.WithCancel(t.Context())
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- srv.ListenAndServe(serveCtx)
	}()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if info, err := os.Lstat(sockPath); err == nil && info.Mode()&os.ModeSocket != 0 {
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("expected 0o600 socket permissions, got %o", info.Mode().Perm())
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sockPath)
		},
	}
	hc := &http.Client{Transport: tr, Timeout: 2 * time.Second}
	defer tr.CloseIdleConnections()

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://localhost/v1/agent/health", nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("UDS GET /v1/agent/health: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 over UDS, got %d", resp.StatusCode)
	}

	cancelServe()
	if err := <-serveErr; err != nil {
		t.Fatalf("ListenAndServe exit error: %v", err)
	}
	if _, err := os.Lstat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("expected UDS socket cleaned up on shutdown, stat err=%v", err)
	}
}

func TestValidateWorkspaceTildeVaultRoot(t *testing.T) {
	fakeHome := t.TempDir()
	subRepo := filepath.Join(fakeHome, "Developer", "ai", "qwegn-agent")
	if err := os.MkdirAll(subRepo, 0o700); err != nil {
		t.Fatalf("mkdir subRepo: %v", err)
	}
	t.Setenv("HOME", fakeHome)

	env := newServerTestEnv(t, 4)
	env.eng.vaultRoots = []string{"~/Developer/ai"}

	wsBody, _ := json.Marshal(map[string]string{"path": subRepo})
	wsResp := env.doReq(t, http.MethodPost, "/v1/agent/workspaces/validate", string(wsBody), nil)
	var wsOut map[string]any
	_ = json.NewDecoder(wsResp.Body).Decode(&wsOut)
	_ = wsResp.Body.Close()
	if wsResp.StatusCode != http.StatusOK || wsOut["agent_allowed"] != true || wsOut["vault_authorized"] != true {
		t.Fatalf("expected tilde vault root ~/Developer/ai to authorize %q, got %v", subRepo, wsOut)
	}
}
