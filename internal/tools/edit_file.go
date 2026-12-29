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
	"path/filepath"
	"sort"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

const maxEditableFileBytes = 8 * 1024 * 1024

type editHunk struct {
	Target      string `json:"target"`
	Replacement string `json:"replacement"`
	OldText     string `json:"old_text"`
	NewText     string `json:"new_text"`
	ReplaceAll  bool   `json:"replace_all"`
}

type editFileArgs struct {
	Path           string     `json:"path"`
	Action         string     `json:"action"` // "modify" (default), "create", "delete"
	Target         string     `json:"target"`
	Replacement    string     `json:"replacement"`
	OldText        string     `json:"old_text"`
	NewText        string     `json:"new_text"`
	ReplaceAll     bool       `json:"replace_all"`
	Edits          []editHunk `json:"edits"`
	ExpectedSHA256 string     `json:"expected_sha256"`
}

func normalizeEditFileAliases(args *editFileArgs) {
	if args.Target == "" && args.OldText != "" {
		args.Target = args.OldText
	}
	if args.Replacement == "" && args.NewText != "" {
		args.Replacement = args.NewText
	}
	for i := range args.Edits {
		if args.Edits[i].Target == "" && args.Edits[i].OldText != "" {
			args.Edits[i].Target = args.Edits[i].OldText
		}
		if args.Edits[i].Replacement == "" && args.Edits[i].NewText != "" {
			args.Edits[i].Replacement = args.Edits[i].NewText
		}
	}
}

func executeEditFile(ctx context.Context, env ExecEnv, blobs BlobStore, rawArgs json.RawMessage) (Output, error) {
	if err := ctx.Err(); err != nil {
		return Output{}, err
	}
	var args editFileArgs
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return Output{}, err
	}
	normalizeEditFileAliases(&args)
	if args.Path == "" {
		return Output{}, fmt.Errorf("%w: edit_file requires path", ErrInvalidArgs)
	}
	if env.Jail == nil {
		return Output{}, ErrNoWorkspace
	}
	target, err := resolveEditTarget(env.Jail, args.Path)
	if err != nil {
		return Output{}, err
	}
	args.Path = target.RelPath

	action := store.EditAction(args.Action)
	if action == "" {
		action = store.EditActionModify
	}

	root := target.Root
	switch action {
	case store.EditActionCreate:
		return applyCreate(ctx, root, blobs, args, target)
	case store.EditActionModify:
		return applyModify(ctx, root, blobs, args, target)
	case store.EditActionDelete:
		return applyDelete(ctx, root, blobs, args, target)
	default:
		return Output{}, fmt.Errorf("%w: unknown edit_file action %q", ErrInvalidArgs, args.Action)
	}
}

func resolveEditTarget(jail *sandbox.WorkspaceJail, rawPath string) (sandbox.ResolvedTarget, error) {
	target, err := jail.Resolve(rawPath, true)
	if err != nil {
		if jail.WorkspaceRoot() == nil && errors.Is(err, sandbox.ErrPathEscaped) {
			if sc, _, _ := config.ClassifyVirtualPath(rawPath); sc == config.VirtualNone && !filepath.IsAbs(rawPath) {
				return sandbox.ResolvedTarget{}, ErrNoWorkspace
			}
		}
		return sandbox.ResolvedTarget{}, err
	}
	return target, nil
}

// editTargetVirtualScope maps a sandbox TargetScope onto config.VirtualScope.
func editTargetVirtualScope(scope sandbox.TargetScope) config.VirtualScope {
	switch scope {
	case sandbox.TargetArtifacts:
		return config.VirtualArtifacts
	case sandbox.TargetScratch:
		return config.VirtualScratch
	default:
		return config.VirtualNone
	}
}

// editDisplayPath is the path recorded in tool_runs.edited_path and shown in diffs:
// virtual @artifacts/@scratch prefixes for conversation dirs, relative for workspace/attached-root
// targets (undo resolves them through the jail), and canonical absolute for external Host Mode targets.
func editDisplayPath(target sandbox.ResolvedTarget) string {
	if vScope := editTargetVirtualScope(target.Scope); vScope != config.VirtualNone {
		return config.FormatVirtualDisplayPath(vScope, target.RelPath)
	}
	if !target.External {
		return target.RelPath
	}
	return target.Canonical
}

func applyCreate(ctx context.Context, root *os.Root, blobs BlobStore, args editFileArgs, target sandbox.ResolvedTarget) (Output, error) {
	if len(args.Edits) > 0 {
		return Output{}, fmt.Errorf("%w: edit_file create does not accept edits[]", ErrInvalidArgs)
	}
	if args.ExpectedSHA256 != "" {
		return Output{}, fmt.Errorf("%w: edit_file create does not accept expected_sha256", ErrInvalidArgs)
	}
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
	if len(newBytes) > maxEditableFileBytes {
		return Output{}, fmt.Errorf("%w: %q exceeds %d-byte edit limit", ErrInvalidArgs, clean, maxEditableFileBytes)
	}
	if err := atomicWriteInRoot(root, clean, newBytes, 0o644); err != nil {
		return Output{}, err
	}

	afterID, err := putEditBlob(ctx, blobs, store.BlobPurposeEditAfter, editDisplayPath(target), newBytes)
	if err != nil {
		return Output{}, err
	}
	diff, stats := buildUnifiedDiff(clean, "", args.Replacement)
	summary := fmt.Sprintf("Created %s (%d bytes, +%d lines).\n", editDisplayPath(target), len(newBytes), stats.added)
	return Output{
		Raw: []byte(summary),
		Edit: &EditMeta{
			Path:         editDisplayPath(target),
			Scope:        editTargetVirtualScope(target.Scope),
			Action:       store.EditActionCreate,
			BeforeBlobID: "", // NULL in SQLite for create (Spec 02 §5.1).
			AfterBlobID:  afterID,
			UnifiedDiff:  diff,
		},
	}, nil
}

func applyModify(ctx context.Context, root *os.Root, blobs BlobStore, args editFileArgs, target sandbox.ResolvedTarget) (Output, error) {
	clean, err := sandbox.VerifyNoSymlinkComponents(root, args.Path, false)
	if err != nil {
		return Output{}, err
	}
	hunks, err := resolveModifyHunks(args)
	if err != nil {
		return Output{}, err
	}

	oldBytes, perm, err := readRegularFileInRoot(root, clean)
	if err != nil {
		return Output{}, err
	}
	if looksBinary(oldBytes) {
		return Output{}, fmt.Errorf("%w: refusing to text-edit binary file %q", ErrBinaryFile, clean)
	}
	if err := verifyExpectedSHA256(clean, args.ExpectedSHA256, oldBytes); err != nil {
		return Output{}, err
	}

	oldText := string(oldBytes)
	newText, err := applyModifyHunks(clean, oldText, hunks)
	if err != nil {
		return Output{}, err
	}
	newBytes := []byte(newText)

	beforeID, err := putEditBlob(ctx, blobs, store.BlobPurposeEditBefore, editDisplayPath(target), oldBytes)
	if err != nil {
		return Output{}, err
	}
	if err := atomicWriteInRoot(root, clean, newBytes, perm); err != nil {
		return Output{}, err
	}
	afterID, err := putEditBlob(ctx, blobs, store.BlobPurposeEditAfter, editDisplayPath(target), newBytes)
	if err != nil {
		return Output{}, err
	}

	diff, stats := buildUnifiedDiff(clean, oldText, newText)
	summary := fmt.Sprintf("Edited %s (+%d -%d lines, %d -> %d bytes).\n", editDisplayPath(target), stats.added, stats.removed, len(oldBytes), len(newBytes))
	return Output{
		Raw: []byte(summary),
		Edit: &EditMeta{
			Path:         editDisplayPath(target),
			Scope:        editTargetVirtualScope(target.Scope),
			Action:       store.EditActionModify,
			BeforeBlobID: beforeID,
			AfterBlobID:  afterID,
			UnifiedDiff:  diff,
		},
	}, nil
}

type editSpan struct {
	start       int
	end         int
	replacement string
}

func resolveModifyHunks(args editFileArgs) ([]editHunk, error) {
	if len(args.Edits) > 0 {
		if args.Target != "" || args.Replacement != "" || args.ReplaceAll {
			return nil, fmt.Errorf("%w: edit_file modify cannot mix top-level target/replacement with edits[]", ErrInvalidArgs)
		}
		for i, h := range args.Edits {
			if h.Target == "" {
				return nil, fmt.Errorf("%w: edit_file edits[%d] requires non-empty target", ErrInvalidArgs, i)
			}
		}
		return args.Edits, nil
	}
	if args.Target == "" {
		return nil, fmt.Errorf("%w: edit_file modify requires non-empty target or edits", ErrInvalidArgs)
	}
	return []editHunk{{Target: args.Target, Replacement: args.Replacement, ReplaceAll: args.ReplaceAll}}, nil
}

func verifyExpectedSHA256(clean, expected string, actualBytes []byte) error {
	if expected == "" {
		return nil
	}
	norm := strings.ToLower(strings.TrimSpace(expected))
	if !store.ValidateSHA256(norm) {
		return fmt.Errorf("%w: invalid expected_sha256 %q", ErrInvalidArgs, expected)
	}
	sum := sha256.Sum256(actualBytes)
	actual := hex.EncodeToString(sum[:])
	if actual != norm {
		return &UndoDriftError{
			RelPath:        clean,
			ExpectedSHA256: norm,
			ActualSHA256:   actual,
		}
	}
	return nil
}

func applyModifyHunks(clean, oldText string, hunks []editHunk) (string, error) {
	multi := len(hunks) > 1
	var spans []editSpan
	var errs []string
	for i, h := range hunks {
		matched, errMsg := collectHunkSpans(clean, oldText, i, multi, h)
		if errMsg != "" {
			errs = append(errs, errMsg)
			continue
		}
		spans = append(spans, matched...)
	}
	if len(errs) > 0 {
		return "", fmt.Errorf("%w: %s", ErrInvalidArgs, strings.Join(errs, "; "))
	}

	sort.Slice(spans, func(i, j int) bool {
		if spans[i].start != spans[j].start {
			return spans[i].start < spans[j].start
		}
		return spans[i].end < spans[j].end
	})
	for i := 1; i < len(spans); i++ {
		if spans[i].start < spans[i-1].end {
			return "", fmt.Errorf("%w: overlapping edit hunks in %q", ErrInvalidArgs, clean)
		}
	}

	var sb strings.Builder
	cursor := 0
	for _, sp := range spans {
		sb.WriteString(oldText[cursor:sp.start])
		sb.WriteString(sp.replacement)
		cursor = sp.end
	}
	sb.WriteString(oldText[cursor:])
	return sb.String(), nil
}

func collectHunkSpans(clean, oldText string, idx int, multi bool, h editHunk) ([]editSpan, string) {
	prefix := ""
	if multi {
		prefix = fmt.Sprintf("hunk %d: ", idx+1)
	}
	positions := findAllTargetOffsets(oldText, h.Target)
	if len(positions) == 0 {
		return nil, fmt.Sprintf("%starget text not found in %q", prefix, clean)
	}
	if len(positions) > 1 && !h.ReplaceAll {
		return nil, fmt.Sprintf("%starget text matched %d times in %q; provide more context or set replace_all=true", prefix, len(positions), clean)
	}
	if !h.ReplaceAll {
		positions = positions[:1]
	}
	out := make([]editSpan, len(positions))
	for i, start := range positions {
		out[i] = editSpan{start: start, end: start + len(h.Target), replacement: h.Replacement}
	}
	return out, ""
}

func findAllTargetOffsets(haystack, needle string) []int {
	var offsets []int
	from := 0
	for {
		idx := strings.Index(haystack[from:], needle)
		if idx < 0 {
			return offsets
		}
		start := from + idx
		offsets = append(offsets, start)
		from = start + len(needle)
	}
}

func applyDelete(ctx context.Context, root *os.Root, blobs BlobStore, args editFileArgs, target sandbox.ResolvedTarget) (Output, error) {
	if len(args.Edits) > 0 {
		return Output{}, fmt.Errorf("%w: edit_file delete does not accept edits[]", ErrInvalidArgs)
	}
	clean, err := sandbox.VerifyNoSymlinkComponents(root, args.Path, false)
	if err != nil {
		return Output{}, err
	}
	oldBytes, _, err := readRegularFileInRoot(root, clean)
	if err != nil {
		return Output{}, err
	}
	if err := verifyExpectedSHA256(clean, args.ExpectedSHA256, oldBytes); err != nil {
		return Output{}, err
	}

	beforeID, err := putEditBlob(ctx, blobs, store.BlobPurposeEditBefore, editDisplayPath(target), oldBytes)
	if err != nil {
		return Output{}, err
	}
	if err := root.Remove(clean); err != nil {
		return Output{}, fmt.Errorf("edit_file delete %q: %w", clean, err)
	}

	diff, stats := buildUnifiedDiff(clean, string(oldBytes), "")
	summary := fmt.Sprintf("Deleted %s (%d bytes, -%d lines).\n", editDisplayPath(target), len(oldBytes), stats.removed)
	return Output{
		Raw: []byte(summary),
		Edit: &EditMeta{
			Path:         editDisplayPath(target),
			Scope:        editTargetVirtualScope(target.Scope),
			Action:       store.EditActionDelete,
			BeforeBlobID: beforeID,
			AfterBlobID:  "", // NULL in SQLite for delete (Spec 02 §5.1).
			UnifiedDiff:  diff,
		},
	}, nil
}

// UndoEdit verifies SHA-256 drift inside os.OpenRoot and restores or deletes the edited file.
// Workspace edits are recorded as jail-relative paths; Host Mode and attached-root
// edits are recorded as canonical absolute paths and undo through a validated parent root.
func UndoEdit(ctx context.Context, jail *sandbox.WorkspaceJail, blobs BlobStore, run store.ToolRun, force bool) (UndoResult, error) {
	if err := ctx.Err(); err != nil {
		return UndoResult{}, err
	}
	editedPath, action, err := validateUndoPreconditions(jail, run)
	if err != nil {
		return UndoResult{}, err
	}

	root, clean, displayPath, err := undoTargetRoot(jail, editedPath)
	if err != nil {
		return UndoResult{}, err
	}
	actualSHA, exists, err := currentFileSHA256(root, clean)
	if err != nil {
		return UndoResult{}, err
	}
	if !force {
		if err := checkUndoDrift(displayPath, action, run.AfterBlobID, actualSHA, exists); err != nil {
			return UndoResult{}, err
		}
	}
	return applyUndoAction(ctx, root, blobs, run, clean, action, exists, force)
}

// undoTargetRoot resolves a recorded edit path back onto a confined *os.Root.
func undoTargetRoot(jail *sandbox.WorkspaceJail, editedPath string) (*os.Root, string, string, error) {
	if vScope, _, vErr := config.ClassifyVirtualPath(editedPath); vErr != nil {
		return nil, "", "", vErr
	} else if vScope != config.VirtualNone {
		target, err := jail.Resolve(editedPath, true)
		if err != nil {
			return nil, "", "", err
		}
		clean, err := sandbox.VerifyNoSymlinkComponents(target.Root, target.RelPath, true)
		if err != nil {
			return nil, "", "", err
		}
		return target.Root, clean, config.FormatVirtualDisplayPath(vScope, clean), nil
	}
	if filepath.IsAbs(editedPath) {
		root, parentCanon, rel, err := sandbox.OpenExternalTargetRoot(editedPath, true)
		if err != nil {
			return nil, "", "", err
		}
		clean, err := sandbox.VerifyNoSymlinkComponents(root, rel, true)
		if err != nil {
			_ = root.Close()
			return nil, "", "", err
		}
		return root, clean, filepath.Join(parentCanon, filepath.FromSlash(clean)), nil
	}

	root := jail.WorkspaceRoot()
	clean, err := sandbox.VerifyNoSymlinkComponents(root, editedPath, true)
	if err != nil {
		return nil, "", "", err
	}
	return root, clean, clean, nil
}

func validateUndoPreconditions(jail *sandbox.WorkspaceJail, run store.ToolRun) (string, store.EditAction, error) {
	if run.ToolName != "edit_file" {
		return "", "", fmt.Errorf("%w: %s filesystem changes cannot be undone automatically", ErrUndoInvalid, run.ToolName)
	}
	if run.Status != store.ToolRunSucceeded || run.UndoneAt != nil || run.EditedPath == nil || run.EditAction == nil {
		return "", "", fmt.Errorf("%w: tool run is not an active succeeded edit", ErrUndoInvalid)
	}
	if jail == nil {
		return "", "", ErrNoWorkspace
	}
	vScope, _, _ := config.ClassifyVirtualPath(*run.EditedPath)
	if vScope == config.VirtualNone && jail.WorkspaceRoot() == nil {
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
