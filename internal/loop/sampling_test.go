package loop

import (
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

func TestResolveEffectiveStepSamplingPrecedence(t *testing.T) {
	t.Parallel()
	mgr := &Manager{latchedEfforts: make(map[string]latchedEffortEntry)}
	sess := store.Session{
		ID:         "s1",
		PresetID:   "coding-agent",
		ParamsJSON: `{"temperature":0.5,"top_p":0.8,"top_k":40,"repetition_penalty":1.1,"reasoning_effort":"medium"}`,
	}
	globalTemp := 0.9
	settings := config.Settings{
		Ergonomic: config.ErgonomicSettings{
			DefaultTemperature:     &globalTemp,
			DefaultReasoningEffort: "high",
		},
	}

	// 1. Preset fallback when session, global, and turn omit values:
	// Temperature remains nil so default_temperature: null inherits the engine/model default.
	bareSess := store.Session{ID: "s0", PresetID: "debugger"}
	got, eff, _ := mgr.resolveEffectiveStepSampling(nil, bareSess, config.Settings{}, "")
	if got.Temperature != nil {
		t.Fatalf("debugger preset temp = %v, want nil (inherit engine default)", *got.Temperature)
	}
	if got.TopP == nil || *got.TopP != 0.9 {
		t.Fatalf("debugger preset top_p = %v, want 0.9", got.TopP)
	}
	if got.RepetitionPenalty == nil || *got.RepetitionPenalty != 1.05 {
		t.Fatalf("debugger preset rep = %v, want 1.05", got.RepetitionPenalty)
	}
	if eff != "" {
		t.Fatalf("expected empty effort, got %q", eff)
	}

	// 2. Global beats preset; session beats global.
	got, eff, _ = mgr.resolveEffectiveStepSampling(nil, bareSess, settings, "")
	if got.Temperature == nil || *got.Temperature != 0.9 {
		t.Fatalf("global temp = %v, want 0.9", got.Temperature)
	}
	if eff != "high" {
		t.Fatalf("global effort = %q, want high", eff)
	}

	got, eff, _ = mgr.resolveEffectiveStepSampling(nil, sess, settings, "")
	if got.Temperature == nil || *got.Temperature != 0.5 || *got.TopP != 0.8 || *got.TopK != 40 || *got.RepetitionPenalty != 1.1 || eff != "medium" {
		t.Fatalf("session override mismatch: %+v effort=%q", got, eff)
	}

	// 3. Per-turn override beats session override without mutating session.
	tTemp := 0.0
	tTopK := 16
	run := &activeRun{
		turnSampling: &SamplingParams{
			Temperature:     &tTemp,
			TopK:            &tTopK,
			ReasoningEffort: "low",
		},
	}
	got, eff, _ = mgr.resolveEffectiveStepSampling(run, sess, settings, "")
	if got.Temperature == nil || *got.Temperature != 0.0 || *got.TopP != 0.8 || *got.TopK != 16 || *got.RepetitionPenalty != 1.1 || eff != "low" {
		t.Fatalf("turn override mismatch: %+v effort=%q", got, eff)
	}
}
