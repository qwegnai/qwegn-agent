package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

func TestEditAndUndoVirtualArtifactsWithoutWorkspace(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	base := t.TempDir()
	artDir := filepath.Join(base, "artifacts", "r1")
	scDir := filepath.Join(base, "scratch", "s1")
	blobsDir := filepath.Join(base, "blobs")
	st, err := store.Open(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	jail, err := sandbox.OpenWorkspaceJailWithArtifactRoots("", scDir, artDir, filepath.Join(scDir, "work"), blobsDir, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = jail.Close() })

	env := ExecEnv{SessionID: "s1", Jail: jail}
	createArgs, _ := json.Marshal(map[string]any{
		"action":      "create",
		"path":        "@artifacts/plan.md",
		"replacement": "# Plan\nInitial draft.\n",
	})
	out, err := executeEditFile(ctx, env, st, createArgs)
	if err != nil {
		t.Fatalf("create @artifacts/plan.md: %v", err)
	}
	if out.Edit == nil || out.Edit.Path != "@artifacts/plan.md" {
		t.Fatalf("unexpected edit meta: %+v", out.Edit)
	}

	readArgs, _ := json.Marshal(map[string]any{"path": "@artifacts/plan.md"})
	rOut, err := executeReadFile(ctx, env, st, readArgs)
	if err != nil || len(rOut.Raw) == 0 {
		t.Fatalf("read @artifacts/plan.md failed: %v", err)
	}

	pathStr := out.Edit.Path
	act := store.EditActionCreate
	after := out.Edit.AfterBlobID
	tr := store.ToolRun{
		ToolName:    "edit_file",
		Status:      store.ToolRunSucceeded,
		EditedPath:  &pathStr,
		EditAction:  &act,
		AfterBlobID: &after,
	}
	if _, err := UndoEdit(ctx, jail, st, tr, false); err != nil {
		t.Fatalf("UndoEdit on @artifacts/plan.md: %v", err)
	}
	if _, err := os.Stat(filepath.Join(artDir, "plan.md")); !os.IsNotExist(err) {
		t.Fatalf("expected @artifacts/plan.md removed by undo, err=%v", err)
	}
}
