package config

import (
	"os"
	"path/filepath"
	"strings"
)

// ReadGitBranch resolves the active git branch (or short detached SHA) for workspacePath
// by reading .git/HEAD without spawning subprocesses. Returns "" for non-git paths.
func ReadGitBranch(workspacePath string) string {
	trimmed := strings.TrimSpace(workspacePath)
	if trimmed == "" {
		return ""
	}
	if expanded, err := ExpandTilde(trimmed); err == nil {
		trimmed = expanded
	}
	headPath, ok := resolveGitHeadPath(trimmed)
	if !ok {
		return ""
	}
	raw, err := os.ReadFile(headPath) //nolint:gosec // workspacePath validated and capped to .git/HEAD
	if err != nil {
		return ""
	}
	return parseGitHEAD(string(raw))
}

func resolveGitHeadPath(dir string) (string, bool) {
	gitPath := filepath.Join(dir, ".git")
	info, err := os.Stat(gitPath)
	if err != nil {
		return "", false
	}
	if info.IsDir() {
		return filepath.Join(gitPath, "HEAD"), true
	}
	if !info.Mode().IsRegular() {
		return "", false
	}
	raw, err := os.ReadFile(gitPath) //nolint:gosec // reading gitdir pointer inside workspace
	if err != nil {
		return "", false
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(line, "gitdir:"); ok {
			gitDir := strings.TrimSpace(rest)
			if gitDir == "" {
				return "", false
			}
			if !filepath.IsAbs(gitDir) {
				gitDir = filepath.Join(dir, gitDir)
			}
			return filepath.Join(filepath.Clean(gitDir), "HEAD"), true
		}
	}
	return "", false
}

// ReadGitWorktreeName returns the linked-worktree name for workspacePath when
// its .git is a gitdir pointer file, or "" for main checkouts and non-git paths.
func ReadGitWorktreeName(workspacePath string) string {
	trimmed := strings.TrimSpace(workspacePath)
	if trimmed == "" {
		return ""
	}
	if expanded, err := ExpandTilde(trimmed); err == nil {
		trimmed = expanded
	}
	gitPath := filepath.Join(trimmed, ".git")
	info, err := os.Stat(gitPath)
	if err != nil || info.IsDir() || !info.Mode().IsRegular() {
		return "" // main checkout or missing .git
	}
	raw, err := os.ReadFile(gitPath) //nolint:gosec // gitdir pointer inside workspace
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(raw), "\n") {
		line = strings.TrimSpace(line)
		rest, ok := strings.CutPrefix(line, "gitdir:")
		if !ok {
			continue
		}
		gitDir := strings.TrimSpace(rest)
		if gitDir == "" {
			return ""
		}
		if !filepath.IsAbs(gitDir) {
			gitDir = filepath.Join(trimmed, gitDir)
		}
		clean := filepath.Clean(gitDir)
		marker := filepath.Join(".git", "worktrees") + string(filepath.Separator)
		if _, after, found := strings.Cut(clean, marker); found {
			if name, _, _ := strings.Cut(after, string(filepath.Separator)); name != "" {
				return name
			}
		}
		return filepath.Base(clean)
	}
	return ""
}

func parseGitHEAD(raw string) string {
	line := strings.TrimSpace(raw)
	if line == "" {
		return ""
	}
	if ref, ok := strings.CutPrefix(line, "ref:"); ok {
		ref = strings.TrimSpace(ref)
		if branch, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
			return branch
		}
		if idx := strings.LastIndex(ref, "/"); idx >= 0 && idx+1 < len(ref) {
			return ref[idx+1:]
		}
		return ref
	}
	if len(line) >= 7 && isHexString(line) {
		return line[:7]
	}
	return ""
}

func isHexString(s string) bool {
	for i := range len(s) {
		c := s[i]
		isDigit := c >= '0' && c <= '9'
		isLower := c >= 'a' && c <= 'f'
		isUpper := c >= 'A' && c <= 'F'
		if !isDigit && !isLower && !isUpper {
			return false
		}
	}
	return true
}
