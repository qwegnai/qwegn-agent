package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
)

const testSkillBody = "---\nname: demo-skill\ndescription: demo skill for tests\n---\n\n# Demo\n\nUse it.\n"

func newCapabilityTestEnv(t *testing.T) (ExecEnv, string, *int) {
	t.Helper()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	scratchDir := filepath.Join(tmp, "scratch", "01946f4e-0000-7000-8000-000000000000")
	blobsDir := filepath.Join(tmp, "blobs")
	homeDir := filepath.Join(tmp, "home")
	for _, d := range []string{wsDir, scratchDir, blobsDir, homeDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	jail, err := sandbox.OpenWorkspaceJail(wsDir, scratchDir, blobsDir)
	if err != nil {
		t.Fatalf("OpenWorkspaceJail: %v", err)
	}
	t.Cleanup(func() { _ = jail.Close() })
	reloads := 0
	env := ExecEnv{
		WorkspaceRoot: jail.WorkspacePath(),
		RealHomeDir:   homeDir,
		Jail:          jail,
		OnSkillsReloaded: func(_ config.SkillReloadSummary) {
			reloads++
		},
	}
	return env, homeDir, &reloads
}

func mustJSONString(t *testing.T, s string) string {
	t.Helper()
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestManageSkillsCreateReadListUpdateRemove(t *testing.T) {
	t.Parallel()
	env, _, reloads := newCapabilityTestEnv(t)
	ctx := context.Background()

	out, err := executeManageSkills(ctx, env, nil, json.RawMessage(`{"action":"create","name":"demo-skill","body":`+mustJSONString(t, testSkillBody)+`}`))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	_ = out
	skillPath := filepath.Join(env.WorkspaceRoot, ".qwg", "skills", "demo-skill", "SKILL.md")
	data, err := os.ReadFile(skillPath)
	if err != nil || string(data) != testSkillBody {
		t.Fatalf("created file = (%v, %q), want %q", err, string(data), testSkillBody)
	}
	if *reloads != 1 {
		t.Fatalf("reload callbacks = %d, want 1", *reloads)
	}

	if _, err := executeManageSkills(ctx, env, nil, json.RawMessage(`{"action":"create","name":"demo-skill","body":`+mustJSONString(t, testSkillBody)+`}`)); err == nil {
		t.Fatal("duplicate create should fail")
	}

	out, err = executeManageSkills(ctx, env, nil, json.RawMessage(`{"action":"list"}`))
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var list struct {
		Skills []struct {
			Name string `json:"name"`
		} `json:"skills"`
	}
	if err := json.Unmarshal(out.Raw, &list); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range list.Skills {
		if s.Name == "demo-skill" {
			found = true
		}
	}
	if !found {
		t.Fatalf("demo-skill missing from list: %s", out.Raw)
	}

	out, err = executeManageSkills(ctx, env, nil, json.RawMessage(`{"action":"read","name":"demo-skill"}`))
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var read struct {
		Body string `json:"body"`
	}
	if err := json.Unmarshal(out.Raw, &read); err != nil {
		t.Fatal(err)
	}
	if read.Body != testSkillBody {
		t.Fatalf("read body = %q", read.Body)
	}

	updated := "---\nname: demo-skill\ndescription: updated demo\n---\n\n# Demo v2\n"
	if _, err := executeManageSkills(ctx, env, nil, json.RawMessage(`{"action":"update","name":"demo-skill","body":`+mustJSONString(t, updated)+`}`)); err != nil {
		t.Fatalf("update: %v", err)
	}
	data, err = os.ReadFile(skillPath)
	if err != nil || string(data) != updated {
		t.Fatalf("updated file = (%v, %q)", err, string(data))
	}

	if _, err := executeManageSkills(ctx, env, nil, json.RawMessage(`{"action":"remove","name":"demo-skill"}`)); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, err := os.Stat(skillPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("skill file still exists after remove: %v", err)
	}
}

func TestManageSkillsValidatesNameAndFrontmatter(t *testing.T) {
	t.Parallel()
	env, _, _ := newCapabilityTestEnv(t)
	ctx := context.Background()
	if _, err := executeManageSkills(ctx, env, nil, json.RawMessage(`{"action":"create","name":"Bad Name","body":`+mustJSONString(t, testSkillBody)+`}`)); err == nil {
		t.Fatal("invalid name should fail")
	}
	if _, err := executeManageSkills(ctx, env, nil, json.RawMessage(`{"action":"create","name":"demo-skill","body":"no frontmatter here"}`)); err == nil {
		t.Fatal("missing frontmatter should fail")
	}
	mismatch := "---\nname: other\ndescription: d\n---\nbody\n"
	if _, err := executeManageSkills(ctx, env, nil, json.RawMessage(`{"action":"create","name":"demo-skill","body":`+mustJSONString(t, mismatch)+`}`)); err == nil {
		t.Fatal("frontmatter name mismatch should fail")
	}
}

func TestManageSkillsPromoteAndGlobalRemove(t *testing.T) {
	t.Parallel()
	env, homeDir, _ := newCapabilityTestEnv(t)
	ctx := context.Background()
	if _, err := executeManageSkills(ctx, env, nil, json.RawMessage(`{"action":"create","name":"demo-skill","body":`+mustJSONString(t, testSkillBody)+`}`)); err != nil {
		t.Fatalf("create: %v", err)
	}
	out, err := executeManageSkills(ctx, env, nil, json.RawMessage(`{"action":"promote","name":"demo-skill"}`))
	if err != nil {
		t.Fatalf("promote: %v", err)
	}
	var promo struct {
		OK        bool   `json:"ok"`
		Canonical string `json:"canonical"`
	}
	if err := json.Unmarshal(out.Raw, &promo); err != nil {
		t.Fatal(err)
	}
	if !promo.OK {
		t.Fatalf("promote output = %s", out.Raw)
	}
	globalPath := filepath.Join(homeDir, ".qwg", "skills", "demo-skill", "SKILL.md")
	data, err := os.ReadFile(globalPath)
	if err != nil || string(data) != testSkillBody {
		t.Fatalf("promoted file = (%v, %q)", err, string(data))
	}
	if _, err := executeManageSkills(ctx, env, nil, json.RawMessage(`{"action":"remove","name":"demo-skill","scope":"global"}`)); err != nil {
		t.Fatalf("global remove: %v", err)
	}
	if _, err := os.Stat(globalPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("global skill still exists: %v", err)
	}
}

func TestManageSkillsRequiresJailForMutations(t *testing.T) {
	t.Parallel()
	env := ExecEnv{} // no jail, no home
	_, err := executeManageSkills(context.Background(), env, nil, json.RawMessage(`{"action":"create","name":"demo-skill","body":`+mustJSONString(t, testSkillBody)+`}`))
	if err == nil {
		t.Fatal("create without jail should fail")
	}
}

func TestExecuteManageMCPServersDispatch(t *testing.T) {
	t.Parallel()
	if _, err := executeManageMCPServers(context.Background(), ExecEnv{}, json.RawMessage(`{"action":"list"}`)); err == nil {
		t.Fatal("nil handler should fail")
	}
	env := ExecEnv{ManageMCPServers: func(_ context.Context, raw json.RawMessage) (json.RawMessage, error) {
		return raw, nil
	}}
	out, err := executeManageMCPServers(context.Background(), env, json.RawMessage(`{"action":"upsert"}`))
	if err != nil || string(out.Raw) != `{"action":"upsert"}` {
		t.Fatalf("passthrough = (%v, %q)", err, string(out.Raw))
	}
	if _, err := executeManageMCPServers(context.Background(), env, json.RawMessage(`{"action":"destroy"}`)); err == nil {
		t.Fatal("unknown action should fail")
	}
}
