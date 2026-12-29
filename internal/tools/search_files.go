package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
)

const (
	maxSearchFileBytes   = 2 * 1024 * 1024
	maxSearchFileResults = 200
)

type searchFilesArgs struct {
	Mode            string `json:"mode"`
	Pattern         string `json:"pattern"`
	Path            string `json:"path"`
	Glob            string `json:"glob"`
	Literal         bool   `json:"literal"`
	CaseInsensitive bool   `json:"case_insensitive"`
	MaxResults      int    `json:"max_results"`
}

func executeSearchFiles(ctx context.Context, env ExecEnv, rawArgs json.RawMessage) (Output, error) {
	if err := ctx.Err(); err != nil {
		return Output{}, err
	}
	var args searchFilesArgs
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return Output{}, err
	}
	if env.Jail == nil {
		return Output{}, ErrNoWorkspace
	}

	mode, re, maxMatches, err := prepareSearchParams(args)
	if err != nil {
		return Output{}, err
	}
	filesOnly := mode == "files"

	target, err := resolveSearchTarget(env.Jail, args.Path)
	if err != nil {
		return Output{}, err
	}
	state := &searchState{
		root:       target.Root,
		gi:         LoadGitignore(target.Root),
		re:         re,
		fileGlob:   strings.TrimPrefix(args.Glob, "./"),
		filesOnly:  filesOnly,
		maxMatches: maxMatches,
		display:    searchDisplayRoot(target),
	}
	if err := state.runFromPath(ctx, target.RelPath); err != nil {
		return Output{}, err
	}
	return formatSearchOutput(state, filesOnly), nil
}

func prepareSearchParams(args searchFilesArgs) (string, *regexp.Regexp, int, error) {
	mode, err := resolveSearchMode(args)
	if err != nil {
		return "", nil, 0, err
	}
	if err := validateFileGlob(args.Glob); err != nil {
		return "", nil, 0, err
	}
	re, err := compileOptionalSearchPattern(args)
	if err != nil {
		return "", nil, 0, err
	}
	return mode, re, resolveMaxSearchResults(args.MaxResults, mode == "files"), nil
}

func resolveSearchTarget(jail *sandbox.WorkspaceJail, rawPath string) (sandbox.ResolvedTarget, error) {
	target, err := jail.Resolve(rawPath, false)
	if err != nil {
		if jail.WorkspaceRoot() == nil && errors.Is(err, sandbox.ErrPathEscaped) {
			if sc, _, _ := config.ClassifyVirtualPath(rawPath); sc == config.VirtualNone && !strings.HasPrefix(rawPath, "/") {
				return sandbox.ResolvedTarget{}, ErrNoWorkspace
			}
		}
		return sandbox.ResolvedTarget{}, err
	}
	return target, nil
}

func formatSearchOutput(state *searchState, filesOnly bool) Output {
	if state.matches == 0 {
		return Output{Raw: []byte("No matches found.\n")}
	}
	if state.truncated {
		unit := "matches"
		if filesOnly {
			unit = "files"
		}
		fmt.Fprintf(&state.out, "\n... [truncated at %d %s / %d bytes] ...\n", state.matches, unit, state.out.Len())
	}
	return Output{Raw: []byte(state.out.String())}
}

func resolveSearchMode(args searchFilesArgs) (string, error) {
	mode := strings.TrimSpace(args.Mode)
	switch mode {
	case "":
		if args.Pattern != "" {
			return "content", nil
		}
		if args.Glob != "" || args.Path != "" {
			return "files", nil
		}
		return "", fmt.Errorf("%w: search_files requires pattern, glob, path, or mode=\"files\"", ErrInvalidArgs)
	case "content":
		if args.Pattern == "" {
			return "", fmt.Errorf("%w: search_files requires non-empty pattern in content mode", ErrInvalidArgs)
		}
		return "content", nil
	case "files":
		return "files", nil
	default:
		return "", fmt.Errorf("%w: unknown search_files mode %q", ErrInvalidArgs, args.Mode)
	}
}

func resolveMaxSearchResults(requested int, filesOnly bool) int {
	capLimit := MaxSearchMatches
	if filesOnly {
		capLimit = maxSearchFileResults
	}
	if requested <= 0 || requested > capLimit {
		return capLimit
	}
	return requested
}

func compileOptionalSearchPattern(args searchFilesArgs) (*regexp.Regexp, error) {
	if args.Pattern == "" {
		return nil, nil
	}
	expr := args.Pattern
	if args.Literal {
		expr = regexp.QuoteMeta(expr)
	}
	if args.CaseInsensitive {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid regex %q: %w", ErrInvalidArgs, args.Pattern, err)
	}
	return re, nil
}

func validateFileGlob(glob string) error {
	clean := strings.TrimPrefix(glob, "./")
	if clean == "" {
		return nil
	}
	if !strings.Contains(clean, "**") {
		if _, err := path.Match(clean, "x"); err != nil {
			return fmt.Errorf("%w: invalid glob %q: %w", ErrInvalidArgs, glob, err)
		}
		return nil
	}
	for seg := range strings.SplitSeq(clean, "/") {
		if seg == "**" || seg == "" {
			continue
		}
		if _, err := path.Match(seg, "x"); err != nil {
			return fmt.Errorf("%w: invalid glob %q: %w", ErrInvalidArgs, glob, err)
		}
	}
	return nil
}

type searchState struct {
	root       *os.Root
	gi         *GitignoreMatcher
	re         *regexp.Regexp
	fileGlob   string
	filesOnly  bool
	maxMatches int
	matches    int
	truncated  bool
	display    string // "" for workspace-relative output; canonical absolute root prefix for external targets.
	out        strings.Builder
}

func searchDisplayRoot(target sandbox.ResolvedTarget) string {
	switch target.Scope {
	case sandbox.TargetArtifacts:
		return config.VirtualArtifacts.Prefix()
	case sandbox.TargetScratch:
		return config.VirtualScratch.Prefix()
	case sandbox.TargetWorkspace, sandbox.TargetExtraRoot, sandbox.TargetExternal:
		if target.External {
			return target.Canonical
		}
		return ""
	default:
		if target.External {
			return target.Canonical
		}
		return ""
	}
}

func (s *searchState) displayPath(relPath string) string {
	if s.display == "" || relPath == "." {
		return relPath
	}
	if s.display == "." {
		return relPath
	}
	return s.display + "/" + relPath
}

func (s *searchState) runFromPath(ctx context.Context, rawPath string) error {
	if rawPath == "" || rawPath == "." {
		return s.walkDir(ctx, ".")
	}
	clean, err := sandbox.CleanRelPath(rawPath)
	if err != nil {
		return err
	}
	info, err := s.root.Lstat(clean)
	if err != nil {
		return fmt.Errorf("search_files %q: %w", clean, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: symlink %q not followed", sandbox.ErrSymlinkBlocked, clean)
	}
	loadGitignoreAncestors(s.root, s.gi, clean)
	if !info.IsDir() {
		if s.filesOnly {
			if matchFileGlob(s.fileGlob, clean, path.Base(clean)) && (s.re == nil || s.re.MatchString(clean)) {
				s.appendFilePath(clean)
			}
			return nil
		}
		return s.searchOneFile(ctx, clean)
	}
	return s.walkDir(ctx, clean)
}

func (s *searchState) walkDir(ctx context.Context, relDir string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.truncated {
		return nil
	}
	if relDir != "." && relDir != "" {
		s.gi.LoadDir(s.root, relDir)
	}

	entries, ok := s.readSortedDir(relDir)
	if !ok {
		return nil
	}
	for _, entry := range entries {
		if err := s.visitEntry(ctx, relDir, entry); err != nil {
			return err
		}
		if s.truncated {
			return nil
		}
	}
	return nil
}

func (s *searchState) readSortedDir(relDir string) ([]os.DirEntry, bool) {
	dir, err := s.root.Open(relDir)
	if err != nil {
		return nil, false
	}
	entries, err := dir.ReadDir(-1)
	_ = dir.Close()
	if err != nil {
		return nil, false
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	return entries, true
}

func (s *searchState) visitEntry(ctx context.Context, relDir string, entry os.DirEntry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if entry.Type()&os.ModeSymlink != 0 {
		return nil
	}
	name := entry.Name()
	childRel := name
	if relDir != "." && relDir != "" {
		childRel = path.Join(relDir, name)
	}
	if entry.IsDir() {
		if name == ".git" || s.gi.Match(childRel, true) {
			return nil
		}
		return s.walkDir(ctx, childRel)
	}
	if !entry.Type().IsRegular() || s.gi.Match(childRel, false) {
		return nil
	}
	return s.visitFile(ctx, childRel, name)
}

func (s *searchState) visitFile(ctx context.Context, childRel, name string) error {
	if !matchFileGlob(s.fileGlob, childRel, name) {
		return nil
	}
	if s.filesOnly {
		if s.re == nil || s.re.MatchString(childRel) {
			s.appendFilePath(childRel)
		}
		return nil
	}
	return s.searchOneFile(ctx, childRel)
}

func matchFileGlob(glob, relPath, baseName string) bool {
	if glob == "" {
		return true
	}
	if !strings.Contains(glob, "/") {
		ok, _ := path.Match(glob, baseName)
		return ok
	}
	if !strings.Contains(glob, "**") {
		ok, _ := path.Match(glob, relPath)
		return ok
	}
	return matchDoublestarSegments(strings.Split(glob, "/"), strings.Split(relPath, "/"))
}

func matchDoublestarSegments(patSegs, pathSegs []string) bool {
	if len(patSegs) == 0 {
		return len(pathSegs) == 0
	}
	if patSegs[0] == "**" {
		for len(patSegs) > 1 && patSegs[1] == "**" {
			patSegs = patSegs[1:]
		}
		if matchDoublestarSegments(patSegs[1:], pathSegs) {
			return true
		}
		return len(pathSegs) > 0 && matchDoublestarSegments(patSegs, pathSegs[1:])
	}
	if len(pathSegs) == 0 {
		return false
	}
	ok, _ := path.Match(patSegs[0], pathSegs[0])
	return ok && matchDoublestarSegments(patSegs[1:], pathSegs[1:])
}

func (s *searchState) appendFilePath(relPath string) bool {
	entry := s.displayPath(relPath) + "\n"
	if s.matches >= s.maxMatches || s.out.Len()+len(entry) > MaxSearchBytes {
		s.truncated = true
		return false
	}
	s.out.WriteString(entry)
	s.matches++
	return true
}

func (s *searchState) searchOneFile(ctx context.Context, relPath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f, err := s.root.Open(relPath)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()

	probe := make([]byte, binaryProbeBytes)
	n, readErr := io.ReadFull(f, probe)
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return nil
	}
	probe = probe[:n]
	if looksBinary(probe) {
		return nil
	}
	s.scanFileLines(relPath, io.LimitReader(io.MultiReader(bytes.NewReader(probe), f), maxSearchFileBytes))
	return nil
}

func (s *searchState) scanFileLines(relPath string, r io.Reader) {
	br := bufio.NewReaderSize(r, 16*1024)
	lineNo := 0
	for {
		line, err := br.ReadString('\n')
		if len(line) == 0 && err != nil {
			return
		}
		lineNo++
		cleanLine := strings.TrimRight(line, "\r\n")
		if s.re.MatchString(cleanLine) && !s.appendMatch(relPath, lineNo, cleanLine) {
			return
		}
		if err != nil {
			return
		}
	}
}

func (s *searchState) appendMatch(relPath string, lineNo int, cleanLine string) bool {
	clipped := cleanLine
	if len(clipped) > 512 {
		clipped = truncateUTF8(clipped, 500) + "..."
	}
	entry := fmt.Sprintf("%s:%d:%s\n", s.displayPath(relPath), lineNo, clipped)
	if s.matches >= s.maxMatches || s.out.Len()+len(entry) > MaxSearchBytes {
		s.truncated = true
		return false
	}
	s.out.WriteString(entry)
	s.matches++
	return true
}
