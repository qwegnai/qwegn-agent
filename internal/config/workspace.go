package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// WorkspaceValidation reports directory inspection results for POST /v1/agent/workspaces/validate.
type WorkspaceValidation struct {
	CanonicalPath string
	Exists        bool
	IsDir         bool
	AgentAllowed  bool
	DenyReason    string
}

// ValidateWorkspaceRoot validates rawPath against the safe-root denylist, ownership rules,
// and optional allowedRoots containment, returning the canonical directory path.
func ValidateWorkspaceRoot(rawPath string, allowedRoots []string) (string, error) {
	res := InspectWorkspace(rawPath, allowedRoots)
	if !res.AgentAllowed {
		return "", fmt.Errorf("%w: %s", ErrForbiddenWorkspace, res.DenyReason)
	}
	return res.CanonicalPath, nil
}

// CreateWorkspaceDir ensures rawPath exists as a policy-compliant directory,
// verifying all ancestor ownership and workspace policy rules before creating directories.
func CreateWorkspaceDir(rawPath string, allowedRoots []string) (WorkspaceValidation, bool) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || strings.ContainsRune(trimmed, '\x00') {
		return WorkspaceValidation{DenyReason: "workspace path must not be empty or contain NUL bytes"}, false
	}
	expanded, err := ExpandTilde(trimmed)
	if err != nil {
		return WorkspaceValidation{DenyReason: err.Error()}, false
	}
	absPath, err := filepath.Abs(expanded)
	if err != nil {
		return WorkspaceValidation{DenyReason: fmt.Sprintf("invalid path: %v", err)}, false
	}
	if isInsideAppBundle(absPath) {
		return WorkspaceValidation{CanonicalPath: absPath, DenyReason: "workspace must not reside inside an application bundle"}, false
	}
	if _, statErr := os.Stat(absPath); statErr == nil {
		return InspectWorkspace(rawPath, allowedRoots), false
	} else if !os.IsNotExist(statErr) {
		return WorkspaceValidation{CanonicalPath: absPath, DenyReason: fmt.Sprintf("cannot access workspace: %v", statErr)}, false
	}

	targetCanonical, reason := resolveAndCheckNewWorkspaceTarget(absPath, allowedRoots)
	if reason != "" {
		return WorkspaceValidation{CanonicalPath: targetCanonical, Exists: false, IsDir: false, AgentAllowed: false, DenyReason: reason}, false
	}
	if mkErr := os.MkdirAll(targetCanonical, 0o750); mkErr != nil {
		return WorkspaceValidation{CanonicalPath: targetCanonical, DenyReason: fmt.Sprintf("failed to create workspace directory: %v", mkErr)}, false
	}
	return InspectWorkspace(targetCanonical, allowedRoots), true
}

func resolveAndCheckNewWorkspaceTarget(absPath string, allowedRoots []string) (string, string) {
	cur := absPath
	var missingSegments []string
	var ancestorInfo os.FileInfo
	for {
		info, err := os.Stat(cur)
		if err == nil {
			ancestorInfo = info
			break
		}
		if !os.IsNotExist(err) {
			return absPath, fmt.Sprintf("cannot access ancestor directory: %v", err)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return absPath, "cannot locate existing ancestor directory"
		}
		missingSegments = append(missingSegments, filepath.Base(cur))
		cur = parent
	}
	if !ancestorInfo.IsDir() {
		return absPath, "ancestor path is not a directory"
	}
	if !isOwnedByCurrentUID(ancestorInfo) {
		return absPath, "parent workspace directory must be owned by the current user"
	}
	canonAncestor, err := filepath.EvalSymlinks(cur)
	if err != nil {
		return absPath, fmt.Sprintf("cannot resolve workspace symlinks: %v", err)
	}
	parts := make([]string, 0, 1+len(missingSegments))
	parts = append(parts, filepath.Clean(canonAncestor))
	for _, seg := range slices.Backward(missingSegments) {
		parts = append(parts, seg)
	}
	targetCanonical := filepath.Clean(filepath.Join(parts...))
	if reason := checkWorkspacePathPolicy(targetCanonical, allowedRoots); reason != "" {
		return targetCanonical, reason
	}
	return targetCanonical, ""
}

// InspectWorkspace validates rawPath and returns structured fields for workspace APIs.
func InspectWorkspace(rawPath string, allowedRoots []string) WorkspaceValidation {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || strings.ContainsRune(trimmed, '\x00') {
		return WorkspaceValidation{DenyReason: "workspace path must not be empty or contain NUL bytes"}
	}
	expanded, err := ExpandTilde(trimmed)
	if err != nil {
		return WorkspaceValidation{DenyReason: err.Error()}
	}
	absPath, err := filepath.Abs(expanded)
	if err != nil {
		return WorkspaceValidation{DenyReason: fmt.Sprintf("invalid path: %v", err)}
	}
	if isInsideAppBundle(absPath) {
		return WorkspaceValidation{CanonicalPath: absPath, DenyReason: "workspace must not reside inside an application bundle"}
	}

	info, statErr := os.Stat(absPath)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			return WorkspaceValidation{CanonicalPath: absPath, Exists: false, IsDir: false, DenyReason: "workspace directory does not exist"}
		}
		return WorkspaceValidation{CanonicalPath: absPath, DenyReason: fmt.Sprintf("cannot access workspace: %v", statErr)}
	}
	if !info.IsDir() {
		return WorkspaceValidation{CanonicalPath: absPath, Exists: true, IsDir: false, DenyReason: "workspace path is not a directory"}
	}

	canonical, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return WorkspaceValidation{CanonicalPath: absPath, Exists: true, IsDir: true, DenyReason: fmt.Sprintf("cannot resolve workspace symlinks: %v", err)}
	}
	canonical = filepath.Clean(canonical)

	if reason := checkWorkspacePolicy(canonical, info, allowedRoots); reason != "" {
		return WorkspaceValidation{CanonicalPath: canonical, Exists: true, IsDir: true, AgentAllowed: false, DenyReason: reason}
	}
	return WorkspaceValidation{CanonicalPath: canonical, Exists: true, IsDir: true, AgentAllowed: true}
}

// ValidateExtraReadPath validates a disk-configured sandbox_extra_read_paths entry.
func ValidateExtraReadPath(rawPath string) (string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || strings.ContainsAny(trimmed, "\x00\r\n\")") {
		return "", fmt.Errorf("%w: sandbox_extra_read_paths entry contains forbidden characters", ErrForbiddenWorkspace)
	}
	expanded, err := ExpandTilde(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrForbiddenWorkspace, err)
	}
	absPath, err := filepath.Abs(expanded)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrForbiddenWorkspace, err)
	}
	if isInsideAppBundle(absPath) {
		return "", fmt.Errorf("%w: extra read path must not reside inside an app bundle", ErrForbiddenWorkspace)
	}
	canonical := filepath.Clean(absPath)
	if resolved, err := filepath.EvalSymlinks(absPath); err == nil {
		canonical = filepath.Clean(resolved)
	}
	if err := checkExtraReadPolicy(canonical); err != nil {
		return "", err
	}
	return canonical, nil
}

// ValidateExtraWritePath validates a disk-configured sandbox_extra_write_paths entry.
// Stricter than ValidateExtraReadPath: also rejects protected OS/system directories.
func ValidateExtraWritePath(rawPath string) (string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || strings.ContainsAny(trimmed, "\x00\r\n\")") {
		return "", fmt.Errorf("%w: sandbox_extra_write_paths entry contains forbidden characters", ErrForbiddenWorkspace)
	}
	expanded, err := ExpandTilde(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrForbiddenWorkspace, err)
	}
	absPath, err := filepath.Abs(expanded)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrForbiddenWorkspace, err)
	}
	if isInsideAppBundle(absPath) {
		return "", fmt.Errorf("%w: extra write path must not reside inside an app bundle", ErrForbiddenWorkspace)
	}
	canonical := filepath.Clean(absPath)
	if resolved, err := filepath.EvalSymlinks(absPath); err == nil {
		canonical = filepath.Clean(resolved)
	}
	if err := checkExtraWritePolicy(canonical); err != nil {
		return "", err
	}
	return canonical, nil
}

func checkExtraWritePolicy(canonical string) error {
	if err := checkExtraReadPolicy(canonical); err != nil {
		return err
	}
	for _, prefix := range blockedSystemPrefixes() {
		if IsPathContained(canonical, prefix) {
			return fmt.Errorf("%w: extra write path %q is inside a protected system path", ErrForbiddenWorkspace, canonical)
		}
	}
	return nil
}

func checkExtraReadPolicy(canonical string) error {
	if strings.ContainsAny(canonical, "\x00\r\n\")") {
		return fmt.Errorf("%w: canonical extra read path contains forbidden SBPL characters", ErrForbiddenWorkspace)
	}
	if isBlockedBroadRoot(canonical) || isInsideAppBundle(canonical) {
		return fmt.Errorf("%w: extra read path %q is too broad or inside an app bundle", ErrForbiddenWorkspace, canonical)
	}
	for _, prefix := range []string{"/etc", "/private/etc", "/private/var/root", "/dev"} {
		if IsPathContained(canonical, prefix) {
			return fmt.Errorf("%w: extra read path %q is inside a protected system path", ErrForbiddenWorkspace, canonical)
		}
	}
	home, err := canonicalHomeDir()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrForbiddenWorkspace, err)
	}
	if canonical == home || isSensitiveHomePath(canonical, home) {
		return fmt.Errorf("%w: extra read path %q is inside a protected credential or agent state path", ErrForbiddenWorkspace, canonical)
	}
	return nil
}

// IsPathContained reports whether candidate equals root or resides strictly beneath root.
func IsPathContained(candidate, root string) bool {
	c := filepath.Clean(candidate)
	r := filepath.Clean(root)
	if r == "/" {
		return strings.HasPrefix(c, "/")
	}
	return c == r || strings.HasPrefix(c, r+"/")
}

// ValidateLoopbackURL ensures rawURL is a plain http:// loopback URL without credentials or query/fragment.
func ValidateLoopbackURL(rawURL string) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNonLoopbackURL, err)
	}
	if strings.ToLower(u.Scheme) != "http" {
		return nil, fmt.Errorf("%w: scheme must be http", ErrNonLoopbackURL)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("%w: userinfo, query, and fragment are not permitted", ErrNonLoopbackURL)
	}
	if !isLoopbackHostname(u.Hostname()) {
		return nil, fmt.Errorf("%w: host %q is not loopback", ErrNonLoopbackURL, u.Hostname())
	}
	if portStr := u.Port(); portStr != "" {
		p, err := strconv.Atoi(portStr)
		if err != nil || p < 1 || p > 65535 {
			return nil, fmt.Errorf("%w: invalid port %q", ErrNonLoopbackURL, portStr)
		}
	}
	return u, nil
}

// ValidateLoopbackListenAddr ensures addr targets 127.0.0.1:<port> or [::1]:<port>.
func ValidateLoopbackListenAddr(addr string) (string, int, error) {
	host, portStr, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return "", 0, fmt.Errorf("%w: invalid listen address %q: %w", ErrNonLoopbackURL, addr, err)
	}
	if host != "127.0.0.1" && host != "::1" {
		return "", 0, fmt.Errorf("%w: listen host %q must be 127.0.0.1 or ::1", ErrNonLoopbackURL, host)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 {
		return "", 0, fmt.Errorf("%w: invalid listen port %q", ErrNonLoopbackURL, portStr)
	}
	return host, port, nil
}

func checkWorkspacePolicy(canonical string, info os.FileInfo, allowedRoots []string) string {
	if !isOwnedByCurrentUID(info) {
		return "workspace directory must be owned by the current user"
	}
	return checkWorkspacePathPolicy(canonical, allowedRoots)
}

func checkWorkspacePathPolicy(canonical string, allowedRoots []string) string {
	if isInsideAppBundle(canonical) {
		return "workspace must not reside inside an application bundle"
	}
	home, err := canonicalHomeDir()
	if err != nil {
		return fmt.Sprintf("cannot determine home directory: %v", err)
	}
	if isBlockedBroadRoot(canonical) || canonical == home {
		return fmt.Sprintf("workspace root %q is too broad or not permitted", canonical)
	}
	for _, prefix := range blockedSystemPrefixes() {
		if IsPathContained(canonical, prefix) {
			return fmt.Sprintf("workspace root %q is inside a protected system path", canonical)
		}
	}
	if isSensitiveHomePath(canonical, home) {
		return fmt.Sprintf("workspace root %q is inside a protected credential or agent state path", canonical)
	}
	if len(allowedRoots) > 0 && !matchesAnyAllowedRoot(canonical, allowedRoots) {
		return fmt.Sprintf("workspace root %q is outside locked allowed_workspace_roots", canonical)
	}
	return ""
}

// BlockedSystemPrefixes returns protected OS/system directory prefixes that no
// workspace, extra root, or Host Mode target may reside inside.
func BlockedSystemPrefixes() []string {
	return blockedSystemPrefixes()
}

// IsBlockedBroadRoot reports whether canonical is one of the intentionally
// excluded overly-broad filesystem roots (/ , /Users, /tmp, /var, ...).
func IsBlockedBroadRoot(canonical string) bool {
	return isBlockedBroadRoot(canonical)
}

// IsInsideAppBundle reports whether any path component targets a *.app bundle.
func IsInsideAppBundle(path string) bool {
	return isInsideAppBundle(path)
}

func blockedSystemPrefixes() []string {
	return []string{
		"/etc",
		"/private/etc",
		"/System",
		"/Library",
		"/Applications",
		"/usr",
		"/bin",
		"/sbin",
		"/dev",
		"/private/var/root",
	}
}

func sensitiveHomeSuffixes() []string {
	return []string{
		".ssh",
		".aws",
		".gnupg",
		".kube",
		".config/gcloud",
		".qwg",
		"Library/Keychains",
		"Library/Cookies",
		"Library/Application Support/Keychain",
		"Library/Mail",
		"Library/Messages",
	}
}

func isBlockedBroadRoot(canonical string) bool {
	switch canonical {
	case "/", "/Users", "/Volumes", "/tmp", "/private/tmp", "/var", "/private/var":
		return true
	default:
		return false
	}
}

func isSensitiveHomePath(canonical, home string) bool {
	for _, suffix := range sensitiveHomeSuffixes() {
		if IsPathContained(canonical, filepath.Join(home, suffix)) {
			return true
		}
	}
	return false
}

func isInsideAppBundle(path string) bool {
	for part := range strings.SplitSeq(filepath.Clean(path), string(filepath.Separator)) {
		if strings.HasSuffix(strings.ToLower(part), ".app") {
			return true
		}
	}
	return false
}

func isOwnedByCurrentUID(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return int(st.Uid) == os.Getuid()
}

func matchesAnyAllowedRoot(canonical string, allowedRoots []string) bool {
	for _, raw := range allowedRoots {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.ContainsRune(trimmed, '\x00') {
			continue
		}
		expanded, err := ExpandTilde(trimmed)
		if err != nil {
			continue
		}
		resolved, err := filepath.EvalSymlinks(expanded)
		if err != nil {
			continue
		}
		if IsPathContained(canonical, filepath.Clean(resolved)) {
			return true
		}
	}
	return false
}

// ExpandTilde expands a leading "~" or "~/" path segment against os.UserHomeDir.
func ExpandTilde(path string) (string, error) {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot resolve user home directory: %w", err)
	}
	if path == "~" {
		return home, nil
	}
	return filepath.Join(home, path[2:]), nil
}

func canonicalHomeDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(home); err == nil {
		return filepath.Clean(resolved), nil
	}
	return filepath.Clean(home), nil
}

func isLoopbackHostname(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" || h == "::1" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}
