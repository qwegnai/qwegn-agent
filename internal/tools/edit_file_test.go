package tools

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

func TestEditFile_CreateDeleteSymlinkGuardAndUndo(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	scratchDir := filepath.Join(tmp, "scratch", testUUIDv7)
	blobsDir := filepath.Join(tmp, "blobs")
	if err := os.MkdirAll(filepath.Join(wsDir, ".git", "hooks"), 0o700); err != nil {
		t.Fatalf("mkdir hooks: %v", err)
	}
	if err := os.Symlink(".git/hooks", filepath.Join(wsDir, "dir")); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}

	jail, err := sandbox.OpenWorkspaceJail(wsDir, scratchDir, blobsDir)
	if err != nil {
		t.Fatalf("OpenWorkspaceJail: %v", err)
	}
	defer func() { _ = jail.Close() }()

	blobs := newMemBlobStore()
	env := ExecEnv{
		SessionID:     testUUIDv7,
		WorkspaceRoot: jail.WorkspacePath(),
		Jail:          jail,
	}

	// M2: Symlink ancestor must be rejected before write.
	if _, err := executeEditFile(t.Context(), env, blobs, json.RawMessage(`{"path":"dir/pre-commit","action":"create","replacement":"evil"}`)); !errors.Is(err, sandbox.ErrSymlinkBlocked) {
		t.Fatalf("symlink create err = %v, want ErrSymlinkBlocked", err)
	}

	// Confused target-only create must fail with ErrInvalidArgs without creating the file; empty replacement succeeds.
	if _, err := executeEditFile(t.Context(), env, blobs, json.RawMessage(`{"path":"bad.txt","action":"create","target":"hello"}`)); !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("target-only create err = %v, want ErrInvalidArgs", err)
	}
	if _, err := os.Stat(filepath.Join(wsDir, "bad.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected bad.txt not to be created, stat err = %v", err)
	}
	emptyOut, err := executeEditFile(t.Context(), env, blobs, json.RawMessage(`{"path":"empty.txt","action":"create","replacement":""}`))
	if err != nil {
		t.Fatalf("empty create err = %v", err)
	}
	if info, err := os.Stat(filepath.Join(wsDir, "empty.txt")); err != nil || info.Size() != 0 {
		t.Fatalf("empty.txt stat = (%v, %v), want 0 bytes", info, err)
	}
	_ = emptyOut

	// Create leaves BeforeBlobID empty (SQL NULL) and Undo deletes created file.
	createOut, err := executeEditFile(t.Context(), env, blobs, json.RawMessage(`{"path":"sub/new.txt","action":"create","replacement":"hello\n"}`))
	if err != nil || createOut.Edit == nil {
		t.Fatalf("create err = %v", err)
	}
	if !strings.Contains(string(createOut.Raw), "Created sub/new.txt (6 bytes, +1 lines).") {
		t.Fatalf("create summary = %q, want diff-style +1 lines", string(createOut.Raw))
	}
	if createOut.Edit.BeforeBlobID != "" || createOut.Edit.AfterBlobID == "" {
		t.Fatalf("create edit blobs = (%q, %q), want (empty, non-empty)", createOut.Edit.BeforeBlobID, createOut.Edit.AfterBlobID)
	}

	createPath := createOut.Edit.Path
	createAction := store.EditActionCreate
	createAfter := createOut.Edit.AfterBlobID
	createRun := store.ToolRun{
		ID:          "run-create",
		ToolName:    "edit_file",
		Status:      store.ToolRunSucceeded,
		EditedPath:  &createPath,
		EditAction:  &createAction,
		AfterBlobID: &createAfter,
	}
	if _, err := UndoEdit(t.Context(), jail, blobs, createRun, false); err != nil {
		t.Fatalf("UndoEdit create: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wsDir, "sub", "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected created file deleted on undo, stat err = %v", err)
	}

	// Delete leaves AfterBlobID empty (SQL NULL) and Undo restores deleted file.
	if err := os.WriteFile(filepath.Join(wsDir, "del.txt"), []byte("restore-me\n"), 0o600); err != nil {
		t.Fatalf("write del.txt: %v", err)
	}
	delOut, err := executeEditFile(t.Context(), env, blobs, json.RawMessage(`{"path":"del.txt","action":"delete"}`))
	if err != nil || delOut.Edit == nil {
		t.Fatalf("delete err = %v", err)
	}
	if !strings.Contains(string(delOut.Raw), "Deleted del.txt (11 bytes, -1 lines).") {
		t.Fatalf("delete summary = %q, want diff-style -1 lines", string(delOut.Raw))
	}
	if delOut.Edit.BeforeBlobID == "" || delOut.Edit.AfterBlobID != "" {
		t.Fatalf("delete edit blobs = (%q, %q), want (non-empty, empty)", delOut.Edit.BeforeBlobID, delOut.Edit.AfterBlobID)
	}

	delPath := delOut.Edit.Path
	delAction := store.EditActionDelete
	delBefore := delOut.Edit.BeforeBlobID
	delRun := store.ToolRun{
		ID:           "run-delete",
		ToolName:     "edit_file",
		Status:       store.ToolRunSucceeded,
		EditedPath:   &delPath,
		EditAction:   &delAction,
		BeforeBlobID: &delBefore,
	}
	if _, err := UndoEdit(t.Context(), jail, blobs, delRun, false); err != nil {
		t.Fatalf("UndoEdit delete: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(wsDir, "del.txt"))
	if err != nil || string(got) != "restore-me\n" {
		t.Fatalf("restored del.txt = (%q, %v)", string(got), err)
	}

	// Undo rejects non-edit_file runs (e.g. run_shell).
	if _, err := UndoEdit(t.Context(), jail, blobs, store.ToolRun{ID: "sh-1", ToolName: "run_shell", Status: store.ToolRunSucceeded}, false); !errors.Is(err, ErrUndoInvalid) {
		t.Fatalf("UndoEdit run_shell err = %v, want ErrUndoInvalid", err)
	}
}

func TestReadFile_SessionBlobOwnership(t *testing.T) {
	t.Parallel()

	blobs := newMemBlobStore()
	b, err := blobs.PutBlob(t.Context(), store.BlobPurposeToolOutput, "text/plain", "out.txt", []byte("line-1\nline-2\n"))
	if err != nil {
		t.Fatalf("PutBlob: %v", err)
	}

	env := ExecEnv{SessionID: testUUIDv7}
	out, err := executeReadFile(t.Context(), env, blobs, json.RawMessage(`{"blob_id":"`+b.SHA256+`"}`))
	if err != nil || !strings.Contains(string(out.Raw), "2|line-2") {
		t.Fatalf("read owned blob got (%q, %v)", string(out.Raw), err)
	}

	// Unowned blob must fail closed.
	blobs.owned[b.SHA256] = false
	if _, err := executeReadFile(t.Context(), env, blobs, json.RawMessage(`{"blob_id":"`+b.SHA256+`"}`)); err == nil {
		t.Fatalf("expected unowned blob read to fail")
	}
}

func TestEditFileAliasesAndAbsWorkspacePaths(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	jail, err := sandbox.OpenWorkspaceJail(wsDir, filepath.Join(tmp, "scratch", testUUIDv7), filepath.Join(tmp, "blobs"))
	if err != nil {
		t.Fatalf("OpenWorkspaceJail: %v", err)
	}
	t.Cleanup(func() { _ = jail.Close() })
	wsDir = jail.WorkspacePath()
	blobs := newMemBlobStore()
	env := ExecEnv{SessionID: testUUIDv7, WorkspaceRoot: wsDir, Jail: jail}

	targetFile := filepath.Join(wsDir, "sample.txt")
	if err := os.WriteFile(targetFile, []byte("hello world\nsecond line\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// edit_file accepts old_text/new_text aliases + workspace-confined absolute path.
	aliasOut, err := executeEditFile(t.Context(), env, blobs, json.RawMessage(`{"path":`+jsonQuote(targetFile)+`,"old_text":"hello","new_text":"hi"}`))
	if err != nil {
		t.Fatalf("edit_file top-level aliases + abs path: %v", err)
	}
	if !strings.Contains(string(aliasOut.Raw), "sample.txt (+1 -1 lines, 24 -> 21 bytes).") {
		t.Fatalf("modify summary = %q, want diff-style +1 -1 lines", string(aliasOut.Raw))
	}
	if _, err := executeEditFile(t.Context(), env, blobs, json.RawMessage(`{"path":"sample.txt","edits":[{"old_text":"second","new_text":"2nd"}]}`)); err != nil {
		t.Fatalf("edit_file edits[] aliases: %v", err)
	}
	got, err := os.ReadFile(targetFile)
	if err != nil || string(got) != "hi world\n2nd line\n" {
		t.Fatalf("edited content = (%q, %v)", string(got), err)
	}

	// read_file and search_files accept exact workspace root and nested abs paths.
	rOut, err := executeReadFile(t.Context(), env, blobs, json.RawMessage(`{"path":`+jsonQuote(targetFile)+`}`))
	if err != nil || !strings.Contains(string(rOut.Raw), "hi world") {
		t.Fatalf("read_file abs path = (%q, %v)", string(rOut.Raw), err)
	}
	sOut, err := executeSearchFiles(t.Context(), env, json.RawMessage(`{"mode":"content","pattern":"2nd line","path":`+jsonQuote(wsDir)+`}`))
	if err != nil || !strings.Contains(string(sOut.Raw), "sample.txt") {
		t.Fatalf("search_files abs root = (%q, %v)", string(sOut.Raw), err)
	}

	// Outside-workspace absolute paths remain rejected.
	outside := filepath.Join(t.TempDir(), "other.txt")
	if _, err := executeReadFile(t.Context(), env, blobs, json.RawMessage(`{"path":`+jsonQuote(outside)+`}`)); !errors.Is(err, sandbox.ErrPathEscaped) {
		t.Fatalf("read_file outside err = %v, want ErrPathEscaped", err)
	}
}

func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
