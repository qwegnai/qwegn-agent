package config

import (
	"strings"
	"testing"
)

func TestPresetsResolution(t *testing.T) {
	t.Parallel()
	all := BuiltinPresets()
	if len(all) < 8 {
		t.Fatalf("expected >= 8 presets (7 + custom), got %d", len(all))
	}
	for _, id := range []string{"coding-agent", "architect-planner", "orchestrator", "debugger", "code-reviewer", "concise-operator", "research-analyst", "custom"} {
		if _, ok := FindPreset(id); !ok {
			t.Fatalf("missing preset %q", id)
		}
	}
	for _, id := range []string{"coding-agent", "architect-planner", "orchestrator"} {
		p := ResolveSystemPrompt(id, "")
		for _, tok := range []string{"update_plan", "ask_user", "delegate_task"} {
			if !strings.Contains(p, tok) {
				t.Errorf("preset %q prompt should guide usage of %q", id, tok)
			}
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
