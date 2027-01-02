package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/vault"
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

// PlanStore persists session checklist state updated by the update_plan tool.
type PlanStore interface {
	UpsertSessionPlan(ctx context.Context, plan store.SessionPlan) (store.SessionPlan, error)
	GetSessionPlan(ctx context.Context, sessionID string) (store.SessionPlan, bool, error)
}

// ProcessController manages session-scoped background Seatbelt processes.
type ProcessController interface {
	Start(ctx context.Context, req sandbox.BackgroundRequest) (sandbox.BackgroundProcessInfo, error)
	List(sessionID string) []sandbox.BackgroundProcessInfo
	Read(sessionID, procID string, offset int64, maxBytes int) (sandbox.BackgroundReadResult, error)
	SendInput(sessionID, procID, input string) (sandbox.BackgroundProcessInfo, error)
	Kill(ctx context.Context, sessionID, procID string) (sandbox.BackgroundProcessInfo, error)
}

// AskUserRequest carries a structured clarification prompt triggered by ask_user.
type AskUserRequest struct {
	Question      string
	Options       []string
	AllowFreeform bool
}

// AskUserResponse carries the user's selected option and/or freeform reply.
type AskUserResponse struct {
	Answer         string
	SelectedOption string
}

// DelegateTaskSpec defines one node in a delegated subagent task batch/DAG.
type DelegateTaskSpec struct {
	NodeKey       string
	Goal          string
	Context       string
	Role          store.AgentRole
	Command       string
	ReadOnly      *bool
	TimeoutSec    int
	DependsOn     []string
	MaxSteps      int
	MaxAttempts   int
	WorkspaceMode string
	WorkspaceFrom string
	Fork          bool
	OnFail        *store.OnFailSpec
	OutputSchema  json.RawMessage
}

// IsReadOnlyCode reports whether a role='code' node runs with ReadOnlyWorkspace SBPL (default true).
func (s DelegateTaskSpec) IsReadOnlyCode() bool {
	return s.ReadOnly == nil || *s.ReadOnly
}

// DelegateTaskRequest carries one multiplexed delegate_task operation.
type DelegateTaskRequest struct {
	Action     string
	GroupID    string
	NodeKey    string
	Wait       bool
	Tasks      []DelegateTaskSpec
	SubagentID string
	Message    string
	Force      bool
}

// DelegateRunSummary reports one subagent run state and bounded result summary.
type DelegateRunSummary struct {
	ID             string   `json:"id"`
	ChildSessionID string   `json:"child_session_id,omitempty"`
	GroupID        string   `json:"group_id,omitempty"`
	NodeKey        string   `json:"node_key"`
	Role           string   `json:"role"`
	Goal           string   `json:"goal"`
	Status         string   `json:"status"`
	FailureClass   string   `json:"failure_class,omitempty"`
	Attempt        int      `json:"attempt,omitempty"`
	MaxAttempts    int      `json:"max_attempts,omitempty"`
	WorkspaceMode  string   `json:"workspace_mode,omitempty"`
	HasWorktree    bool     `json:"has_worktree,omitempty"`
	ChangedFiles   []string `json:"changed_files,omitempty"`
	DiffUnified    string   `json:"diff_unified,omitempty"`
	Summary        string   `json:"summary,omitempty"`
	Error          string   `json:"error,omitempty"`
	StepsUsed      int      `json:"steps_used"`
	TokensInput    int      `json:"tokens_input"`
	TokensOutput   int      `json:"tokens_output"`
}

// DelegateMergeSummary describes the files merged back into the parent workspace.
type DelegateMergeSummary struct {
	Created  []string `json:"created,omitempty"`
	Modified []string `json:"modified,omitempty"`
	Deleted  []string `json:"deleted,omitempty"`
}

// DelegateEdgeSummary describes one DAG dependency edge returned by delegate_task.
type DelegateEdgeSummary struct {
	FromRunID string `json:"from_run_id"`
	ToRunID   string `json:"to_run_id"`
	FromKey   string `json:"from_key,omitempty"`
	ToKey     string `json:"to_key,omitempty"`
	EdgeKind  string `json:"edge_kind"`
}

// DelegateTaskResult is the structured JSON response from delegate_task.
type DelegateTaskResult struct {
	Action  string                `json:"action"`
	GroupID string                `json:"group_id,omitempty"`
	Steered bool                  `json:"steered,omitempty"`
	Merged  *DelegateMergeSummary `json:"merged,omitempty"`
	Runs    []DelegateRunSummary  `json:"runs"`
	Edges   []DelegateEdgeSummary `json:"edges,omitempty"`
}

// ExecEnv carries immutable per-call execution metadata; never stores context.Context.
type ExecEnv struct {
	SessionID               string
	QwgSessionIDs           []string // Active session episodic shards (<id>..<id>_eN) for fan-out.
	RequestID               string
	UserGoal                string // Active turn goal used by rerank-screen.
	WorkspaceRoot           string // Canonical workspace path; "" when no workspace attached.
	AgentDataDir            string // Canonical ~/.qwg/ (passed to Seatbelt deny).
	RealHomeDir             string // Canonical user $HOME (passed to Seatbelt sensitive denies).
	Jail                    *sandbox.WorkspaceJail
	ExecutionScope          config.ExecutionScope // Host Mode boundary for this session.
	AdditionalRoots         []string              // User-attached extra roots (canonical absolute paths).
	EnvAllowlist            []string
	EnvVars                 map[string]string
	SandboxExtraReadPaths   []string
	SandboxExtraWritePaths  []string
	AllowBackgroundLoopback bool
	AllowHostExec           bool
	FullAccessHostEnv       bool
	ReadOnlyWorkspace       bool
	Processes               ProcessController
	WebToolsEnabled         bool
	WebSearchProvider       string
	WebSearchEndpoint       string
	WebDomainAllowlist      []string
	WebDomainDenylist       []string
	MaxDownloadBytes        int64
	ToolTimeout             time.Duration
	OnOutput                func(stream string, chunk []byte)
	OnPlanUpdated           func(plan store.SessionPlan)
	OnProcessesChanged      func()
	OnSkillsReloaded        func(summary config.SkillReloadSummary)
	AskUser                 func(ctx context.Context, req AskUserRequest) (AskUserResponse, error)
	DelegateTask            func(ctx context.Context, req DelegateTaskRequest) (DelegateTaskResult, error)
	ManageAutomation        func(ctx context.Context, rawArgs json.RawMessage) (json.RawMessage, error)
	ManageMCPServers        func(ctx context.Context, rawArgs json.RawMessage) (json.RawMessage, error)
	RequestSecret           func(ctx context.Context, req SecretRequestPayload) (SecretRequestResult, error)
	Redactor                *vault.SessionRedactor
	ActorKind               string
	ActorID                 string
}

// EditMeta records file mutation metadata emitted by edit_file for persistence and Undo.
type EditMeta struct {
	Path         string
	Scope        config.VirtualScope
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

// FilteredInjectionChunk captures one quarantined passage removed by rerank-screen.
type FilteredInjectionChunk struct {
	ChunkIndex int     `json:"chunk_index"`
	Score      float64 `json:"score,omitempty"`
	Reason     string  `json:"reason,omitempty"`
	Excerpt    string  `json:"excerpt"`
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
	FilteredChunks    []FilteredInjectionChunk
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
