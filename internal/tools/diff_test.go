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
