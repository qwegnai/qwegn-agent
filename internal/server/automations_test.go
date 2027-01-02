package server_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/automation"
	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/server"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

func TestAutomationsRESTWebhookAndGlobalSSE(t *testing.T) {
	t.Parallel()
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
	autoMgr, err := automation.NewManager(automation.Deps{
		Store: st, Settings: cfgMgr, Hub: hub, DataDir: dataDir, SoftNofileLimit: 4096,
	})
	if err != nil {
		t.Fatalf("automation.NewManager: %v", err)
	}
	t.Cleanup(func() { _ = autoMgr.Shutdown(context.Background()) })

	eng := &fakeEngineHealth{vaultRoots: []string{canonWS}}
	srv, err := server.New(server.Deps{
		Listen: server.ListenConfig{
			Mode: server.ListenLoopbackTCP, Address: "127.0.0.1:0", AuthToken: testToken, MaxSSEConns: 4,
		},
		Loop: lp, Store: st, Settings: cfgMgr, Engine: eng, DataDir: dataDir,
	}, server.WithSSEKeepalive(50*time.Millisecond), server.WithAutomations(autoMgr))
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// 0. Pre-mux traversal attempt must NOT bypass bearer auth.
	travReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/v1/agent/webhooks/../settings", bytes.NewReader([]byte(`{}`)))
	travReq.RemoteAddr = "127.0.0.1:12345"
	travReq.Header.Set("Content-Type", "application/json")
	travRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(travRec, travReq)
	if travRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on webhook traversal, got %d body=%s", travRec.Code, travRec.Body.String())
	}

	// 1. Create webhook automation via REST.
	body, _ := json.Marshal(map[string]any{
		"name": "REST Hook", "workspace_path": canonWS, "trigger_type": "webhook",
		"webhook_slug": "rest-hook", "prompt": "hi", "no_agent": true, "allow_unscreened_webhook": true,
	})
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/v1/agent/automations", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("create automation status=%v err=%v", resp, err)
	}
	var created struct {
		Automation store.Automation `json:"automation"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)
	_ = resp.Body.Close()

	// 2. Enable with bodyless POST must fail TOCTOU 409 (empty hash); then succeed with exact hash.
	enReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/v1/agent/automations/"+created.Automation.ID+"/enable", nil)
	enReq.Header.Set("Authorization", "Bearer "+testToken)
	enResp, err := http.DefaultClient.Do(enReq)
	if err != nil || enResp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 without hash, got %v err=%v", enResp, err)
	}
	_ = enResp.Body.Close()

	hashBody, _ := json.Marshal(map[string]any{"expected_spec_sha256": created.Automation.SpecSHA256})
	enReq2, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/v1/agent/automations/"+created.Automation.ID+"/enable", bytes.NewReader(hashBody))
	enReq2.Header.Set("Authorization", "Bearer "+testToken)
	enReq2.Header.Set("Content-Type", "application/json")
	enResp2, err := http.DefaultClient.Do(enReq2)
	if err != nil || enResp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 enable, got %v err=%v", enResp2, err)
	}
	_ = enResp2.Body.Close()

	// 3. Call webhook without Bearer token using HMAC signature.
	secret, err := autoMgr.DeriveWebhookSecret(t.Context(), created.Automation.ID)
	if err != nil {
		t.Fatalf("DeriveWebhookSecret: %v", err)
	}
	hookBody := []byte(`{"event":"push"}`)
	tsStr := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(tsStr))
	mac.Write([]byte("."))
	mac.Write(hookBody)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	whReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/v1/agent/webhooks/rest-hook", bytes.NewReader(hookBody))
	whReq.Header.Set("Content-Type", "text/plain")
	whReq.Header.Set("X-Qwegn-Timestamp", tsStr)
	whReq.Header.Set("X-Qwegn-Signature-256", sig)
	whResp, err := http.DefaultClient.Do(whReq)
	if err != nil || whResp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 webhook accepted, got %v err=%v", whResp, err)
	}
	_ = whResp.Body.Close()

	// 4. Verify global SSE endpoint streams published global event.
	sseCtx, cancelSSE := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/v1/agent/events?after=0", nil)
	sseReq.Header.Set("Authorization", "Bearer "+testToken)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil || sseResp.StatusCode != http.StatusOK {
		t.Fatalf("global SSE failed: %v err=%v", sseResp, err)
	}
	defer func() { _ = sseResp.Body.Close() }()
	hub.PublishGlobal(loop.Event{Type: "notification.alert", Payload: json.RawMessage(`{"title":"hello"}`)})
	buf := make([]byte, 1024)
	n, _ := sseResp.Body.Read(buf)
	chunk := string(buf[:n])
	if !strings.Contains(chunk, "event: ") {
		t.Fatalf("expected SSE event frame, got %q", chunk)
	}

	// 5. System wake accepts bodyless POST.
	wakeReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/v1/agent/system/wake", nil)
	wakeReq.Header.Set("Authorization", "Bearer "+testToken)
	wakeResp, err := http.DefaultClient.Do(wakeReq)
	if err != nil || wakeResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 system/wake, got %v err=%v", wakeResp, err)
	}
	_ = wakeResp.Body.Close()
}

func TestAutomationGraphRESTEndpoints(t *testing.T) {
	t.Parallel()

	env := newServerTestEnv(t, 4)
	canonWS, _ := filepath.EvalSymlinks(env.wsDir)
	autoMgr, err := automation.NewManager(automation.Deps{
		Store: env.st, Settings: env.cfg, Hub: env.hub, DataDir: env.dataDir, AgentDataDir: filepath.Dir(env.dataDir),
	})
	if err != nil {
		t.Fatalf("automation.NewManager: %v", err)
	}
	t.Cleanup(func() { _ = autoMgr.Shutdown(context.Background()) })

	srv, err := server.New(server.Deps{
		Listen:   server.ListenConfig{Mode: server.ListenLoopbackTCP, Address: "127.0.0.1:0", AuthToken: testToken, MaxSSEConns: 4},
		Loop:     env.lp,
		Store:    env.st,
		Settings: env.cfg,
		Engine:   env.eng,
		DataDir:  env.dataDir,
	}, server.WithAutomations(autoMgr))
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	createBody, _ := json.Marshal(map[string]any{
		"name": "REST Graph", "workspace_path": canonWS, "trigger_type": "interval",
		"trigger_config": map[string]any{"every": "15m"},
		"graph_spec": []map[string]any{
			{"node_key": "chk", "role": "code", "goal": "Check", "command": "echo ok"},
		},
	})
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/v1/agent/automations", bytes.NewReader(createBody))
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("create graph automation status=%v err=%v", resp, err)
	}
	var created struct {
		Automation store.Automation `json:"automation"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)
	_ = resp.Body.Close()
	if created.Automation.GraphSpecJSON == "" {
		t.Fatalf("expected graph_spec_json persisted, got %+v", created.Automation)
	}

	patchBody, _ := json.Marshal(map[string]any{
		"graph_spec": []map[string]any{
			{"node_key": "chk", "role": "code", "goal": "Check2", "command": "echo ok2"},
		},
	})
	pReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPatch, ts.URL+"/v1/agent/automations/"+created.Automation.ID, bytes.NewReader(patchBody))
	pReq.Header.Set("Authorization", "Bearer "+testToken)
	pReq.Header.Set("Content-Type", "application/json")
	pResp, err := http.DefaultClient.Do(pReq)
	if err != nil || pResp.StatusCode != http.StatusOK {
		t.Fatalf("patch graph automation status=%v err=%v", pResp, err)
	}
	var patched struct {
		Automation store.Automation `json:"automation"`
	}
	_ = json.NewDecoder(pResp.Body).Decode(&patched)
	_ = pResp.Body.Close()
	if patched.Automation.SpecSHA256 == created.Automation.SpecSHA256 {
		t.Fatalf("expected SpecSHA256 to change after graph_spec PATCH")
	}

	badBody, _ := json.Marshal(map[string]any{
		"graph_spec": []map[string]any{
			{"node_key": "bad", "role": "research", "goal": "Bad", "fork": true},
		},
	})
	bReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/v1/agent/automations", bytes.NewReader(badBody))
	bReq.Header.Set("Authorization", "Bearer "+testToken)
	bReq.Header.Set("Content-Type", "application/json")
	bResp, err := http.DefaultClient.Do(bReq)
	if err != nil || bResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid graph_spec, got %v err=%v", bResp, err)
	}
	_ = bResp.Body.Close()
}
