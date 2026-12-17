package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/server"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

type fakeQueueLoop struct {
	*fakeLoop
	items map[string][]loop.QueuedMessage
}

func (q *fakeQueueLoop) ListQueue(sessionID string) []loop.QueuedMessage {
	return append([]loop.QueuedMessage(nil), q.items[sessionID]...)
}

func (q *fakeQueueLoop) EnqueueMessage(ctx context.Context, sessionID, content string, mode loop.QueuedMessageMode, refs []loop.ContextRef) (loop.QueuedMessage, error) {
	if _, err := q.st.GetSession(ctx, sessionID); err != nil {
		return loop.QueuedMessage{}, err
	}
	if mode == "" {
		mode = loop.QueueModeQueue
	}
	it := loop.QueuedMessage{
		ID:          store.NewID(),
		SessionID:   sessionID,
		Mode:        mode,
		Content:     content,
		ContextRefs: refs,
		CreatedAt:   time.Now().UTC(),
	}
	q.items[sessionID] = append(q.items[sessionID], it)
	return it, nil
}

func (q *fakeQueueLoop) UpdateQueuedMessage(sessionID, itemID string, content *string, mode *loop.QueuedMessageMode) (loop.QueuedMessage, error) {
	for i := range q.items[sessionID] {
		if q.items[sessionID][i].ID == itemID {
			if content != nil {
				q.items[sessionID][i].Content = *content
			}
			if mode != nil {
				q.items[sessionID][i].Mode = *mode
			}
			return q.items[sessionID][i], nil
		}
	}
	return loop.QueuedMessage{}, store.ErrNotFound
}

func (q *fakeQueueLoop) DeleteQueuedMessage(sessionID, itemID string) error {
	list := q.items[sessionID]
	for i := range list {
		if list[i].ID == itemID {
			q.items[sessionID] = append(list[:i], list[i+1:]...)
			return nil
		}
	}
	return store.ErrNotFound
}

func TestSessionAutopilotParamsPatchAndValidation(t *testing.T) {
	t.Parallel()

	env := newServerTestEnv(t, 4)
	sess, err := env.st.CreateSession(t.Context(), store.Session{
		Title:         "Server Autopilot Test",
		WorkspacePath: env.wsDir,
		ApprovalMode:  config.ModeSandboxAuto,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	okResp := env.doReq(t, http.MethodPatch, "/v1/agent/sessions/"+sess.ID,
		`{"params":{"autopilot":true,"autopilot_max_steps":60,"autopilot_max_minutes":15,"plan_mode":true,"plan_return_mode":"sandbox-auto","goal_mode":false,"reasoning_effort":"auto"}}`, nil)
	rawOK, err := io.ReadAll(okResp.Body)
	_ = okResp.Body.Close()
	if err != nil {
		t.Fatalf("read PATCH body: %v", err)
	}
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("PATCH status=%d body=%s", okResp.StatusCode, string(rawOK))
	}
	var okBody struct {
		Session struct {
			MaxSteps int            `json:"max_steps"`
			Params   map[string]any `json:"params"`
		} `json:"session"`
	}
	if err := json.Unmarshal(rawOK, &okBody); err != nil {
		t.Fatalf("decode PATCH response: %v", err)
	}
	if okBody.Session.MaxSteps != 60 {
		t.Fatalf("expected max_steps=60 when autopilot_max_steps=60, got %d", okBody.Session.MaxSteps)
	}
	if ap, _ := okBody.Session.Params["autopilot"].(bool); !ap {
		t.Fatalf("expected params.autopilot=true, got %+v", okBody.Session.Params)
	}
	if pm, _ := okBody.Session.Params["plan_mode"].(bool); !pm {
		t.Fatalf("expected params.plan_mode=true, got %+v", okBody.Session.Params)
	}

	// Verify goal_mode alone also surfaces effective Autopilot max_steps.
	goalResp := env.doReq(t, http.MethodPatch, "/v1/agent/sessions/"+sess.ID,
		`{"params":{"goal_mode":true,"plan_mode":false}}`, nil)
	rawGoal, _ := io.ReadAll(goalResp.Body)
	_ = goalResp.Body.Close()
	if goalResp.StatusCode != http.StatusOK {
		t.Fatalf("goal PATCH status=%d body=%s", goalResp.StatusCode, string(rawGoal))
	}
	var goalBody struct {
		Session struct {
			MaxSteps int `json:"max_steps"`
		} `json:"session"`
	}
	_ = json.Unmarshal(rawGoal, &goalBody)
	if goalBody.Session.MaxSteps != loop.DefaultAutopilotMaxSteps {
		t.Fatalf("expected goal_mode max_steps=%d, got %d", loop.DefaultAutopilotMaxSteps, goalBody.Session.MaxSteps)
	}

	for _, badBody := range []string{
		`{"params":{"autopilot":true,"autopilot_max_steps":5}}`,
		`{"params":{"autopilot":true,"autopilot_max_steps":500}}`,
		`{"params":{"autopilot":true,"autopilot_max_minutes":0}}`,
		`{"params":{"autopilot":true,"autopilot_max_minutes":500}}`,
		`{"params":{"plan_mode":true,"plan_return_mode":"auto"}}`,
		`{"params":{"plan_mode":true,"plan_return_mode":"bogus"}}`,
	} {
		badResp := env.doReq(t, http.MethodPatch, "/v1/agent/sessions/"+sess.ID, badBody, nil)
		rawBad, _ := io.ReadAll(badResp.Body)
		_ = badResp.Body.Close()
		if badResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s, got %d body=%s", badBody, badResp.StatusCode, string(rawBad))
		}
	}
}

func TestSessionQueueHTTPCRUD(t *testing.T) {
	t.Parallel()

	env := newServerTestEnv(t, 4)
	fl := &fakeQueueLoop{fakeLoop: &fakeLoop{st: env.st, hub: env.hub}, items: map[string][]loop.QueuedMessage{}}
	qSrv, err := server.New(server.Deps{
		Listen: server.ListenConfig{
			Mode:        server.ListenLoopbackTCP,
			Address:     "127.0.0.1:0",
			AuthToken:   testToken,
			MaxSSEConns: 4,
		},
		Loop:     fl,
		Store:    env.st,
		Settings: env.cfg,
		Engine:   env.eng,
		DataDir:  env.dataDir,
		Version:  "0.1.0-test",
	})
	if err != nil {
		t.Fatalf("server.New queue: %v", err)
	}
	qTS := httptest.NewServer(qSrv.Handler())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = qSrv.Shutdown(ctx)
		qTS.Close()
	})

	sess, err := env.st.CreateSession(t.Context(), store.Session{
		Title:         "Queue HTTP Session",
		WorkspacePath: env.wsDir,
		ApprovalMode:  config.ModeSandboxAuto,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	call := func(method, path, body string) (int, []byte) {
		var r io.Reader
		if body != "" {
			r = bytes.NewBufferString(body)
		}
		req, _ := http.NewRequestWithContext(t.Context(), method, qTS.URL+path, r)
		req.Header.Set("Authorization", "Bearer "+testToken)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, raw
	}

	// 1. POST enqueue
	code, raw := call(http.MethodPost, "/v1/agent/sessions/"+sess.ID+"/queue", `{"content":"check tests","mode":"queue"}`)
	if code != http.StatusAccepted {
		t.Fatalf("POST queue status=%d body=%s", code, string(raw))
	}
	var enqBody struct {
		Item  loop.QueuedMessage   `json:"item"`
		Queue []loop.QueuedMessage `json:"queue"`
	}
	_ = json.Unmarshal(raw, &enqBody)
	if enqBody.Item.ID == "" || len(enqBody.Queue) != 1 {
		t.Fatalf("unexpected enqueue payload: %+v", enqBody)
	}

	// 2. GET queue + GET session includes queue
	code, raw = call(http.MethodGet, "/v1/agent/sessions/"+sess.ID+"/queue", "")
	if code != http.StatusOK || !bytes.Contains(raw, []byte("check tests")) {
		t.Fatalf("GET queue status=%d body=%s", code, string(raw))
	}
	code, raw = call(http.MethodGet, "/v1/agent/sessions/"+sess.ID, "")
	if code != http.StatusOK || !bytes.Contains(raw, []byte(`"queue":[`)) {
		t.Fatalf("GET session missing queue: status=%d body=%s", code, string(raw))
	}

	// 3. PATCH edit content and promote to steer
	code, raw = call(http.MethodPatch, "/v1/agent/sessions/"+sess.ID+"/queue/"+enqBody.Item.ID, `{"content":"steer to lint","mode":"steer"}`)
	if code != http.StatusOK || !bytes.Contains(raw, []byte(`"mode":"steer"`)) || !bytes.Contains(raw, []byte("steer to lint")) {
		t.Fatalf("PATCH queue status=%d body=%s", code, string(raw))
	}

	// 4. DELETE item & verify 404 on second delete
	code, raw = call(http.MethodDelete, "/v1/agent/sessions/"+sess.ID+"/queue/"+enqBody.Item.ID, "")
	if code != http.StatusOK || !bytes.Contains(raw, []byte(`"queue":[]`)) {
		t.Fatalf("DELETE queue status=%d body=%s", code, string(raw))
	}
	code, _ = call(http.MethodDelete, "/v1/agent/sessions/"+sess.ID+"/queue/"+enqBody.Item.ID, "")
	if code != http.StatusNotFound {
		t.Fatalf("expected 404 deleting missing item, got %d", code)
	}
}

type fakeCaptionLoop struct {
	*fakeLoop
	nextSessionTitle string
}

func (f *fakeCaptionLoop) StartTurn(ctx context.Context, sessionID string, req loop.TurnRequest) (loop.TurnInfo, error) {
	info, err := f.fakeLoop.StartTurn(ctx, sessionID, req)
	if err != nil {
		return info, err
	}
	if f.nextSessionTitle != "" {
		info.SessionTitle = f.nextSessionTitle
	}
	return info, nil
}

func TestStartTurnIncludesAndOmitsSessionTitle(t *testing.T) {
	t.Parallel()

	env := newServerTestEnv(t, 4)
	capLoop := &fakeCaptionLoop{fakeLoop: env.lp}
	srv, err := server.New(server.Deps{
		Listen: server.ListenConfig{
			Mode:        server.ListenLoopbackTCP,
			Address:     "127.0.0.1:0",
			AuthToken:   testToken,
			MaxSSEConns: 4,
		},
		Store:    env.st,
		Settings: env.cfg,
		Engine:   env.eng,
		Loop:     capLoop,
		DataDir:  env.dataDir,
		Version:  "0.1.0-test",
	})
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

	sess, err := env.st.CreateSession(t.Context(), store.Session{
		WorkspacePath: env.wsDir,
		ApprovalMode:  config.ModeSandboxAuto,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	postTurn := func(body string) (int, map[string]any) {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, ts.URL+"/v1/agent/sessions/"+sess.ID+"/turns", bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer "+testToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST turns: %v", err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		var parsed map[string]any
		_ = json.Unmarshal(raw, &parsed)
		return resp.StatusCode, parsed
	}

	capLoop.nextSessionTitle = "Debug Makefile history"
	code, body1 := postTurn(`{"content":"when was the last change?"}`)
	if code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d (%+v)", code, body1)
	}
	if got, _ := body1["session_title"].(string); got != "Debug Makefile history" {
		t.Fatalf("expected session_title=%q, got %+v", "Debug Makefile history", body1)
	}

	capLoop.nextSessionTitle = ""
	code, body2 := postTurn(`{"content":"follow up question"}`)
	if code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d (%+v)", code, body2)
	}
	if _, exists := body2["session_title"]; exists {
		t.Fatalf("expected session_title omitted when empty, got %+v", body2)
	}
}
