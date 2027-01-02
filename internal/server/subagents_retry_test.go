package server_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

func TestRetrySubagentBranchEndpoint(t *testing.T) {
	t.Parallel()

	env := newServerTestEnv(t, 4)
	sess, err := env.st.CreateSession(t.Context(), store.Session{
		Title:         "retry-test",
		WorkspacePath: env.wsDir,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	run, err := env.st.CreateAgentRun(t.Context(), store.AgentRun{
		ParentSessionID: sess.ID,
		GroupID:         "g-http",
		NodeKey:         "chk",
		Role:            store.AgentRoleCode,
		Goal:            "Check",
		Status:          store.AgentRunFailed,
		FailureClass:    store.FailureClassVerification,
		WorkspaceMode:   "inherit",
		SpecJSON:        `{"node_key":"chk","role":"code","goal":"Check","command":"true","read_only":true,"timeout_sec":30,"workspace_mode":"inherit"}`,
	})
	if err != nil {
		t.Fatalf("CreateAgentRun: %v", err)
	}

	postRetry := func(id string) *http.Response {
		t.Helper()
		req, reqErr := http.NewRequestWithContext(t.Context(), http.MethodPost, env.ts.URL+"/v1/agent/subagents/"+id+"/retry-branch", bytes.NewReader([]byte(`{}`)))
		if reqErr != nil {
			t.Fatalf("NewRequest: %v", reqErr)
		}
		req.Header.Set("Authorization", "Bearer "+testToken)
		req.Header.Set("Content-Type", "application/json")
		resp, doErr := http.DefaultClient.Do(req)
		if doErr != nil {
			t.Fatalf("Do: %v", doErr)
		}
		return resp
	}

	cases := []struct {
		name     string
		id       string
		err      error
		wantCode int
		wantErr  string
	}{
		{name: "not_found", id: "missing", err: nil, wantCode: http.StatusNotFound, wantErr: "SUBAGENT_NOT_FOUND"},
		{name: "session_busy", id: run.ID, err: loop.ErrSessionBusy, wantCode: http.StatusConflict, wantErr: "SESSION_BUSY"},
		{name: "worktree_missing", id: run.ID, err: errors.New("delegate_task: WORKTREE_MISSING: coder worktree gone"), wantCode: http.StatusConflict, wantErr: "WORKTREE_MISSING"},
		{name: "invalid_readonly", id: run.ID, err: errors.New("delegate_task: cannot retry mutating node in read-only mode"), wantCode: http.StatusBadRequest, wantErr: "RETRY_BRANCH_INVALID"},
		{name: "ok", id: run.ID, err: nil, wantCode: http.StatusOK},
	}

	for _, tc := range cases {
		env.lp.retryErr = tc.err
		resp := postRetry(tc.id)
		var body map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&body)
		_ = resp.Body.Close()
		if resp.StatusCode != tc.wantCode {
			t.Fatalf("%s: status = %d, want %d (body=%v)", tc.name, resp.StatusCode, tc.wantCode, body)
		}
		if tc.wantErr != "" {
			errObj, _ := body["error"].(map[string]any)
			if errObj["code"] != tc.wantErr {
				t.Fatalf("%s: error.code = %v, want %q", tc.name, errObj["code"], tc.wantErr)
			}
		}
	}
}
