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

	"github.com/qwegnai/qwegn-agent/internal/sandbox"
)

const maxSearchFileBytes = 2 * 1024 * 1024

type searchFilesArgs struct {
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
	if env.Jail == nil || env.Jail.WorkspaceRoot() == nil {
		return Output{}, ErrNoWorkspace
	}

	re, err := compileSearchPattern(args)
	if err != nil {
		return Output{}, err
	}
	maxMatches := args.MaxResults
	if maxMatches <= 0 || maxMatches > MaxSearchMatches {
		maxMatches = MaxSearchMatches
	}

	root := env.Jail.WorkspaceRoot()
	state := &searchState{
		root:       root,
		gi:         LoadGitignore(root),
		re:         re,
		fileGlob:   args.Glob,
		maxMatches: maxMatches,
	}
	if err := state.runFromPath(ctx, args.Path); err != nil {
		return Output{}, err
	}
	if state.matches == 0 {
		return Output{Raw: []byte("No matches found.\n")}, nil
	}
	if state.truncated {
		fmt.Fprintf(&state.out, "\n... [truncated at %d matches / %d bytes] ...\n", state.matches, state.out.Len())
	}
	return Output{Raw: []byte(state.out.String())}, nil
}

func compileSearchPattern(args searchFilesArgs) (*regexp.Regexp, error) {
	if args.Pattern == "" {
		return nil, fmt.Errorf("%w: search_files requires non-empty pattern", ErrInvalidArgs)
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

type searchState struct {
	root       *os.Root
	gi         *GitignoreMatcher
	re         *regexp.Regexp
	fileGlob   string
	maxMatches int
	matches    int
	truncated  bool
	out        strings.Builder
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
	if !info.IsDir() {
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
	if s.fileGlob != "" {
		if ok, _ := path.Match(s.fileGlob, name); !ok {
			return nil
		}
	}
	return s.searchOneFile(ctx, childRel)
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
	entry := fmt.Sprintf("%s:%d:%s\n", relPath, lineNo, clipped)
	if s.matches >= s.maxMatches || s.out.Len()+len(entry) > MaxSearchBytes {
		s.truncated = true
		return false
	}
	s.out.WriteString(entry)
	s.matches++
	return true
}
