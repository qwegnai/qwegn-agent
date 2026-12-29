package loop

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/tools"
)

const (
	maxArtifactScanEntries   = 256
	maxArtifactBlobBytes     = 2 * 1024 * 1024
	maxArtifactHashBytes     = 16 * 1024 * 1024
	maxArtifactInlineBytes   = 16 * 1024 * 1024
	maxArtifactDirWarnBytes  = 100 * 1024 * 1024
	maxArtifactDiffFileBytes = 8 * 1024 * 1024
)

var (
	ErrArtifactNoWorkspace = errors.New("loop: session has no attached workspace")
	ErrArtifactSensitive   = errors.New("loop: destination path is protected")
	ErrArtifactBinary      = errors.New("loop: binary file cannot be diffed")
	ErrArtifactTooLarge    = errors.New("loop: artifact exceeds size limit")
	ErrArtifactBadPath     = errors.New("loop: invalid artifact or destination path")
	ErrArtifactConflict    = errors.New("loop: destination file already exists")
)

type artifactStore interface {
	UpsertSessionArtifact(ctx context.Context, art store.SessionArtifact) (store.SessionArtifact, error)
	ListSessionArtifacts(ctx context.Context, sessionID string) ([]store.SessionArtifact, error)
	CountSessionArtifacts(ctx context.Context, sessionID string) (int, error)
	GetSessionArtifact(ctx context.Context, sessionID, artifactID string) (store.SessionArtifact, error)
	DeleteSessionArtifact(ctx context.Context, sessionID, artifactID string) error
	DeleteSessionArtifactByPath(ctx context.Context, sessionID, relPath string) error
}

// ArtifactOriginHint supplies attribution and optional pre-stored blob IDs from edit_file.
type ArtifactOriginHint struct {
	RelPath      string
	TurnID       string
	MsgID        string
	ToolRunID    string
	BeforeBlobID string
	AfterBlobID  string
}

// ArtifactListResult returns indexed deliverables and scan truncation status.
type ArtifactListResult struct {
	Artifacts []ArtifactDTO `json:"artifacts"`
	Truncated bool          `json:"truncated"`
	TotalSeen int           `json:"total_seen"`
}

// ArtifactContentHandle wraps an opened regular file plus serving metadata.
type ArtifactContentHandle struct {
	File      *os.File
	Filename  string
	MIME      string
	Kind      string
	SizeBytes int64
	SHA256    string
	ModTime   time.Time
	CloseFn   func()
}

// Close releases the underlying file and os.Root handles.
func (h *ArtifactContentHandle) Close() {
	if h == nil {
		return
	}
	if h.File != nil {
		_ = h.File.Close()
		h.File = nil
	}
	if h.CloseFn != nil {
		h.CloseFn()
		h.CloseFn = nil
	}
}

// ArtifactDiffDTO carries unified diff text and line stats for an artifact revision or workspace comparison.
type ArtifactDiffDTO struct {
	BaseLabel   string `json:"base_label"`
	TargetLabel string `json:"target_label"`
	UnifiedDiff string `json:"unified_diff"`
	Added       int    `json:"added"`
	Removed     int    `json:"removed"`
	IsBinary    bool   `json:"is_binary"`
}

// PromoteResult summarizes copying an artifact into the active project workspace.
type PromoteResult struct {
	PromotedPath    string `json:"promoted_path"`
	Bytes           int64  `json:"bytes"`
	RedactedWarning bool   `json:"redacted_warning"`
}

// SessionArtifactPaths resolves the root session ID, artifacts directory, and optional subagent namespace.
func (m *Manager) SessionArtifactPaths(ctx context.Context, sess store.Session) (rootID, artifactsDir, subagentNS string) {
	rootID = sess.ID
	cur := sess
	for depth := 0; depth < 8 && cur.ParentSessionID != nil && *cur.ParentSessionID != ""; depth++ {
		parent, err := m.store.GetSession(ctx, *cur.ParentSessionID)
		if err != nil {
			break
		}
		rootID = parent.ID
		cur = parent
	}
	base := filepath.Join(m.dataDir, "artifacts", rootID)
	if rootID != sess.ID {
		role := "subagent"
		if runs, err := m.store.ListAgentRuns(ctx, rootID); err == nil {
			for _, r := range runs {
				if r.ChildSessionID == sess.ID && r.Role != "" {
					role = string(r.Role)
					break
				}
			}
		}
		shortID := sess.ID
		if len(shortID) > 8 {
			shortID = shortID[:8]
		}
		subagentNS = sanitizeNamespaceSlug(role + "-" + shortID)
		return rootID, filepath.Join(base, "subagents", subagentNS), subagentNS
	}
	return rootID, base, ""
}

func sanitizeNamespaceSlug(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
		if b.Len() >= 64 {
			break
		}
	}
	s := strings.Trim(b.String(), "-_")
	if s == "" {
		return "subagent"
	}
	return s
}

func (m *Manager) artifactLock(rootSessionID string) *sync.Mutex {
	m.artifactMu.Lock()
	defer m.artifactMu.Unlock()
	if m.artifactLocks == nil {
		m.artifactLocks = make(map[string]*sync.Mutex)
	}
	l, ok := m.artifactLocks[rootSessionID]
	if !ok {
		l = &sync.Mutex{}
		m.artifactLocks[rootSessionID] = l
	}
	return l
}

func (m *Manager) countSessionArtifacts(ctx context.Context, sessionID string) int {
	as, ok := m.store.(artifactStore)
	if !ok {
		return 0
	}
	n, err := as.CountSessionArtifacts(ctx, sessionID)
	if err != nil {
		return 0
	}
	return n
}

func (m *Manager) listArtifactRelPathsForCompaction(ctx context.Context, sessionID string) []string {
	as, ok := m.store.(artifactStore)
	if !ok {
		return nil
	}
	rows, err := as.ListSessionArtifacts(ctx, sessionID)
	if err != nil || len(rows) == 0 {
		return nil
	}
	out := make([]string, 0, min(len(rows), 48))
	for _, r := range rows {
		out = append(out, config.FormatVirtualDisplayPath(config.VirtualArtifacts, r.RelPath))
		if len(out) >= 48 {
			break
		}
	}
	return out
}

func (m *Manager) resolveArtifactsRootDir(ctx context.Context, sessionID string) (string, string, error) {
	sess, err := m.store.GetSession(ctx, sessionID)
	if err != nil {
		return "", "", err
	}
	rootID, _, _ := m.SessionArtifactPaths(ctx, sess)
	return rootID, filepath.Join(m.dataDir, "artifacts", rootID), nil
}

// ReconcileSessionArtifacts scans <dataDir>/artifacts/<rootSessionID> via os.OpenRoot,
// updates session_artifacts rows in SQLite, reuses edit_file blobs or snapshots small
// shell-created files (<= 2 MiB) into blobs, and emits SSE events.
func (m *Manager) ReconcileSessionArtifacts(ctx context.Context, rootSessionID string, hint *ArtifactOriginHint) (bool, int) {
	as, ok := m.store.(artifactStore)
	if !ok || rootSessionID == "" {
		return false, 0
	}
	mu := m.artifactLock(rootSessionID)
	mu.Lock()
	defer mu.Unlock()

	rootDir := filepath.Join(m.dataDir, "artifacts", rootSessionID)
	existingRows, err := as.ListSessionArtifacts(ctx, rootSessionID)
	if err != nil {
		return false, 0
	}
	existingByPath := indexArtifactsByPath(existingRows)

	osRoot, ok := m.openArtifactDirForReconcile(ctx, as, rootSessionID, rootDir, existingRows)
	if !ok {
		return false, 0
	}
	defer func() { _ = osRoot.Close() }()

	seen := make(map[string]struct{}, len(existingRows))
	var (
		totalSeen  int
		totalBytes int64
		truncated  bool
	)
	files := collectArtifactFiles(osRoot, ".", &totalSeen, &totalBytes, &truncated)
	for _, f := range files {
		seen[f.relPath] = struct{}{}
		prev, had := existingByPath[f.relPath]
		if artifactUnchanged(f, prev, had, hint) {
			continue
		}
		m.upsertOneScannedArtifact(ctx, as, osRoot, rootSessionID, f, prev, had, hint)
	}
	m.deleteMissingArtifactRows(ctx, as, rootSessionID, existingRows, seen)
	m.maybeWarnLargeArtifactDir(rootSessionID, totalBytes)
	return truncated, totalSeen
}

func indexArtifactsByPath(rows []store.SessionArtifact) map[string]store.SessionArtifact {
	out := make(map[string]store.SessionArtifact, len(rows))
	for _, r := range rows {
		out[r.RelPath] = r
	}
	return out
}

func artifactUnchanged(f scannedArtifactFile, prev store.SessionArtifact, had bool, hint *ArtifactOriginHint) bool {
	if !had || prev.SizeBytes != f.size || prev.MTimeMS != f.mtimeMS {
		return false
	}
	return hint == nil || hint.RelPath != f.relPath
}

func (m *Manager) openArtifactDirForReconcile(
	ctx context.Context,
	as artifactStore,
	rootSessionID, rootDir string,
	existingRows []store.SessionArtifact,
) (*os.Root, bool) {
	entries, err := os.ReadDir(rootDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			m.deleteMissingArtifactRows(ctx, as, rootSessionID, existingRows, nil)
		}
		return nil, false
	}
	if len(entries) == 0 && len(existingRows) == 0 {
		return nil, false
	}
	osRoot, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, false
	}
	return osRoot, true
}

type scannedArtifactFile struct {
	relPath string
	size    int64
	mtimeMS int64
}

func collectArtifactFiles(root *os.Root, dirRel string, totalSeen *int, totalBytes *int64, truncated *bool) []scannedArtifactFile {
	dir, err := root.Open(dirRel)
	if err != nil {
		return nil
	}
	entries, err := dir.ReadDir(-1)
	_ = dir.Close()
	if err != nil {
		return nil
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	var out []scannedArtifactFile
	for _, e := range entries {
		name := e.Name()
		if shouldSkipArtifactEntry(name) {
			continue
		}
		rel := name
		if dirRel != "." {
			rel = path.Join(dirRel, name)
		}
		info, lErr := root.Lstat(rel)
		if lErr != nil || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if info.IsDir() {
			out = append(out, collectArtifactFiles(root, rel, totalSeen, totalBytes, truncated)...)
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		*totalSeen++
		*totalBytes += info.Size()
		if len(out) >= maxArtifactScanEntries || *totalSeen > maxArtifactScanEntries {
			*truncated = true
			continue
		}
		out = append(out, scannedArtifactFile{
			relPath: rel,
			size:    info.Size(),
			mtimeMS: info.ModTime().UTC().UnixMilli(),
		})
	}
	return out
}

func shouldSkipArtifactEntry(name string) bool {
	if name == ".DS_Store" || name == ".git" || name == "node_modules" || name == "__pycache__" || name == ".venv" {
		return true
	}
	return strings.Contains(name, ".qwg-tmp.")
}

func (m *Manager) upsertOneScannedArtifact(
	ctx context.Context,
	as artifactStore,
	osRoot *os.Root,
	rootSessionID string,
	f scannedArtifactFile,
	prev store.SessionArtifact,
	had bool,
	hint *ArtifactOriginHint,
) {
	head, digest, err := readArtifactHeadAndHash(osRoot, f.relPath, f.size)
	if err != nil {
		return
	}
	kind, mimeType, title := classifyArtifact(f.relPath, head)
	blobID, prevBlobID := m.resolveArtifactBlobs(ctx, osRoot, f, kind, hint)

	art := store.SessionArtifact{
		SessionID:  rootSessionID,
		RelPath:    f.relPath,
		Title:      title,
		Kind:       kind,
		MIME:       mimeType,
		SizeBytes:  f.size,
		MTimeMS:    f.mtimeMS,
		SHA256:     digest,
		BlobID:     blobID,
		PrevBlobID: prevBlobID,
		UpdatedAt:  m.nowFn().UTC(),
	}
	applyArtifactOriginHint(&art, f.relPath, hint)

	saved, uErr := as.UpsertSessionArtifact(ctx, art)
	if uErr != nil {
		return
	}
	if !had || saved.Version != prev.Version || saved.MTimeMS != prev.MTimeMS || saved.Title != prev.Title {
		m.emitArtifactUpserted(rootSessionID, ToArtifactDTO(saved))
	}
}

func (m *Manager) resolveArtifactBlobs(
	ctx context.Context,
	osRoot *os.Root,
	f scannedArtifactFile,
	kind store.ArtifactKind,
	hint *ArtifactOriginHint,
) (blobID, prevBlobID *string) {
	if hint != nil && hint.RelPath == f.relPath && hint.AfterBlobID != "" {
		a := hint.AfterBlobID
		blobID = &a
		if hint.BeforeBlobID != "" {
			b := hint.BeforeBlobID
			prevBlobID = &b
		}
		return blobID, prevBlobID
	}
	if !shouldSnapshotArtifactBlob(f.size, kind) {
		return nil, nil
	}
	raw, rErr := readFileInRootBounded(osRoot, f.relPath, maxArtifactBlobBytes)
	if rErr != nil {
		return nil, nil
	}
	blob, pErr := m.store.PutBlob(ctx, store.BlobPurposeEditAfter, "text/plain; charset=utf-8", path.Base(f.relPath), raw)
	if pErr != nil {
		return nil, nil
	}
	sha := blob.SHA256
	return &sha, nil
}

func shouldSnapshotArtifactBlob(size int64, kind store.ArtifactKind) bool {
	if size > maxArtifactBlobBytes {
		return false
	}
	return kind != store.ArtifactKindBinary && kind != store.ArtifactKindMedia && kind != store.ArtifactKindImage
}

func applyArtifactOriginHint(art *store.SessionArtifact, relPath string, hint *ArtifactOriginHint) {
	if hint == nil || hint.RelPath != relPath {
		return
	}
	if hint.TurnID != "" {
		t := hint.TurnID
		art.OriginTurnID = &t
	}
	if hint.MsgID != "" {
		ms := hint.MsgID
		art.OriginMsgID = &ms
	}
	if hint.ToolRunID != "" {
		tr := hint.ToolRunID
		art.OriginToolRunID = &tr
	}
}

func (m *Manager) deleteMissingArtifactRows(
	ctx context.Context,
	as artifactStore,
	rootSessionID string,
	existing []store.SessionArtifact,
	seen map[string]struct{},
) {
	for _, r := range existing {
		if seen != nil {
			if _, ok := seen[r.RelPath]; ok {
				continue
			}
		}
		if err := as.DeleteSessionArtifact(ctx, rootSessionID, r.ID); err == nil {
			m.emitArtifactDeleted(rootSessionID, r.ID, r.RelPath)
		}
	}
}

func (m *Manager) maybeWarnLargeArtifactDir(rootSessionID string, totalBytes int64) {
	if totalBytes <= maxArtifactDirWarnBytes {
		return
	}
	m.artifactMu.Lock()
	if m.artifactWarned == nil {
		m.artifactWarned = make(map[string]bool)
	}
	if m.artifactWarned[rootSessionID] {
		m.artifactMu.Unlock()
		return
	}
	m.artifactWarned[rootSessionID] = true
	m.artifactMu.Unlock()
	m.emitWarning(rootSessionID, "ARTIFACT_DIR_LARGE",
		fmt.Sprintf("Conversation artifacts directory uses %d MiB (over 100 MiB soft limit).", totalBytes/(1024*1024)),
		map[string]any{"bytes": totalBytes})
}

func readArtifactHeadAndHash(osRoot *os.Root, rel string, size int64) ([]byte, string, error) {
	f, err := osRoot.Open(rel)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = f.Close() }()

	headBuf := make([]byte, 8192)
	n, _ := io.ReadFull(f, headBuf)
	head := headBuf[:n]
	if size > maxArtifactHashBytes {
		return head, "", nil
	}
	h := sha256.New()
	_, _ = h.Write(head)
	if _, err := io.Copy(h, io.LimitReader(f, maxArtifactHashBytes-int64(len(head))+1)); err != nil {
		return head, "", err
	}
	return head, hex.EncodeToString(h.Sum(nil)), nil
}

func readFileInRootBounded(osRoot *os.Root, rel string, limit int64) ([]byte, error) {
	f, err := osRoot.Open(rel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, ErrArtifactTooLarge
	}
	return data, nil
}

type artifactTypeSpec struct {
	kind store.ArtifactKind
	mime string
}

//nolint:gochecknoglobals // immutable extension-to-type lookup table, read-only after package init.
var artifactExtSpecs = map[string]artifactTypeSpec{
	".md":         {store.ArtifactKindMarkdown, "text/markdown; charset=utf-8"},
	".markdown":   {store.ArtifactKindMarkdown, "text/markdown; charset=utf-8"},
	".svg":        {store.ArtifactKindSVG, "image/svg+xml"},
	".png":        {store.ArtifactKindImage, "image/png"},
	".jpg":        {store.ArtifactKindImage, "image/jpeg"},
	".jpeg":       {store.ArtifactKindImage, "image/jpeg"},
	".webp":       {store.ArtifactKindImage, "image/webp"},
	".gif":        {store.ArtifactKindImage, "image/gif"},
	".avif":       {store.ArtifactKindImage, "image/avif"},
	".mp4":        {store.ArtifactKindMedia, "video/mp4"},
	".webm":       {store.ArtifactKindMedia, "video/webm"},
	".wav":        {store.ArtifactKindMedia, "audio/wav"},
	".mp3":        {store.ArtifactKindMedia, "audio/mpeg"},
	".diff":       {store.ArtifactKindDiff, "text/x-diff; charset=utf-8"},
	".patch":      {store.ArtifactKindDiff, "text/x-diff; charset=utf-8"},
	".json":       {store.ArtifactKindJSON, "application/json; charset=utf-8"},
	".jsonl":      {store.ArtifactKindJSON, "application/json; charset=utf-8"},
	".ndjson":     {store.ArtifactKindJSON, "application/json; charset=utf-8"},
	".geojson":    {store.ArtifactKindJSON, "application/json; charset=utf-8"},
	".xml":        {store.ArtifactKindXML, "application/xml; charset=utf-8"},
	".plist":      {store.ArtifactKindXML, "application/xml; charset=utf-8"},
	".xhtml":      {store.ArtifactKindXML, "application/xml; charset=utf-8"},
	".csv":        {store.ArtifactKindCSV, "text/csv; charset=utf-8"},
	".tsv":        {store.ArtifactKindCSV, "text/tab-separated-values; charset=utf-8"},
	".html":       {store.ArtifactKindHTML, "text/html; charset=utf-8"},
	".htm":        {store.ArtifactKindHTML, "text/html; charset=utf-8"},
	".pdf":        {store.ArtifactKindBinary, "application/pdf"},
	".go":         {store.ArtifactKindCode, "text/plain; charset=utf-8"},
	".py":         {store.ArtifactKindCode, "text/plain; charset=utf-8"},
	".js":         {store.ArtifactKindCode, "text/plain; charset=utf-8"},
	".mjs":        {store.ArtifactKindCode, "text/plain; charset=utf-8"},
	".ts":         {store.ArtifactKindCode, "text/plain; charset=utf-8"},
	".tsx":        {store.ArtifactKindCode, "text/plain; charset=utf-8"},
	".jsx":        {store.ArtifactKindCode, "text/plain; charset=utf-8"},
	".sh":         {store.ArtifactKindCode, "text/plain; charset=utf-8"},
	".bash":       {store.ArtifactKindCode, "text/plain; charset=utf-8"},
	".zsh":        {store.ArtifactKindCode, "text/plain; charset=utf-8"},
	".rs":         {store.ArtifactKindCode, "text/plain; charset=utf-8"},
	".swift":      {store.ArtifactKindCode, "text/plain; charset=utf-8"},
	".c":          {store.ArtifactKindCode, "text/plain; charset=utf-8"},
	".h":          {store.ArtifactKindCode, "text/plain; charset=utf-8"},
	".cc":         {store.ArtifactKindCode, "text/plain; charset=utf-8"},
	".cpp":        {store.ArtifactKindCode, "text/plain; charset=utf-8"},
	".sql":        {store.ArtifactKindCode, "text/plain; charset=utf-8"},
	".yaml":       {store.ArtifactKindCode, "text/plain; charset=utf-8"},
	".yml":        {store.ArtifactKindCode, "text/plain; charset=utf-8"},
	".toml":       {store.ArtifactKindCode, "text/plain; charset=utf-8"},
	".css":        {store.ArtifactKindCode, "text/plain; charset=utf-8"},
	".ini":        {store.ArtifactKindCode, "text/plain; charset=utf-8"},
	".makefile":   {store.ArtifactKindCode, "text/plain; charset=utf-8"},
	".dockerfile": {store.ArtifactKindCode, "text/plain; charset=utf-8"},
	".txt":        {store.ArtifactKindText, "text/plain; charset=utf-8"},
	".log":        {store.ArtifactKindText, "text/plain; charset=utf-8"},
	".env":        {store.ArtifactKindText, "text/plain; charset=utf-8"},
	".cfg":        {store.ArtifactKindText, "text/plain; charset=utf-8"},
}

func classifyArtifact(relPath string, head []byte) (kind store.ArtifactKind, mimeType, title string) {
	ext := strings.ToLower(path.Ext(relPath))
	title = path.Base(relPath)

	if bytes.HasPrefix(head, []byte("bplist00")) {
		return store.ArtifactKindBinary, "application/octet-stream", title
	}
	if spec, ok := artifactExtSpecs[ext]; ok {
		if spec.kind == store.ArtifactKindMarkdown {
			if h := extractMarkdownHeading(head); h != "" {
				title = h
			}
		}
		return spec.kind, spec.mime, title
	}
	if isPlainUTF8Head(head) {
		return store.ArtifactKindText, "text/plain; charset=utf-8", title
	}
	mt := mime.TypeByExtension(ext)
	if mt == "" {
		mt = "application/octet-stream"
	}
	return store.ArtifactKindBinary, mt, title
}

func isPlainUTF8Head(head []byte) bool {
	return len(head) > 0 && !bytes.ContainsRune(head, '\x00') && utf8.Valid(head)
}

func extractMarkdownHeading(head []byte) string {
	for line := range strings.SplitSeq(string(head), "\n") {
		trimmed := strings.TrimSpace(line)
		if after, ok := strings.CutPrefix(trimmed, "# "); ok {
			heading := strings.TrimSpace(after)
			if utf8.RuneCountInString(heading) > 80 {
				runes := []rune(heading)
				heading = string(runes[:80])
			}
			return heading
		}
	}
	return ""
}

// ListArtifacts reconciles and lists persistent deliverables for sessionID (or its root parent).
func (m *Manager) ListArtifacts(ctx context.Context, sessionID string) (ArtifactListResult, error) {
	as, ok := m.store.(artifactStore)
	if !ok {
		return ArtifactListResult{Artifacts: []ArtifactDTO{}}, nil
	}
	rootID, _, err := m.resolveArtifactsRootDir(ctx, sessionID)
	if err != nil {
		return ArtifactListResult{}, err
	}
	truncated, totalSeen := m.ReconcileSessionArtifacts(ctx, rootID, nil)
	rows, err := as.ListSessionArtifacts(ctx, rootID)
	if err != nil {
		return ArtifactListResult{}, err
	}
	out := make([]ArtifactDTO, 0, len(rows))
	for _, r := range rows {
		out = append(out, ToArtifactDTO(r))
	}
	return ArtifactListResult{Artifacts: out, Truncated: truncated, TotalSeen: totalSeen}, nil
}

// ListScratchFiles returns a stateless listing of <dataDir>/scratch/<sessionID>/work/.
func (m *Manager) ListScratchFiles(ctx context.Context, sessionID string) ([]ScratchFileDTO, bool, error) {
	if _, err := m.store.GetSession(ctx, sessionID); err != nil {
		return nil, false, err
	}
	workDir := filepath.Join(m.dataDir, "scratch", sessionID, "work")
	if _, err := os.Stat(workDir); errors.Is(err, os.ErrNotExist) {
		return []ScratchFileDTO{}, false, nil
	}
	osRoot, err := os.OpenRoot(workDir)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = osRoot.Close() }()

	var (
		totalSeen  int
		totalBytes int64
		truncated  bool
	)
	files := collectArtifactFiles(osRoot, ".", &totalSeen, &totalBytes, &truncated)
	sort.Slice(files, func(i, j int) bool { return files[i].mtimeMS > files[j].mtimeMS })
	out := make([]ScratchFileDTO, 0, len(files))
	for _, f := range files {
		head, _, _ := readArtifactHeadAndHash(osRoot, f.relPath, min(f.size, 8192))
		kind, mimeType, _ := classifyArtifact(f.relPath, head)
		out = append(out, ScratchFileDTO{
			RelPath:   f.relPath,
			Ref:       config.FormatVirtualDisplayPath(config.VirtualScratch, f.relPath),
			Title:     path.Base(f.relPath),
			Kind:      string(kind),
			MIME:      mimeType,
			SizeBytes: f.size,
			UpdatedAt: FormatTime(time.UnixMilli(f.mtimeMS)),
		})
	}
	return out, truncated, nil
}

// OpenArtifactContent opens a persistent artifact file for sliced, raw, Range, or download serving.
func (m *Manager) OpenArtifactContent(ctx context.Context, sessionID, artifactID string) (*ArtifactContentHandle, error) {
	as, ok := m.store.(artifactStore)
	if !ok {
		return nil, store.ErrNotFound
	}
	rootID, rootDir, err := m.resolveArtifactsRootDir(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	art, err := as.GetSessionArtifact(ctx, rootID, artifactID)
	if err != nil {
		return nil, err
	}
	return openConfinedFileHandle(rootDir, art.RelPath, art.MIME, string(art.Kind), art.SHA256)
}

// OpenScratchContent opens an ephemeral scratch work file strictly inside scratch/<sessionID>/work/.
func (m *Manager) OpenScratchContent(ctx context.Context, sessionID, relPath string) (*ArtifactContentHandle, error) {
	if _, err := m.store.GetSession(ctx, sessionID); err != nil {
		return nil, err
	}
	clean, err := sandbox.CleanRelPath(relPath)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrArtifactBadPath, err)
	}
	workDir := filepath.Join(m.dataDir, "scratch", sessionID, "work")
	return openConfinedFileHandle(workDir, clean, "", "", "")
}

func openConfinedFileHandle(baseDir, relPath, knownMIME, knownKind, knownSHA string) (*ArtifactContentHandle, error) {
	osRoot, err := os.OpenRoot(baseDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, store.ErrNotFound
		}
		return nil, err
	}
	clean, err := sandbox.VerifyNoSymlinkComponents(osRoot, relPath, false)
	if err != nil {
		_ = osRoot.Close()
		if errors.Is(err, fs.ErrNotExist) {
			return nil, store.ErrNotFound
		}
		return nil, fmt.Errorf("%w: %w", ErrArtifactBadPath, err)
	}
	f, err := osRoot.Open(clean)
	if err != nil {
		_ = osRoot.Close()
		if errors.Is(err, os.ErrNotExist) {
			return nil, store.ErrNotFound
		}
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		_ = osRoot.Close()
		return nil, store.ErrNotFound
	}
	mimeType, kind := knownMIME, knownKind
	if mimeType == "" || kind == "" {
		buf := make([]byte, 4096)
		n, _ := io.ReadFull(f, buf)
		_, _ = f.Seek(0, io.SeekStart)
		k, mt, _ := classifyArtifact(clean, buf[:n])
		mimeType, kind = mt, string(k)
	}
	return &ArtifactContentHandle{
		File:      f,
		Filename:  path.Base(clean),
		MIME:      mimeType,
		Kind:      kind,
		SizeBytes: info.Size(),
		SHA256:    knownSHA,
		ModTime:   info.ModTime().UTC(),
		CloseFn:   func() { _ = osRoot.Close() },
	}, nil
}

// RedactArtifactText redacts known active session secrets from text slices when a run redactor is active.
func (m *Manager) RedactArtifactText(sessionID, text string) (string, bool) {
	if text == "" {
		return text, false
	}
	m.mu.Lock()
	run := m.activeRuns[sessionID]
	m.mu.Unlock()
	if run == nil || run.redactor == nil {
		return text, false
	}
	redacted := run.redactor.RedactString(text)
	return redacted, redacted != text
}

// DiffArtifact returns a unified diff between prev_blob_id -> current artifact, or against a workspace file.
func (m *Manager) DiffArtifact(ctx context.Context, sessionID, artifactID, againstWorkspace string) (ArtifactDiffDTO, error) {
	sess, art, targetBytes, err := m.loadArtifactForDiff(ctx, sessionID, artifactID)
	if err != nil {
		return ArtifactDiffDTO{}, err
	}
	if bytes.ContainsRune(targetBytes, '\x00') {
		return ArtifactDiffDTO{IsBinary: true, TargetLabel: art.RelPath}, ErrArtifactBinary
	}

	baseLabel, baseBytes, err := m.resolveDiffBase(ctx, sess.WorkspacePath, art, againstWorkspace)
	if err != nil {
		return ArtifactDiffDTO{}, err
	}
	if bytes.ContainsRune(baseBytes, '\x00') {
		return ArtifactDiffDTO{IsBinary: true, BaseLabel: baseLabel, TargetLabel: art.RelPath}, ErrArtifactBinary
	}
	diff, added, removed := tools.BuildUnifiedDiff(art.RelPath, string(baseBytes), string(targetBytes))
	return ArtifactDiffDTO{
		BaseLabel:   baseLabel,
		TargetLabel: config.FormatVirtualDisplayPath(config.VirtualArtifacts, art.RelPath),
		UnifiedDiff: diff,
		Added:       added,
		Removed:     removed,
	}, nil
}

func (m *Manager) loadArtifactForDiff(ctx context.Context, sessionID, artifactID string) (store.Session, store.SessionArtifact, []byte, error) {
	as, ok := m.store.(artifactStore)
	if !ok {
		return store.Session{}, store.SessionArtifact{}, nil, store.ErrNotFound
	}
	sess, err := m.store.GetSession(ctx, sessionID)
	if err != nil {
		return store.Session{}, store.SessionArtifact{}, nil, err
	}
	rootID, rootDir, err := m.resolveArtifactsRootDir(ctx, sessionID)
	if err != nil {
		return store.Session{}, store.SessionArtifact{}, nil, err
	}
	art, err := as.GetSessionArtifact(ctx, rootID, artifactID)
	if err != nil {
		return store.Session{}, store.SessionArtifact{}, nil, err
	}
	osRoot, err := os.OpenRoot(rootDir)
	if err != nil {
		return store.Session{}, store.SessionArtifact{}, nil, err
	}
	defer func() { _ = osRoot.Close() }()
	targetBytes, err := readFileInRootBounded(osRoot, art.RelPath, maxArtifactDiffFileBytes)
	if err != nil {
		return store.Session{}, store.SessionArtifact{}, nil, err
	}
	return sess, art, targetBytes, nil
}

func (m *Manager) resolveDiffBase(ctx context.Context, workspacePath string, art store.SessionArtifact, againstWorkspace string) (string, []byte, error) {
	if trimmed := strings.TrimSpace(againstWorkspace); trimmed != "" {
		return resolveWorkspaceDiffBase(workspacePath, trimmed)
	}
	baseLabel := fmt.Sprintf("v%d", max(1, art.Version-1))
	if art.PrevBlobID != nil && *art.PrevBlobID != "" {
		if _, b, gErr := m.store.GetBlob(ctx, *art.PrevBlobID); gErr == nil {
			return baseLabel, b, nil
		}
	}
	return baseLabel, nil, nil
}

func resolveWorkspaceDiffBase(workspacePath, againstWorkspace string) (string, []byte, error) {
	if workspacePath == "" {
		return "", nil, ErrArtifactNoWorkspace
	}
	cleanWS, err := sandbox.CleanRelPath(againstWorkspace)
	if err != nil {
		return "", nil, fmt.Errorf("%w: %w", ErrArtifactBadPath, err)
	}
	wsRoot, err := os.OpenRoot(workspacePath)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = wsRoot.Close() }()
	if _, err := sandbox.VerifyNoSymlinkComponents(wsRoot, cleanWS, true); err != nil {
		return "", nil, fmt.Errorf("%w: %w", ErrArtifactBadPath, err)
	}
	b, rErr := readFileInRootBounded(wsRoot, cleanWS, maxArtifactDiffFileBytes)
	if rErr != nil && !errors.Is(rErr, os.ErrNotExist) {
		return "", nil, rErr
	}
	return cleanWS, b, nil
}

// PromoteArtifact atomically copies an artifact into a validated relative path inside the session's workspace.
func (m *Manager) PromoteArtifact(ctx context.Context, sessionID, artifactID, destPath string, overwrite bool) (PromoteResult, error) {
	as, sess, cleanDest, err := m.preparePromoteTarget(ctx, sessionID, destPath)
	if err != nil {
		return PromoteResult{}, err
	}
	rootID, rootDir, err := m.resolveArtifactsRootDir(ctx, sessionID)
	if err != nil {
		return PromoteResult{}, err
	}

	artLock := m.artifactLock(rootID)
	artLock.Lock()
	defer artLock.Unlock()
	wsLock := m.workspaceLock(sess.WorkspacePath)
	wsLock.Lock()
	defer wsLock.Unlock()

	data, err := readArtifactForPromote(ctx, as, rootID, rootDir, artifactID)
	if err != nil {
		return PromoteResult{}, err
	}
	if err := writePromotedFile(sess.WorkspacePath, cleanDest, data, overwrite); err != nil {
		return PromoteResult{}, err
	}
	_, redactedWarning := m.RedactArtifactText(sessionID, string(data))
	return PromoteResult{
		PromotedPath:    cleanDest,
		Bytes:           int64(len(data)),
		RedactedWarning: redactedWarning,
	}, nil
}

func (m *Manager) preparePromoteTarget(ctx context.Context, sessionID, destPath string) (artifactStore, store.Session, string, error) {
	as, ok := m.store.(artifactStore)
	if !ok {
		return nil, store.Session{}, "", store.ErrNotFound
	}
	sess, err := m.store.GetSession(ctx, sessionID)
	if err != nil {
		return nil, store.Session{}, "", err
	}
	if sess.WorkspacePath == "" {
		return nil, store.Session{}, "", ErrArtifactNoWorkspace
	}
	cleanDest, err := sandbox.CleanRelPath(destPath)
	if err != nil {
		return nil, store.Session{}, "", fmt.Errorf("%w: %w", ErrArtifactBadPath, err)
	}
	if isSensitivePromotePath(cleanDest) {
		return nil, store.Session{}, "", fmt.Errorf("%w: %s", ErrArtifactSensitive, cleanDest)
	}
	return as, sess, cleanDest, nil
}

func readArtifactForPromote(ctx context.Context, as artifactStore, rootID, rootDir, artifactID string) ([]byte, error) {
	art, err := as.GetSessionArtifact(ctx, rootID, artifactID)
	if err != nil {
		return nil, err
	}
	artRoot, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = artRoot.Close() }()
	return readFileInRootBounded(artRoot, art.RelPath, maxArtifactInlineBytes)
}

func writePromotedFile(workspacePath, cleanDest string, data []byte, overwrite bool) error {
	wsRoot, err := os.OpenRoot(workspacePath)
	if err != nil {
		return err
	}
	defer func() { _ = wsRoot.Close() }()
	if _, err := sandbox.VerifyNoSymlinkComponents(wsRoot, cleanDest, true); err != nil {
		return fmt.Errorf("%w: %w", ErrArtifactBadPath, err)
	}
	if !overwrite {
		if _, statErr := wsRoot.Lstat(cleanDest); statErr == nil {
			return ErrArtifactConflict
		}
	}
	if dir := path.Dir(cleanDest); dir != "." && dir != "" {
		if err := mkdirAllInRoot(wsRoot, dir); err != nil {
			return err
		}
	}
	return atomicWritePromote(wsRoot, cleanDest, data)
}

func isSensitivePromotePath(cleanRel string) bool {
	lower := strings.ToLower(cleanRel)
	if lower == ".git" || strings.HasPrefix(lower, ".git/") {
		return true
	}
	base := path.Base(lower)
	return base == ".env" || strings.HasPrefix(base, ".env.") || base == ".mcp.json" ||
		strings.Contains(lower, ".ssh/") || strings.Contains(lower, ".aws/") ||
		strings.HasSuffix(base, ".pem") || strings.HasSuffix(base, ".key")
}

func mkdirAllInRoot(root *os.Root, dir string) error {
	cur := ""
	for seg := range strings.SplitSeq(dir, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if cur == "" {
			cur = seg
		} else {
			cur += "/" + seg
		}
		if info, err := root.Lstat(cur); err == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return ErrArtifactBadPath
			}
			continue
		}
		if err := root.Mkdir(cur, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	return nil
}

func atomicWritePromote(root *os.Root, clean string, data []byte) error {
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	tmp := path.Join(path.Dir(clean), fmt.Sprintf(".%s.qwg-tmp.%s", path.Base(clean), hex.EncodeToString(rnd[:])))
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = root.Remove(tmp)
		return err
	}
	_ = f.Sync()
	if err := f.Close(); err != nil {
		_ = root.Remove(tmp)
		return err
	}
	if err := root.Rename(tmp, clean); err != nil {
		_ = root.Remove(tmp)
		return err
	}
	return nil
}

// DeleteArtifact idempotently removes the file on disk and its session_artifacts row.
func (m *Manager) DeleteArtifact(ctx context.Context, sessionID, artifactID string) error {
	as, ok := m.store.(artifactStore)
	if !ok {
		return store.ErrNotFound
	}
	rootID, rootDir, err := m.resolveArtifactsRootDir(ctx, sessionID)
	if err != nil {
		return err
	}
	mu := m.artifactLock(rootID)
	mu.Lock()
	defer mu.Unlock()
	art, err := as.GetSessionArtifact(ctx, rootID, artifactID)
	if err != nil {
		return err
	}
	if osRoot, oErr := os.OpenRoot(rootDir); oErr == nil {
		if clean, cErr := sandbox.VerifyNoSymlinkComponents(osRoot, art.RelPath, true); cErr == nil {
			_ = osRoot.Remove(clean)
		}
		_ = osRoot.Close()
	}
	if err := as.DeleteSessionArtifact(ctx, rootID, artifactID); err != nil {
		return err
	}
	m.emitArtifactDeleted(rootID, artifactID, art.RelPath)
	return nil
}

// DeleteScratchFile removes an ephemeral file strictly inside scratch/<sessionID>/work/.
func (m *Manager) DeleteScratchFile(ctx context.Context, sessionID, relPath string) error {
	if _, err := m.store.GetSession(ctx, sessionID); err != nil {
		return err
	}
	clean, err := sandbox.CleanRelPath(relPath)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrArtifactBadPath, err)
	}
	workDir := filepath.Join(m.dataDir, "scratch", sessionID, "work")
	osRoot, err := os.OpenRoot(workDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return store.ErrNotFound
		}
		return err
	}
	defer func() { _ = osRoot.Close() }()
	verified, err := sandbox.VerifyNoSymlinkComponents(osRoot, clean, false)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return store.ErrNotFound
		}
		return fmt.Errorf("%w: %w", ErrArtifactBadPath, err)
	}
	if err := osRoot.Remove(verified); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return store.ErrNotFound
		}
		return err
	}
	return nil
}

// MarshalArtifactJSON helper prevents unused import warnings when tests inspect payloads.
var _ = json.Marshal
