package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

const (
	// MaxInstructionFileBytes bounds each discovered AGENTS.md file before formatting.
	MaxInstructionFileBytes = 16 * 1024
	// MaxInstructionTotalBytes bounds combined AGENTS.md content across all scopes.
	MaxInstructionTotalBytes   = 24 * 1024
	maxInstructionRawReadBytes = MaxInstructionFileBytes + 1
)

// InstructionSource identifies the scope of a discovered AGENTS.md instruction file.
type InstructionSource string

const (
	InstructionSourceGlobal     InstructionSource = "global"
	InstructionSourceQwgGlobal  InstructionSource = "qwg-global"
	InstructionSourceProject    InstructionSource = "project"
	InstructionSourceQwgProject InstructionSource = "qwg-project"
)

// InstructionFile holds one loaded, normalized, and bounded AGENTS.md instruction file.
type InstructionFile struct {
	Source      InstructionSource `json:"source"`
	Label       string            `json:"label"`
	Path        string            `json:"path"`
	Content     string            `json:"content"`
	ContentHash string            `json:"-"`
	Truncated   bool              `json:"truncated,omitempty"`
}

// DiscoverInstructions loads common global/project and Qwegn-specific AGENTS.md files
// in broadest-to-most-specific precedence order, strictly avoiding other-agent configs.
func DiscoverInstructions(workspacePath, agentDataDir, homeDir string) []InstructionFile {
	home := expandCleanDir(homeDir)
	qwgDir := resolveQwgInstructionsDir(agentDataDir, home)
	ws := expandCleanDir(workspacePath)

	seenPaths := make(map[string]struct{}, 4)
	seenHashes := make(map[string]struct{}, 4)
	var entries []InstructionFile

	add := func(entry InstructionFile, ok bool) {
		if !ok {
			return
		}
		if _, dup := seenPaths[entry.Path]; dup {
			return
		}
		if _, dup := seenHashes[entry.ContentHash]; dup {
			return
		}
		seenPaths[entry.Path] = struct{}{}
		seenHashes[entry.ContentHash] = struct{}{}
		entries = append(entries, entry)
	}

	if home != "" {
		add(loadGlobalInstructionFile(
			filepath.Join(home, ".agents", "AGENTS.md"),
			InstructionSourceGlobal,
			"~/.agents/AGENTS.md",
		))
	}
	if qwgDir != "" {
		add(loadGlobalInstructionFile(
			filepath.Join(qwgDir, "AGENTS.md"),
			InstructionSourceQwgGlobal,
			"~/.qwg/AGENTS.md",
		))
	}
	if ws != "" {
		if root, err := os.OpenRoot(ws); err == nil {
			defer func() { _ = root.Close() }()
			add(loadWorkspaceInstructionFile(root, ws, "AGENTS.md", InstructionSourceProject))
			add(loadWorkspaceInstructionFile(root, ws, filepath.ToSlash(filepath.Join(".qwg", "AGENTS.md")), InstructionSourceQwgProject))
		}
	}

	return applyInstructionTotalBudget(entries, MaxInstructionTotalBytes)
}

// FormatInstructionsSection renders discovered instruction files as a bounded prompt block.
func FormatInstructionsSection(entries []InstructionFile) string {
	if len(entries) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("<agent_instructions>\n")
	b.WriteString("User and project instruction files loaded in precedence order (later entries override earlier ones). Safety, sandbox, and approval policies always take precedence.\n")
	for _, entry := range entries {
		b.WriteByte('\n')
		fmt.Fprintf(&b, "<instruction_file scope=%q source=%q>\n", entry.Source, entry.Label)
		b.WriteString(entry.Content)
		if entry.Truncated {
			b.WriteString("\n... (truncated)")
		}
		b.WriteString("\n</instruction_file>\n")
	}
	b.WriteString("</agent_instructions>")
	return b.String()
}

func expandCleanDir(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if expanded, err := ExpandTilde(trimmed); err == nil {
		trimmed = expanded
	}
	return filepath.Clean(trimmed)
}

func resolveQwgInstructionsDir(agentDataDir, expandedHome string) string {
	if qwg := expandCleanDir(agentDataDir); qwg != "" {
		return qwg
	}
	if expandedHome != "" {
		return filepath.Join(expandedHome, ".qwg")
	}
	return ""
}

func loadGlobalInstructionFile(path string, source InstructionSource, label string) (InstructionFile, bool) {
	f, err := os.Open(path) //nolint:gosec // reading known global AGENTS.md instruction paths
	if err != nil {
		return InstructionFile{}, false
	}
	defer func() { _ = f.Close() }()
	return readInstructionFromFile(f, path, source, label)
}

func loadWorkspaceInstructionFile(root *os.Root, ws, relPath string, source InstructionSource) (InstructionFile, bool) {
	f, err := root.Open(relPath)
	if err != nil {
		return InstructionFile{}, false
	}
	defer func() { _ = f.Close() }()
	return readInstructionFromFile(f, filepath.Join(ws, filepath.FromSlash(relPath)), source, relPath)
}

func readInstructionFromFile(f *os.File, displayPath string, source InstructionSource, label string) (InstructionFile, bool) {
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return InstructionFile{}, false
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxInstructionRawReadBytes))
	if err != nil || len(raw) == 0 || bytes.IndexByte(raw, 0) >= 0 {
		return InstructionFile{}, false
	}

	readTruncated := len(raw) > MaxInstructionFileBytes
	if readTruncated {
		cut := MaxInstructionFileBytes
		for cut > 0 && !utf8.RuneStart(raw[cut]) {
			cut--
		}
		raw = raw[:cut]
	}

	normalized := strings.TrimSpace(strings.ReplaceAll(string(raw), "\r\n", "\n"))
	if normalized == "" {
		return InstructionFile{}, false
	}

	sum := sha256.Sum256([]byte(normalized))
	canonPath := canonicalInstructionPath(displayPath)

	content := normalized
	truncated := readTruncated
	if truncated {
		if nl := strings.LastIndexByte(content, '\n'); nl >= (MaxInstructionFileBytes*3)/4 {
			content = strings.TrimRight(content[:nl], " \t\n")
		}
	}
	if len(content) > MaxInstructionFileBytes {
		content = truncateInstructionUTF8(content, MaxInstructionFileBytes)
		truncated = true
	}

	return InstructionFile{
		Source:      source,
		Label:       label,
		Path:        canonPath,
		Content:     content,
		ContentHash: hex.EncodeToString(sum[:]),
		Truncated:   truncated,
	}, true
}

func canonicalInstructionPath(path string) string {
	clean := filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	return clean
}

func applyInstructionTotalBudget(entries []InstructionFile, totalBudget int) []InstructionFile {
	if len(entries) == 0 {
		return nil
	}
	total := 0
	for _, e := range entries {
		total += len(e.Content)
	}
	if total <= totalBudget {
		return entries
	}

	remaining := totalBudget
	keep := make([]bool, len(entries))
	// Allocate budget from most-specific to broadest so project rules win.
	for i := len(entries) - 1; i >= 0; i-- {
		if remaining <= 0 {
			continue
		}
		if len(entries[i].Content) <= remaining {
			keep[i] = true
			remaining -= len(entries[i].Content)
			continue
		}
		trimmed := truncateInstructionUTF8(entries[i].Content, remaining)
		if trimmed == "" {
			continue
		}
		entries[i].Content = trimmed
		entries[i].Truncated = true
		keep[i] = true
		remaining = 0
	}

	out := make([]InstructionFile, 0, len(entries))
	for i, e := range entries {
		if keep[i] {
			out = append(out, e)
		}
	}
	return out
}

func truncateInstructionUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	if cut == 0 {
		return ""
	}
	if nl := strings.LastIndexByte(s[:cut], '\n'); nl >= (maxBytes*3)/4 {
		cut = nl
	}
	return strings.TrimRight(s[:cut], " \t\n")
}
