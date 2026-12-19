package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ValidateAdditionalRoot validates a per-session user-attached extra root
// (params.additional_roots). Additional roots are held read-write and must satisfy
// the same policy as workspace roots: existing directory, owned by the current
// user, outside protected system paths, credential trees, app bundles, and
// overly broad filesystem roots.
func ValidateAdditionalRoot(rawPath string) (string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || strings.ContainsRune(trimmed, '\x00') {
		return "", fmt.Errorf("%w: additional root must not be empty or contain NUL bytes", ErrForbiddenWorkspace)
	}
	expanded, err := ExpandTilde(trimmed)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrForbiddenWorkspace, err)
	}
	absPath, err := filepath.Abs(expanded)
	if err != nil {
		return "", fmt.Errorf("%w: invalid additional root path: %w", ErrForbiddenWorkspace, err)
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return "", fmt.Errorf("%w: cannot access additional root %q: %w", ErrForbiddenWorkspace, absPath, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%w: additional root %q is not a directory", ErrForbiddenWorkspace, absPath)
	}
	canon, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		canon = filepath.Clean(absPath)
	}
	canon = filepath.Clean(canon)
	if isInsideAppBundle(canon) {
		return "", fmt.Errorf("%w: additional root must not reside inside an application bundle", ErrForbiddenWorkspace)
	}
	if !isOwnedByCurrentUID(info) {
		return "", fmt.Errorf("%w: additional root %q must be owned by the current user", ErrForbiddenWorkspace, canon)
	}
	if reason := checkAdditionalRootPolicy(canon); reason != "" {
		return "", fmt.Errorf("%w: %s", ErrForbiddenWorkspace, reason)
	}
	return canon, nil
}

func checkAdditionalRootPolicy(canonical string) string {
	home, err := canonicalHomeDir()
	if err != nil {
		return fmt.Sprintf("cannot determine home directory: %v", err)
	}
	if isBlockedBroadRoot(canonical) || canonical == home {
		return fmt.Sprintf("additional root %q is too broad or not permitted", canonical)
	}
	for _, prefix := range blockedSystemPrefixes() {
		if IsPathContained(canonical, prefix) {
			return fmt.Sprintf("additional root %q is inside a protected system path", canonical)
		}
	}
	if isSensitiveHomePath(canonical, home) {
		return fmt.Sprintf("additional root %q is inside a protected credential or agent state path", canonical)
	}
	if IsPathContained(canonical, filepath.Join(home, ".qwg")) {
		return fmt.Sprintf("additional root %q must not contain agent state", canonical)
	}
	return ""
}
