package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

const (
	MaxInlineOutputBytes = 64 * 1024 // SQLite output_inline cap
	MaxLLMExcerptBytes   = 8 * 1024  // Prompt excerpt cap (~2K tokens head+tail)
	MaxReadFileLines     = 400
	MaxReadFileBytes     = 32 * 1024
	MaxSearchMatches     = 100
	MaxSearchBytes       = 32 * 1024
	binaryProbeBytes     = 8 * 1024
	excerptHeadBytes     = 4096
)

var (
	ErrUnknownTool = errors.New("tools: unknown tool")
	ErrUndoDrift   = errors.New("tools: file hash drifted since edit")
	ErrBinaryFile  = errors.New("tools: binary file detected")
	ErrNoWorkspace = errors.New("tools: session has no workspace root attached")
	ErrInvalidArgs = errors.New("tools: invalid tool arguments")
	ErrUndoInvalid = errors.New("tools: tool run cannot be undone")
	ErrWebDisabled = errors.New("tools: web tools disabled")
	ErrWebBlocked  = errors.New("tools: url blocked by web policy")
)

// UndoDriftError reports a SHA-256 mismatch detected during hash-checked UndoEdit.
type UndoDriftError struct {
	RelPath        string
	ExpectedSHA256 string
	ActualSHA256   string
}

func (e *UndoDriftError) Error() string {
	return fmt.Sprintf("tools: file %q drifted (expected %s, actual %s)", e.RelPath, e.ExpectedSHA256, e.ActualSHA256)
}

func (e *UndoDriftError) Unwrap() error { return ErrUndoDrift }

// BlobStore is the narrow store contract required by tools for blob spills and undo snapshots.
type BlobStore interface {
	PutBlob(ctx context.Context, purpose store.BlobPurpose, mime, name string, data []byte) (store.Blob, error)
	GetBlob(ctx context.Context, sha256Hex string) (store.Blob, []byte, error)
	BlobOwnedBySession(ctx context.Context, sessionID, sha256Hex string) (bool, error)
}

// ExecEnv carries immutable per-call execution metadata; never stores context.Context.
type ExecEnv struct {
	SessionID             string
	QwgSessionIDs         []string // Active session episodic shards (<id>..<id>_eN) for fan-out.
	RequestID             string
	UserGoal              string // Active turn goal used by rerank-screen.
	WorkspaceRoot         string // Canonical workspace path; "" when no workspace attached.
	AgentDataDir          string // Canonical ~/.qwg/ (passed to Seatbelt deny).
	RealHomeDir           string // Canonical user $HOME (passed to Seatbelt sensitive denies).
	Jail                  *sandbox.WorkspaceJail
	EnvAllowlist          []string
	SandboxExtraReadPaths []string
	WebToolsEnabled       bool
	WebSearchProvider     string
	WebSearchEndpoint     string
	WebDomainAllowlist    []string
	WebDomainDenylist     []string
	MaxDownloadBytes      int64
	ToolTimeout           time.Duration
	OnOutput              func(stream string, chunk []byte)
}

// EditMeta records file mutation metadata emitted by edit_file for persistence and Undo.
type EditMeta struct {
	Path         string
	Action       store.EditAction
	BeforeBlobID string // Empty => SQL NULL (edit_action == "create").
	AfterBlobID  string // Empty => SQL NULL (edit_action == "delete").
	UnifiedDiff  string
}

// Output is the raw result produced by a Tool before two-tier output budgeting.
type Output struct {
	Raw          []byte
	ExitCode     *int
	ErrorCode    string
	Edit         *EditMeta
	FromExternal bool
	VaultDenied  bool
}

// BudgetedOutput holds bounded SQLite storage fields and <= 8 KiB LLM prompt excerpt.
type BudgetedOutput struct {
	OutputInline      string
	OutputBlobID      string
	OutputBytes       int64
	LLMExcerpt        string
	Truncated         bool
	ExitCode          *int
	ErrorCode         string
	Edit              *EditMeta
	InjectionScreened bool
	VaultDenied       bool
}

// UndoResult describes the completed UndoEdit operation.
type UndoResult struct {
	ToolRunID      string
	RelPath        string
	EditAction     store.EditAction
	RestoredBlobID string
	Forced         bool
}

// BudgetOutput enforces the two-tier output budget (Spec 02 §4.4):
// <= 64 KiB inline in SQLite (larger outputs spill to global content-addressed blobs)
// and <= 8 KiB UTF-8-safe head+tail excerpt for the LLM prompt.
func BudgetOutput(ctx context.Context, raw []byte, blobs BlobStore) (inline, excerpt, blobID string, truncated bool, err error) {
	if len(raw) > MaxInlineOutputBytes && blobs != nil {
		b, putErr := blobs.PutBlob(ctx, store.BlobPurposeToolOutput, "text/plain; charset=utf-8", "tool_output.txt", raw)
		if putErr != nil {
			return "", "", "", false, fmt.Errorf("tools: spill tool output blob: %w", putErr)
		}
		blobID = b.SHA256
		inline = truncateUTF8(string(raw), MaxInlineOutputBytes)
	} else {
		inline = truncateUTF8(string(raw), MaxInlineOutputBytes)
	}

	if len(raw) <= MaxLLMExcerptBytes {
		return inline, string(raw), blobID, false, nil
	}

	text := string(raw)
	totalLines := bytes.Count(raw, []byte{'\n'}) + 1
	var mid string
	if blobID != "" {
		mid = fmt.Sprintf("\n... [truncated %d bytes / %d lines; blob=%s; use read_file(blob_id=%q)] ...\n", len(raw), totalLines, blobID, blobID)
	} else {
		mid = fmt.Sprintf("\n... [truncated %d bytes / %d lines] ...\n", len(raw), totalLines)
	}

	headBudget := min(excerptHeadBytes, max(0, MaxLLMExcerptBytes-len(mid)))
	head := truncateUTF8(text, headBudget)

	tailBudget := max(0, MaxLLMExcerptBytes-len(head)-len(mid))
	tail := tailUTF8(text, tailBudget)

	return inline, head + mid + tail, blobID, true, nil
}

// IsSensitiveEditPath reports whether a clean relative workspace path requires ask confirmation
// in sandbox-auto mode (.git/config, .git/hooks/*, .env, .env.*, .mcp.json).
func IsSensitiveEditPath(relPath string) bool {
	clean := strings.TrimPrefix(path.Clean("/"+relPath), "/")
	low := strings.ToLower(clean)
	if low == ".git/config" || low == ".git/hooks" || strings.HasPrefix(low, ".git/hooks/") {
		return true
	}
	base := path.Base(low)
	if base == ".env" || strings.HasPrefix(base, ".env.") || base == ".mcp.json" {
		return true
	}
	return false
}

func looksBinary(data []byte) bool {
	n := min(len(data), binaryProbeBytes)
	return bytes.IndexByte(data[:n], 0) >= 0
}

func tailUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) == 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && (s[start]&0xC0) == 0x80 {
		start++
	}
	return s[start:]
}
