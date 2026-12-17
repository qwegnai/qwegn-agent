package loop

import (
	"encoding/json"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/store"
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

// ApprovalDTO is the canonical wire representation of one approvals row joined with tool_runs.
type ApprovalDTO struct {
	ID                string   `json:"id"`
	SessionID         string   `json:"session_id"`
	ToolRunID         string   `json:"tool_run_id"`
	ToolName          string   `json:"tool_name"`
	ArgsPreview       string   `json:"args_preview"`
	Decision          string   `json:"decision"`
	CanApproveSession bool     `json:"can_approve_session"`
	RiskSummary       string   `json:"risk_summary"`
	GuardVerdict      string   `json:"guard_verdict"`
	GuardConfidence   *float64 `json:"guard_confidence"`
	GuardReason       *string  `json:"guard_reason"`
	GuardRedLine      bool     `json:"guard_red_line"`
	GuardDegraded     bool     `json:"guard_degraded"`
	CreatedAt         string   `json:"created_at"`
	DecidedAt         *string  `json:"decided_at"`
	ExpiresAt         string   `json:"expires_at"`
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

// ToApprovalDTO converts a store.ApprovalView into a canonical ApprovalDTO.
func ToApprovalDTO(a store.ApprovalView) ApprovalDTO {
	return ApprovalDTO{
		ID:                a.ID,
		SessionID:         a.SessionID,
		ToolRunID:         a.ToolRunID,
		ToolName:          a.ToolName,
		ArgsPreview:       a.ArgsPreview,
		Decision:          string(a.Decision),
		CanApproveSession: a.CanApproveSession,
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
