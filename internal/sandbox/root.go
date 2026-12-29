package sandbox

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/qwegnai/qwegn-agent/internal/config"
)

var (
	ErrSeatbeltDenied = errors.New("sandbox: SEATBELT_DENIED")
	ErrEnvScrubbed    = errors.New("sandbox: ENV_SCRUBBED")
	ErrTimeout        = errors.New("sandbox: TIMEOUT")
	ErrPathEscaped    = errors.New("sandbox: PATH_ESCAPED")
	ErrSymlinkBlocked = errors.New("sandbox: SYMLINK_BLOCKED")
	ErrHostDenied     = errors.New("sandbox: HOST_TARGET_DENIED")
)

// ExtraRoot is one kernel-enforced root outside the session workspace, either a
// disk-configured sandbox extra path or a user-attached additional root.
type ExtraRoot struct {
	Path     string // canonical absolute path
	Root     *os.Root
	Writable bool
}

// TargetScope identifies which root owns a resolved file operation target.
type TargetScope uint8

const (
	TargetWorkspace TargetScope = iota
	TargetExtraRoot
	TargetExternal
	TargetArtifacts
	TargetScratch
)

// WorkspaceJail confines file operations via Go 1.27 os.OpenRoot (openat/O_NOFOLLOW).
type WorkspaceJail struct {
	workspacePath   string
	scratchEnvDir   string
	scratchWorkPath string
	artifactsPath   string
	workspaceRoot   *os.Root
	scratchRoot     *os.Root
	scratchWorkRoot *os.Root
	artifactsRoot   *os.Root
	blobsRoot       *os.Root
	extraRoots      []ExtraRoot
	hostScope       bool
}

// OpenWorkspaceJail opens kernel-enforced os.Root handles for workspace, session scratch, and blobs.
// Empty workspaceRoot is allowed (WorkspaceRoot() returns nil without error or panic).
func OpenWorkspaceJail(workspaceRoot, sessionScratchDir, blobsDir string) (*WorkspaceJail, error) {
	return OpenWorkspaceJailWithArtifactRoots(workspaceRoot, sessionScratchDir, "", "", blobsDir, nil, nil, false)
}

// OpenWorkspaceJailWithRoots additionally opens *os.Root handles for extra read/write roots
// (disk sandbox_extra_*_paths and per-session additional_roots) and, when hostScope is true,
// permits resolving absolute paths outside every attached root through a validated parent root.
func OpenWorkspaceJailWithRoots(
	workspaceRoot, sessionScratchDir, blobsDir string,
	extraReads, extraWrites []string,
	hostScope bool,
) (*WorkspaceJail, error) {
	return OpenWorkspaceJailWithArtifactRoots(workspaceRoot, sessionScratchDir, "", "", blobsDir, extraReads, extraWrites, hostScope)
}

// OpenWorkspaceJailWithArtifactRoots opens workspace, scratch env, scratch work, optional persistent
// artifacts, blobs, and extra roots. Empty artifactsDir leaves ArtifactsRoot() nil; empty scratchWorkDir
// defaults to <sessionScratchDir>/work.
func OpenWorkspaceJailWithArtifactRoots(
	workspaceRoot, sessionScratchDir, artifactsDir, scratchWorkDir, blobsDir string,
	extraReads, extraWrites []string,
	hostScope bool,
) (*WorkspaceJail, error) {
	if sessionScratchDir == "" || blobsDir == "" {
		return nil, fmt.Errorf("%w: sessionScratchDir and blobsDir must not be empty", ErrPathEscaped)
	}
	if err := ensureJailDirs(sessionScratchDir, artifactsDir, scratchWorkDir, blobsDir); err != nil {
		return nil, err
	}

	j := &WorkspaceJail{hostScope: hostScope}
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

	workTarget := scratchWorkDir
	if workTarget == "" {
		workTarget = filepath.Join(scCanon, "work")
	}
	workCanon, workRoot, err := openCanonicalRoot(workTarget, "scratch_work")
	if err != nil {
		_ = j.Close()
		return nil, err
	}
	j.scratchWorkPath = workCanon
	j.scratchWorkRoot = workRoot

	if artifactsDir != "" {
		artCanon, artRoot, err := openCanonicalRoot(artifactsDir, "artifacts")
		if err != nil {
			_ = j.Close()
			return nil, err
		}
		j.artifactsPath = artCanon
		j.artifactsRoot = artRoot
	}

	_, blobRoot, err := openCanonicalRoot(blobsDir, "blobs")
	if err != nil {
		_ = j.Close()
		return nil, err
	}
	j.blobsRoot = blobRoot

	if err := j.openExtraRoots(extraReads, extraWrites); err != nil {
		_ = j.Close()
		return nil, err
	}
	return j, nil
}

func (j *WorkspaceJail) openExtraRoots(extraReads, extraWrites []string) error {
	seen := make(map[string]struct{}, len(extraReads)+len(extraWrites))
	open := func(raw string, writable bool, validate func(string) (string, error)) error {
		clean, err := validate(raw)
		if err != nil {
			return fmt.Errorf("%w: extra root %q: %w", ErrPathEscaped, raw, err)
		}
		if j.workspacePath != "" && config.IsPathContained(clean, j.workspacePath) {
			return nil // already confined by the workspace root
		}
		if _, dup := seen[clean]; dup {
			return nil
		}
		root, err := os.OpenRoot(clean)
		if err != nil {
			return fmt.Errorf("%w: open extra root %q: %w", ErrPathEscaped, clean, err)
		}
		seen[clean] = struct{}{}
		j.extraRoots = append(j.extraRoots, ExtraRoot{Path: clean, Root: root, Writable: writable})
		return nil
	}
	for _, p := range extraReads {
		if err := open(p, false, config.ValidateExtraReadPath); err != nil {
			return err
		}
	}
	for _, p := range extraWrites {
		if err := open(p, true, config.ValidateExtraWritePath); err != nil {
			return err
		}
	}
	return nil
}

// ExtraRoots returns the attached extra roots outside the workspace, in attach order.
func (j *WorkspaceJail) ExtraRoots() []ExtraRoot { return slices.Clone(j.extraRoots) }

// HostScope reports whether this jail may resolve paths outside every attached root.
func (j *WorkspaceJail) HostScope() bool { return j.hostScope }

// ResolvedTarget describes one file operation target: the kernel-enforced root to operate in,
// the root-relative path, the canonical absolute path, scope, and whether it left the workspace jail.
type ResolvedTarget struct {
	Root      *os.Root
	RelPath   string
	Canonical string
	Scope     TargetScope
	External  bool
	Writable  bool
}

// Resolve maps a tool-supplied path (virtual @artifacts/@scratch, relative, or absolute) onto a confined *os.Root target.
// Absolute paths check lexical containment in artifacts/scratch first (blocking symlink escapes), then workspace,
// attached extra roots, and finally (Host Mode only) a validated external parent root.
func (j *WorkspaceJail) Resolve(rawPath string, wantWrite bool) (ResolvedTarget, error) {
	if j == nil {
		return ResolvedTarget{}, fmt.Errorf("%w: jail is nil", ErrPathEscaped)
	}
	trimmed := strings.TrimSpace(rawPath)
	if strings.ContainsRune(trimmed, '\x00') {
		return ResolvedTarget{}, fmt.Errorf("%w: path contains NUL byte", ErrPathEscaped)
	}
	if vScope, vRel, vErr := config.ClassifyVirtualPath(trimmed); vErr != nil {
		return ResolvedTarget{}, fmt.Errorf("%w: %w", ErrPathEscaped, vErr)
	} else if vScope != config.VirtualNone {
		return j.resolveVirtual(vScope, vRel)
	}
	if !filepath.IsAbs(trimmed) {
		return j.resolveRelative(trimmed, rawPath)
	}
	return j.resolveAbsolute(trimmed, wantWrite)
}

func (j *WorkspaceJail) resolveVirtual(vScope config.VirtualScope, rel string) (ResolvedTarget, error) {
	var (
		root      *os.Root
		basePath  string
		scope     TargetScope
		scopeName string
	)
	if vScope == config.VirtualArtifacts {
		root, basePath, scope, scopeName = j.artifactsRoot, j.artifactsPath, TargetArtifacts, "artifacts"
	} else {
		root, basePath, scope, scopeName = j.scratchWorkRoot, j.scratchWorkPath, TargetScratch, "scratch"
	}
	if root == nil || basePath == "" {
		return ResolvedTarget{}, fmt.Errorf("%w: %s directory is not available for this session", ErrPathEscaped, scopeName)
	}
	if rel == "." {
		return ResolvedTarget{Root: root, RelPath: ".", Canonical: basePath, Scope: scope, Writable: true}, nil
	}
	clean, err := VerifyNoSymlinkComponents(root, rel, true)
	if err != nil {
		return ResolvedTarget{}, err
	}
	return ResolvedTarget{
		Root:      root,
		RelPath:   clean,
		Canonical: filepath.Join(basePath, filepath.FromSlash(clean)),
		Scope:     scope,
		Writable:  true,
	}, nil
}

// resolveRelative maps a workspace-relative path (including "" for the root) onto the
// workspace *os.Root, preserving NormalizeWorkspacePath's legacy empty-path behavior.
func (j *WorkspaceJail) resolveRelative(trimmed, rawPath string) (ResolvedTarget, error) {
	if j.workspaceRoot == nil {
		if trimmed == "" {
			return ResolvedTarget{}, fmt.Errorf("%w: empty path requires a workspace root", ErrPathEscaped)
		}
		return ResolvedTarget{}, fmt.Errorf("%w: relative path %q requires a workspace root", ErrPathEscaped, rawPath)
	}
	if trimmed == "" {
		return ResolvedTarget{Root: j.workspaceRoot, RelPath: ".", Canonical: j.workspacePath, Writable: true}, nil
	}
	rel, err := NormalizeWorkspacePath(j.workspacePath, trimmed)
	if err != nil {
		return ResolvedTarget{}, err
	}
	return ResolvedTarget{
		Root:      j.workspaceRoot,
		RelPath:   rel,
		Canonical: filepath.Join(j.workspacePath, filepath.FromSlash(rel)),
		Writable:  true,
	}, nil
}

// resolveAbsolute checks lexical containment in artifacts/scratch first (so symlinks placed inside them
// fail with ErrSymlinkBlocked instead of falling through to external Host Mode), then resolves workspace,
// attached extra roots, and (Host Mode only) a validated external parent root.
func (j *WorkspaceJail) resolveAbsolute(rawPath string, wantWrite bool) (ResolvedTarget, error) {
	cleanAbs := filepath.Clean(rawPath)
	if target, matched, err := j.resolveLexicalSessionRoot(cleanAbs); matched {
		return target, err
	}
	canon := canonicalizeTarget(cleanAbs)
	if target, matched, err := j.resolveLexicalSessionRoot(canon); matched {
		return target, err
	}
	if j.workspaceRoot != nil {
		if rel, err := containedRelPath(j.workspacePath, canon); err == nil {
			return ResolvedTarget{Root: j.workspaceRoot, RelPath: rel, Canonical: canon, Scope: TargetWorkspace, Writable: true}, nil
		}
	}
	if target, found, err := j.resolveExtraRoot(canon, rawPath, wantWrite); err != nil {
		return ResolvedTarget{}, err
	} else if found {
		target.Scope = TargetExtraRoot
		return target, nil
	}
	if !j.hostScope {
		return ResolvedTarget{}, fmt.Errorf("%w: path %q is outside the workspace and attached roots", ErrPathEscaped, rawPath)
	}
	target, err := j.resolveExternalRoot(rawPath, wantWrite)
	target.Scope = TargetExternal
	return target, err
}

func (j *WorkspaceJail) resolveLexicalSessionRoot(absPath string) (ResolvedTarget, bool, error) {
	check := func(base string, vScope config.VirtualScope) (ResolvedTarget, bool, error) {
		if base == "" {
			return ResolvedTarget{}, false, nil
		}
		if absPath != base && !config.IsPathContained(absPath, base) {
			return ResolvedTarget{}, false, nil
		}
		rel, err := containedRelPath(base, absPath)
		if err != nil {
			return ResolvedTarget{}, true, err
		}
		t, err := j.resolveVirtual(vScope, rel)
		return t, true, err
	}
	if t, ok, err := check(j.artifactsPath, config.VirtualArtifacts); ok {
		return t, true, err
	}
	if t, ok, err := check(j.scratchWorkPath, config.VirtualScratch); ok {
		return t, true, err
	}
	return ResolvedTarget{}, false, nil
}

// resolveExtraRoot matches a canonical absolute path against the attached extra roots.
func (j *WorkspaceJail) resolveExtraRoot(canon, rawPath string, wantWrite bool) (ResolvedTarget, bool, error) {
	for _, extra := range j.extraRoots {
		if !config.IsPathContained(canon, extra.Path) && canon != extra.Path {
			continue
		}
		if wantWrite && !extra.Writable {
			return ResolvedTarget{}, true, fmt.Errorf("%w: path %q resolves to read-only extra root %q", ErrHostDenied, rawPath, extra.Path)
		}
		rel, err := containedRelPath(extra.Path, canon)
		if err != nil {
			return ResolvedTarget{}, true, err
		}
		return ResolvedTarget{Root: extra.Root, RelPath: rel, Canonical: canon, External: true, Writable: extra.Writable}, true, nil
	}
	return ResolvedTarget{}, false, nil
}

// resolveExternalRoot opens a validated parent-directory *os.Root for a Host Mode target,
// preserving TOCTOU safety (no raw os.OpenFile on arbitrary paths) and hard red-lines.
func (j *WorkspaceJail) resolveExternalRoot(rawPath string, wantWrite bool) (ResolvedTarget, error) {
	root, parentCanon, rel, err := OpenExternalTargetRoot(rawPath, wantWrite)
	if err != nil {
		return ResolvedTarget{}, err
	}
	canonical := filepath.Join(parentCanon, filepath.FromSlash(rel))
	if wantWrite && !isOwnedByCurrentUIDPath(canonical) && !isOwnedByCurrentUIDPath(parentCanon) {
		_ = root.Close()
		return ResolvedTarget{}, fmt.Errorf("%w: write target %q is not owned by the current user", ErrHostDenied, rawPath)
	}
	return ResolvedTarget{Root: root, RelPath: rel, Canonical: canonical, External: true, Writable: wantWrite}, nil
}

// OpenExternalTargetRoot validates an absolute Host Mode path and returns a short-lived
// *os.Root anchored at the deepest existing ancestor directory, plus the root-relative target path.
// Hard red-lines (credential trees, agent state, protected OS prefixes, app bundles) fail closed.
func OpenExternalTargetRoot(rawPath string, wantWrite bool) (*os.Root, string, string, error) {
	canonicalTarget, err := canonicalHostTarget(rawPath)
	if err != nil {
		return nil, "", "", err
	}
	canonicalParent := filepath.Dir(canonicalTarget)
	if err := checkHostTargetAllowed(rawPath, canonicalParent, canonicalTarget); err != nil {
		return nil, "", "", err
	}
	root, err := os.OpenRoot(canonicalParent)
	if err != nil {
		return nil, "", "", fmt.Errorf("%w: open host parent root %q: %w", ErrPathEscaped, canonicalParent, err)
	}
	rel, err := containedRelPath(canonicalParent, canonicalTarget)
	if err != nil {
		_ = root.Close()
		return nil, "", "", fmt.Errorf("%w: cannot relativize host target %q: %w", ErrPathEscaped, rawPath, err)
	}
	return root, canonicalParent, rel, nil
}

// canonicalHostTarget expands ~ and resolves the absolute Host Mode target through its
// deepest existing ancestor, so filepath.Rel never emits an escaping ".." path
// (macOS /tmp -> /private/tmp).
func canonicalHostTarget(rawPath string) (string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || strings.ContainsRune(trimmed, '\x00') {
		return "", fmt.Errorf("%w: empty or NUL path", ErrPathEscaped)
	}
	expanded, err := config.ExpandTilde(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrPathEscaped, err)
	}
	abs, err := filepath.Abs(expanded)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrPathEscaped, err)
	}
	return resolveExistingAncestor(abs), nil
}

// checkHostTargetAllowed enforces the Host Mode hard red-lines on a canonical target
// and its parent, returning a wrapped ErrHostDenied error when the target is refused.
func checkHostTargetAllowed(rawPath, canonicalParent, canonicalTarget string) error {
	if config.IsSensitiveExternalPath(canonicalParent, "") || config.IsSensitiveExternalPath(canonicalTarget, "") {
		return fmt.Errorf("%w: host target %q is a protected credential, agent-state, or persistence path", ErrHostDenied, rawPath)
	}
	for _, prefix := range config.BlockedSystemPrefixes() {
		if config.IsPathContained(canonicalParent, prefix) || config.IsPathContained(canonicalTarget, prefix) {
			return fmt.Errorf("%w: host target %q is inside protected system path %q", ErrHostDenied, rawPath, prefix)
		}
	}
	if config.IsBlockedBroadRoot(canonicalParent) || config.IsInsideAppBundle(canonicalParent) {
		return fmt.Errorf("%w: host target %q is too broad or inside an app bundle", ErrHostDenied, rawPath)
	}
	return nil
}

func containedRelPath(rootCanon, targetCanon string) (string, error) {
	rel, err := filepath.Rel(rootCanon, targetCanon)
	if err != nil {
		return "", fmt.Errorf("%w: path %q is outside root %q", ErrPathEscaped, targetCanon, rootCanon)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: path %q escapes root %q", ErrPathEscaped, targetCanon, rootCanon)
	}
	return filepath.ToSlash(rel), nil
}

func canonicalizeTarget(rawPath string) string {
	clean := filepath.Clean(rawPath)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	return resolveExistingAncestor(clean)
}

func isOwnedByCurrentUIDPath(path string) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}

func ensureJailDirs(sessionScratchDir, artifactsDir, scratchWorkDir, blobsDir string) error {
	envDir := filepath.Join(sessionScratchDir, "env")
	workDir := scratchWorkDir
	if workDir == "" {
		workDir = filepath.Join(sessionScratchDir, "work")
	}
	dirs := []string{
		sessionScratchDir,
		envDir,
		workDir,
		filepath.Join(envDir, "tmp"),
		filepath.Join(envDir, "gocache"),
		filepath.Join(envDir, "gopath"),
		filepath.Join(envDir, "gomodcache"),
		filepath.Join(envDir, "cache"),
		filepath.Join(envDir, "config"),
		blobsDir,
	}
	if artifactsDir != "" {
		dirs = append(dirs, artifactsDir)
	}
	for _, dir := range dirs {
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

// ScratchWorkPath returns the canonical writable scratch/<session_id>/work directory path.
func (j *WorkspaceJail) ScratchWorkPath() string { return j.scratchWorkPath }

// ArtifactsPath returns the canonical writable artifacts/<root_id>[/subagents/...] directory path, or "".
func (j *WorkspaceJail) ArtifactsPath() string { return j.artifactsPath }

// WorkspaceRoot returns the read-write workspace *os.Root, or nil when no workspace is attached.
func (j *WorkspaceJail) WorkspaceRoot() *os.Root { return j.workspaceRoot }

// ScratchRoot returns the session scratch *os.Root for reading spilled files.
func (j *WorkspaceJail) ScratchRoot() *os.Root { return j.scratchRoot }

// ScratchWorkRoot returns the read-write scratch work *os.Root (@scratch/).
func (j *WorkspaceJail) ScratchWorkRoot() *os.Root { return j.scratchWorkRoot }

// ArtifactsRoot returns the read-write persistent artifacts *os.Root (@artifacts/), or nil if disabled.
func (j *WorkspaceJail) ArtifactsRoot() *os.Root { return j.artifactsRoot }

// BlobsRoot returns the blobs *os.Root for reading content-addressed blobs.
func (j *WorkspaceJail) BlobsRoot() *os.Root { return j.blobsRoot }

// Close closes every open *os.Root handle owned by the jail.
func (j *WorkspaceJail) Close() error {
	if j == nil {
		return nil
	}
	var errs []error
	for _, extra := range j.extraRoots {
		if extra.Root != nil {
			errs = append(errs, extra.Root.Close())
		}
	}
	j.extraRoots = nil
	if j.workspaceRoot != nil {
		errs = append(errs, j.workspaceRoot.Close())
		j.workspaceRoot = nil
	}
	if j.scratchRoot != nil {
		errs = append(errs, j.scratchRoot.Close())
		j.scratchRoot = nil
	}
	if j.scratchWorkRoot != nil {
		errs = append(errs, j.scratchWorkRoot.Close())
		j.scratchWorkRoot = nil
	}
	if j.artifactsRoot != nil {
		errs = append(errs, j.artifactsRoot.Close())
		j.artifactsRoot = nil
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
