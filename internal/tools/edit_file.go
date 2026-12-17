package tools

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

const maxEditableFileBytes = 8 * 1024 * 1024

type editFileArgs struct {
	Path        string `json:"path"`
	Action      string `json:"action"` // "modify" (default), "create", "delete"
	Target      string `json:"target"`
	Replacement string `json:"replacement"`
	ReplaceAll  bool   `json:"replace_all"`
}

func executeEditFile(ctx context.Context, env ExecEnv, blobs BlobStore, rawArgs json.RawMessage) (Output, error) {
	if err := ctx.Err(); err != nil {
		return Output{}, err
	}
	var args editFileArgs
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return Output{}, err
	}
	if args.Path == "" {
		return Output{}, fmt.Errorf("%w: edit_file requires path", ErrInvalidArgs)
	}
	if env.Jail == nil || env.Jail.WorkspaceRoot() == nil {
		return Output{}, ErrNoWorkspace
	}

	action := store.EditAction(args.Action)
	if action == "" {
		action = store.EditActionModify
	}

	root := env.Jail.WorkspaceRoot()
	switch action {
	case store.EditActionCreate:
		return applyCreate(ctx, root, blobs, args)
	case store.EditActionModify:
		return applyModify(ctx, root, blobs, args)
	case store.EditActionDelete:
		return applyDelete(ctx, root, blobs, args)
	default:
		return Output{}, fmt.Errorf("%w: unknown edit_file action %q", ErrInvalidArgs, args.Action)
	}
}

func applyCreate(ctx context.Context, root *os.Root, blobs BlobStore, args editFileArgs) (Output, error) {
	clean, err := ensureParentDirsNoSymlinks(root, args.Path)
	if err != nil {
		return Output{}, err
	}
	if _, err := root.Lstat(clean); err == nil {
		return Output{}, fmt.Errorf("%w: cannot create %q because it already exists", ErrInvalidArgs, clean)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return Output{}, fmt.Errorf("edit_file stat %q: %w", clean, err)
	}
	if args.Replacement == "" && args.Target != "" {
		return Output{}, fmt.Errorf("%w: edit_file create requires 'replacement' for file contents (got non-empty 'target')", ErrInvalidArgs)
	}

	newBytes := []byte(args.Replacement)
	if err := atomicWriteInRoot(root, clean, newBytes, 0o644); err != nil {
		return Output{}, err
	}

	afterID, err := putEditBlob(ctx, blobs, store.BlobPurposeEditAfter, clean, newBytes)
	if err != nil {
		return Output{}, err
	}
	diff := UnifiedDiff(clean, "", args.Replacement)
	summary := fmt.Sprintf("Created %s (%d bytes).\n", clean, len(newBytes))
	return Output{
		Raw: []byte(summary),
		Edit: &EditMeta{
			Path:         clean,
			Action:       store.EditActionCreate,
			BeforeBlobID: "", // NULL in SQLite for create (Spec 02 §5.1).
			AfterBlobID:  afterID,
			UnifiedDiff:  diff,
		},
	}, nil
}

func applyModify(ctx context.Context, root *os.Root, blobs BlobStore, args editFileArgs) (Output, error) {
	clean, err := sandbox.VerifyNoSymlinkComponents(root, args.Path, false)
	if err != nil {
		return Output{}, err
	}
	if args.Target == "" {
		return Output{}, fmt.Errorf("%w: edit_file modify requires non-empty target", ErrInvalidArgs)
	}

	oldBytes, perm, err := readRegularFileInRoot(root, clean)
	if err != nil {
		return Output{}, err
	}
	if looksBinary(oldBytes) {
		return Output{}, fmt.Errorf("%w: refusing to text-edit binary file %q", ErrBinaryFile, clean)
	}

	oldText := string(oldBytes)
	count := strings.Count(oldText, args.Target)
	if count == 0 {
		return Output{}, fmt.Errorf("%w: target text not found in %q", ErrInvalidArgs, clean)
	}
	if count > 1 && !args.ReplaceAll {
		return Output{}, fmt.Errorf("%w: target text matched %d times in %q; provide more context or set replace_all=true", ErrInvalidArgs, count, clean)
	}

	var newText string
	if args.ReplaceAll {
		newText = strings.ReplaceAll(oldText, args.Target, args.Replacement)
	} else {
		newText = strings.Replace(oldText, args.Target, args.Replacement, 1)
	}
	newBytes := []byte(newText)

	beforeID, err := putEditBlob(ctx, blobs, store.BlobPurposeEditBefore, clean, oldBytes)
	if err != nil {
		return Output{}, err
	}
	if err := atomicWriteInRoot(root, clean, newBytes, perm); err != nil {
		return Output{}, err
	}
	afterID, err := putEditBlob(ctx, blobs, store.BlobPurposeEditAfter, clean, newBytes)
	if err != nil {
		return Output{}, err
	}

	diff := UnifiedDiff(clean, oldText, newText)
	summary := fmt.Sprintf("Edited %s (%d -> %d bytes).\n", clean, len(oldBytes), len(newBytes))
	return Output{
		Raw: []byte(summary),
		Edit: &EditMeta{
			Path:         clean,
			Action:       store.EditActionModify,
			BeforeBlobID: beforeID,
			AfterBlobID:  afterID,
			UnifiedDiff:  diff,
		},
	}, nil
}

func applyDelete(ctx context.Context, root *os.Root, blobs BlobStore, args editFileArgs) (Output, error) {
	clean, err := sandbox.VerifyNoSymlinkComponents(root, args.Path, false)
	if err != nil {
		return Output{}, err
	}
	oldBytes, _, err := readRegularFileInRoot(root, clean)
	if err != nil {
		return Output{}, err
	}

	beforeID, err := putEditBlob(ctx, blobs, store.BlobPurposeEditBefore, clean, oldBytes)
	if err != nil {
		return Output{}, err
	}
	if err := root.Remove(clean); err != nil {
		return Output{}, fmt.Errorf("edit_file delete %q: %w", clean, err)
	}

	diff := UnifiedDiff(clean, string(oldBytes), "")
	summary := fmt.Sprintf("Deleted %s (%d bytes).\n", clean, len(oldBytes))
	return Output{
		Raw: []byte(summary),
		Edit: &EditMeta{
			Path:         clean,
			Action:       store.EditActionDelete,
			BeforeBlobID: beforeID,
			AfterBlobID:  "", // NULL in SQLite for delete (Spec 02 §5.1).
			UnifiedDiff:  diff,
		},
	}, nil
}

// UndoEdit verifies SHA-256 drift inside os.OpenRoot and restores or deletes the edited file.
func UndoEdit(ctx context.Context, jail *sandbox.WorkspaceJail, blobs BlobStore, run store.ToolRun, force bool) (UndoResult, error) {
	if err := ctx.Err(); err != nil {
		return UndoResult{}, err
	}
	relPath, action, err := validateUndoPreconditions(jail, run)
	if err != nil {
		return UndoResult{}, err
	}

	root := jail.WorkspaceRoot()
	clean, err := sandbox.VerifyNoSymlinkComponents(root, relPath, true)
	if err != nil {
		return UndoResult{}, err
	}
	actualSHA, exists, err := currentFileSHA256(root, clean)
	if err != nil {
		return UndoResult{}, err
	}
	if !force {
		if err := checkUndoDrift(clean, action, run.AfterBlobID, actualSHA, exists); err != nil {
			return UndoResult{}, err
		}
	}
	return applyUndoAction(ctx, root, blobs, run, clean, action, exists, force)
}

func validateUndoPreconditions(jail *sandbox.WorkspaceJail, run store.ToolRun) (string, store.EditAction, error) {
	if run.ToolName != "edit_file" {
		return "", "", fmt.Errorf("%w: %s filesystem changes cannot be undone automatically", ErrUndoInvalid, run.ToolName)
	}
	if run.Status != store.ToolRunSucceeded || run.UndoneAt != nil || run.EditedPath == nil || run.EditAction == nil {
		return "", "", fmt.Errorf("%w: tool run is not an active succeeded edit", ErrUndoInvalid)
	}
	if jail == nil || jail.WorkspaceRoot() == nil {
		return "", "", ErrNoWorkspace
	}
	return *run.EditedPath, *run.EditAction, nil
}

func applyUndoAction(
	ctx context.Context,
	root *os.Root,
	blobs BlobStore,
	run store.ToolRun,
	clean string,
	action store.EditAction,
	exists, force bool,
) (UndoResult, error) {
	switch action {
	case store.EditActionCreate:
		if exists {
			if err := root.Remove(clean); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return UndoResult{}, fmt.Errorf("undo create %q: %w", clean, err)
			}
		}
		return UndoResult{ToolRunID: run.ID, RelPath: clean, EditAction: action, Forced: force}, nil

	case store.EditActionModify, store.EditActionDelete:
		if run.BeforeBlobID == nil || *run.BeforeBlobID == "" {
			return UndoResult{}, fmt.Errorf("%w: missing before_blob_id for undo", ErrUndoInvalid)
		}
		if blobs == nil {
			return UndoResult{}, errors.New("undo: blob store unavailable")
		}
		_, beforeBytes, err := blobs.GetBlob(ctx, *run.BeforeBlobID)
		if err != nil {
			return UndoResult{}, fmt.Errorf("undo: load before blob: %w", err)
		}
		if _, err := ensureParentDirsNoSymlinks(root, clean); err != nil {
			return UndoResult{}, err
		}
		if err := atomicWriteInRoot(root, clean, beforeBytes, 0o644); err != nil {
			return UndoResult{}, err
		}
		return UndoResult{
			ToolRunID:      run.ID,
			RelPath:        clean,
			EditAction:     action,
			RestoredBlobID: *run.BeforeBlobID,
			Forced:         force,
		}, nil

	default:
		return UndoResult{}, fmt.Errorf("%w: unsupported edit action %q", ErrUndoInvalid, action)
	}
}

func checkUndoDrift(clean string, action store.EditAction, afterBlobID *string, actualSHA string, exists bool) error {
	switch action {
	case store.EditActionCreate, store.EditActionModify:
		expected := ""
		if afterBlobID != nil {
			expected = *afterBlobID
		}
		if !exists || actualSHA != expected {
			return &UndoDriftError{
				RelPath:        clean,
				ExpectedSHA256: expected,
				ActualSHA256:   actualSHA,
			}
		}
	case store.EditActionDelete:
		if exists {
			return &UndoDriftError{
				RelPath:        clean,
				ExpectedSHA256: "",
				ActualSHA256:   actualSHA,
			}
		}
	}
	return nil
}

func currentFileSHA256(root *os.Root, clean string) (string, bool, error) {
	info, err := root.Lstat(clean)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", false, nil
		}
		return "", false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", true, fmt.Errorf("%w: %q became a symlink", sandbox.ErrSymlinkBlocked, clean)
	}
	if !info.Mode().IsRegular() {
		return "", true, fmt.Errorf("%w: %q is not a regular file", ErrInvalidArgs, clean)
	}
	f, err := root.Open(clean)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = f.Close() }()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", false, err
	}
	return hex.EncodeToString(h.Sum(nil)), true, nil
}

func ensureParentDirsNoSymlinks(root *os.Root, rawPath string) (string, error) {
	clean, err := sandbox.CleanRelPath(rawPath)
	if err != nil {
		return "", err
	}
	parts := strings.Split(clean, "/")
	cur := ""
	for i := range len(parts) - 1 {
		if cur == "" {
			cur = parts[i]
		} else {
			cur += "/" + parts[i]
		}
		info, statErr := root.Lstat(cur)
		if statErr != nil {
			if errors.Is(statErr, fs.ErrNotExist) {
				if mkErr := root.Mkdir(cur, 0o755); mkErr != nil {
					return "", fmt.Errorf("edit_file mkdir %q: %w", cur, mkErr)
				}
				continue
			}
			return "", statErr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%w: symlink ancestor %q is not permitted", sandbox.ErrSymlinkBlocked, cur)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("%w: ancestor %q is not a directory", sandbox.ErrPathEscaped, cur)
		}
	}
	if info, err := root.Lstat(clean); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: target %q is a symlink", sandbox.ErrSymlinkBlocked, clean)
	}
	return clean, nil
}

func readRegularFileInRoot(root *os.Root, clean string) ([]byte, os.FileMode, error) {
	info, err := root.Lstat(clean)
	if err != nil {
		return nil, 0, fmt.Errorf("edit_file stat %q: %w", clean, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, 0, fmt.Errorf("%w: %q is a symlink", sandbox.ErrSymlinkBlocked, clean)
	}
	if !info.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("%w: %q is not a regular file", ErrInvalidArgs, clean)
	}
	if info.Size() > maxEditableFileBytes {
		return nil, 0, fmt.Errorf("%w: %q exceeds %d-byte edit limit", ErrInvalidArgs, clean, maxEditableFileBytes)
	}
	f, err := root.Open(clean)
	if err != nil {
		return nil, 0, fmt.Errorf("edit_file open %q: %w", clean, err)
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, maxEditableFileBytes+1))
	if err != nil {
		return nil, 0, fmt.Errorf("edit_file read %q: %w", clean, err)
	}
	if len(data) > maxEditableFileBytes {
		return nil, 0, fmt.Errorf("%w: %q exceeds %d-byte edit limit", ErrInvalidArgs, clean, maxEditableFileBytes)
	}
	return data, info.Mode().Perm(), nil
}

func atomicWriteInRoot(root *os.Root, clean string, data []byte, perm os.FileMode) error {
	if perm == 0 {
		perm = 0o644
	}
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return fmt.Errorf("edit_file random temp name: %w", err)
	}
	dir := path.Dir(clean)
	base := path.Base(clean)
	tmpName := fmt.Sprintf(".%s.qwg-tmp.%s", base, hex.EncodeToString(rnd[:]))
	tmpRel := tmpName
	if dir != "." && dir != "" {
		tmpRel = path.Join(dir, tmpName)
	}

	f, err := root.OpenFile(tmpRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return fmt.Errorf("edit_file open temp %q: %w", tmpRel, err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = root.Remove(tmpRel)
		}
	}()

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("edit_file write temp %q: %w", tmpRel, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("edit_file sync temp %q: %w", tmpRel, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("edit_file close temp %q: %w", tmpRel, err)
	}
	if err := root.Rename(tmpRel, clean); err != nil {
		return fmt.Errorf("edit_file rename %q -> %q: %w", tmpRel, clean, err)
	}
	cleanup = false
	return nil
}

func putEditBlob(ctx context.Context, blobs BlobStore, purpose store.BlobPurpose, name string, data []byte) (string, error) {
	if blobs == nil {
		sum := sha256.Sum256(data)
		return hex.EncodeToString(sum[:]), nil
	}
	b, err := blobs.PutBlob(ctx, purpose, "text/plain; charset=utf-8", path.Base(name), data)
	if err != nil {
		return "", fmt.Errorf("edit_file store %s blob: %w", purpose, err)
	}
	return b.SHA256, nil
}
