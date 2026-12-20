package server_test

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestSessionAndTurnSamplingValidation(t *testing.T) {
	t.Parallel()
	env := newServerTestEnv(t, 8)

	// Invalid top_p / top_k / repetition_penalty rejected on session create.
	for _, bad := range []string{
		`{"title":"BadTopP","params":{"top_p":0}}`,
		`{"title":"BadTopP2","params":{"top_p":1.5}}`,
		`{"title":"BadTopK","params":{"top_k":-1}}`,
		`{"title":"BadTopK2","params":{"top_k":1001}}`,
		`{"title":"BadRep","params":{"repetition_penalty":0.4}}`,
		`{"title":"BadRep2","params":{"repetition_penalty":2.5}}`,
	} {
		resp := env.doReq(t, http.MethodPost, "/v1/agent/sessions", bad, nil)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("POST /v1/agent/sessions %s status = %d, want 400", bad, resp.StatusCode)
		}
	}

	// Valid session sampling params accepted.
	okResp := env.doReq(t, http.MethodPost, "/v1/agent/sessions",
		`{"title":"GoodSampling","params":{"temperature":0.25,"top_p":0.9,"top_k":40,"repetition_penalty":1.05,"reasoning_effort":"medium"}}`, nil)
	if okResp.StatusCode != http.StatusCreated {
		t.Fatalf("valid POST /v1/agent/sessions status = %d, want 201", okResp.StatusCode)
	}
	var out struct {
		Session struct {
			ID string `json:"id"`
		} `json:"session"`
	}
	if err := json.NewDecoder(okResp.Body).Decode(&out); err != nil {
		_ = okResp.Body.Close()
		t.Fatalf("decode session response: %v", err)
	}
	_ = okResp.Body.Close()

	// Invalid per-turn sampling overrides rejected with 400.
	for _, bad := range []string{
		`{"content":"hi","top_p":0}`,
		`{"content":"hi","top_k":2000}`,
		`{"content":"hi","repetition_penalty":3.0}`,
		`{"content":"hi","temperature":2.5}`,
		`{"content":"hi","reasoning_effort":"bogus"}`,
	} {
		resp := env.doReq(t, http.MethodPost, "/v1/agent/sessions/"+out.Session.ID+"/turns", bad, nil)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("POST /turns %s status = %d, want 400", bad, resp.StatusCode)
		}
	}
}
