package tools

import (
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const maxGitignoreBytes = 256 * 1024

type gitignoreRule struct {
	baseDir  string
	pattern  string
	negated  bool
	dirOnly  bool
	anchored bool
}

// GitignoreMatcher evaluates .gitignore rules loaded strictly through Go 1.27 *os.Root.
type GitignoreMatcher struct {
	rules []gitignoreRule
}

// LoadGitignore reads the root .gitignore inside root (if present) without escaping os.Root.
func LoadGitignore(root *os.Root) *GitignoreMatcher {
	m := &GitignoreMatcher{}
	if root == nil {
		return m
	}
	m.LoadDir(root, "")
	return m
}

// LoadDir loads <relDir>/.gitignore inside root if it exists as a regular file.
func (m *GitignoreMatcher) LoadDir(root *os.Root, relDir string) {
	if root == nil {
		return
	}
	giPath := ".gitignore"
	if relDir != "" && relDir != "." {
		giPath = path.Join(filepath.ToSlash(relDir), ".gitignore")
	}
	info, err := root.Lstat(giPath)
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	f, err := root.Open(giPath)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()

	raw, err := io.ReadAll(io.LimitReader(f, maxGitignoreBytes))
	if err != nil {
		return
	}
	m.Parse(relDir, string(raw))
}

// Parse appends .gitignore lines scoped to baseDir.
func (m *GitignoreMatcher) Parse(baseDir, content string) {
	cleanBase := strings.Trim(filepath.ToSlash(baseDir), "/")
	if cleanBase == "." {
		cleanBase = ""
	}
	for rawLine := range strings.SplitSeq(content, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		rule := gitignoreRule{baseDir: cleanBase}
		if strings.HasPrefix(line, "!") {
			rule.negated = true
			line = line[1:]
		}
		if strings.HasSuffix(line, "/") {
			rule.dirOnly = true
			line = strings.TrimSuffix(line, "/")
		}
		if strings.HasPrefix(line, "/") {
			rule.anchored = true
			line = strings.TrimPrefix(line, "/")
		} else if strings.Contains(line, "/") {
			rule.anchored = true
		}
		if line == "" {
			continue
		}
		rule.pattern = line
		m.rules = append(m.rules, rule)
	}
}

// Match reports whether slash-separated relPath (directory when isDir=true) is ignored.
func (m *GitignoreMatcher) Match(relPath string, isDir bool) bool {
	clean := strings.Trim(filepath.ToSlash(relPath), "/")
	if clean == "" || clean == "." {
		return false
	}
	if clean == ".git" || strings.HasPrefix(clean, ".git/") {
		return true
	}

	ignored := false
	for _, r := range m.rules {
		rel := clean
		if r.baseDir != "" {
			prefix := r.baseDir + "/"
			if !strings.HasPrefix(clean, prefix) {
				continue
			}
			rel = strings.TrimPrefix(clean, prefix)
		}
		if r.dirOnly && !isDir {
			if !matchesAnyParentDir(r, rel) {
				continue
			}
			ignored = !r.negated
			continue
		}
		if matchGitignoreRule(r, rel) {
			ignored = !r.negated
		}
	}
	return ignored
}

func matchesAnyParentDir(r gitignoreRule, rel string) bool {
	parts := strings.Split(rel, "/")
	cur := ""
	for i := range len(parts) - 1 {
		if cur == "" {
			cur = parts[i]
		} else {
			cur += "/" + parts[i]
		}
		if matchGitignoreRule(r, cur) {
			return true
		}
	}
	return false
}

func matchGitignoreRule(r gitignoreRule, rel string) bool {
	if strings.Contains(r.pattern, "**") {
		return matchGlobstar(r.pattern, rel)
	}
	if r.anchored {
		ok, _ := path.Match(r.pattern, rel)
		return ok
	}
	ok, _ := path.Match(r.pattern, path.Base(rel))
	return ok
}

func matchGlobstar(pattern, rel string) bool {
	pSegs := strings.Split(pattern, "/")
	rSegs := strings.Split(rel, "/")
	return matchSegs(pSegs, rSegs)
}

func matchSegs(pSegs, rSegs []string) bool {
	if len(pSegs) == 0 {
		return len(rSegs) == 0
	}
	if pSegs[0] == "**" {
		if matchSegs(pSegs[1:], rSegs) {
			return true
		}
		if len(rSegs) > 0 {
			return matchSegs(pSegs, rSegs[1:])
		}
		return false
	}
	if len(rSegs) == 0 {
		return false
	}
	ok, _ := path.Match(pSegs[0], rSegs[0])
	if !ok {
		return false
	}
	return matchSegs(pSegs[1:], rSegs[1:])
}
