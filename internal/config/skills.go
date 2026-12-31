package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	maxSkillFileBytes = 128 * 1024
	maxSkillBodyBytes = 32 * 1024
)

// SkillSource categorizes where a SKILL.md was discovered.
type SkillSource string

const (
	SkillSourceProject SkillSource = "project"
	SkillSourceQwg     SkillSource = "qwg"
	SkillSourceGlobal  SkillSource = "global"
	SkillSourceBuiltin SkillSource = "builtin"
)

// SkillEntry describes a discovered skill metadata entry for the / slash palette.
type SkillEntry struct {
	Name        string      `json:"name"`
	Description string      `json:"description"`
	Source      SkillSource `json:"source"`
	Path        string      `json:"path"`
	ContentHash string      `json:"-"`
}

type skillRootSpec struct {
	dir    string
	source SkillSource
}

// DiscoverSkills scans project-local, ~/.qwg/skills, and standard global cross-agent
// skill roots in precedence order, deduplicating by canonical name and realpath/hash.
func DiscoverSkills(workspacePath, homeDir string) []SkillEntry {
	return discoverSkills(workspacePath, homeDir, false)
}

// DiscoverSkillsWithBuiltins runs DiscoverSkills and appends embedded built-in skills
// that are not shadowed by a user or project skill of the same name.
func DiscoverSkillsWithBuiltins(workspacePath, homeDir string) []SkillEntry {
	return discoverSkills(workspacePath, homeDir, true)
}

func discoverSkills(workspacePath, homeDir string, includeBuiltins bool) []SkillEntry {
	roots := skillSearchRoots(workspacePath, homeDir)
	seenNames := make(map[string]struct{})
	seenRealPaths := make(map[string]struct{})
	seenHashes := make(map[string]struct{})
	out := make([]SkillEntry, 0, 32)

	for _, root := range roots {
		info, err := os.Stat(root.dir)
		if err != nil || !info.IsDir() {
			continue
		}
		for _, skillFile := range collectSkillFiles(root.dir) {
			if entry, ok := loadSkillFileEntry(skillFile, root.source, seenNames, seenRealPaths, seenHashes); ok {
				out = append(out, entry)
			}
		}
	}

	if includeBuiltins {
		out = appendBuiltinSkills(out, seenNames, seenHashes)
	}

	sort.Slice(out, func(i, j int) bool {
		pi, pj := skillSourceRank(out[i].Source), skillSourceRank(out[j].Source)
		if pi != pj {
			return pi < pj
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out
}

func loadSkillFileEntry(skillFile string, source SkillSource, seenNames, seenRealPaths, seenHashes map[string]struct{}) (SkillEntry, bool) {
	realFile := skillFile
	if resolved, err := filepath.EvalSymlinks(skillFile); err == nil {
		realFile = resolved
	}
	if _, dup := seenRealPaths[realFile]; dup {
		return SkillEntry{}, false
	}
	raw, err := readBoundedFile(realFile, maxSkillFileBytes)
	if err != nil {
		return SkillEntry{}, false
	}
	sum := sha256.Sum256(raw)
	sumHex := hex.EncodeToString(sum[:])
	if _, dup := seenHashes[sumHex]; dup {
		return SkillEntry{}, false
	}
	name, desc := parseSkillFrontmatter(string(raw), filepath.Base(filepath.Dir(skillFile)))
	if name == "" {
		return SkillEntry{}, false
	}
	normName := strings.ToLower(name)
	if _, dup := seenNames[normName]; dup {
		return SkillEntry{}, false
	}
	seenNames[normName] = struct{}{}
	seenRealPaths[realFile] = struct{}{}
	seenHashes[sumHex] = struct{}{}
	return SkillEntry{Name: name, Description: desc, Source: source, Path: realFile, ContentHash: sumHex}, true
}

func appendBuiltinSkills(out []SkillEntry, seenNames, seenHashes map[string]struct{}) []SkillEntry {
	for _, entry := range builtinSkillEntries() {
		normName := strings.ToLower(entry.Name)
		if _, dup := seenNames[normName]; dup {
			continue
		}
		if _, dup := seenHashes[entry.ContentHash]; dup {
			continue
		}
		seenNames[normName] = struct{}{}
		seenHashes[entry.ContentHash] = struct{}{}
		out = append(out, entry)
	}
	return out
}

// ReadSkillBody resolves name across discovered skills and returns the bounded SKILL.md body.
func ReadSkillBody(workspacePath, homeDir, name string) (SkillEntry, string, error) {
	target := strings.ToLower(strings.TrimSpace(name))
	if target == "" {
		return SkillEntry{}, "", errors.New("config: skill name must not be empty")
	}
	for _, entry := range DiscoverSkillsWithBuiltins(workspacePath, homeDir) {
		if strings.ToLower(entry.Name) == target {
			raw, err := readSkillEntryBody(entry, maxSkillBodyBytes)
			if err != nil {
				return SkillEntry{}, "", err
			}
			return entry, string(raw), nil
		}
	}
	return SkillEntry{}, "", os.ErrNotExist
}

func skillSearchRoots(workspacePath, homeDir string) []skillRootSpec {
	var roots []skillRootSpec
	ws := strings.TrimSpace(workspacePath)
	if ws != "" {
		if expanded, err := ExpandTilde(ws); err == nil {
			ws = expanded
		}
		roots = append(roots,
			skillRootSpec{dir: filepath.Join(ws, ".qwg", "skills"), source: SkillSourceProject},
			skillRootSpec{dir: filepath.Join(ws, ".agents", "skills"), source: SkillSourceProject},
			skillRootSpec{dir: filepath.Join(ws, ".claude", "skills"), source: SkillSourceProject},
		)
	}

	home := strings.TrimSpace(homeDir)
	if home == "" {
		if detected, err := os.UserHomeDir(); err == nil {
			home = detected
		}
	}
	if home != "" {
		roots = append(roots,
			skillRootSpec{dir: filepath.Join(home, ".qwg", "skills"), source: SkillSourceQwg},
			skillRootSpec{dir: filepath.Join(home, ".agents", "skills"), source: SkillSourceGlobal},
			skillRootSpec{dir: filepath.Join(home, ".claude", "skills"), source: SkillSourceGlobal},
			skillRootSpec{dir: filepath.Join(home, ".hermes", "skills"), source: SkillSourceGlobal},
			skillRootSpec{dir: filepath.Join(home, ".codex", "skills"), source: SkillSourceGlobal},
			skillRootSpec{dir: filepath.Join(home, ".copilot", "skills"), source: SkillSourceGlobal},
			skillRootSpec{dir: filepath.Join(home, ".omp", "skills"), source: SkillSourceGlobal},
			skillRootSpec{dir: filepath.Join(home, ".config", "opencode", "skills"), source: SkillSourceGlobal},
			skillRootSpec{dir: filepath.Join(home, ".gemini", "config", "skills"), source: SkillSourceGlobal},
		)
	}
	return roots
}

func skillSourceRank(s SkillSource) int {
	switch s {
	case SkillSourceProject:
		return 0
	case SkillSourceQwg:
		return 1
	case SkillSourceGlobal:
		return 2
	case SkillSourceBuiltin:
		return 3
	default:
		return 4
	}
}

// collectSkillFiles returns <root>/<skill>/SKILL.md and one-level nested <root>/<cat>/<skill>/SKILL.md.
func collectSkillFiles(root string) []string {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var found []string
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		subDir := filepath.Join(root, name)
		if info, err := os.Stat(subDir); err != nil || !info.IsDir() {
			continue
		}
		direct := filepath.Join(subDir, "SKILL.md")
		if isRegularFile(direct) {
			found = append(found, direct)
			continue
		}
		nestedEntries, err := os.ReadDir(subDir)
		if err != nil {
			continue
		}
		for _, ne := range nestedEntries {
			if strings.HasPrefix(ne.Name(), ".") {
				continue
			}
			nestedDir := filepath.Join(subDir, ne.Name())
			if info, err := os.Stat(nestedDir); err != nil || !info.IsDir() {
				continue
			}
			candidate := filepath.Join(nestedDir, "SKILL.md")
			if isRegularFile(candidate) {
				found = append(found, candidate)
			}
		}
	}
	sort.Strings(found)
	return found
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // SKILL.md paths are discovered under known skill roots
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, maxBytes))
}

func parseSkillFrontmatter(content, fallbackName string) (name, desc string) {
	name = strings.TrimSpace(fallbackName)
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	end := findFrontmatterEnd(lines)
	if end < 0 {
		return name, ""
	}

	var descParts []string
	inDescFolded := false
	for i := 1; i < end; i++ {
		if inDescFolded {
			if part, cont := parseFoldedLine(lines[i]); cont {
				if part != "" {
					descParts = append(descParts, part)
				}
				continue
			}
			inDescFolded = false
		}
		key, val, ok := parseFrontmatterKV(lines[i])
		if !ok {
			continue
		}
		inDescFolded = applyFrontmatterField(key, val, &name, &desc)
	}
	if desc == "" && len(descParts) > 0 {
		desc = strings.Join(descParts, " ")
	}
	return name, desc
}

func applyFrontmatterField(key, val string, name, desc *string) bool {
	if key == "name" {
		if unq := unquoteYAMLValue(val); unq != "" {
			*name = unq
		}
		return false
	}
	if key != "description" {
		return false
	}
	if val == ">" || val == "|" || val == ">-" || val == "|-" {
		return true
	}
	*desc = unquoteYAMLValue(val)
	return false
}

func findFrontmatterEnd(lines []string) int {
	if len(lines) < 3 || strings.TrimSpace(lines[0]) != "---" {
		return -1
	}
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			return i
		}
	}
	return -1
}

func parseFoldedLine(rawLine string) (string, bool) {
	if len(rawLine) == 0 || (rawLine[0] != ' ' && rawLine[0] != '\t') {
		return "", false
	}
	return strings.TrimSpace(rawLine), true
}

func parseFrontmatterKV(rawLine string) (key, val string, ok bool) {
	trimmed := strings.TrimSpace(rawLine)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") {
		return "", "", false
	}
	colon := strings.IndexByte(trimmed, ':')
	if colon <= 0 {
		return "", "", false
	}
	return strings.TrimSpace(trimmed[:colon]), strings.TrimSpace(trimmed[colon+1:]), true
}

func unquoteYAMLValue(val string) string {
	val = strings.TrimSpace(val)
	if len(val) >= 2 {
		if (val[0] == '\'' && val[len(val)-1] == '\'') || (val[0] == '"' && val[len(val)-1] == '"') {
			return strings.TrimSpace(val[1 : len(val)-1])
		}
	}
	return val
}

// FormatSkillHeaderLine formats one deterministic "- name: description" bullet capped to <= 160 runes.
func FormatSkillHeaderLine(entry SkillEntry) string {
	name := strings.TrimSpace(entry.Name)
	desc := strings.Join(strings.Fields(entry.Description), " ")
	if desc == "" {
		return "- " + name
	}
	runes := []rune(desc)
	if len(runes) > 160 {
		desc = strings.TrimSpace(string(runes[:157])) + "..."
	}
	return "- " + name + ": " + desc
}

// ValidateSkillMarkdown checks a composed SKILL.md body against the discovery bounds
// and the frontmatter contract (non-empty name and description), returning the
// parsed pair. Used by manage_skills before any write (spec 09 §4).
func ValidateSkillMarkdown(body string) (name, desc string, err error) {
	if strings.TrimSpace(body) == "" {
		return "", "", errors.New("config: skill body must not be empty")
	}
	if len(body) > maxSkillBodyBytes {
		return "", "", fmt.Errorf("config: skill body exceeds %d bytes", maxSkillBodyBytes)
	}
	name, desc = parseSkillFrontmatter(body, "")
	if strings.TrimSpace(name) == "" || strings.TrimSpace(desc) == "" {
		return "", "", errors.New("config: SKILL.md requires frontmatter with name and description")
	}
	return name, desc, nil
}
