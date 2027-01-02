package loop

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/sandbox"
	"github.com/qwegnai/qwegn-agent/internal/store"
	"github.com/qwegnai/qwegn-agent/internal/tools"
)

const rfc3339MillisUTC = "2006-01-02T15:04:05.000Z"

// FormatTime formats t in RFC 3339 UTC milliseconds per Spec 02 §1.1.
func FormatTime(t time.Time) string {
	return t.UTC().Format(rfc3339MillisUTC)
}

// FormatTimePtr formats an optional timestamp pointer in RFC 3339 UTC milliseconds.
func FormatTimePtr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := FormatTime(*t)
	return &s
}

// MessagePartDTO is the canonical wire representation of one message_parts row.
type MessagePartDTO struct {
	ID       string          `json:"id"`
	Seq      int             `json:"seq"`
	Kind     string          `json:"kind"`
	TextBody *string         `json:"text_body"`
	Payload  json.RawMessage `json:"payload"`
	BlobID   *string         `json:"blob_id"`
}

// MessageDTO is the canonical wire representation of one messages row plus parts.
type MessageDTO struct {
	ID              string           `json:"id"`
	Seq             int              `json:"seq"`
	Role            string           `json:"role"`
	CompactionState string           `json:"compaction_state"`
	Parts           []MessagePartDTO `json:"parts"`
	Usage           json.RawMessage  `json:"usage"`
	CreatedAt       string           `json:"created_at"`
}

// ToolRunDTO is the canonical wire representation of one tool_runs row.
type ToolRunDTO struct {
	ID              string          `json:"id"`
	ToolCallID      string          `json:"tool_call_id"`
	MessageID       string          `json:"message_id"`
	Source          string          `json:"source"`
	ServerName      string          `json:"server_name"`
	ToolName        string          `json:"tool_name"`
	Args            json.RawMessage `json:"args"`
	GuardVerdict    string          `json:"guard_verdict"`
	GuardConfidence *float64        `json:"guard_confidence"`
	GuardReason     *string         `json:"guard_reason"`
	GuardRedLine    bool            `json:"guard_red_line"`
	GuardDegraded   bool            `json:"guard_degraded"`
	Status          string          `json:"status"`
	ExitCode        *int            `json:"exit_code"`
	ErrorCode       *string         `json:"error_code"`
	OutputInline    *string         `json:"output_inline"`
	OutputBlobID    *string         `json:"output_blob_id"`
	OutputBytes     int64           `json:"output_bytes"`
	EditedPath      *string         `json:"edited_path"`
	EditAction      *string         `json:"edit_action"`
	DiffUnified     *string         `json:"diff_unified"`
	BeforeBlobID    *string         `json:"before_blob_id"`
	AfterBlobID     *string         `json:"after_blob_id"`
	Undoable        bool            `json:"undoable"`
	UndoneAt        *string         `json:"undone_at"`
	CreatedAt       string          `json:"created_at"`
	StartedAt       *string         `json:"started_at"`
	FinishedAt      *string         `json:"finished_at"`
}

// ApprovalScopeDTO is the wire representation of one selectable session-approval scope.
type ApprovalScopeDTO struct {
	Level   string `json:"level"`   // "exact" | "subcommand"
	Pattern string `json:"pattern"` // Canonical command text or "bin sub" scope.
}

// ApprovalDTO is the canonical wire representation of one approvals row joined with tool_runs.
type ApprovalDTO struct {
	ID                string             `json:"id"`
	SessionID         string             `json:"session_id"`
	ToolRunID         string             `json:"tool_run_id"`
	ToolName          string             `json:"tool_name"`
	ArgsPreview       string             `json:"args_preview"`
	Decision          string             `json:"decision"`
	CanApproveSession bool               `json:"can_approve_session"`
	ApprovalScopes    []ApprovalScopeDTO `json:"approval_scopes,omitempty"`
	PriorApprovals    int                `json:"prior_approvals,omitempty"`
	HostApproval      bool               `json:"host_approval"`
	RiskSummary       string             `json:"risk_summary"`
	GuardVerdict      string             `json:"guard_verdict"`
	GuardConfidence   *float64           `json:"guard_confidence"`
	GuardReason       *string            `json:"guard_reason"`
	GuardRedLine      bool               `json:"guard_red_line"`
	GuardDegraded     bool               `json:"guard_degraded"`
	CreatedAt         string             `json:"created_at"`
	DecidedAt         *string            `json:"decided_at"`
	ExpiresAt         string             `json:"expires_at"`
}

// CompactionDTO is the canonical wire representation of one compactions row.
type CompactionDTO struct {
	ID               string `json:"id"`
	CoversThroughSeq int    `json:"covers_through_seq"`
	SummaryText      string `json:"summary_text"`
	FallbackUsed     bool   `json:"fallback_used"`
	ArchivedCount    int    `json:"archived_count"`
	TokensBefore     int    `json:"tokens_before"`
	TokensAfter      int    `json:"tokens_after"`
	CreatedAt        string `json:"created_at"`
}

// LiveTurnDTO is the canonical wire representation of an in-flight turn snapshot.
type LiveTurnDTO struct {
	TurnID           string   `json:"turn_id"`
	Step             int      `json:"step"`
	Reasoning        string   `json:"reasoning"`
	Content          string   `json:"content"`
	ActiveToolRunIDs []string `json:"active_tool_run_ids"`
	StartedAt        string   `json:"started_at"`
}

// ToMessageDTO converts a store.Message and its parts into a canonical MessageDTO.
func ToMessageDTO(m store.Message, parts []store.MessagePart) MessageDTO {
	outParts := make([]MessagePartDTO, 0, len(parts))
	for _, p := range parts {
		payload := json.RawMessage("null")
		if p.PayloadJSON != nil && json.Valid([]byte(*p.PayloadJSON)) {
			payload = json.RawMessage(*p.PayloadJSON)
		}
		outParts = append(outParts, MessagePartDTO{
			ID:       p.ID,
			Seq:      p.Seq,
			Kind:     string(p.Kind),
			TextBody: p.TextBody,
			Payload:  payload,
			BlobID:   p.BlobID,
		})
	}
	usage := json.RawMessage("null")
	if m.UsageJSON != nil && json.Valid([]byte(*m.UsageJSON)) {
		usage = json.RawMessage(*m.UsageJSON)
	}
	return MessageDTO{
		ID:              m.ID,
		Seq:             m.Seq,
		Role:            string(m.Role),
		CompactionState: string(m.CompactionState),
		Parts:           outParts,
		Usage:           usage,
		CreatedAt:       FormatTime(m.CreatedAt),
	}
}

// ToToolRunDTO converts a store.ToolRun into a canonical ToolRunDTO.
func ToToolRunDTO(r store.ToolRun) ToolRunDTO {
	args := json.RawMessage("{}")
	if r.ArgsJSON != "" && json.Valid([]byte(r.ArgsJSON)) {
		args = json.RawMessage(r.ArgsJSON)
	}
	var editAction *string
	if r.EditAction != nil {
		s := string(*r.EditAction)
		editAction = &s
	}
	undoable := r.ToolName == "edit_file" &&
		r.Status == store.ToolRunSucceeded &&
		r.UndoneAt == nil &&
		r.EditedPath != nil &&
		r.EditAction != nil
	return ToolRunDTO{
		ID:              r.ID,
		ToolCallID:      r.ToolCallID,
		MessageID:       r.MessageID,
		Source:          string(r.Source),
		ServerName:      r.ServerName,
		ToolName:        r.ToolName,
		Args:            args,
		GuardVerdict:    string(r.GuardVerdict),
		GuardConfidence: r.GuardConfidence,
		GuardReason:     r.GuardReason,
		GuardRedLine:    r.GuardRedLine,
		GuardDegraded:   r.GuardDegraded,
		Status:          string(r.Status),
		ExitCode:        r.ExitCode,
		ErrorCode:       r.ErrorCode,
		OutputInline:    r.OutputInline,
		OutputBlobID:    r.OutputBlobID,
		OutputBytes:     r.OutputBytes,
		EditedPath:      r.EditedPath,
		EditAction:      editAction,
		DiffUnified:     r.DiffUnified,
		BeforeBlobID:    r.BeforeBlobID,
		AfterBlobID:     r.AfterBlobID,
		Undoable:        undoable,
		UndoneAt:        FormatTimePtr(r.UndoneAt),
		CreatedAt:       FormatTime(r.CreatedAt),
		StartedAt:       FormatTimePtr(r.StartedAt),
		FinishedAt:      FormatTimePtr(r.FinishedAt),
	}
}

// IsHostApprovalReason reports whether a guard reason marks a Host Mode escalation
// (the tool_runs.guard_reason prefixes written by buildInitialToolRun).
func IsHostApprovalReason(reason *string) bool {
	if reason == nil {
		return false
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(*reason)), "[host")
}

// ToApprovalDTO converts a store.ApprovalView into a canonical ApprovalDTO.
func ToApprovalDTO(a store.ApprovalView) ApprovalDTO {
	dto := ApprovalDTO{
		ID:                a.ID,
		SessionID:         a.SessionID,
		ToolRunID:         a.ToolRunID,
		ToolName:          a.ToolName,
		ArgsPreview:       a.ArgsPreview,
		Decision:          string(a.Decision),
		CanApproveSession: a.CanApproveSession,
		PriorApprovals:    a.PriorApprovals,
		HostApproval:      IsHostApprovalReason(a.GuardReason),
		RiskSummary:       a.RiskSummary,
		GuardVerdict:      string(a.GuardVerdict),
		GuardConfidence:   a.GuardConfidence,
		GuardReason:       a.GuardReason,
		GuardRedLine:      a.GuardRedLine,
		GuardDegraded:     a.GuardDegraded,
		CreatedAt:         FormatTime(a.CreatedAt),
		DecidedAt:         FormatTimePtr(a.DecidedAt),
		ExpiresAt:         FormatTime(a.ExpiresAt),
	}
	if len(a.ApprovalScopes) > 0 {
		scopes := make([]ApprovalScopeDTO, 0, len(a.ApprovalScopes))
		for _, s := range a.ApprovalScopes {
			scopes = append(scopes, ApprovalScopeDTO{Level: s.Level, Pattern: s.Pattern})
		}
		dto.ApprovalScopes = scopes
	}
	return dto
}

// ToCompactionDTO converts a store.Compaction into a canonical CompactionDTO.
func ToCompactionDTO(c store.Compaction) CompactionDTO {
	return CompactionDTO{
		ID:               c.ID,
		CoversThroughSeq: c.CoversThroughSeq,
		SummaryText:      c.SummaryText,
		FallbackUsed:     c.FallbackUsed,
		ArchivedCount:    c.ArchivedCount,
		TokensBefore:     c.TokensBefore,
		TokensAfter:      c.TokensAfter,
		CreatedAt:        FormatTime(c.CreatedAt),
	}
}

// PlanItemDTO is the canonical wire representation of one plan item.
type PlanItemDTO struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Status string `json:"status"`
	Note   string `json:"note,omitempty"`
}

// PlanDTO is the canonical wire representation of session_plans.
type PlanDTO struct {
	SessionID string        `json:"session_id"`
	Title     string        `json:"title"`
	Items     []PlanItemDTO `json:"items"`
	UpdatedAt string        `json:"updated_at"`
}

// QuestionDTO is the canonical wire representation of one user_questions row.
type QuestionDTO struct {
	ID            string   `json:"id"`
	SessionID     string   `json:"session_id"`
	ToolRunID     string   `json:"tool_run_id"`
	Question      string   `json:"question"`
	Options       []string `json:"options"`
	AllowFreeform bool     `json:"allow_freeform"`
	Status        string   `json:"status"`
	Answer        *string  `json:"answer"`
	SelectedOpt   *string  `json:"selected_option"`
	CreatedAt     string   `json:"created_at"`
	AnsweredAt    *string  `json:"answered_at"`
	ExpiresAt     string   `json:"expires_at"`
}

// ToPlanDTO converts an optional store.SessionPlan into a wire PlanDTO.
func ToPlanDTO(p *store.SessionPlan) *PlanDTO {
	if p == nil {
		return nil
	}
	items := make([]PlanItemDTO, 0, len(p.Items))
	for _, it := range p.Items {
		items = append(items, PlanItemDTO{
			ID:     it.ID,
			Title:  it.Title,
			Status: string(it.Status),
			Note:   it.Note,
		})
	}
	return &PlanDTO{
		SessionID: p.SessionID,
		Title:     p.Title,
		Items:     items,
		UpdatedAt: FormatTime(p.UpdatedAt),
	}
}

// ToQuestionDTO converts a store.UserQuestion into a canonical QuestionDTO.
func ToQuestionDTO(q store.UserQuestion) QuestionDTO {
	opts := q.Options
	if opts == nil {
		opts = []string{}
	}
	return QuestionDTO{
		ID:            q.ID,
		SessionID:     q.SessionID,
		ToolRunID:     q.ToolRunID,
		Question:      q.Question,
		Options:       opts,
		AllowFreeform: q.AllowFreeform,
		Status:        string(q.Status),
		Answer:        q.AnswerText,
		SelectedOpt:   q.SelectedOpt,
		CreatedAt:     FormatTime(q.CreatedAt),
		AnsweredAt:    FormatTimePtr(q.AnsweredAt),
		ExpiresAt:     FormatTime(q.ExpiresAt),
	}
}

// ToLiveTurnDTO converts an optional LiveTurnSnapshot into a wire LiveTurnDTO.
func ToLiveTurnDTO(lt *LiveTurnSnapshot) *LiveTurnDTO {
	if lt == nil {
		return nil
	}
	activeIDs := lt.ActiveToolRunIDs
	if activeIDs == nil {
		activeIDs = []string{}
	}
	return &LiveTurnDTO{
		TurnID:           lt.TurnID,
		Step:             lt.Step,
		Reasoning:        lt.Reasoning,
		Content:          lt.Content,
		ActiveToolRunIDs: activeIDs,
		StartedAt:        FormatTime(lt.StartedAt),
	}
}

// AgentAttemptDTO is the wire representation of one archived entry in agent_runs.attempts_json.
type AgentAttemptDTO struct {
	Attempt       int    `json:"attempt"`
	Status        string `json:"status"`
	FailureClass  string `json:"failure_class,omitempty"`
	ErrorText     string `json:"error_text,omitempty"`
	OutputSummary string `json:"output_summary,omitempty"`
	OutputBlobID  string `json:"output_blob_id,omitempty"`
	StepsUsed     int    `json:"steps_used"`
	TokensInput   int    `json:"tokens_input"`
	TokensOutput  int    `json:"tokens_output"`
	FinishedAtMS  int64  `json:"finished_at_ms"`
}

// AgentRunDTO is the canonical wire representation of one agent_runs row.
type AgentRunDTO struct {
	ID             string            `json:"id"`
	ChildSessionID string            `json:"child_session_id,omitempty"`
	ParentRunID    *string           `json:"parent_run_id,omitempty"`
	GroupID        string            `json:"group_id"`
	NodeKey        string            `json:"node_key"`
	Role           string            `json:"role"`
	Goal           string            `json:"goal"`
	Depth          int               `json:"depth"`
	Status         string            `json:"status"`
	FailureClass   string            `json:"failure_class,omitempty"`
	Attempt        int               `json:"attempt"`
	MaxAttempts    int               `json:"max_attempts"`
	AttemptsCount  int               `json:"attempts_count,omitempty"`
	Attempts       []AgentAttemptDTO `json:"attempts,omitempty"`
	WorkspaceMode  string            `json:"workspace_mode"`
	HasWorktree    bool              `json:"has_worktree"`
	OutputSummary  *string           `json:"output_summary"`
	OutputBlobID   *string           `json:"output_blob_id"`
	ErrorText      *string           `json:"error_text"`
	StepsUsed      int               `json:"steps_used"`
	TokensInput    int               `json:"tokens_input"`
	TokensOutput   int               `json:"tokens_output"`
	CreatedAt      string            `json:"created_at"`
	StartedAt      *string           `json:"started_at"`
	FinishedAt     *string           `json:"finished_at"`
}

// SubagentDiffDTO describes uncommitted changes produced inside an isolated subagent worktree.
type SubagentDiffDTO struct {
	SubagentID  string   `json:"subagent_id"`
	Created     []string `json:"created"`
	Modified    []string `json:"modified"`
	Deleted     []string `json:"deleted"`
	DiffUnified string   `json:"diff_unified"`
}

// SubagentRetryDTO is the wire representation returned by POST /v1/agent/subagents/{id}/retry-branch.
type SubagentRetryDTO = tools.DelegateTaskResult

// SubagentMergeDTO lists the files applied when merging an isolated worktree back into parent.
type SubagentMergeDTO struct {
	Created  []string `json:"created"`
	Modified []string `json:"modified"`
	Deleted  []string `json:"deleted"`
}

// AgentEdgeDTO is the canonical wire representation of one agent_edges row.
type AgentEdgeDTO struct {
	ID        string `json:"id"`
	FromRunID string `json:"from_run_id"`
	ToRunID   string `json:"to_run_id"`
	EdgeKind  string `json:"edge_kind"`
}

// ToAgentRunDTO converts a store.AgentRun into an AgentRunDTO.
func ToAgentRunDTO(r store.AgentRun) AgentRunDTO {
	attempts := parseArchivedAttempts(r.AttemptsJSON)
	return AgentRunDTO{
		ID:             r.ID,
		ChildSessionID: r.ChildSessionID,
		ParentRunID:    r.ParentRunID,
		GroupID:        r.GroupID,
		NodeKey:        r.NodeKey,
		Role:           string(r.Role),
		Goal:           r.Goal,
		Depth:          r.Depth,
		Status:         string(r.Status),
		FailureClass:   string(r.FailureClass),
		Attempt:        max(r.Attempt, 1),
		MaxAttempts:    max(r.MaxAttempts, 1),
		AttemptsCount:  len(attempts),
		Attempts:       attempts,
		WorkspaceMode:  r.WorkspaceMode,
		HasWorktree:    r.WorktreePath != "",
		OutputSummary:  r.OutputSummary,
		OutputBlobID:   r.OutputBlobID,
		ErrorText:      r.ErrorText,
		StepsUsed:      r.StepsUsed,
		TokensInput:    r.TokensInput,
		TokensOutput:   r.TokensOutput,
		CreatedAt:      FormatTime(r.CreatedAt),
		StartedAt:      FormatTimePtr(r.StartedAt),
		FinishedAt:     FormatTimePtr(r.FinishedAt),
	}
}

func parseArchivedAttempts(attemptsJSON string) []AgentAttemptDTO {
	trimmed := strings.TrimSpace(attemptsJSON)
	if trimmed == "" || trimmed == "[]" {
		return nil
	}
	var items []AgentAttemptDTO
	if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
		return nil
	}
	if len(items) == 0 {
		return nil
	}
	return items
}

// ToAgentEdgeDTO converts a store.AgentEdge into an AgentEdgeDTO.
func ToAgentEdgeDTO(e store.AgentEdge) AgentEdgeDTO {
	return AgentEdgeDTO{
		ID:        e.ID,
		FromRunID: e.FromRunID,
		ToRunID:   e.ToRunID,
		EdgeKind:  e.EdgeKind,
	}
}

// ProcessDTO is the canonical wire representation of one session-scoped background process.
type ProcessDTO struct {
	ID               string  `json:"id"`
	SessionID        string  `json:"session_id"`
	Command          string  `json:"command"`
	Label            string  `json:"label,omitempty"`
	PID              int     `json:"pid"`
	Running          bool    `json:"running"`
	ExitCode         *int    `json:"exit_code,omitempty"`
	ErrorCode        string  `json:"error_code,omitempty"`
	StartedAt        string  `json:"started_at"`
	FinishedAt       *string `json:"finished_at,omitempty"`
	TotalOutputBytes int64   `json:"total_output_bytes"`
	Truncated        bool    `json:"truncated"`
}

// ProcessOutputDTO returns a byte-offset slice from a background process output ring buffer.
type ProcessOutputDTO struct {
	Process    ProcessDTO `json:"process"`
	Output     string     `json:"output"`
	Offset     int64      `json:"offset"`
	NextOffset int64      `json:"next_offset"`
	Truncated  bool       `json:"truncated"`
}

// ToProcessDTO converts a sandbox.BackgroundProcessInfo into a wire ProcessDTO.
func ToProcessDTO(p sandbox.BackgroundProcessInfo) ProcessDTO {
	return ProcessDTO{
		ID:               p.ID,
		SessionID:        p.SessionID,
		Command:          p.Command,
		Label:            p.Label,
		PID:              p.PID,
		Running:          p.Running,
		ExitCode:         p.ExitCode,
		ErrorCode:        p.ErrorCode,
		StartedAt:        FormatTime(p.StartedAt),
		FinishedAt:       FormatTimePtr(p.FinishedAt),
		TotalOutputBytes: p.TotalOutputBytes,
		Truncated:        p.Truncated,
	}
}

// ToProcessOutputDTO converts a sandbox.BackgroundReadResult into a wire ProcessOutputDTO.
func ToProcessOutputDTO(r sandbox.BackgroundReadResult) ProcessOutputDTO {
	return ProcessOutputDTO{
		Process:    ToProcessDTO(r.Info),
		Output:     r.Output,
		Offset:     r.Offset,
		NextOffset: r.NextOffset,
		Truncated:  r.Truncated,
	}
}

// ArtifactDTO is the wire representation of one persistent session_artifacts row.
type ArtifactDTO struct {
	ID              string  `json:"id"`
	SessionID       string  `json:"session_id"`
	RelPath         string  `json:"rel_path"`
	Ref             string  `json:"ref"`
	Title           string  `json:"title"`
	Kind            string  `json:"kind"`
	MIME            string  `json:"mime"`
	SizeBytes       int64   `json:"size_bytes"`
	SHA256          string  `json:"sha256"`
	Version         int     `json:"version"`
	HasDiff         bool    `json:"has_diff"`
	OriginTurnID    *string `json:"origin_turn_id,omitempty"`
	OriginMsgID     *string `json:"origin_msg_id,omitempty"`
	OriginToolRunID *string `json:"origin_tool_run_id,omitempty"`
	CreatedAt       string  `json:"created_at"`
	UpdatedAt       string  `json:"updated_at"`
}

// ScratchFileDTO is the stateless wire representation of one file in scratch/<id>/work/.
type ScratchFileDTO struct {
	RelPath   string `json:"rel_path"`
	Ref       string `json:"ref"`
	Title     string `json:"title"`
	Kind      string `json:"kind"`
	MIME      string `json:"mime"`
	SizeBytes int64  `json:"size_bytes"`
	UpdatedAt string `json:"updated_at"`
}

// ToArtifactDTO converts a store.SessionArtifact row into its wire ArtifactDTO.
func ToArtifactDTO(a store.SessionArtifact) ArtifactDTO {
	return ArtifactDTO{
		ID:              a.ID,
		SessionID:       a.SessionID,
		RelPath:         a.RelPath,
		Ref:             "@artifacts/" + a.RelPath,
		Title:           a.Title,
		Kind:            string(a.Kind),
		MIME:            a.MIME,
		SizeBytes:       a.SizeBytes,
		SHA256:          a.SHA256,
		Version:         a.Version,
		HasDiff:         a.PrevBlobID != nil && *a.PrevBlobID != "",
		OriginTurnID:    a.OriginTurnID,
		OriginMsgID:     a.OriginMsgID,
		OriginToolRunID: a.OriginToolRunID,
		CreatedAt:       FormatTime(a.CreatedAt),
		UpdatedAt:       FormatTime(a.UpdatedAt),
	}
}
