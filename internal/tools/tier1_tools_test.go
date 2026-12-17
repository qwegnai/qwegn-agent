package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

func openTestJailEnv(t *testing.T, files map[string]string) (string, *sandbox.WorkspaceJail, *memBlobStore, ExecEnv) {
	t.Helper()

	tmp := t.TempDir()
	wsDir := filepath.Join(tmp, "ws")
	scratchDir := filepath.Join(tmp, "scratch", testUUIDv7)
	blobsDir := filepath.Join(tmp, "blobs")
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}
	for rel, content := range files {
		full := filepath.Join(wsDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatalf("mkdir parent for %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	jail, err := sandbox.OpenWorkspaceJail(wsDir, scratchDir, blobsDir)
	if err != nil {
		t.Fatalf("OpenWorkspaceJail: %v", err)
	}
	t.Cleanup(func() { _ = jail.Close() })

	blobs := newMemBlobStore()
	env := ExecEnv{
		SessionID:     testUUIDv7,
		WorkspaceRoot: jail.WorkspacePath(),
		Jail:          jail,
	}
	return wsDir, jail, blobs, env
}

func TestReadFile_DirectoryListing(t *testing.T) {
	t.Parallel()

	wsDir, _, blobs, env := openTestJailEnv(t, map[string]string{
		".gitignore":       "ignored.txt\nbuild/\n",
		".git/HEAD":        "ref: refs/heads/main\n",
		"README.md":        "# hi\n",
		"ignored.txt":      "secret\n",
		"build/out.bin":    "bin\n",
		"pkg/.gitignore":   "gen.go\n",
		"pkg/a.go":         "package pkg\n",
		"pkg/b.go":         "package pkg\n",
		"pkg/gen.go":       "package pkg\n",
		"pkg/sub/c.go":     "package sub\n",
		"empty/.keep_temp": "",
	})
	if err := os.Remove(filepath.Join(wsDir, "empty", ".keep_temp")); err != nil {
		t.Fatalf("remove keep_temp: %v", err)
	}
	if err := os.Symlink("README.md", filepath.Join(wsDir, "link_readme")); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	if err := os.Symlink("pkg", filepath.Join(wsDir, "link_pkg")); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}

	t.Run("workspace root lists filtered entries", func(t *testing.T) {
		t.Parallel()

		out, err := executeReadFile(t.Context(), env, blobs, json.RawMessage(`{"path":"."}`))
		if err != nil {
			t.Fatalf("read_file root dir err = %v", err)
		}
		got := string(out.Raw)
		for _, want := range []string{"Directory .", "README.md (5 B)", "pkg/", "empty/", "link_readme -> [symlink]"} {
			if !strings.Contains(got, want) {
				t.Errorf("root listing missing %q:\n%s", want, got)
			}
		}
		for _, unwanted := range []string{".git/", "ignored.txt", "build/"} {
			if strings.Contains(got, unwanted) {
				t.Errorf("root listing unexpectedly contains %q:\n%s", unwanted, got)
			}
		}
	})

	t.Run("subdirectory honors nested gitignore and pagination", func(t *testing.T) {
		t.Parallel()

		out, err := executeReadFile(t.Context(), env, blobs, json.RawMessage(`{"path":"pkg","offset_line":2,"limit_lines":2}`))
		if err != nil {
			t.Fatalf("read_file subdir err = %v", err)
		}
		got := string(out.Raw)
		if strings.Contains(got, "gen.go") {
			t.Errorf("subdir listing should exclude nested .gitignore gen.go:\n%s", got)
		}
		if !strings.Contains(got, "2|a.go") || !strings.Contains(got, "3|b.go") || !strings.Contains(got, "next offset_line=4") {
			t.Errorf("unexpected paginated subdir listing:\n%s", got)
		}
	})

	t.Run("symlink directory rejected and empty dir handled", func(t *testing.T) {
		t.Parallel()

		if _, err := executeReadFile(t.Context(), env, blobs, json.RawMessage(`{"path":"link_pkg"}`)); !errors.Is(err, sandbox.ErrSymlinkBlocked) {
			t.Fatalf("symlink dir err = %v, want ErrSymlinkBlocked", err)
		}
		emptyOut, err := executeReadFile(t.Context(), env, blobs, json.RawMessage(`{"path":"empty"}`))
		if err != nil || !strings.Contains(string(emptyOut.Raw), "[empty directory empty]") {
			t.Fatalf("empty dir got (%q, %v)", string(emptyOut.Raw), err)
		}
		if _, err := executeReadFile(t.Context(), env, blobs, json.RawMessage(`{}`)); !errors.Is(err, ErrInvalidArgs) {
			t.Fatalf("empty args err = %v, want ErrInvalidArgs", err)
		}
	})
}

func TestSearchFiles_FilesAndGlobMode(t *testing.T) {
	t.Parallel()

	_, _, _, env := openTestJailEnv(t, map[string]string{
		".gitignore":      "ignored.go\nvendor/\n",
		".git/config":     "[core]\n",
		"main.go":         "package main\n",
		"ignored.go":      "package main\n",
		"vendor/dep.go":   "package dep\n",
		"a/x.go":          "package a\n",
		"a/b/y.go":        "package b\n",
		"a/b/c/z.go":      "package c\n",
		"a/b/notes.txt":   "notes\n",
		"assets/logo.bin": "\x00\x01\x02",
	})

	t.Run("explicit files mode includes binary without reading contents", func(t *testing.T) {
		t.Parallel()

		out, err := executeSearchFiles(t.Context(), env, json.RawMessage(`{"mode":"files"}`))
		if err != nil {
			t.Fatalf("mode=files err = %v", err)
		}
		got := string(out.Raw)
		for _, want := range []string{"main.go", "a/b/c/z.go", "assets/logo.bin"} {
			if !strings.Contains(got, want) {
				t.Errorf("mode=files missing %q:\n%s", want, got)
			}
		}
		for _, unwanted := range []string{"ignored.go", "vendor/dep.go", ".git/config"} {
			if strings.Contains(got, unwanted) {
				t.Errorf("mode=files unexpectedly included %q:\n%s", unwanted, got)
			}
		}
	})

	t.Run("implicit files mode with doublestar glob and path regex", func(t *testing.T) {
		t.Parallel()

		out, err := executeSearchFiles(t.Context(), env, json.RawMessage(`{"glob":"a/**/*.go"}`))
		if err != nil {
			t.Fatalf("doublestar glob err = %v", err)
		}
		got := string(out.Raw)
		for _, want := range []string{"a/x.go", "a/b/y.go", "a/b/c/z.go"} {
			if !strings.Contains(got, want) {
				t.Errorf("doublestar glob missing %q:\n%s", want, got)
			}
		}
		if strings.Contains(got, "main.go") || strings.Contains(got, "notes.txt") {
			t.Errorf("doublestar glob leaked extra files:\n%s", got)
		}

		subOut, err := executeSearchFiles(t.Context(), env, json.RawMessage(`{"path":"a/b"}`))
		if err != nil {
			t.Fatalf("path-only implicit files err = %v", err)
		}
		if !strings.Contains(string(subOut.Raw), "a/b/y.go") || strings.Contains(string(subOut.Raw), "a/x.go") {
			t.Errorf("unexpected path-only listing:\n%s", string(subOut.Raw))
		}

		rxOut, err := executeSearchFiles(t.Context(), env, json.RawMessage(`{"mode":"files","pattern":"^a/.*/z\\.go$"}`))
		if err != nil {
			t.Fatalf("files+pattern err = %v", err)
		}
		if strings.TrimSpace(string(rxOut.Raw)) != "a/b/c/z.go" {
			t.Errorf("files+pattern got %q, want a/b/c/z.go", string(rxOut.Raw))
		}
	})

	t.Run("max_results truncation and validation errors", func(t *testing.T) {
		t.Parallel()

		out, err := executeSearchFiles(t.Context(), env, json.RawMessage(`{"mode":"files","max_results":2}`))
		if err != nil {
			t.Fatalf("max_results err = %v", err)
		}
		if !strings.Contains(string(out.Raw), "truncated at 2 files") {
			t.Errorf("expected truncation footer, got:\n%s", string(out.Raw))
		}

		for _, raw := range []string{
			`{}`,
			`{"mode":"content"}`,
			`{"mode":"bogus","pattern":"x"}`,
			`{"mode":"files","glob":"[invalid"}`,
		} {
			if _, err := executeSearchFiles(t.Context(), env, json.RawMessage(raw)); !errors.Is(err, ErrInvalidArgs) {
				t.Errorf("args %s err = %v, want ErrInvalidArgs", raw, err)
			}
		}
	})
}

func TestEditFile_MultiHunkAndExpectedSHA256(t *testing.T) {
	t.Parallel()

	orig := "alpha\nbeta\ngamma\nbeta\ndelta\n"
	sum := sha256.Sum256([]byte(orig))
	origSHA := hex.EncodeToString(sum[:])

	wsDir, jail, blobs, env := openTestJailEnv(t, map[string]string{
		"sample.txt": orig,
	})

	t.Run("atomic multi-hunk modify and undo", func(t *testing.T) {
		t.Parallel()

		_, j, b, e := openTestJailEnv(t, map[string]string{"sample.txt": orig})
		args := json.RawMessage(`{
			"path":"sample.txt",
			"expected_sha256":"` + origSHA + `",
			"edits":[
				{"target":"alpha","replacement":"ALPHA"},
				{"target":"beta","replacement":"BETA","replace_all":true},
				{"target":"delta","replacement":"DELTA"}
			]
		}`)
		out, err := executeEditFile(t.Context(), e, b, args)
		if err != nil {
			t.Fatalf("multi-hunk edit err = %v", err)
		}
		if out.Edit == nil || !strings.Contains(out.Edit.UnifiedDiff, "-alpha") || !strings.Contains(out.Edit.UnifiedDiff, "+DELTA") {
			t.Fatalf("unexpected diff: %+v", out.Edit)
		}
		got, err := os.ReadFile(filepath.Join(e.WorkspaceRoot, "sample.txt"))
		if err != nil {
			t.Fatalf("read modified: %v", err)
		}
		want := "ALPHA\nBETA\ngamma\nBETA\nDELTA\n"
		if string(got) != want {
			t.Fatalf("modified = %q, want %q", string(got), want)
		}

		p := out.Edit.Path
		act := out.Edit.Action
		beforeID := out.Edit.BeforeBlobID
		afterID := out.Edit.AfterBlobID
		run := store.ToolRun{
			ID:           "run-multi",
			ToolName:     "edit_file",
			Status:       store.ToolRunSucceeded,
			EditedPath:   &p,
			EditAction:   &act,
			BeforeBlobID: &beforeID,
			AfterBlobID:  &afterID,
		}
		if _, err := UndoEdit(t.Context(), j, b, run, false); err != nil {
			t.Fatalf("UndoEdit multi-hunk: %v", err)
		}
		restored, _ := os.ReadFile(filepath.Join(e.WorkspaceRoot, "sample.txt"))
		if string(restored) != orig {
			t.Fatalf("restored = %q, want %q", string(restored), orig)
		}
	})

	t.Run("partial failure and overlapping hunks leave disk untouched", func(t *testing.T) {
		t.Parallel()

		badCalls := []string{
			`{"path":"sample.txt","edits":[{"target":"alpha","replacement":"A"},{"target":"missing","replacement":"M"}]}`,
			`{"path":"sample.txt","edits":[{"target":"alpha\nbeta","replacement":"X"},{"target":"beta\ngamma","replacement":"Y"}]}`,
			`{"path":"sample.txt","target":"alpha","edits":[{"target":"delta","replacement":"D"}]}`,
			`{"path":"sample.txt","action":"create","edits":[{"target":"a","replacement":"b"}]}`,
			`{"path":"sample.txt","action":"delete","edits":[{"target":"a","replacement":"b"}]}`,
			`{"path":"sample.txt","target":"alpha","replacement":"A","expected_sha256":"not-a-sha"}`,
		}
		for _, raw := range badCalls {
			if _, err := executeEditFile(t.Context(), env, blobs, json.RawMessage(raw)); !errors.Is(err, ErrInvalidArgs) {
				t.Errorf("call %s err = %v, want ErrInvalidArgs", raw, err)
			}
		}

		// Mismatched expected_sha256 returns ErrUndoDrift without touching disk.
		wrongSHA := strings.Repeat("0", 64)
		var driftErr *UndoDriftError
		if _, err := executeEditFile(t.Context(), env, blobs, json.RawMessage(`{"path":"sample.txt","target":"alpha","replacement":"A","expected_sha256":"`+wrongSHA+`"}`)); !errors.As(err, &driftErr) || !errors.Is(err, ErrUndoDrift) {
			t.Fatalf("expected_sha256 mismatch err = %v, want ErrUndoDrift", err)
		}
		if _, err := executeEditFile(t.Context(), env, blobs, json.RawMessage(`{"path":"sample.txt","action":"delete","expected_sha256":"`+wrongSHA+`"}`)); !errors.As(err, &driftErr) || !errors.Is(err, ErrUndoDrift) {
			t.Fatalf("delete expected_sha256 mismatch err = %v, want ErrUndoDrift", err)
		}

		disk, err := os.ReadFile(filepath.Join(wsDir, "sample.txt"))
		if err != nil || string(disk) != orig {
			t.Fatalf("sample.txt mutated unexpectedly: (%q, %v)", string(disk), err)
		}
		_ = jail
	})
}
