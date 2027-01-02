package store

import (
	"errors"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
)

// CurrentSchemaVersion is the SQLite PRAGMA user_version supported by this binary.
const CurrentSchemaVersion = 16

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
	// ErrDuplicateTrigger reports an already-enqueued scheduled occurrence or idempotent request.
	ErrDuplicateTrigger = errors.New("store: duplicate automation trigger")
	// ErrAutomationSpecChanged reports a TOCTOU spec hash mismatch on enable.
	ErrAutomationSpecChanged = errors.New("store: automation spec changed since review")
	// ErrAutomationRateLimited reports that an automation exceeded max_runs_per_hour.
	ErrAutomationRateLimited = errors.New("store: automation hourly run limit exceeded")
	// ErrSecretRequestExpired reports that a secret_request expired before resolution.
	ErrSecretRequestExpired = errors.New("store: secret request expired")
	// ErrSecretRequestAlreadyResolved reports that a secret_request was already resolved.
	ErrSecretRequestAlreadyResolved = errors.New("store: secret request already resolved")
	// ErrSecretRequestPending reports another pending secret_request already exists for the session.
	ErrSecretRequestPending = errors.New("store: another secret request is already pending for this session")
)

// SessionOrigin enumerates valid sessions.origin values.
type SessionOrigin string

const (
	SessionOriginInteractive SessionOrigin = "interactive"
	SessionOriginAutomation  SessionOrigin = "automation"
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

// ArtifactKind enumerates valid session_artifacts.kind values.
type ArtifactKind string

const (
	ArtifactKindMarkdown ArtifactKind = "markdown"
	ArtifactKindCode     ArtifactKind = "code"
	ArtifactKindSVG      ArtifactKind = "svg"
	ArtifactKindImage    ArtifactKind = "image"
	ArtifactKindMedia    ArtifactKind = "media"
	ArtifactKindDiff     ArtifactKind = "diff"
	ArtifactKindJSON     ArtifactKind = "json"
	ArtifactKindXML      ArtifactKind = "xml"
	ArtifactKindCSV      ArtifactKind = "csv"
	ArtifactKindHTML     ArtifactKind = "html"
	ArtifactKindText     ArtifactKind = "text"
	ArtifactKindBinary   ArtifactKind = "binary"
)

// SessionArtifact maps 1:1 to the session_artifacts SQLite table (schema v13).
type SessionArtifact struct {
	ID              string
	SessionID       string
	RelPath         string
	Title           string
	Kind            ArtifactKind
	MIME            string
	SizeBytes       int64
	MTimeMS         int64
	SHA256          string
	BlobID          *string
	PrevBlobID      *string
	Version         int
	OriginTurnID    *string
	OriginMsgID     *string
	OriginToolRunID *string
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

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
	Origin               SessionOrigin
	PauseReason          PauseReason
	InterruptedOnRestart bool
	CreatedAt            time.Time
	UpdatedAt            time.Time
	// ArchivedAt is set when the session transitions to archived and cleared on unarchive.
	ArchivedAt *time.Time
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

// Session allow-rule scope levels persisted in session_allow_rules.scope_level
// and workspace_allow_rules.scope_level.
const (
	ScopeExact      = "exact"
	ScopeSubcommand = "subcommand"
)

// Approval persistence targets accepted by POST /v1/agent/approvals/:id.
const (
	PersistSession   = "session"
	PersistWorkspace = "workspace"
)

// SessionAllowRule maps 1:1 to the session_allow_rules SQLite table.
type SessionAllowRule struct {
	ID         string
	SessionID  string
	ToolName   string
	Pattern    string
	ScopeLevel string // "exact" (default) or "subcommand"
	CreatedAt  time.Time
}

// WorkspaceAllowRule maps 1:1 to the workspace_allow_rules SQLite table.
type WorkspaceAllowRule struct {
	ID            string
	WorkspacePath string
	ToolName      string
	Pattern       string
	ScopeLevel    string // "exact" (default) or "subcommand"
	CreatedAt     time.Time
}

// ApprovalScopeEntry is the wire-friendly scope candidate attached to an approval view.
type ApprovalScopeEntry struct {
	Level   string // "exact" | "subcommand"
	Pattern string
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
	IncludeArchived bool
	// OnlyArchived restricts listing to archived sessions only and takes
	// precedence over IncludeArchived when both are set.
	OnlyArchived       bool
	IncludeSubagents   bool
	IncludeAutomations bool
	ProjectID          *string
	Limit              int
	Cursor             string
	Query              string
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
	ApprovalScopes    []ApprovalScopeEntry // user-selectable session-approval scopes (exact/subcommand)
	PriorApprovals    int                  // count of prior approved_once decisions for the same target in this session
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
	AgentRoleResearch   AgentRole = "research"
	AgentRoleCoder      AgentRole = "coder"
	AgentRoleVerifier   AgentRole = "verifier"
	AgentRoleChallenger AgentRole = "challenger"
	AgentRoleCode       AgentRole = "code"
)

// Valid reports whether r is a supported AgentRole.
func (r AgentRole) Valid() bool {
	switch r {
	case AgentRoleResearch, AgentRoleCoder, AgentRoleVerifier, AgentRoleChallenger, AgentRoleCode:
		return true
	default:
		return false
	}
}

// AgentRun maps 1:1 to the agent_runs SQLite table.
type AgentRun struct {
	ID              string
	ParentSessionID string
	ChildSessionID  string // Empty string maps to SQL NULL (for non-LLM roles like 'code').
	ParentRunID     *string
	GroupID         string
	NodeKey         string
	Role            AgentRole
	Goal            string
	Depth           int
	Status          AgentRunStatus
	WorkspaceMode   string
	WorktreePath    string
	SpecJSON        string
	FailureClass    AgentFailureClass
	Attempt         int
	MaxAttempts     int
	AttemptsJSON    string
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
	CancelledToolRuns       int
	CancelledAgentRuns      int
	CancelledAutomationRuns int
	FailedAutomationSteps   int
	ExpiredApprovals        int
	ExpiredQuestions        int
	ExpiredSecretRequests   int
	ResetSessions           int
}

// AutomationTriggerType enumerates valid automations.trigger_type values.
type AutomationTriggerType string

const (
	TriggerCron     AutomationTriggerType = "cron"
	TriggerInterval AutomationTriggerType = "interval"
	TriggerOneshot  AutomationTriggerType = "oneshot"
	TriggerFSWatch  AutomationTriggerType = "fs_watch"
	TriggerWebhook  AutomationTriggerType = "webhook"
)

// AutomationRunStatus enumerates valid automation_runs.status values.
type AutomationRunStatus string

const (
	AutoRunQueued    AutomationRunStatus = "queued"
	AutoRunRunning   AutomationRunStatus = "running"
	AutoRunCompleted AutomationRunStatus = "completed"
	AutoRunFailed    AutomationRunStatus = "failed"
	AutoRunCancelled AutomationRunStatus = "cancelled"
	AutoRunSkipped   AutomationRunStatus = "skipped"
)

// AutomationStepStatus enumerates valid automation_steps.status values.
type AutomationStepStatus string

const (
	AutoStepRunning   AutomationStepStatus = "running"
	AutoStepCompleted AutomationStepStatus = "completed"
	AutoStepFailed    AutomationStepStatus = "failed"
	AutoStepSkipped   AutomationStepStatus = "skipped"
)

// Automation maps 1:1 to the automations SQLite table.
type Automation struct {
	ID                     string                  `json:"id"`
	Name                   string                  `json:"name"`
	Description            string                  `json:"description"`
	Enabled                bool                    `json:"enabled"`
	ProjectID              *string                 `json:"project_id,omitempty"`
	WorkspacePath          string                  `json:"workspace_path"`
	TriggerType            AutomationTriggerType   `json:"trigger_type"`
	TriggerConfigJSON      string                  `json:"trigger_config_json"`
	Prompt                 string                  `json:"prompt"`
	GraphSpecJSON          string                  `json:"graph_spec_json,omitempty"`
	SessionMode            string                  `json:"session_mode"` // "ephemeral" | "reuse"
	ReuseSessionID         *string                 `json:"reuse_session_id,omitempty"`
	PolicyMode             config.ApprovalMode     `json:"policy_mode"`     // "read-only" | "sandbox-auto"
	ExecutionScope         string                  `json:"execution_scope"` // "sandbox"
	ModelID                *string                 `json:"model_id,omitempty"`
	ReasoningEffort        *string                 `json:"reasoning_effort,omitempty"`
	PreflightScript        string                  `json:"preflight_script"`
	NoAgent                bool                    `json:"no_agent"`
	CheckpointGit          bool                    `json:"checkpoint_git"`
	AllowUnscreenedWebhook bool                    `json:"allow_unscreened_webhook"`
	SecretBindingsJSON     string                  `json:"secret_bindings_json"`
	SecretBindingsSnapshot []SecretBindingSnapshot `json:"secret_bindings_snapshot,omitempty"`
	IdleTimeoutSec         int                     `json:"idle_timeout_sec"`
	RetentionRuns          int                     `json:"retention_runs"`
	MaxRunsPerHour         int                     `json:"max_runs_per_hour"`
	NotifyPolicy           string                  `json:"notify_policy"`  // "always" | "on_error" | "on_change" | "silent" | "never"
	MaxSteps               int                     `json:"max_steps"`      // 0 = unbounded (Phase 0)
	MaxTokensIn            int                     `json:"max_tokens_in"`  // 0 = unbounded
	MaxTokensOut           int                     `json:"max_tokens_out"` // 0 = unbounded
	MaxAttempts            int                     `json:"max_attempts"`   // retry budget; 0 = default 2
	AllowOnBattery         bool                    `json:"allow_on_battery"`
	WebhookSlug            *string                 `json:"webhook_slug,omitempty"`
	WebhookSecretGen       int                     `json:"webhook_secret_gen"`
	SpecSHA256             string                  `json:"spec_sha256"`
	ConsecutiveFailures    int                     `json:"consecutive_failures"`
	AutoPausedReason       *string                 `json:"auto_paused_reason,omitempty"`
	Revision               int                     `json:"revision"`
	CreatedAt              time.Time               `json:"created_at"`
	UpdatedAt              time.Time               `json:"updated_at"`
	DeletedAt              *time.Time              `json:"deleted_at,omitempty"`
}

// AutomationPatch holds partial updates applied by UpdateAutomation.
type AutomationPatch struct {
	Name                   *string
	Description            *string
	ProjectID              *string
	ClearProject           bool
	WorkspacePath          *string
	TriggerType            *AutomationTriggerType
	TriggerConfigJSON      *string
	Prompt                 *string
	GraphSpecJSON          *string
	SessionMode            *string
	ReuseSessionID         *string
	ClearReuseSession      bool
	PolicyMode             *config.ApprovalMode
	ModelID                *string
	ClearModelID           bool
	ReasoningEffort        *string
	ClearReasoningEffort   bool
	PreflightScript        *string
	NoAgent                *bool
	CheckpointGit          *bool
	AllowUnscreenedWebhook *bool
	SecretBindingsJSON     *string
	IdleTimeoutSec         *int
	RetentionRuns          *int
	MaxRunsPerHour         *int
	NotifyPolicy           *string
	AllowOnBattery         *bool
	WebhookSlug            *string
	ClearWebhookSlug       bool
	MaxSteps               *int
	MaxTokensIn            *int
	MaxTokensOut           *int
	MaxAttempts            *int
}

// AutomationGrant maps 1:1 to the automation_grants SQLite table.
type AutomationGrant struct {
	ID            string    `json:"id"`
	AutomationID  string    `json:"automation_id"`
	Pattern       string    `json:"pattern"`
	ToolName      string    `json:"tool_name"`
	BlastRadius   string    `json:"blast_radius"`
	Status        string    `json:"status"`         // "active" | "candidate"
	HarvestedFrom string    `json:"harvested_from"` // "dry_run_session" | "dry_run_once" | "user_manual"
	CreatedAt     time.Time `json:"created_at"`
}

// SecretBindingSnapshot captures immutable secret posture hashed into automations.spec_sha256.
type SecretBindingSnapshot struct {
	Name         string   `json:"name"`
	SecretID     string   `json:"secret_id,omitempty"`
	ExposureMode string   `json:"exposure_mode,omitempty"`
	AllowedHosts []string `json:"allowed_hosts,omitempty"`
	AllowedBins  []string `json:"allowed_bins,omitempty"`
}

// SecretRequestStatus enumerates valid secret_requests.status values.
type SecretRequestStatus string

const (
	SecretRequestPending        SecretRequestStatus = "pending"
	SecretRequestGrantedOnce    SecretRequestStatus = "granted_once"
	SecretRequestGrantedSession SecretRequestStatus = "granted_session"
	SecretRequestDenied         SecretRequestStatus = "denied"
	SecretRequestExpired        SecretRequestStatus = "expired"
)

// VaultSecret maps 1:1 to the vault_secrets SQLite table.
type VaultSecret struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	Description   string     `json:"description"`
	ExposureMode  string     `json:"exposure_mode"` // "http" | "http_basic" | "http_hmac" | "pipe_fd" | "env" | "totp"
	Scope         string     `json:"scope"`         // "global" | "workspace" | "session"
	WorkspacePath string     `json:"workspace_path"`
	SessionID     string     `json:"session_id,omitempty"`
	AllowedHosts  []string   `json:"allowed_hosts"`
	AllowedBins   []string   `json:"allowed_bins"`
	HeaderName    string     `json:"header_name"`
	HeaderFormat  string     `json:"header_format"`
	Ciphertext    []byte     `json:"-"`
	Nonce         []byte     `json:"-"`
	KeyVersion    int        `json:"key_version"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
	LastUsedAt    *time.Time `json:"last_used_at,omitempty"`
}

// SecretRequest maps 1:1 to the secret_requests SQLite table.
type SecretRequest struct {
	ID           string              `json:"id"`
	SessionID    string              `json:"session_id"`
	ToolRunID    string              `json:"tool_run_id"`
	SecretName   string              `json:"secret_name"`
	ExposureMode string              `json:"exposure_mode"`
	TargetHint   string              `json:"target_hint"`
	Reason       string              `json:"reason"`
	Status       SecretRequestStatus `json:"status"`
	CreatedAt    time.Time           `json:"created_at"`
	ExpiresAt    time.Time           `json:"expires_at"`
	ResolvedAt   *time.Time          `json:"resolved_at,omitempty"`
}

// VaultAuditEntry maps 1:1 to the vault_audit_log SQLite table.
type VaultAuditEntry struct {
	ID         string    `json:"id"`
	SecretID   *string   `json:"secret_id,omitempty"`
	SecretName string    `json:"secret_name"`
	ActorKind  string    `json:"actor_kind"` // "user" | "session" | "automation" | "mcp"
	ActorID    string    `json:"actor_id"`
	Action     string    `json:"action"`
	Target     string    `json:"target"`
	Reason     string    `json:"reason"`
	CreatedAt  time.Time `json:"created_at"`
}

// SchedulerJob maps 1:1 to the scheduler_jobs SQLite table.
type SchedulerJob struct {
	AutomationID       string `json:"automation_id"`
	Timezone           string `json:"timezone"`
	ScheduleSpec       string `json:"schedule_spec"`
	GraceMS            int64  `json:"grace_ms"`
	MisfirePolicy      string `json:"misfire_policy"` // "skip" | "run_once"
	State              string `json:"state"`          // "active" | "paused" | "completed" | "expired"
	NextRunAtMS        *int64 `json:"next_run_at_ms,omitempty"`
	LastScheduledMS    *int64 `json:"last_scheduled_ms,omitempty"`
	ScheduleGeneration int    `json:"schedule_generation"`
}

// AutomationRun maps 1:1 to the automation_runs SQLite table.
type AutomationRun struct {
	ID                 string              `json:"id"`
	AutomationID       string              `json:"automation_id"`
	TriggerSource      string              `json:"trigger_source"` // "scheduled" | "fs_watch" | "webhook" | "manual" | "dry_run"
	ScheduledAtMS      *int64              `json:"scheduled_at_ms,omitempty"`
	ManualRequestID    *string             `json:"manual_request_id,omitempty"`
	TriggerPayloadJSON string              `json:"trigger_payload_json"`
	Status             AutomationRunStatus `json:"status"`
	Attempt            int                 `json:"attempt"`
	NextAttemptAtMS    *int64              `json:"next_attempt_at_ms,omitempty"`
	SessionID          *string             `json:"session_id,omitempty"`
	CheckpointRef      *string             `json:"checkpoint_ref,omitempty"`
	Summary            string              `json:"summary"`
	ErrorCode          *string             `json:"error_code,omitempty"`
	ErrorText          *string             `json:"error_text,omitempty"`
	CreatedAt          time.Time           `json:"created_at"`
	StartedAt          *time.Time          `json:"started_at,omitempty"`
	FinishedAt         *time.Time          `json:"finished_at,omitempty"`
}

// AutomationStep maps 1:1 to the automation_steps SQLite table.
type AutomationStep struct {
	RunID            string               `json:"run_id"`
	StepKey          string               `json:"step_key"`
	Status           AutomationStepStatus `json:"status"`
	OutputJSON       string               `json:"output_json"`
	OutputBlobSHA256 *string              `json:"output_blob_sha256,omitempty"`
	ErrorText        *string              `json:"error_text,omitempty"`
	StartedAt        time.Time            `json:"started_at"`
	FinishedAt       *time.Time           `json:"finished_at,omitempty"`
}

// AutomationWithScheduler joins an automation definition with its optional scheduler state.
type AutomationWithScheduler struct {
	Automation Automation
	Scheduler  *SchedulerJob
	Grants     []AutomationGrant
	LastRun    *AutomationRun
}
