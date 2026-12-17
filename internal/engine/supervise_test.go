package engine_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/engine"
)

func TestSuperviseWireAndTailClamp(t *testing.T) {
	t.Parallel()

	exitOne := 1
	longTail := strings.Repeat("x", 5000) + "-END"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/cognitive/supervise" {
			http.NotFound(w, r)
			return
		}
		var raw map[string]any
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if raw["task_id"] != "turn_123" {
			t.Errorf("unexpected task_id: %v", raw["task_id"])
		}
		if ec, ok := raw["exit_code"].(float64); !ok || int(ec) != 1 {
			t.Errorf("unexpected exit_code: %v", raw["exit_code"])
		}
		tail, _ := raw["tail_output"].(string)
		if len(tail) > 4096 || !strings.HasSuffix(tail, "-END") {
			t.Errorf("expected tail_output clamped to <=4096 bytes keeping suffix, got len=%d", len(tail))
		}
		if ca, ok := raw["consecutive_alerts"].(float64); !ok || int(ca) != 2 {
			t.Errorf("unexpected consecutive_alerts: %v", raw["consecutive_alerts"])
		}

		loopTrue := true
		driftFalse := false
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(engine.SuperviseResponse{
			Verdict:               "escalate",
			Confidence:            0.93,
			Reason:                "Repeating identical failing build command",
			NextConsecutiveAlerts: 3,
			FactOverride:          true,
			LatencyMS:             3.8,
			IsLooping:             &loopTrue,
			GoalDrift:             &driftFalse,
		})
	}))
	defer srv.Close()

	client, err := engine.NewClient(srv.URL, "secret", engine.WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = client.Close() }()

	res, err := client.Supervise(t.Context(), engine.SuperviseRequest{
		TaskID:             "turn_123",
		ExitCode:           &exitOne,
		SecondsSinceOutput: 2.5,
		TailOutput:         longTail,
		ConsecutiveAlerts:  2,
	})
	if err != nil {
		t.Fatalf("Supervise: %v", err)
	}
	if res.Verdict != "escalate" || res.NextConsecutiveAlerts != 3 || !res.FactOverride {
		t.Fatalf("unexpected Supervise response: %+v", res)
	}
	if res.IsLooping == nil || !*res.IsLooping || res.GoalDrift == nil || *res.GoalDrift {
		t.Fatalf("unexpected loop/drift booleans: %+v", res)
	}

	// Verify HTTP error propagation.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"message":"unavailable"}}`, http.StatusServiceUnavailable)
	}))
	defer errSrv.Close()
	errClient, err := engine.NewClient(errSrv.URL, "", engine.WithHTTPClient(errSrv.Client()))
	if err != nil {
		t.Fatalf("NewClient errSrv: %v", err)
	}
	defer func() { _ = errClient.Close() }()

	if _, err := errClient.Supervise(t.Context(), engine.SuperviseRequest{TaskID: "t"}); err == nil {
		t.Fatal("expected HTTP 503 error from Supervise")
	}
}
