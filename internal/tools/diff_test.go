package tools

import (
	"strings"
	"testing"
)

func TestUnifiedDiff(t *testing.T) {
	t.Parallel()

	oldText := "line1\nline2\nline3\n"
	newText := "line1\nline2-edited\nline3\nline4\n"

	got := UnifiedDiff("pkg/a.go", oldText, newText)
	for _, want := range []string{
		"--- a/pkg/a.go",
		"+++ b/pkg/a.go",
		"-line2",
		"+line2-edited",
		"+line4",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("UnifiedDiff missing %q in:\n%s", want, got)
		}
	}

	if empty := UnifiedDiff("pkg/a.go", oldText, oldText); empty != "" {
		t.Errorf("identical inputs produced non-empty diff: %q", empty)
	}
}

func TestBuildUnifiedDiffStats(t *testing.T) {
	t.Parallel()

	oldText := "line1\nline2\nline3\n"
	newText := "line1\nline2-edited\nline3\nline4\n"
	got, stats := buildUnifiedDiff("pkg/a.go", oldText, newText)
	if stats.added != 2 || stats.removed != 1 {
		t.Errorf("stats = (+%d -%d), want (+2 -1)", stats.added, stats.removed)
	}
	if !strings.Contains(got, "+line2-edited") || !strings.Contains(got, "-line2") {
		t.Errorf("diff missing changed lines in:\n%s", got)
	}

	if diff, stats := buildUnifiedDiff("pkg/a.go", oldText, oldText); diff != "" || stats.added != 0 || stats.removed != 0 {
		t.Errorf("identical inputs = (%q, +0 -%d), want empty diff and zero stats", diff, stats.removed)
	}

	// Delete action (newText empty) counts removed lines only.
	if diff, stats := buildUnifiedDiff("pkg/a.go", oldText, ""); diff == "" || stats.added != 0 || stats.removed != 3 {
		t.Errorf("delete diff = (%q, +0 -%d), want 3 removed lines", diff, stats.removed)
	}

	// Create action (oldText empty) counts added lines only.
	if diff, stats := buildUnifiedDiff("pkg/new.go", "", "fresh\n"); diff == "" || stats.added != 1 || stats.removed != 0 {
		t.Errorf("create diff = (%q, +%d -0), want 1 added line", diff, stats.added)
	}
}
