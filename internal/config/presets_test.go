package config

import (
	"strings"
	"testing"
)

func TestPresetsResolution(t *testing.T) {
	t.Parallel()
	all := BuiltinPresets()
	if len(all) < 7 {
		t.Fatalf("expected >= 7 presets (6 + custom), got %d", len(all))
	}
	for _, id := range []string{"coding-agent", "architect-planner", "debugger", "code-reviewer", "concise-operator", "research-analyst", "custom"} {
		if _, ok := FindPreset(id); !ok {
			t.Fatalf("missing preset %q", id)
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
