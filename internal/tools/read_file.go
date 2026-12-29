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
	"sort"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

type readFileArgs struct {
	Path       string `json:"path"`
	BlobID     string `json:"blob_id"`
	OffsetLine int    `json:"offset_line"`
	LimitLines int    `json:"limit_lines"`
}

func executeReadFile(ctx context.Context, env ExecEnv, blobs BlobStore, rawArgs json.RawMessage) (Output, error) {
	if err := ctx.Err(); err != nil {
		return Output{}, err
	}
	var args readFileArgs
	if err := decodeStrictArgs(rawArgs, &args); err != nil {
		return Output{}, err
	}
	offset, limit := normalizeReadWindow(args.OffsetLine, args.LimitLines)
	if args.BlobID != "" {
		return readBlobSpill(ctx, env, blobs, args.BlobID, offset, limit)
	}
	return readWorkspaceFile(env, args.Path, offset, limit)
}

func normalizeReadWindow(offset, limit int) (int, int) {
	if offset <= 0 {
		offset = 1
	}
	if limit <= 0 || limit > MaxReadFileLines {
		limit = MaxReadFileLines
	}
	return offset, limit
}

const maxDirListEntries = 200

func readWorkspaceFile(env ExecEnv, relPath string, offset, limit int) (Output, error) {
	if relPath == "" {
		return Output{}, fmt.Errorf("%w: read_file requires path or blob_id", ErrInvalidArgs)
	}
	if env.Jail == nil {
		return Output{}, ErrNoWorkspace
	}

	target, err := env.Jail.Resolve(relPath, false)
	if err != nil {
		if env.Jail.WorkspaceRoot() == nil && errors.Is(err, sandbox.ErrPathEscaped) {
			if sc, _, _ := config.ClassifyVirtualPath(relPath); sc == config.VirtualNone && !strings.HasPrefix(relPath, "/") {
				return Output{}, ErrNoWorkspace
			}
		}
		return Output{}, err
	}
	root := target.Root
	clean, err := cleanReadPath(root, target.RelPath)
	if err != nil {
		return Output{}, err
	}
	f, err := root.Open(clean)
	if err != nil {
		return Output{}, fmt.Errorf("read_file %q: %w", clean, err)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return Output{}, fmt.Errorf("read_file stat %q: %w", clean, err)
	}
	if info.IsDir() {
		return listWorkspaceDir(root, clean, f, offset, min(limit, maxDirListEntries))
	}

	formatted, err := paginateTextReader(f, clean, offset, limit)
	if err != nil {
		return Output{}, err
	}
	return Output{Raw: []byte(formatted)}, nil
}

func cleanReadPath(root *os.Root, relPath string) (string, error) {
	if strings.TrimSpace(relPath) == "." {
		return ".", nil
	}
	clean, err := sandbox.CleanRelPath(relPath)
	if err != nil {
		return "", err
	}
	info, err := root.Lstat(clean)
	if err != nil {
		return "", fmt.Errorf("read_file %q: %w", clean, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: symlink %q not followed", sandbox.ErrSymlinkBlocked, clean)
	}
	return clean, nil
}

func listWorkspaceDir(root *os.Root, clean string, dir *os.File, offset, limit int) (Output, error) {
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return Output{}, fmt.Errorf("read_file readdir %q: %w", clean, err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })

	gi := LoadGitignore(root)
	loadGitignoreAncestors(root, gi, clean)

	visible := filterVisibleDirEntries(clean, entries, gi)
	total := len(visible)
	if total == 0 {
		return Output{Raw: []byte(fmt.Sprintf("[empty directory %s]\n", clean))}, nil
	}
	if offset > total {
		return Output{Raw: []byte(fmt.Sprintf("[offset %d past end (%d total entries)]\n", offset, total))}, nil
	}

	var body strings.Builder
	emitted := 0
	for idx := offset - 1; idx < total && emitted < limit; idx++ {
		line := formatDirEntryLine(idx+1, visible[idx])
		if emitted > 0 && body.Len()+len(line) > MaxReadFileBytes {
			break
		}
		body.WriteString(line)
		emitted++
	}

	var out strings.Builder
	fmt.Fprintf(&out, "Directory %s (%d/%d entries):\n", clean, emitted, total)
	out.WriteString(body.String())
	if offset-1+emitted < total {
		fmt.Fprintf(&out, "\n... [truncated; next offset_line=%d (%d total entries)] ...\n", offset+emitted, total)
	}
	return Output{Raw: []byte(out.String())}, nil
}

func loadGitignoreAncestors(root *os.Root, gi *GitignoreMatcher, clean string) {
	if clean == "." || clean == "" {
		return
	}
	cur := ""
	for part := range strings.SplitSeq(clean, "/") {
		if cur == "" {
			cur = part
		} else {
			cur += "/" + part
		}
		gi.LoadDir(root, cur)
	}
}

func filterVisibleDirEntries(clean string, entries []os.DirEntry, gi *GitignoreMatcher) []os.DirEntry {
	visible := make([]os.DirEntry, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if name == ".git" {
			continue
		}
		childRel := name
		if clean != "." && clean != "" {
			childRel = path.Join(clean, name)
		}
		if gi.Match(childRel, entry.IsDir()) {
			continue
		}
		visible = append(visible, entry)
	}
	return visible
}

func formatDirEntryLine(index int, entry os.DirEntry) string {
	name := entry.Name()
	if entry.Type()&os.ModeSymlink != 0 {
		return fmt.Sprintf("%d|%s -> [symlink]\n", index, name)
	}
	if entry.IsDir() {
		return fmt.Sprintf("%d|%s/\n", index, name)
	}
	if info, err := entry.Info(); err == nil {
		return fmt.Sprintf("%d|%s (%d B)\n", index, name, info.Size())
	}
	return fmt.Sprintf("%d|%s\n", index, name)
}

func readBlobSpill(ctx context.Context, env ExecEnv, blobs BlobStore, blobID string, offset, limit int) (Output, error) {
	if !store.ValidateSHA256(blobID) {
		return Output{}, fmt.Errorf("%w: invalid blob_id %q", ErrInvalidArgs, blobID)
	}
	if blobs == nil {
		return Output{}, errors.New("read_file: blob store unavailable")
	}
	owned, err := blobs.BlobOwnedBySession(ctx, env.SessionID, blobID)
	if err != nil {
		return Output{}, fmt.Errorf("read_file: check blob ownership: %w", err)
	}
	if !owned {
		return Output{}, fmt.Errorf("read_file: blob %q does not belong to active session", blobID)
	}

	var r io.Reader
	if env.Jail != nil && env.Jail.BlobsRoot() != nil {
		f, openErr := env.Jail.BlobsRoot().Open(blobID[:2] + "/" + blobID)
		if openErr != nil {
			return Output{}, fmt.Errorf("read_file: open blob %q: %w", blobID, openErr)
		}
		defer func() { _ = f.Close() }()
		r = f
	} else {
		_, data, getErr := blobs.GetBlob(ctx, blobID)
		if getErr != nil {
			return Output{}, fmt.Errorf("read_file: get blob %q: %w", blobID, getErr)
		}
		r = bytes.NewReader(data)
	}

	formatted, err := paginateTextReader(r, "blob:"+blobID[:12], offset, limit)
	if err != nil {
		return Output{}, err
	}
	return Output{Raw: []byte(formatted)}, nil
}

func paginateTextReader(r io.Reader, label string, offset, limit int) (string, error) {
	probe, err := readBinaryProbe(r, label)
	if err != nil {
		return "", err
	}
	br := bufio.NewReaderSize(io.MultiReader(bytes.NewReader(probe), r), 16*1024)
	return collectPaginatedLines(br, label, offset, limit)
}

func readBinaryProbe(r io.Reader, label string) ([]byte, error) {
	probe := make([]byte, binaryProbeBytes)
	n, err := io.ReadFull(r, probe)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, fmt.Errorf("read_file %s: %w", label, err)
	}
	probe = probe[:n]
	if looksBinary(probe) {
		return nil, fmt.Errorf("%w: %s contains NUL bytes", ErrBinaryFile, label)
	}
	return probe, nil
}

type paginationState struct {
	sb          strings.Builder
	offset      int
	limit       int
	lineNo      int
	emitted     int
	emittedByte int
	nextOffset  int
	truncated   bool
}

func (p *paginationState) consumeLine(line string) bool {
	p.lineNo++
	if p.lineNo < p.offset {
		return true
	}
	formatted := fmt.Sprintf("%d|%s\n", p.lineNo, strings.TrimRight(line, "\r\n"))
	if p.emitted >= p.limit || (p.emitted > 0 && p.emittedByte+len(formatted) > MaxReadFileBytes) {
		p.truncated = true
		if p.nextOffset == 0 {
			p.nextOffset = p.lineNo
		}
		return p.lineNo <= p.offset+p.limit+2000
	}
	if len(formatted) > MaxReadFileBytes {
		formatted = truncateUTF8(formatted, MaxReadFileBytes-24) + "...[line clipped]\n"
		p.truncated = true
	}
	p.sb.WriteString(formatted)
	p.emitted++
	p.emittedByte += len(formatted)
	return true
}

func collectPaginatedLines(br *bufio.Reader, label string, offset, limit int) (string, error) {
	st := &paginationState{offset: offset, limit: limit}
	for {
		line, readErr := br.ReadString('\n')
		if len(line) == 0 && readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return "", fmt.Errorf("read_file %s: %w", label, readErr)
		}
		if !st.consumeLine(line) {
			break
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
	}
	if st.emitted == 0 {
		return fmt.Sprintf("[empty or offset %d past EOF (%d total lines)]\n", offset, st.lineNo), nil
	}
	if st.truncated {
		if st.nextOffset == 0 {
			st.nextOffset = offset + st.emitted
		}
		fmt.Fprintf(&st.sb, "\n... [truncated; next offset_line=%d (scanned %d lines)] ...\n", st.nextOffset, st.lineNo)
	}
	return st.sb.String(), nil
}

func decodeStrictArgs(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		trimmed = []byte("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidArgs, err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("%w: unexpected trailing JSON", ErrInvalidArgs)
	}
	return nil
}
