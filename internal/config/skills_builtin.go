package config

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
)

const (
	builtinSkillRootDir = "builtin_skills"
	builtinURIPrologue  = "builtin://"
)

//go:embed builtin_skills/*/*.md
var builtinSkillsFS embed.FS

func builtinSkillEntries() []SkillEntry {
	dirs, err := fs.ReadDir(builtinSkillsFS, builtinSkillRootDir)
	if err != nil {
		return nil
	}
	out := make([]SkillEntry, 0, len(dirs))
	for _, dir := range dirs {
		if !dir.IsDir() || strings.HasPrefix(dir.Name(), ".") {
			continue
		}
		relPath := path.Join(builtinSkillRootDir, dir.Name(), "SKILL.md")
		raw, err := readBuiltinSkillBytes(relPath, maxSkillFileBytes)
		if err != nil {
			continue
		}
		name, desc := parseSkillFrontmatter(string(raw), dir.Name())
		if name == "" {
			continue
		}
		sum := sha256.Sum256(raw)
		out = append(out, SkillEntry{
			Name:        name,
			Description: desc,
			Source:      SkillSourceBuiltin,
			Path:        builtinURIPrologue + path.Join(dir.Name(), "SKILL.md"),
			ContentHash: hex.EncodeToString(sum[:]),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out
}

func readBuiltinSkillBytes(relPath string, maxBytes int64) ([]byte, error) {
	f, err := builtinSkillsFS.Open(relPath)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, maxBytes))
}

func readSkillEntryBody(entry SkillEntry, maxBytes int64) ([]byte, error) {
	if entry.Source == SkillSourceBuiltin || strings.HasPrefix(entry.Path, builtinURIPrologue) {
		rel := strings.TrimPrefix(entry.Path, builtinURIPrologue)
		rel = path.Clean(rel)
		if rel == "" || rel == "." || strings.HasPrefix(rel, "..") || strings.HasPrefix(rel, "/") {
			return nil, os.ErrNotExist
		}
		return readBuiltinSkillBytes(path.Join(builtinSkillRootDir, rel), maxBytes)
	}
	return readBoundedFile(entry.Path, maxBytes)
}
