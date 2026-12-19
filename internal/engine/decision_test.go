package engine_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/engine"
)

func TestDecideWireExplicitContentLength(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/decisions" {
			http.NotFound(w, r)
			return
		}
		if r.ContentLength <= 0 {
			http.Error(w, "missing explicit content-length", http.StatusNotImplemented)
			return
		}
		var req engine.DecisionRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if len(req.Questions) != 1 || req.Questions[0].Kind != "choice" || len(req.Questions[0].Options) != 2 {
			http.Error(w, "unexpected questions", http.StatusBadRequest)
			return
		}
		choice := "read_only"
		_ = json.NewEncoder(w).Encode(engine.DecisionResponse{
			Answers: []engine.DecisionAnswer{{
				Name:       "mutation_check",
				Kind:       "choice",
				Choice:     &choice,
				Confidence: 0.93,
			}},
			Model:   "d1-2B-bf16",
			Backend: "coreml",
		})
	}))
	defer srv.Close()

	client, err := engine.NewClient(srv.URL, "secret", engine.WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = client.Close() }()

	resp, err := client.Decide(t.Context(), engine.DecisionRequest{
		State: map[string]any{"tool": "run_shell", "command": "git log -n 5"},
		Questions: []engine.DecisionQuestion{{
			Name:         "mutation_check",
			Kind:         "choice",
			Instructions: "Classify read_only vs mutating",
			Options:      []string{"read_only", "mutating"},
		}},
	})
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if len(resp.Answers) != 1 || resp.Answers[0].Choice == nil || *resp.Answers[0].Choice != "read_only" || resp.Answers[0].Confidence < 0.9 {
		t.Fatalf("unexpected Decide response: %+v", resp)
	}
}
