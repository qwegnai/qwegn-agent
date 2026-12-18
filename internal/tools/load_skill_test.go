package tools_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/tools"
)

func TestLoadSkillTool(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	wsDir := filepath.Join(base, "repo")
	homeDir := filepath.Join(base, "home")
	skillDir := filepath.Join(homeDir, ".qwg", "skills", "clean-diff")
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(skillDir, 0o700); err != nil {
		t.Fatal(err)
	}
	content := "---\nname: clean-diff\ndescription: Keep diffs minimal.\n---\n1. Inspect files.\n2. Run tests.\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	reg, err := tools.NewRegistry(tools.RegistryDeps{})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	tool, ok := reg.Get("load_skill")
	if !ok {
		t.Fatalf("expected load_skill registered in tools registry")
	}
	if tool.Mutating() {
		t.Fatalf("expected load_skill Mutating() == false")
	}

	args, _ := json.Marshal(map[string]string{"name": "clean-diff"})
	out, err := tool.Execute(t.Context(), tools.ExecEnv{
		WorkspaceRoot: wsDir,
		RealHomeDir:   homeDir,
	}, args)
	if err != nil {
		t.Fatalf("load_skill Execute: %v", err)
	}
	got := string(out.Raw)
	if !strings.Contains(got, `<skill_instructions name="clean-diff"`) || !strings.Contains(got, "1. Inspect files.") {
		t.Fatalf("unexpected load_skill output: %s", got)
	}

	missArgs, _ := json.Marshal(map[string]string{"name": "no-such-skill"})
	missOut, err := tool.Execute(t.Context(), tools.ExecEnv{
		WorkspaceRoot: wsDir,
		RealHomeDir:   homeDir,
	}, missArgs)
	if err != nil || missOut.ErrorCode != "SKILL_NOT_FOUND" {
		t.Fatalf("expected SKILL_NOT_FOUND without hard error, got err=%v out=%+v", err, missOut)
	}
}

func TestLoadSkillRefreshAndLiveBodyUpdate(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	wsDir := filepath.Join(base, "repo")
	homeDir := filepath.Join(base, "home")
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		t.Fatal(err)
	}

	cat := config.NewSkillCatalog(config.WithSkillCatalogTTL(10 * time.Minute))
	reg, err := tools.NewRegistry(tools.RegistryDeps{Skills: cat})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	tool, ok := reg.Get("load_skill")
	if !ok {
		t.Fatalf("missing load_skill")
	}

	// Prime cache with empty catalog.
	_, _ = cat.Get(wsDir, homeDir)

	skillDir := filepath.Join(wsDir, ".qwg", "skills", "new-skill")
	if err := os.MkdirAll(skillDir, 0o700); err != nil {
		t.Fatal(err)
	}
	skillPath := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(skillPath, []byte("---\nname: new-skill\ndescription: Added live.\n---\nVersion 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var notified config.SkillReloadSummary
	env := tools.ExecEnv{
		WorkspaceRoot: wsDir,
		RealHomeDir:   homeDir,
		OnSkillsReloaded: func(s config.SkillReloadSummary) {
			notified = s
		},
	}

	listOut, err := tool.Execute(t.Context(), env, json.RawMessage(`{"refresh":true}`))
	if err != nil {
		t.Fatalf("load_skill refresh: %v", err)
	}
	if !strings.Contains(string(listOut.Raw), "new-skill") || !strings.Contains(string(listOut.Raw), `added="new-skill"`) {
		t.Fatalf("unexpected refresh list output: %s", string(listOut.Raw))
	}
	if len(notified.Added) != 1 || notified.Added[0] != "new-skill" {
		t.Fatalf("OnSkillsReloaded got %+v, want added=[new-skill]", notified)
	}

	v1Out, err := tool.Execute(t.Context(), env, json.RawMessage(`{"name":"new-skill"}`))
	if err != nil || !strings.Contains(string(v1Out.Raw), "Version 1") {
		t.Fatalf("load_skill v1 got (%s, %v)", string(v1Out.Raw), err)
	}

	if err := os.WriteFile(skillPath, []byte("---\nname: new-skill\ndescription: Updated live.\n---\nVersion 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	v2Out, err := tool.Execute(t.Context(), env, json.RawMessage(`{"name":"new-skill"}`))
	if err != nil || !strings.Contains(string(v2Out.Raw), "Version 2") {
		t.Fatalf("load_skill v2 got (%s, %v)", string(v2Out.Raw), err)
	}
}
