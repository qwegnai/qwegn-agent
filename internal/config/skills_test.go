package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiscoverSkillsPrecedenceAndBody(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	ws := filepath.Join(tmp, "ws")
	home := filepath.Join(tmp, "home")

	writeSkill := func(root, relDir, content string) {
		dir := filepath.Join(root, relDir)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Project skill overrides same-named qwg and global skills
	writeSkill(filepath.Join(ws, ".qwg", "skills"), "shared-skill", "---\nname: shared-skill\ndescription: \"Project override\"\n---\n# Project Body\n")
	writeSkill(filepath.Join(home, ".qwg", "skills"), "shared-skill", "---\nname: shared-skill\ndescription: Qwg copy\n---\n# Qwg Body\n")
	writeSkill(filepath.Join(home, ".qwg", "skills"), "qwg-only", "---\nname: qwg-only\ndescription: >\n  Folded multi-line\n  description text.\n---\n# Qwg Only\n")
	// Nested category skill (like ~/.hermes/skills/category/name/SKILL.md)
	writeSkill(filepath.Join(home, ".hermes", "skills"), filepath.Join("dev", "hermes-nested"), "---\nname: hermes-nested\ndescription: Nested hermes skill\n---\n# Nested\n")
	// Duplicate identical content under ~/.agents/skills vs ~/.codex/skills
	dupContent := "---\nname: global-dup\ndescription: Exact dup\n---\n# Same\n"
	writeSkill(filepath.Join(home, ".agents", "skills"), "global-dup", dupContent)
	writeSkill(filepath.Join(home, ".codex", "skills"), "global-dup", dupContent)

	entries := DiscoverSkills(ws, home)
	byName := make(map[string]SkillEntry, len(entries))
	for _, e := range entries {
		byName[e.Name] = e
	}

	if got := byName["shared-skill"]; got.Source != SkillSourceProject || got.Description != "Project override" {
		t.Fatalf("shared-skill = %+v, want project override", got)
	}
	if got := byName["qwg-only"]; got.Source != SkillSourceQwg || got.Description != "Folded multi-line description text." {
		t.Fatalf("qwg-only = %+v", got)
	}
	if got := byName["hermes-nested"]; got.Source != SkillSourceGlobal || got.Description != "Nested hermes skill" {
		t.Fatalf("hermes-nested = %+v", got)
	}
	if got := byName["global-dup"]; got.Source != SkillSourceGlobal {
		t.Fatalf("global-dup = %+v", got)
	}
	if len(entries) != 4 {
		t.Fatalf("expected 4 deduplicated skills, got %d (%+v)", len(entries), entries)
	}

	entry, body, err := ReadSkillBody(ws, home, "shared-skill")
	if err != nil {
		t.Fatal(err)
	}
	if entry.Source != SkillSourceProject || !strings.Contains(body, "# Project Body") {
		t.Fatalf("ReadSkillBody got %+v / %q", entry, body)
	}
}
