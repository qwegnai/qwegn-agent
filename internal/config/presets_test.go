package config

import (
	"strings"
	"testing"
)

func TestPresetsResolution(t *testing.T) {
	t.Parallel()
	all := BuiltinPresets()
	if len(all) < 9 {
		t.Fatalf("expected >= 9 presets (8 + custom), got %d", len(all))
	}
	for _, id := range []string{"coding-agent", "architect-planner", "design-challenger", "orchestrator", "debugger", "code-reviewer", "concise-operator", "research-analyst", "custom"} {
		if _, ok := FindPreset(id); !ok {
			t.Fatalf("missing preset %q", id)
		}
	}
	for _, id := range []string{"coding-agent", "architect-planner", "design-challenger", "orchestrator"} {
		p := ResolveSystemPrompt(id, "")
		for _, tok := range []string{"update_plan", "ask_user", "delegate_task"} {
			if !strings.Contains(p, tok) {
				t.Errorf("preset %q prompt should guide usage of %q", id, tok)
			}
		}
	}

	for _, p := range all {
		if strings.TrimSpace(p.Description) == "" {
			t.Errorf("preset %q must have non-empty Description", p.ID)
		}
		if p.ID == "custom" {
			if p.Sampling != nil {
				t.Errorf("custom preset must not force Sampling defaults")
			}
			continue
		}
		if p.Sampling == nil || p.Sampling.TopP == nil || p.Sampling.RepetitionPenalty == nil {
			t.Errorf("preset %q must define Sampling defaults (top_p, repetition_penalty)", p.ID)
		} else {
			if p.Sampling.Temperature != nil {
				t.Errorf("preset %q must leave Temperature nil to inherit calibrated engine default, got %v", p.ID, *p.Sampling.Temperature)
			}
			if *p.Sampling.TopP <= 0 || *p.Sampling.TopP > 1 {
				t.Errorf("preset %q top_p out of range: %v", p.ID, *p.Sampling.TopP)
			}
			if *p.Sampling.RepetitionPenalty < 0.5 || *p.Sampling.RepetitionPenalty > 2 {
				t.Errorf("preset %q repetition_penalty out of range: %v", p.ID, *p.Sampling.RepetitionPenalty)
			}
		}
		if strings.TrimSpace(p.Prompt) == "" {
			t.Errorf("preset %q must have non-empty Prompt", p.ID)
		}
		if len(p.Prompt) > 4096 {
			t.Errorf("preset %q prompt length %d exceeds 4096-byte Radix KV budget", p.ID, len(p.Prompt))
		}
	}

	for _, id := range []string{"coding-agent", "orchestrator"} {
		p := ResolveSystemPrompt(id, "")
		for _, tok := range []string{`role="code"`, "on_fail", "retry_branch", "read_file(blob_id="} {
			if !strings.Contains(p, tok) {
				t.Errorf("preset %q prompt should guide usage of %q", id, tok)
			}
		}
	}
	for _, p := range all {
		if strings.Contains(strings.ToLower(p.Prompt), "qwen") {
			t.Errorf("preset %q prompt must stay model-agnostic across qwegine models (found 'qwen')", p.ID)
		}
	}

	codingPrompt := ResolveSystemPrompt("coding-agent", "")
	for _, tok := range []string{"edit_file", "run_shell", "load_skill"} {
		if !strings.Contains(codingPrompt, tok) {
			t.Errorf("coding-agent prompt should guide usage of %q", tok)
		}
	}

	// Built-in preset base
	got := ResolveSystemPrompt("debugger", "")
	if !strings.Contains(got, "Systematic Debugger") {
		t.Fatalf("expected debugger prompt, got %q", got)
	}

	// Preset + extra session instructions
	combined := ResolveSystemPrompt("coding-agent", "Keep tests concise.")
	if !strings.Contains(combined, "Session Instructions:\nKeep tests concise.") {
		t.Fatalf("expected combined instructions, got %q", combined)
	}

	// Custom uses raw stored prompt
	custom := ResolveSystemPrompt("custom", "Only speak haiku.")
	if custom != "Only speak haiku." {
		t.Fatalf("ResolveSystemPrompt(custom) = %q", custom)
	}
}
