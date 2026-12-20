package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/qwegnai/qwegn-agent/internal/config"
)

func writeInstrFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func TestDiscoverInstructionsPrecedenceAndNonCoupling(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	home := filepath.Join(base, "home")
	qwgDir := filepath.Join(base, "qwg-data")
	ws := filepath.Join(base, "repo")

	// Allowed 4 instruction files.
	writeInstrFile(t, filepath.Join(home, ".agents", "AGENTS.md"), "global-common")
	writeInstrFile(t, filepath.Join(qwgDir, "AGENTS.md"), "global-qwg")
	writeInstrFile(t, filepath.Join(ws, "AGENTS.md"), "project-common")
	writeInstrFile(t, filepath.Join(ws, ".qwg", "AGENTS.md"), "project-qwg")

	// Disallowed other-agent and nested files.
	writeInstrFile(t, filepath.Join(ws, "CLAUDE.md"), "forbidden-claude")
	writeInstrFile(t, filepath.Join(ws, "CLAUDE.local.md"), "forbidden-claude-local")
	writeInstrFile(t, filepath.Join(ws, ".cursorrules"), "forbidden-cursorrules")
	writeInstrFile(t, filepath.Join(ws, ".cursor", "rules", "style.mdc"), "forbidden-cursor-mdc")
	writeInstrFile(t, filepath.Join(ws, "GEMINI.md"), "forbidden-gemini")
	writeInstrFile(t, filepath.Join(ws, ".github", "copilot-instructions.md"), "forbidden-copilot")
	writeInstrFile(t, filepath.Join(ws, "sub", "AGENTS.md"), "forbidden-nested")
	writeInstrFile(t, filepath.Join(home, ".claude", "CLAUDE.md"), "forbidden-global-claude")

	got := config.DiscoverInstructions(ws, qwgDir, home)
	if len(got) != 4 {
		t.Fatalf("expected 4 instruction files, got %d: %+v", len(got), got)
	}

	wantOrder := []struct {
		source  config.InstructionSource
		label   string
		content string
	}{
		{config.InstructionSourceGlobal, "~/.agents/AGENTS.md", "global-common"},
		{config.InstructionSourceQwgGlobal, "~/.qwg/AGENTS.md", "global-qwg"},
		{config.InstructionSourceProject, "AGENTS.md", "project-common"},
		{config.InstructionSourceQwgProject, ".qwg/AGENTS.md", "project-qwg"},
	}
	for i, want := range wantOrder {
		if got[i].Source != want.source || got[i].Label != want.label || got[i].Content != want.content {
			t.Errorf("entry[%d] = %+v, want source=%s label=%s content=%s", i, got[i], want.source, want.label, want.content)
		}
	}

	formatted := config.FormatInstructionsSection(got)
	if strings.Contains(formatted, "forbidden-") {
		t.Fatalf("formatted instructions leaked disallowed agent file:\n%s", formatted)
	}
}

func TestDiscoverInstructionsDefaultsQwgDirToHome(t *testing.T) {
	t.Parallel()
	home := filepath.Join(t.TempDir(), "home")
	ws := filepath.Join(t.TempDir(), "repo")
	writeInstrFile(t, filepath.Join(home, ".qwg", "AGENTS.md"), "default-qwg-global")

	got := config.DiscoverInstructions(ws, "", home)
	if len(got) != 1 || got[0].Source != config.InstructionSourceQwgGlobal || got[0].Content != "default-qwg-global" {
		t.Fatalf("expected fallback to <home>/.qwg/AGENTS.md, got %+v", got)
	}

	// Empty homeDir must remain hermetic (never read real user home).
	if empty := config.DiscoverInstructions(ws, "", ""); len(empty) != 0 {
		t.Fatalf("expected no instructions for empty home/agentDataDir, got %+v", empty)
	}
}

func TestDiscoverInstructionsDeduplication(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	home := filepath.Join(base, "home")
	ws := filepath.Join(base, "repo")

	// Symlink dedup: ~/.qwg/AGENTS.md -> ~/.agents/AGENTS.md.
	globalPath := filepath.Join(home, ".agents", "AGENTS.md")
	writeInstrFile(t, globalPath, "shared rules")
	if err := os.MkdirAll(filepath.Join(home, ".qwg"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(globalPath, filepath.Join(home, ".qwg", "AGENTS.md")); err != nil {
		t.Fatal(err)
	}

	// Content-hash dedup: project .qwg/AGENTS.md has identical content to AGENTS.md.
	writeInstrFile(t, filepath.Join(ws, "AGENTS.md"), "repo rules\r\n")
	writeInstrFile(t, filepath.Join(ws, ".qwg", "AGENTS.md"), "  repo rules\n")

	got := config.DiscoverInstructions(ws, "", home)
	if len(got) != 2 {
		t.Fatalf("expected 2 deduplicated entries, got %d: %+v", len(got), got)
	}
	if got[0].Source != config.InstructionSourceGlobal || got[1].Source != config.InstructionSourceProject {
		t.Fatalf("unexpected sources after dedup: %+v", got)
	}
}

func TestDiscoverInstructionsWorkspaceSymlinkConfinement(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	outside := filepath.Join(base, "outside.txt")
	writeInstrFile(t, outside, "escaped-secret")

	ws := filepath.Join(base, "repo")
	if err := os.MkdirAll(ws, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(ws, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}

	if got := config.DiscoverInstructions(ws, "", ""); len(got) != 0 {
		t.Fatalf("expected escaping symlink AGENTS.md to be rejected, got %+v", got)
	}

	// In-workspace symlink must be allowed.
	ws2 := filepath.Join(base, "repo2")
	writeInstrFile(t, filepath.Join(ws2, "docs", "rules.md"), "inside-rules")
	if err := os.Symlink(filepath.Join("docs", "rules.md"), filepath.Join(ws2, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}

	got := config.DiscoverInstructions(ws2, "", "")
	if len(got) != 1 || got[0].Content != "inside-rules" {
		t.Fatalf("expected in-workspace symlink AGENTS.md to load, got %+v", got)
	}
}

func TestDiscoverInstructionsEdgeCases(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	home := filepath.Join(base, "home")
	ws := filepath.Join(base, "repo")

	// Empty / whitespace-only file.
	writeInstrFile(t, filepath.Join(home, ".agents", "AGENTS.md"), "   \r\n\t\n")
	// Binary file with NUL byte.
	writeInstrFile(t, filepath.Join(home, ".qwg", "AGENTS.md"), "hello\x00world")
	// Directory named AGENTS.md.
	if err := os.MkdirAll(filepath.Join(ws, "AGENTS.md"), 0o700); err != nil {
		t.Fatal(err)
	}

	if got := config.DiscoverInstructions(ws, "", home); len(got) != 0 {
		t.Fatalf("expected edge-case files to be skipped, got %+v", got)
	}
	if s := config.FormatInstructionsSection(nil); s != "" {
		t.Fatalf("expected empty format for nil entries, got %q", s)
	}
}

func TestDiscoverInstructionsBudgetsAndUTF8Truncation(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	home := filepath.Join(base, "home")
	ws := filepath.Join(base, "repo")

	// Place a 4-byte UTF-8 rune spanning the 16 KiB boundary (byte 16382..16385).
	globalBody := strings.Repeat("a", config.MaxInstructionFileBytes-2) + "🚀" + strings.Repeat("z", 1024)
	writeInstrFile(t, filepath.Join(home, ".agents", "AGENTS.md"), globalBody)

	// Project file alone is near 16 KiB, so combined exceeds 24 KiB.
	projBody := strings.Repeat("p", 12*1024)
	writeInstrFile(t, filepath.Join(ws, "AGENTS.md"), projBody)
	projQwgBody := strings.Repeat("q", 10*1024)
	writeInstrFile(t, filepath.Join(ws, ".qwg", "AGENTS.md"), projQwgBody)

	got := config.DiscoverInstructions(ws, "", home)
	if len(got) != 3 {
		t.Fatalf("expected 3 entries after total budget trim, got %d", len(got))
	}
	if got[0].Source != config.InstructionSourceGlobal || !got[0].Truncated {
		t.Fatalf("expected global entry to be truncated, got source=%s truncated=%v", got[0].Source, got[0].Truncated)
	}
	if got[1].Content != projBody || got[1].Truncated {
		t.Fatalf("expected project AGENTS.md preserved intact (len=%d truncated=%v)", len(got[1].Content), got[1].Truncated)
	}
	if got[2].Content != projQwgBody || got[2].Truncated {
		t.Fatalf("expected project .qwg/AGENTS.md preserved intact (len=%d truncated=%v)", len(got[2].Content), got[2].Truncated)
	}

	total := 0
	for _, e := range got {
		if !utf8.ValidString(e.Content) {
			t.Fatalf("entry %s contains invalid UTF-8 after truncation", e.Source)
		}
		if len(e.Content) > config.MaxInstructionFileBytes {
			t.Fatalf("entry %s exceeds per-file limit: %d", e.Source, len(e.Content))
		}
		total += len(e.Content)
	}
	if total > config.MaxInstructionTotalBytes {
		t.Fatalf("combined instruction bytes %d exceed total budget %d", total, config.MaxInstructionTotalBytes)
	}

	// Verify per-file UTF-8 truncation alone (global only).
	single := config.DiscoverInstructions("", "", home)
	if len(single) != 1 || !single[0].Truncated {
		t.Fatalf("expected single truncated entry, got %d", len(single))
	}
	if !utf8.ValidString(single[0].Content) {
		t.Fatalf("single entry has invalid UTF-8 after 16 KiB rune-boundary cut")
	}
	if len(single[0].Content) > config.MaxInstructionFileBytes {
		t.Fatalf("single entry exceeds 16 KiB: %d", len(single[0].Content))
	}

	formatted := config.FormatInstructionsSection(single)
	if !strings.Contains(formatted, "... (truncated)") {
		t.Fatalf("expected truncation marker in formatted output")
	}
	if !strings.Contains(formatted, `<agent_instructions>`) || !strings.Contains(formatted, `scope="global" source="~/.agents/AGENTS.md"`) {
		t.Fatalf("unexpected formatted header:\n%s", formatted)
	}
}
