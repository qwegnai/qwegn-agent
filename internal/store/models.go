package store

import (
	"errors"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
)

// CurrentSchemaVersion is the SQLite PRAGMA user_version supported by this binary.
const CurrentSchemaVersion = 5

var (
	// ErrNotFound reports that a requested entity does not exist.
	ErrNotFound = errors.New("store: not found")
	// ErrSchemaNewerThanBinary reports that state.db has a user_version higher than CurrentSchemaVersion.
	ErrSchemaNewerThanBinary = errors.New("store: database schema newer than binary")
	// ErrConflict reports an invalid state transition or uniqueness conflict.
	ErrConflict = errors.New("store: state conflict")
	// ErrApprovalExpired reports that an approval gate expired before resolution.
	ErrApprovalExpired = errors.New("store: approval expired")
	// ErrApprovalAlreadyResolved reports that an approval gate was already resolved.
	ErrApprovalAlreadyResolved = errors.New("store: approval already resolved")
	// ErrQuestionExpired reports that a user question expired before being answered.
	ErrQuestionExpired = errors.New("store: question expired")
	// ErrQuestionAlreadyAnswered reports that a user question was already answered or resolved.
	ErrQuestionAlreadyAnswered = errors.New("store: question already resolved")
)

// SessionStatus enumerates valid sessions.status values.
type SessionStatus string

const (
	SessionIdle             SessionStatus = "idle"
	SessionRunning          SessionStatus = "running"
	SessionAwaitingApproval SessionStatus = "awaiting_approval"
	SessionPaused           SessionStatus = "paused"
	SessionError            SessionStatus = "error"
	SessionArchived         SessionStatus = "archived"
)

// PauseReason enumerates valid sessions.pause_reason values.
type PauseReason string

const (
	PauseReasonNone               PauseReason = ""
	PauseReasonMaxSteps           PauseReason = "max_steps"
	PauseReasonRepeatedToolErrors PauseReason = "repeated_tool_errors"
)

// ToolRunStatus enumerates valid tool_runs.status values.
type ToolRunStatus string

const (
	ToolRunPendingApproval ToolRunStatus = "pending_approval"
	ToolRunRunning         ToolRunStatus = "running"
	ToolRunSucceeded       ToolRunStatus = "succeeded"
	ToolRunFailed          ToolRunStatus = "failed"
	ToolRunDenied          ToolRunStatus = "denied"
	ToolRunCancelled       ToolRunStatus = "cancelled"
	ToolRunTimedOut        ToolRunStatus = "timed_out"
)

// ApprovalStatus enumerates valid approvals.decision values.
type ApprovalStatus string

const (
	ApprovalPending         ApprovalStatus = "pending"
	ApprovalApprovedOnce    ApprovalStatus = "approved_once"
	ApprovalApprovedSession ApprovalStatus = "approved_session"
	ApprovalDenied          ApprovalStatus = "denied"
	ApprovalExpired         ApprovalStatus = "expired"
)

// GuardVerdict enumerates valid tool_runs.guard_verdict values.
type GuardVerdict string

const (
	GuardVerdictAllow   GuardVerdict = "allow"
	GuardVerdictConfirm GuardVerdict = "confirm"
	GuardVerdictDeny    GuardVerdict = "deny"
	GuardVerdictSkipped GuardVerdict = "skipped"
)

// EditAction enumerates valid tool_runs.edit_action values.
type EditAction string

const (
	EditActionCreate EditAction = "create"
	EditActionModify EditAction = "modify"
	EditActionDelete EditAction = "delete"
)

// BlobPurpose enumerates valid blobs.purpose values.
type BlobPurpose string

const (
	BlobPurposeMedia      BlobPurpose = "media"
	BlobPurposeEditBefore BlobPurpose = "edit_before"
	BlobPurposeEditAfter  BlobPurpose = "edit_after"
	BlobPurposeToolOutput BlobPurpose = "tool_output"
)

// MessageRole enumerates valid messages.role values.
type MessageRole string

const (
	RoleSystem    MessageRole = "system"
	RoleUser      MessageRole = "user"
	RoleAssistant MessageRole = "assistant"
	RoleTool      MessageRole = "tool"
)

// CompactionState enumerates valid messages.compaction_state values.
type CompactionState string

const (
	CompactionActive     CompactionState = "active"
	CompactionSummarized CompactionState = "summarized"
	CompactionDropped    CompactionState = "dropped"
)

// PartKind enumerates valid message_parts.kind values.
type PartKind string

const (
	PartText       PartKind = "text"
	PartReasoning  PartKind = "reasoning"
	PartToolCall   PartKind = "tool_call"
	PartToolResult PartKind = "tool_result"
	PartBlob       PartKind = "blob"
	PartError      PartKind = "error"
)

// ToolSource enumerates valid tool_runs.source values.
type ToolSource string

const (
	ToolSourceBuiltin ToolSource = "builtin"
	ToolSourceMCP     ToolSource = "mcp"
)

// Project maps 1:1 to the projects SQLite table.
type Project struct {
	ID                  string
	Name                string
	WorkspacePath       string
	DefaultPresetID     string
	DefaultSystemPrompt string
	DefaultApprovalMode config.ApprovalMode
	Collapsed           bool
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// ProjectPatch holds partial updates applied by UpdateProject.
type ProjectPatch struct {
	Name                *string
	WorkspacePath       *string
	DefaultPresetID     *string
	DefaultSystemPrompt *string
	DefaultApprovalMode *config.ApprovalMode
	Collapsed           *bool
}

// ProjectSummary extends Project with its linked active session count.
type ProjectSummary struct {
	Project
	SessionCount int
}

// DeleteSessionResult summarizes metadata freed when deleting a session.
type DeleteSessionResult struct {
	SessionID                string
	ProjectID                *string
	WorkspacePath            string
	ProjectRemainingSessions int
	WorkspaceUnreferenced    bool
}

// DeleteProjectResult summarizes metadata and sessions freed when deleting a project.
type DeleteProjectResult struct {
	ProjectID             string
	WorkspacePath         string
	DeletedSessionIDs     []string
	WorkspaceUnreferenced bool
}

// Session maps 1:1 to the sessions SQLite table.
type Session struct {
	ID                   string
	ProjectID            *string
	PresetID             string
	ParentSessionID      *string
	ForkFromSeq          *int
	Title                string
	WorkspacePath        string
	ApprovalMode         config.ApprovalMode
	ModelID              *string
	SystemPrompt         string
	ParamsJSON           string
	CacheSalt            string
	QwgSessionID         string
	QwgNodeID            *string
	ImportSourceID       *string
	EnabledMCPsJSON      string
	TokensInput          int
	TokensOutput         int
	TokensCacheRead      int
	LastPromptTokens     int
	SummaryFiles         int
	Status               SessionStatus
	PauseReason          PauseReason
	InterruptedOnRestart bool
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

// Blob maps 1:1 to the global content-addressed blobs SQLite table.
type Blob struct {
	SHA256    string
	Purpose   BlobPurpose
	MIME      string
	Bytes     int64
	Name      *string
	CreatedAt time.Time
}

// Message maps 1:1 to the messages SQLite table.
type Message struct {
	ID              string
	SessionID       string
	Seq             int
	Role            MessageRole
	QwgNodeID       *string
	QwgResponseID   *string
	CompactionState CompactionState
	UsageJSON       *string
	CreatedAt       time.Time
}

// MessagePart maps 1:1 to the message_parts SQLite table.
type MessagePart struct {
	ID          string
	MessageID   string
	Seq         int
	Kind        PartKind
	TextBody    *string
	PayloadJSON *string
	BlobID      *string
}

// ToolRun maps 1:1 to the tool_runs SQLite table.
type ToolRun struct {
	ID              string
	ToolCallID      string
	SessionID       string
	MessageID       string
	Source          ToolSource
	ServerName      string
	ToolName        string
	ArgsJSON        string
	GuardVerdict    GuardVerdict
	GuardConfidence *float64
	GuardReason     *string
	GuardRedLine    bool
	GuardDegraded   bool
	Status          ToolRunStatus
	ExitCode        *int
	ErrorCode       *string
	OutputInline    *string
	OutputBlobID    *string
	OutputBytes     int64
	EditedPath      *string
	EditAction      *EditAction
	DiffUnified     *string
	BeforeBlobID    *string
	AfterBlobID     *string
	UndoneAt        *time.Time
	CreatedAt       time.Time
	StartedAt       *time.Time
	FinishedAt      *time.Time
}

// Approval maps 1:1 to the approvals SQLite table.
type Approval struct {
	ID          string
	SessionID   string
	ToolRunID   string
	Decision    ApprovalStatus
	RiskSummary string
	CreatedAt   time.Time
	DecidedAt   *time.Time
	ExpiresAt   time.Time
}

// SessionAllowRule maps 1:1 to the session_allow_rules SQLite table.
type SessionAllowRule struct {
	ID        string
	SessionID string
	ToolName  string
	Pattern   string
	CreatedAt time.Time
}

// Compaction maps 1:1 to the compactions SQLite table.
type Compaction struct {
	ID               string
	SessionID        string
	CoversThroughSeq int
	SummaryText      string
	FallbackUsed     bool
	ArchivedCount    int
	TokensBefore     int
	TokensAfter      int
	CreatedAt        time.Time
}

// SessionPatch holds partial updates applied by UpdateSession.
type SessionPatch struct {
	Title         *string
	ProjectID     *string
	ClearProject  bool
	PresetID      *string
	WorkspacePath *string
	ApprovalMode  *config.ApprovalMode
	SystemPrompt  *string
	ParamsJSON    *string
	Archived      *bool
}

// SessionListFilter configures paginated session listing.
type SessionListFilter struct {
	IncludeArchived  bool
	IncludeSubagents bool
	ProjectID        *string
	Limit            int
	Cursor           string
	Query            string
}

// SessionListPage returns one page of sessions plus an optional next cursor.
type SessionListPage struct {
	Sessions   []Session
	NextCursor string
}

// ImportedSession summarizes one newly imported browser chat session.
type ImportedSession struct {
	SourceID     string
	SessionID    string
	Title        string
	MessageCount int
}

// SkippedSession summarizes a browser chat skipped during idempotent import.
type SkippedSession struct {
	SourceID  string
	SessionID string
	Reason    string
}

// ImportWarning captures a non-fatal per-session import warning.
type ImportWarning struct {
	SourceID string
	Message  string
}

// ImportResult reports outcomes of ImportChats.
type ImportResult struct {
	Imported []ImportedSession
	Skipped  []SkippedSession
	Warnings []ImportWarning
}

// ApprovalView joins approvals with tool_runs metadata required by ApprovalDTO.
type ApprovalView struct {
	Approval
	ToolName          string
	ArgsJSON          string
	ArgsPreview       string
	CanApproveSession bool
	GuardVerdict      GuardVerdict
	GuardConfidence   *float64
	GuardReason       *string
	GuardRedLine      bool
	GuardDegraded     bool
}

// PlanItemStatus enumerates valid plan checklist item statuses.
type PlanItemStatus string

const (
	PlanItemPending    PlanItemStatus = "pending"
	PlanItemInProgress PlanItemStatus = "in_progress"
	PlanItemDone       PlanItemStatus = "done"
	PlanItemBlocked    PlanItemStatus = "blocked"
)

// Valid reports whether s is a supported PlanItemStatus.
func (s PlanItemStatus) Valid() bool {
	switch s {
	case PlanItemPending, PlanItemInProgress, PlanItemDone, PlanItemBlocked:
		return true
	default:
		return false
	}
}

// PlanItem represents one checklist step in a session's active plan.
type PlanItem struct {
	ID     string         `json:"id"`
	Title  string         `json:"title"`
	Status PlanItemStatus `json:"status"`
	Note   string         `json:"note,omitempty"`
}

// SessionPlan maps 1:1 to the session_plans SQLite table.
type SessionPlan struct {
	SessionID string
	Title     string
	Items     []PlanItem
	UpdatedAt time.Time
}

// QuestionStatus enumerates valid user_questions.status values.
type QuestionStatus string

const (
	QuestionPending   QuestionStatus = "pending"
	QuestionAnswered  QuestionStatus = "answered"
	QuestionCancelled QuestionStatus = "cancelled"
	QuestionExpired   QuestionStatus = "expired"
)

// UserQuestion maps 1:1 to the user_questions SQLite table.
type UserQuestion struct {
	ID            string
	SessionID     string
	ToolRunID     string
	Question      string
	Options       []string
	AllowFreeform bool
	Status        QuestionStatus
	AnswerText    *string
	SelectedOpt   *string
	CreatedAt     time.Time
	AnsweredAt    *time.Time
	ExpiresAt     time.Time
}

// AgentRunStatus enumerates valid agent_runs.status values.
type AgentRunStatus string

const (
	AgentRunQueued    AgentRunStatus = "queued"
	AgentRunRunning   AgentRunStatus = "running"
	AgentRunSucceeded AgentRunStatus = "succeeded"
	AgentRunFailed    AgentRunStatus = "failed"
	AgentRunCancelled AgentRunStatus = "cancelled"
	AgentRunBlocked   AgentRunStatus = "blocked"
)

// AgentRole enumerates valid subagent execution roles.
type AgentRole string

const (
	AgentRoleResearch AgentRole = "research"
	AgentRoleCoder    AgentRole = "coder"
	AgentRoleVerifier AgentRole = "verifier"
)

// Valid reports whether r is a supported AgentRole.
func (r AgentRole) Valid() bool {
	switch r {
	case AgentRoleResearch, AgentRoleCoder, AgentRoleVerifier:
		return true
	default:
		return false
	}
}

// AgentRun maps 1:1 to the agent_runs SQLite table.
type AgentRun struct {
	ID              string
	ParentSessionID string
	ChildSessionID  string
	ParentRunID     *string
	GroupID         string
	NodeKey         string
	Role            AgentRole
	Goal            string
	Depth           int
	Status          AgentRunStatus
	WorkspaceMode   string
	WorktreePath    string
	OutputSummary   *string
	OutputBlobID    *string
	ErrorText       *string
	StepsUsed       int
	TokensInput     int
	TokensOutput    int
	CreatedAt       time.Time
	StartedAt       *time.Time
	FinishedAt      *time.Time
}

// AgentEdge maps 1:1 to the agent_edges SQLite table representing DAG dependencies.
type AgentEdge struct {
	ID              string
	ParentSessionID string
	FromRunID       string
	ToRunID         string
	EdgeKind        string
	CreatedAt       time.Time
}

// RecoveryReport summarizes rows repaired by RecoverOnBoot.
type RecoveryReport struct {
	CancelledToolRuns  int
	CancelledAgentRuns int
	ExpiredApprovals   int
	ExpiredQuestions   int
	ResetSessions      int
}
