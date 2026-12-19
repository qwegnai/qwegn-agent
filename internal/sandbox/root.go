package sandbox

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

var (
	ErrSeatbeltDenied = errors.New("sandbox: SEATBELT_DENIED")
	ErrEnvScrubbed    = errors.New("sandbox: ENV_SCRUBBED")
	ErrTimeout        = errors.New("sandbox: TIMEOUT")
	ErrPathEscaped    = errors.New("sandbox: PATH_ESCAPED")
	ErrSymlinkBlocked = errors.New("sandbox: SYMLINK_BLOCKED")
)

// WorkspaceJail confines file operations via Go 1.27 os.OpenRoot (openat/O_NOFOLLOW).
type WorkspaceJail struct {
	workspacePath string
	scratchEnvDir string
	workspaceRoot *os.Root
	scratchRoot   *os.Root
	blobsRoot     *os.Root
}

// OpenWorkspaceJail opens kernel-enforced os.Root handles for workspace, session scratch, and blobs.
// Empty workspaceRoot is allowed (WorkspaceRoot() returns nil without error or panic).
func OpenWorkspaceJail(workspaceRoot, sessionScratchDir, blobsDir string) (*WorkspaceJail, error) {
	if sessionScratchDir == "" || blobsDir == "" {
		return nil, fmt.Errorf("%w: sessionScratchDir and blobsDir must not be empty", ErrPathEscaped)
	}
	if err := ensureJailDirs(sessionScratchDir, blobsDir); err != nil {
		return nil, err
	}

	j := &WorkspaceJail{}
	if workspaceRoot != "" {
		canon, root, err := openCanonicalRoot(workspaceRoot, "workspace")
		if err != nil {
			return nil, err
		}
		j.workspacePath = canon
		j.workspaceRoot = root
	}

	scCanon, scRoot, err := openCanonicalRoot(sessionScratchDir, "scratch")
	if err != nil {
		_ = j.Close()
		return nil, err
	}
	j.scratchEnvDir = filepath.Join(scCanon, "env")
	j.scratchRoot = scRoot

	_, blobRoot, err := openCanonicalRoot(blobsDir, "blobs")
	if err != nil {
		_ = j.Close()
		return nil, err
	}
	j.blobsRoot = blobRoot
	return j, nil
}

func ensureJailDirs(sessionScratchDir, blobsDir string) error {
	envDir := filepath.Join(sessionScratchDir, "env")
	for _, dir := range []string{
		sessionScratchDir,
		envDir,
		filepath.Join(envDir, "tmp"),
		filepath.Join(envDir, "gocache"),
		filepath.Join(envDir, "gopath"),
		filepath.Join(envDir, "gomodcache"),
		filepath.Join(envDir, "cache"),
		filepath.Join(envDir, "config"),
		blobsDir,
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("sandbox: prepare dir %q: %w", dir, err)
		}
	}
	return nil
}

func openCanonicalRoot(dir, label string) (string, *os.Root, error) {
	canon, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", nil, fmt.Errorf("sandbox: canonicalize %s: %w", label, err)
	}
	canon = filepath.Clean(canon)
	root, err := os.OpenRoot(canon)
	if err != nil {
		return "", nil, fmt.Errorf("sandbox: open %s root: %w", label, err)
	}
	return canon, root, nil
}

// WorkspacePath returns the canonical workspace directory path, or "" if none is attached.
func (j *WorkspaceJail) WorkspacePath() string { return j.workspacePath }

// ScratchEnvDir returns the canonical writable scratch/<session_id>/env directory path.
func (j *WorkspaceJail) ScratchEnvDir() string { return j.scratchEnvDir }

// WorkspaceRoot returns the read-write workspace *os.Root, or nil when no workspace is attached.
func (j *WorkspaceJail) WorkspaceRoot() *os.Root { return j.workspaceRoot }

// ScratchRoot returns the session scratch *os.Root for reading spilled files.
func (j *WorkspaceJail) ScratchRoot() *os.Root { return j.scratchRoot }

// BlobsRoot returns the blobs *os.Root for reading content-addressed blobs.
func (j *WorkspaceJail) BlobsRoot() *os.Root { return j.blobsRoot }

// Close closes every open *os.Root handle owned by the jail.
func (j *WorkspaceJail) Close() error {
	if j == nil {
		return nil
	}
	var errs []error
	if j.workspaceRoot != nil {
		errs = append(errs, j.workspaceRoot.Close())
		j.workspaceRoot = nil
	}
	if j.scratchRoot != nil {
		errs = append(errs, j.scratchRoot.Close())
		j.scratchRoot = nil
	}
	if j.blobsRoot != nil {
		errs = append(errs, j.blobsRoot.Close())
		j.blobsRoot = nil
	}
	return errors.Join(errs...)
}

// NormalizeWorkspacePath converts an absolute path strictly inside workspaceRoot into a
// relative path suitable for os.Root confinement. Relative paths are returned unchanged.
// Absolute paths outside workspaceRoot fail closed with ErrPathEscaped.
func NormalizeWorkspacePath(workspaceRoot, rawPath string) (string, error) {
	if !filepath.IsAbs(rawPath) {
		return rawPath, nil
	}
	if workspaceRoot == "" {
		return "", fmt.Errorf("%w: absolute path %q not allowed without workspace root", ErrPathEscaped, rawPath)
	}
	canonRoot, err := filepath.EvalSymlinks(workspaceRoot)
	if err != nil {
		canonRoot = filepath.Clean(workspaceRoot)
	} else {
		canonRoot = filepath.Clean(canonRoot)
	}
	targetClean := filepath.Clean(rawPath)
	canonTarget, err := filepath.EvalSymlinks(targetClean)
	if err != nil {
		// Target leaf may not exist yet (e.g. edit_file create): canonicalize existing parent chain.
		canonTarget = resolveExistingAncestor(targetClean)
	}
	canonTarget = filepath.Clean(canonTarget)

	rel, err := filepath.Rel(canonRoot, canonTarget)
	if err != nil {
		return "", fmt.Errorf("%w: path %q escapes workspace root", ErrPathEscaped, rawPath)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: path %q is outside workspace root", ErrPathEscaped, rawPath)
	}
	return filepath.ToSlash(rel), nil
}

func resolveExistingAncestor(absPath string) string {
	var tail []string
	cur := filepath.Clean(absPath)
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for _, part := range slices.Backward(tail) {
				resolved = filepath.Join(resolved, part)
			}
			return resolved
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return absPath
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// CleanRelPath validates relPath as a normalized relative path inside an *os.Root.
func CleanRelPath(relPath string) (string, error) {
	if relPath == "" || strings.ContainsRune(relPath, '\x00') {
		return "", fmt.Errorf("%w: empty or NUL path", ErrPathEscaped)
	}
	if filepath.IsAbs(relPath) {
		return "", fmt.Errorf("%w: absolute path %q not allowed", ErrPathEscaped, relPath)
	}
	cleaned := filepath.Clean(relPath)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "..\\") {
		return "", fmt.Errorf("%w: path %q escapes workspace root", ErrPathEscaped, relPath)
	}
	return filepath.ToSlash(cleaned), nil
}

// VerifyNoSymlinkComponents walks every path component inside root with root.Lstat and rejects
// any symlink component on ancestors or target before sensitive-file policy checks (Spec 02 §5.1).
func VerifyNoSymlinkComponents(root *os.Root, relPath string, allowMissingLeaf bool) (string, error) {
	if root == nil {
		return "", fmt.Errorf("%w: workspace root is nil", ErrPathEscaped)
	}
	clean, err := CleanRelPath(relPath)
	if err != nil {
		return "", err
	}
	parts := strings.Split(clean, "/")
	cur := ""
	for i, part := range parts {
		if cur == "" {
			cur = part
		} else {
			cur += "/" + part
		}
		info, statErr := root.Lstat(cur)
		if statErr != nil {
			if errors.Is(statErr, fs.ErrNotExist) && allowMissingLeaf && i == len(parts)-1 {
				return clean, nil
			}
			return "", statErr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("%w: symlink component %q is not permitted", ErrSymlinkBlocked, cur)
		}
		if i < len(parts)-1 && !info.IsDir() {
			return "", fmt.Errorf("%w: ancestor %q is not a directory", ErrPathEscaped, cur)
		}
	}
	return clean, nil
}
