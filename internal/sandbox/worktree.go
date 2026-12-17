package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

const (
	worktreeDirName       = "qwg-worktrees"
	worktreeMetaSuffix    = ".meta.json"
	maxWorktreeDiffBytes  = 64 * 1024
	maxManifestHashBytes  = 32 * 1024 * 1024
	defaultMergedFilePerm = 0o644
)

// ErrWorktreeConflict reports a parent workspace conflict blocking non-forced worktree merge.
var ErrWorktreeConflict = errors.New("sandbox: worktree merge conflict")

// WorktreeConflictError lists relative paths in the parent workspace whose contents diverged from base.
type WorktreeConflictError struct {
	Conflicts []string
}

func (e *WorktreeConflictError) Error() string {
	return fmt.Sprintf("%s: parent workspace modified %d conflicting path(s): %s",
		ErrWorktreeConflict.Error(), len(e.Conflicts), strings.Join(e.Conflicts, ", "))
}

func (e *WorktreeConflictError) Unwrap() error { return ErrWorktreeConflict }

// WorkspaceFileChange describes a single file mutation inside an isolated worktree.
type WorkspaceFileChange struct {
	RelPath    string
	Action     string // "create" | "modify" | "delete"
	BaseSHA256 string
	NewSHA256  string
	Mode       fs.FileMode
	BaseBytes  []byte
	NewBytes   []byte
}

// WorkspaceDiff summarizes all file changes recorded in an isolated worktree relative to its base snapshot.
type WorkspaceDiff struct {
	Created  []string
	Modified []string
	Deleted  []string
	Changes  []WorkspaceFileChange
}

// HasChanges reports whether the diff contains any created, modified, or deleted files.
func (d WorkspaceDiff) HasChanges() bool {
	return len(d.Created) > 0 || len(d.Modified) > 0 || len(d.Deleted) > 0
}

// ChangedFiles returns a sorted combined list of created, modified, and deleted relative paths.
func (d WorkspaceDiff) ChangedFiles() []string {
	out := make([]string, 0, len(d.Changes))
	for _, ch := range d.Changes {
		out = append(out, ch.RelPath)
	}
	return out
}

// WorkspaceMergeResult lists the paths applied when merging a worktree back into its parent workspace.
type WorkspaceMergeResult struct {
	Created  []string
	Modified []string
	Deleted  []string
}

type worktreeManifestEntry struct {
	SHA256 string      `json:"sha256"`
	Mode   fs.FileMode `json:"mode"`
	Size   int64       `json:"size"`
}

type worktreeManifest struct {
	ParentWorkspace string                           `json:"parent_workspace"`
	ParentSessionID string                           `json:"parent_session_id"`
	RunID           string                           `json:"run_id"`
	CreatedAt       time.Time                        `json:"created_at"`
	Files           map[string]worktreeManifestEntry `json:"files"`
}

// WorktreeBaseDir ensures and returns the canonical root directory for isolated subagent worktrees.
// It is placed under os.TempDir() so WORKSPACE never sits inside AGENT_DATA_DIR (~/.qwg).
func WorktreeBaseDir() (string, error) {
	raw := filepath.Join(os.TempDir(), worktreeDirName)
	if err := os.MkdirAll(raw, 0o700); err != nil {
		return "", fmt.Errorf("sandbox: prepare worktree base dir: %w", err)
	}
	canon, err := filepath.EvalSymlinks(raw)
	if err != nil {
		return "", fmt.Errorf("sandbox: canonicalize worktree base dir: %w", err)
	}
	return filepath.Clean(canon), nil
}

// CreateIsolatedWorkspace clones parentWorkspace into a confined per-run directory under WorktreeBaseDir()
// and records a SHA-256 base manifest in a sibling .meta.json file outside the writable workspace.
func CreateIsolatedWorkspace(ctx context.Context, parentWorkspace, parentSessionID, runID string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	parentCanon, err := canonicalExistingDir(parentWorkspace, "parent workspace")
	if err != nil {
		return "", err
	}
	baseDir, err := WorktreeBaseDir()
	if err != nil {
		return "", err
	}
	sessSeg := sanitizeWorktreeSegment(parentSessionID)
	runSeg := sanitizeWorktreeSegment(runID)
	sessDir := filepath.Join(baseDir, sessSeg)
	if err := os.MkdirAll(sessDir, 0o700); err != nil {
		return "", fmt.Errorf("sandbox: create session worktree dir: %w", err)
	}
	dstDir := filepath.Join(sessDir, runSeg)
	_ = os.RemoveAll(dstDir)
	_ = os.Remove(dstDir + worktreeMetaSuffix)

	if err := os.MkdirAll(dstDir, 0o700); err != nil {
		return "", fmt.Errorf("sandbox: create worktree dir: %w", err)
	}
	if err := cloneOrCopyWorkspace(ctx, parentCanon, dstDir); err != nil {
		_ = os.RemoveAll(dstDir)
		return "", err
	}

	files, err := snapshotWorkspaceFiles(dstDir)
	if err != nil {
		_ = os.RemoveAll(dstDir)
		return "", err
	}
	manifest := worktreeManifest{
		ParentWorkspace: parentCanon,
		ParentSessionID: parentSessionID,
		RunID:           runID,
		CreatedAt:       time.Now().UTC(),
		Files:           files,
	}
	rawManifest, err := json.Marshal(manifest)
	if err != nil {
		_ = os.RemoveAll(dstDir)
		return "", fmt.Errorf("sandbox: marshal worktree manifest: %w", err)
	}
	baseRoot, err := os.OpenRoot(baseDir)
	if err != nil {
		_ = os.RemoveAll(dstDir)
		return "", fmt.Errorf("sandbox: open worktree base root: %w", err)
	}
	defer func() { _ = baseRoot.Close() }()
	metaRel := path.Join(sessSeg, runSeg+worktreeMetaSuffix)
	if err := writeFileIntoRoot(baseRoot, metaRel, rawManifest, 0o600); err != nil {
		_ = os.RemoveAll(dstDir)
		return "", fmt.Errorf("sandbox: write worktree manifest: %w", err)
	}
	return dstDir, nil
}

// DiffIsolatedWorkspace computes created, modified, and deleted files inside worktreeDir compared to its base snapshot.
func DiffIsolatedWorkspace(worktreeDir string) (WorkspaceDiff, error) {
	wtCanon, manifest, err := loadWorktreeAndManifest(worktreeDir)
	if err != nil {
		return WorkspaceDiff{}, err
	}
	current, err := snapshotWorkspaceFiles(wtCanon)
	if err != nil {
		return WorkspaceDiff{}, err
	}

	var diff WorkspaceDiff
	wtRoot, err := os.OpenRoot(wtCanon)
	if err != nil {
		return WorkspaceDiff{}, fmt.Errorf("sandbox: open worktree root: %w", err)
	}
	defer func() { _ = wtRoot.Close() }()

	var parentRoot *os.Root
	if manifest.ParentWorkspace != "" {
		if r, pErr := os.OpenRoot(manifest.ParentWorkspace); pErr == nil {
			parentRoot = r
			defer func() { _ = parentRoot.Close() }()
		}
	}

	for rel, curEntry := range current {
		baseEntry, existed := manifest.Files[rel]
		if !existed {
			diff.Created = append(diff.Created, rel)
			newBytes := readDiffTextSample(wtRoot, rel)
			diff.Changes = append(diff.Changes, WorkspaceFileChange{
				RelPath:   rel,
				Action:    "create",
				NewSHA256: curEntry.SHA256,
				Mode:      curEntry.Mode,
				NewBytes:  newBytes,
			})
			continue
		}
		if curEntry.SHA256 != baseEntry.SHA256 {
			diff.Modified = append(diff.Modified, rel)
			baseBytes := readMatchingBaseSample(parentRoot, rel, baseEntry.SHA256)
			newBytes := readDiffTextSample(wtRoot, rel)
			diff.Changes = append(diff.Changes, WorkspaceFileChange{
				RelPath:    rel,
				Action:     "modify",
				BaseSHA256: baseEntry.SHA256,
				NewSHA256:  curEntry.SHA256,
				Mode:       curEntry.Mode,
				BaseBytes:  baseBytes,
				NewBytes:   newBytes,
			})
		}
	}

	for rel, baseEntry := range manifest.Files {
		if _, ok := current[rel]; ok {
			continue
		}
		diff.Deleted = append(diff.Deleted, rel)
		diff.Changes = append(diff.Changes, WorkspaceFileChange{
			RelPath:    rel,
			Action:     "delete",
			BaseSHA256: baseEntry.SHA256,
			Mode:       baseEntry.Mode,
			BaseBytes:  readMatchingBaseSample(parentRoot, rel, baseEntry.SHA256),
		})
	}

	sort.Strings(diff.Created)
	sort.Strings(diff.Modified)
	sort.Strings(diff.Deleted)
	sort.Slice(diff.Changes, func(i, j int) bool {
		return diff.Changes[i].RelPath < diff.Changes[j].RelPath
	})
	return diff, nil
}

// MergeIsolatedWorkspace validates conflicts against parentWorkspace and applies worktree edits via os.Root,
// then removes worktreeDir and its manifest upon success.
func MergeIsolatedWorkspace(parentWorkspace, worktreeDir string, force bool) (WorkspaceMergeResult, error) {
	parentCanon, err := canonicalExistingDir(parentWorkspace, "parent workspace")
	if err != nil {
		return WorkspaceMergeResult{}, err
	}
	wtCanon, _, err := loadWorktreeAndManifest(worktreeDir)
	if err != nil {
		return WorkspaceMergeResult{}, err
	}
	diff, err := DiffIsolatedWorkspace(wtCanon)
	if err != nil {
		return WorkspaceMergeResult{}, err
	}

	parentRoot, err := os.OpenRoot(parentCanon)
	if err != nil {
		return WorkspaceMergeResult{}, fmt.Errorf("sandbox: open parent root: %w", err)
	}
	defer func() { _ = parentRoot.Close() }()

	if !force {
		if conflicts, err := detectMergeConflicts(parentRoot, diff.Changes); err != nil {
			return WorkspaceMergeResult{}, err
		} else if len(conflicts) > 0 {
			return WorkspaceMergeResult{}, &WorktreeConflictError{Conflicts: conflicts}
		}
	}

	wtRoot, err := os.OpenRoot(wtCanon)
	if err != nil {
		return WorkspaceMergeResult{}, fmt.Errorf("sandbox: open worktree root: %w", err)
	}
	defer func() { _ = wtRoot.Close() }()

	if err := applyWorktreeChanges(parentRoot, wtRoot, diff.Changes); err != nil {
		return WorkspaceMergeResult{}, err
	}
	_ = RemoveIsolatedWorkspace(wtCanon)
	return WorkspaceMergeResult{
		Created:  diff.Created,
		Modified: diff.Modified,
		Deleted:  diff.Deleted,
	}, nil
}

// RemoveIsolatedWorkspace deletes a single worktree directory and its sibling manifest after checking containment.
func RemoveIsolatedWorkspace(worktreeDir string) error {
	if strings.TrimSpace(worktreeDir) == "" {
		return nil
	}
	baseDir, err := WorktreeBaseDir()
	if err != nil {
		return err
	}
	wtCanon, err := resolveWorktreeDirForRemoval(baseDir, worktreeDir)
	if err != nil {
		return err
	}
	var errs []error
	if err := os.RemoveAll(wtCanon); err != nil {
		errs = append(errs, err)
	}
	if err := os.Remove(wtCanon + worktreeMetaSuffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// RemoveSessionWorktrees deletes all isolated worktree clones belonging to parentSessionID.
func RemoveSessionWorktrees(parentSessionID string) error {
	if strings.TrimSpace(parentSessionID) == "" {
		return nil
	}
	baseDir, err := WorktreeBaseDir()
	if err != nil {
		return err
	}
	sessDir := filepath.Join(baseDir, sanitizeWorktreeSegment(parentSessionID))
	return os.RemoveAll(sessDir)
}

func resolveWorktreeDirForRemoval(baseDir, worktreeDir string) (string, error) {
	cleaned := filepath.Clean(worktreeDir)
	if canon, err := filepath.EvalSymlinks(cleaned); err == nil {
		cleaned = filepath.Clean(canon)
	}
	if _, err := resolveWorktreeRelPath(baseDir, cleaned); err != nil {
		return "", err
	}
	return cleaned, nil
}

func resolveWorktreeRelPath(baseDir, target string) (string, error) {
	rel, err := filepath.Rel(baseDir, target)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %q is outside worktree base %q", ErrPathEscaped, target, baseDir)
	}
	if !strings.ContainsRune(rel, filepath.Separator) {
		return "", fmt.Errorf("%w: refusing to target top-level session worktree bucket %q", ErrPathEscaped, target)
	}
	return rel, nil
}

func loadWorktreeAndManifest(worktreeDir string) (string, worktreeManifest, error) {
	baseDir, err := WorktreeBaseDir()
	if err != nil {
		return "", worktreeManifest{}, err
	}
	wtCanon, err := canonicalExistingDir(worktreeDir, "worktree")
	if err != nil {
		return "", worktreeManifest{}, err
	}
	rel, err := resolveWorktreeRelPath(baseDir, wtCanon)
	if err != nil {
		return "", worktreeManifest{}, err
	}
	baseRoot, err := os.OpenRoot(baseDir)
	if err != nil {
		return "", worktreeManifest{}, fmt.Errorf("sandbox: open worktree base root: %w", err)
	}
	defer func() { _ = baseRoot.Close() }()
	raw, err := readAllFromRoot(baseRoot, filepath.ToSlash(rel)+worktreeMetaSuffix)
	if err != nil {
		return "", worktreeManifest{}, fmt.Errorf("sandbox: read worktree manifest: %w", err)
	}
	var manifest worktreeManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return "", worktreeManifest{}, fmt.Errorf("sandbox: decode worktree manifest: %w", err)
	}
	if manifest.Files == nil {
		manifest.Files = make(map[string]worktreeManifestEntry)
	}
	return wtCanon, manifest, nil
}

func detectMergeConflicts(parentRoot *os.Root, changes []WorkspaceFileChange) ([]string, error) {
	var conflicts []string
	for _, ch := range changes {
		if _, err := VerifyNoSymlinkComponents(parentRoot, ch.RelPath, true); err != nil {
			return nil, err
		}
		curHash, exists, err := hashRootFile(parentRoot, ch.RelPath)
		if err != nil {
			return nil, err
		}
		switch ch.Action {
		case "create":
			if exists && curHash != ch.NewSHA256 {
				conflicts = append(conflicts, ch.RelPath)
			}
		case "modify", "delete":
			if !exists || curHash != ch.BaseSHA256 {
				conflicts = append(conflicts, ch.RelPath)
			}
		}
	}
	sort.Strings(conflicts)
	return conflicts, nil
}

func applyWorktreeChanges(parentRoot, wtRoot *os.Root, changes []WorkspaceFileChange) error {
	for _, ch := range changes {
		if _, err := VerifyNoSymlinkComponents(parentRoot, ch.RelPath, true); err != nil {
			return err
		}
		switch ch.Action {
		case "delete":
			if err := parentRoot.Remove(ch.RelPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("sandbox: remove merged file %q: %w", ch.RelPath, err)
			}
		case "create", "modify":
			data, err := readAllFromRoot(wtRoot, ch.RelPath)
			if err != nil {
				return fmt.Errorf("sandbox: read worktree file %q: %w", ch.RelPath, err)
			}
			if dir := path.Dir(ch.RelPath); dir != "." && dir != "" {
				if err := parentRoot.MkdirAll(dir, 0o750); err != nil {
					return fmt.Errorf("sandbox: create parent dir %q: %w", dir, err)
				}
			}
			perm := ch.Mode.Perm()
			if perm == 0 {
				perm = defaultMergedFilePerm
			}
			if err := writeFileIntoRoot(parentRoot, ch.RelPath, data, perm); err != nil {
				return fmt.Errorf("sandbox: write merged file %q: %w", ch.RelPath, err)
			}
		}
	}
	return nil
}

func writeFileIntoRoot(root *os.Root, relPath string, data []byte, perm fs.FileMode) error {
	f, err := root.OpenFile(relPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func cloneOrCopyWorkspace(ctx context.Context, srcCanon, dstDir string) error {
	if runtime.GOOS == "darwin" {
		// #nosec G204 -- constant /bin/cp invocation with canonicalized workspace directory arguments.
		cmd := exec.CommandContext(ctx, "/bin/cp", "-cR", srcCanon+"/.", dstDir)
		if err := cmd.Run(); err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_ = os.RemoveAll(dstDir)
		if err := os.MkdirAll(dstDir, 0o700); err != nil {
			return fmt.Errorf("sandbox: recreate worktree dir after clone fallback: %w", err)
		}
	}
	return copyDirRecursive(ctx, srcCanon, dstDir)
}

func copyDirRecursive(ctx context.Context, srcDir, dstDir string) error {
	srcRoot, err := os.OpenRoot(srcDir)
	if err != nil {
		return fmt.Errorf("sandbox: open copy source root: %w", err)
	}
	defer func() { _ = srcRoot.Close() }()
	dstRoot, err := os.OpenRoot(dstDir)
	if err != nil {
		return fmt.Errorf("sandbox: open copy dest root: %w", err)
	}
	defer func() { _ = dstRoot.Close() }()

	return filepath.WalkDir(srcDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(srcDir, p)
		if err != nil {
			return err
		}
		if rel == "." || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		slashRel := filepath.ToSlash(rel)
		if d.IsDir() {
			return dstRoot.MkdirAll(slashRel, 0o750)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		return copyRegularFileInRoot(srcRoot, dstRoot, slashRel)
	})
}

func copyRegularFileInRoot(srcRoot, dstRoot *os.Root, relPath string) error {
	info, err := srcRoot.Lstat(relPath)
	if err != nil {
		return err
	}
	in, err := srcRoot.Open(relPath)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	out, err := dstRoot.OpenFile(relPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func snapshotWorkspaceFiles(dir string) (map[string]worktreeManifestEntry, error) {
	dirRoot, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("sandbox: open snapshot root: %w", err)
	}
	defer func() { _ = dirRoot.Close() }()

	files := make(map[string]worktreeManifestEntry)
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Name() == ".git" && d.IsDir() {
			return fs.SkipDir
		}
		if d.IsDir() || d.Type()&os.ModeSymlink != 0 || !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		slashRel := filepath.ToSlash(rel)
		hashHex, _, err := hashRootFile(dirRoot, slashRel)
		if err != nil {
			return err
		}
		files[slashRel] = worktreeManifestEntry{
			SHA256: hashHex,
			Mode:   info.Mode().Perm(),
			Size:   info.Size(),
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("sandbox: snapshot workspace files: %w", err)
	}
	return files, nil
}

func hashRootFile(root *os.Root, relPath string) (string, bool, error) {
	info, err := root.Lstat(relPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", false, nil
		}
		return "", false, err
	}
	if !info.Mode().IsRegular() {
		return "", true, fmt.Errorf("%w: target %q is not a regular file", ErrPathEscaped, relPath)
	}
	if info.Size() > maxManifestHashBytes {
		return fmt.Sprintf("oversize:%d", info.Size()), true, nil
	}
	f, err := root.Open(relPath)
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

func readAllFromRoot(root *os.Root, relPath string) ([]byte, error) {
	f, err := root.Open(relPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, maxManifestHashBytes+1))
}

func readDiffTextSample(root *os.Root, relPath string) []byte {
	if root == nil {
		return nil
	}
	f, err := root.Open(relPath)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxWorktreeDiffBytes+1))
	if err != nil || len(data) > maxWorktreeDiffBytes || bytes.IndexByte(data, 0) >= 0 {
		return nil
	}
	return data
}

func readMatchingBaseSample(root *os.Root, relPath, expectedSHA string) []byte {
	if root == nil || expectedSHA == "" {
		return nil
	}
	h, ok, err := hashRootFile(root, relPath)
	if err != nil || !ok || h != expectedSHA {
		return nil
	}
	return readDiffTextSample(root, relPath)
}

func sanitizeWorktreeSegment(raw string) string {
	var sb strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			sb.WriteRune(r)
		default:
			sb.WriteByte('_')
		}
	}
	out := sb.String()
	if out == "" || out == "." || out == ".." {
		return "wt"
	}
	return out
}
