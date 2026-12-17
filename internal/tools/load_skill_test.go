package tools_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
