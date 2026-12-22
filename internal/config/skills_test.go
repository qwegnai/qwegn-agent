package config

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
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

func TestSkillCatalogTTLCacheReloadDiffAndReadBody(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	ws := filepath.Join(tmp, "ws")
	home := filepath.Join(tmp, "home")

	writeSkill := func(name, desc, body string) string {
		dir := filepath.Join(ws, ".qwg", "skills", name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, "SKILL.md")
		content := "---\nname: " + name + "\ndescription: " + desc + "\n---\n" + body + "\n"
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	alphaPath := writeSkill("alpha", "Alpha v1", "Step 1")
	betaPath := writeSkill("beta", "Beta v1", "Old beta")

	var mu sync.Mutex
	now := time.Unix(1000, 0)
	cat := NewSkillCatalog(
		WithSkillCatalogTTL(10*time.Second),
		WithSkillCatalogClock(func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}),
	)

	// Initial Get populates revision 1.
	got1, rev1 := cat.Get(ws, home)
	if len(got1) != 2 || rev1 != 1 {
		t.Fatalf("initial Get = (%d, rev=%d), want (2, rev=1)", len(got1), rev1)
	}

	// Add gamma within TTL: Get still serves cached snapshot of 2 skills.
	writeSkill("gamma", "Gamma v1", "New gamma")
	gotCached, revCached := cat.Get(ws, home)
	if len(gotCached) != 2 || revCached != 1 {
		t.Fatalf("cached Get = (%d, rev=%d), want (2, rev=1)", len(gotCached), revCached)
	}

	// ReadBody finds gamma even inside TTL by reloading once.
	gammaEntry, gammaBody, err := cat.ReadBody(ws, home, "gamma")
	if err != nil || gammaEntry.Name != "gamma" || !strings.Contains(gammaBody, "New gamma") {
		t.Fatalf("ReadBody(gamma) = (%+v, %q, %v)", gammaEntry, gammaBody, err)
	}

	// Update alpha and remove beta, then Reload forces immediate diff.
	writeSkill("alpha", "Alpha v2", "Step 2")
	_ = os.RemoveAll(filepath.Dir(betaPath))
	sum := cat.Reload(ws, home)
	if sum.Total != 2 || sum.Revision != 3 {
		t.Fatalf("Reload summary = %+v, want total=2 rev=3", sum)
	}
	if strings.Join(sum.Added, ",") != "" || strings.Join(sum.Updated, ",") != "alpha" || strings.Join(sum.Removed, ",") != "beta" {
		t.Fatalf("unexpected Reload diff: added=%v updated=%v removed=%v", sum.Added, sum.Updated, sum.Removed)
	}

	// No-op Reload preserves revision and reports empty slices.
	noop := cat.Reload(ws, home)
	if noop.Revision != sum.Revision || len(noop.Added)+len(noop.Updated)+len(noop.Removed) != 0 {
		t.Fatalf("no-op Reload = %+v, want rev=%d with no diff", noop, sum.Revision)
	}

	// Editing alpha on disk is reflected immediately by ReadBody even within TTL.
	if err := os.WriteFile(alphaPath, []byte("---\nname: alpha\ndescription: Alpha v3\n---\nStep 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, alphaBody, err := cat.ReadBody(ws, home, "alpha")
	if err != nil || !strings.Contains(alphaBody, "Step 3") {
		t.Fatalf("ReadBody(alpha) after edit = (%q, %v), want Step 3", alphaBody, err)
	}

	// Advancing past TTL picks up changes via Get.
	mu.Lock()
	now = now.Add(15 * time.Second)
	mu.Unlock()
	gotAfterTTL, revAfterTTL := cat.Get(ws, home)
	if len(gotAfterTTL) != 2 || revAfterTTL != sum.Revision+1 {
		t.Fatalf("Get after TTL = (%d, rev=%d), want (2, rev=%d)", len(gotAfterTTL), revAfterTTL, sum.Revision+1)
	}
}

func TestSkillCatalogSymlinkCanonicalScope(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	ws := filepath.Join(tmp, "real-ws")
	linkWS := filepath.Join(tmp, "link-ws")
	home := filepath.Join(tmp, "home")

	writeSkill := func(root, name, desc, body string) {
		t.Helper()
		dir := filepath.Join(root, ".qwg", "skills", name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		content := "---\nname: " + name + "\ndescription: " + desc + "\n---\n" + body + "\n"
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	writeSkill(ws, "alpha", "Alpha v1", "Step 1")
	if err := os.Symlink(ws, linkWS); err != nil {
		t.Fatal(err)
	}

	cat := NewSkillCatalog(WithSkillCatalogTTL(10 * time.Minute))
	got1, rev1 := cat.Get(linkWS, home)
	if len(got1) != 1 || rev1 != 1 {
		t.Fatalf("initial Get(linkWS) = (%d, rev=%d), want (1, rev=1)", len(got1), rev1)
	}

	writeSkill(ws, "beta", "Beta v1", "Step 2")
	sum := cat.Reload(ws, home)
	if sum.Total != 2 || strings.Join(sum.Added, ",") != "beta" || sum.Revision != 2 {
		t.Fatalf("Reload(ws) = %+v, want total=2 added=[beta] rev=2", sum)
	}

	got2, rev2 := cat.Get(linkWS, home)
	if len(got2) != 2 || rev2 != sum.Revision {
		t.Fatalf("Get(linkWS) after Reload(ws) = (%d, rev=%d), want (2, rev=%d)", len(got2), rev2, sum.Revision)
	}
}

func TestBuiltinAutomationSkillAndOverride(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	ws := filepath.Join(tmp, "ws")
	home := filepath.Join(tmp, "home")

	// Hermetic default catalog excludes built-ins so baseline tests stay unchanged.
	plainCat := NewSkillCatalog()
	if got, _ := plainCat.Get(ws, home); len(got) != 0 {
		t.Fatalf("default SkillCatalog should omit builtins, got %d entries", len(got))
	}

	cat := NewSkillCatalog(WithBuiltinSkills())
	entries, _ := cat.Get(ws, home)
	var found *SkillEntry
	for i := range entries {
		if entries[i].Name == "automation" {
			found = &entries[i]
			break
		}
	}
	if found == nil || found.Source != SkillSourceBuiltin || found.Path != "builtin://automation/SKILL.md" {
		t.Fatalf("expected builtin automation skill, got %+v", entries)
	}

	_, body, err := cat.ReadBody(ws, home, "automation")
	if err != nil || !strings.Contains(body, "manage_automation") {
		t.Fatalf("SkillCatalog.ReadBody(automation) err=%v bodyLen=%d", err, len(body))
	}
	_, body2, err := ReadSkillBody(ws, home, "automation")
	if err != nil || body2 != body {
		t.Fatalf("ReadSkillBody(automation) err=%v match=%v", err, body2 == body)
	}

	// User skill in ~/.qwg/skills overrides built-in.
	overrideDir := filepath.Join(home, ".qwg", "skills", "automation")
	if err := os.MkdirAll(overrideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	overrideContent := "---\nname: automation\ndescription: Custom override\n---\ncustom-override-body\n"
	if err := os.WriteFile(filepath.Join(overrideDir, "SKILL.md"), []byte(overrideContent), 0o600); err != nil {
		t.Fatal(err)
	}
	reloaded := cat.Reload(ws, home)
	entry, overrideBody, err := cat.ReadBody(ws, home, "automation")
	if err != nil || entry.Source != SkillSourceQwg || !strings.Contains(overrideBody, "custom-override-body") || len(reloaded.Skills) != 1 {
		t.Fatalf("override failed: entry=%+v err=%v count=%d", entry, err, len(reloaded.Skills))
	}
}
