package server

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

type startTurnRequest struct {
	Content           string                 `json:"content"`
	Attachments       []loop.AttachmentInput `json:"attachments"`
	ContextRefs       []loop.ContextRef      `json:"context_refs"`
	IdempotencyKey    string                 `json:"idempotency_key"`
	Temperature       *float64               `json:"temperature,omitempty"`
	TopP              *float64               `json:"top_p,omitempty"`
	TopK              *int                   `json:"top_k,omitempty"`
	RepetitionPenalty *float64               `json:"repetition_penalty,omitempty"`
	ReasoningEffort   string                 `json:"reasoning_effort,omitempty"`
}

func parseTurnSamplingRequest(req startTurnRequest) (*loop.SamplingParams, error) {
	if err := validateSamplingRange(req.Temperature, req.TopP, req.TopK, req.RepetitionPenalty, ""); err != nil {
		return nil, err
	}
	if req.ReasoningEffort != "" {
		switch req.ReasoningEffort {
		case "inherit", "auto", "off", "low", "medium", "high", "xhigh":
		default:
			return nil, fmt.Errorf("invalid reasoning_effort %q", req.ReasoningEffort)
		}
	}
	if req.Temperature == nil && req.TopP == nil && req.TopK == nil && req.RepetitionPenalty == nil && req.ReasoningEffort == "" {
		return nil, nil
	}
	return &loop.SamplingParams{
		Temperature:       req.Temperature,
		TopP:              req.TopP,
		TopK:              req.TopK,
		RepetitionPenalty: req.RepetitionPenalty,
		ReasoningEffort:   req.ReasoningEffort,
	}, nil
}

func (s *Server) writeStartTurnError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeAPIError(w, r, http.StatusNotFound, "not_found_error", "SESSION_NOT_FOUND", "Session not found.", nil)
	case errors.Is(err, loop.ErrInvalidTurnInput):
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", err.Error(), nil)
	case errors.Is(err, loop.ErrSessionArchived):
		writeAPIError(w, r, http.StatusConflict, "conflict_error", "SESSION_ARCHIVED", "Session is archived. Unarchive it to continue.", nil)
	case errors.Is(err, loop.ErrSessionBusy):
		writeAPIError(w, r, http.StatusConflict, "conflict_error", "SESSION_BUSY", "Session already has an active turn.", nil)
	case errors.Is(err, loop.ErrIdempotencyConflict):
		writeAPIError(w, r, http.StatusConflict, "conflict_error", "IDEMPOTENCY_CONFLICT", "idempotency_key reused with different payload.", nil)
	default:
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "TURN_START_ERROR", "Failed to start turn.", nil)
	}
}

func (s *Server) handleStartTurn(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req startTurnRequest
	if !decodeStrictJSON(w, r, largeMaxBodyBytes, false, &req) {
		return
	}
	turnSampling, err := parseTurnSamplingRequest(req)
	if err != nil {
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", err.Error(), nil)
		return
	}

	info, err := s.loop.StartTurn(r.Context(), id, loop.TurnRequest{
		Content:        req.Content,
		Attachments:    req.Attachments,
		ContextRefs:    req.ContextRefs,
		IdempotencyKey: req.IdempotencyKey,
		Sampling:       turnSampling,
	})
	if err != nil {
		s.writeStartTurnError(w, r, err)
		return
	}

	resp := map[string]any{
		"session_id":   info.SessionID,
		"turn_id":      info.TurnID,
		"user_message": loop.ToMessageDTO(info.UserMessage, info.UserParts),
		"status":       "running",
		"snapshot_seq": info.SnapshotSeq,
	}
	if info.SessionTitle != "" {
		resp["session_title"] = info.SessionTitle
	}
	writeJSON(w, http.StatusAccepted, resp)
}

func (s *Server) handleContinueSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		ExtraSteps int `json:"extra_steps"`
	}
	if !decodeStrictJSON(w, r, controlMaxBodyBytes, true, &req) {
		return
	}

	info, err := s.loop.ContinuePaused(r.Context(), id, req.ExtraSteps)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "SESSION_NOT_FOUND", "Session not found.", nil)
		case errors.Is(err, loop.ErrSessionNotPaused):
			writeAPIError(w, r, http.StatusConflict, "conflict_error", "SESSION_NOT_PAUSED", "Session is not in paused state.", nil)
		case errors.Is(err, loop.ErrSessionArchived):
			writeAPIError(w, r, http.StatusConflict, "conflict_error", "SESSION_ARCHIVED", "Session is archived. Unarchive it to continue.", nil)
		case errors.Is(err, loop.ErrSessionBusy):
			writeAPIError(w, r, http.StatusConflict, "conflict_error", "SESSION_BUSY", "Session already has an active turn.", nil)
		default:
			writeAPIError(w, r, http.StatusInternalServerError, "server_error", "TURN_START_ERROR", "Failed to continue session.", nil)
		}
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"session_id":   info.SessionID,
		"turn_id":      info.TurnID,
		"status":       "running",
		"snapshot_seq": info.SnapshotSeq,
	})
}

func (s *Server) handleStopSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct{}
	if !decodeStrictJSON(w, r, controlMaxBodyBytes, true, &req) {
		return
	}
	stopped, err := s.loop.StopSession(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "SESSION_NOT_FOUND", "Session not found.", nil)
			return
		}
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STOP_ERROR", "Failed to stop session.", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"session_id": id,
		"stopped":    stopped,
		"status":     "idle",
	})
}

func (s *Server) handleCompactSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		KeepTailCount int `json:"keep_tail_count"`
	}
	if !decodeStrictJSON(w, r, controlMaxBodyBytes, true, &req) {
		return
	}
	comp, noop, err := s.loop.CompactNow(r.Context(), id, req.KeepTailCount)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "SESSION_NOT_FOUND", "Session not found.", nil)
		case errors.Is(err, loop.ErrSessionBusy):
			writeAPIError(w, r, http.StatusConflict, "conflict_error", "SESSION_BUSY", "Cannot compact while session is running.", nil)
		case errors.Is(err, loop.ErrSessionArchived):
			writeAPIError(w, r, http.StatusConflict, "conflict_error", "SESSION_ARCHIVED", "Cannot compact an archived session.", nil)
		default:
			writeAPIError(w, r, http.StatusInternalServerError, "server_error", "COMPACT_ERROR", "Failed to compact session.", nil)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"compaction":           loop.ToCompactionDTO(comp),
		"prompt_tokens_before": comp.TokensBefore,
		"prompt_tokens_after":  comp.TokensAfter,
		"fallback_used":        comp.FallbackUsed,
		"archived_count":       comp.ArchivedCount,
		"noop":                 noop,
	})
}

type resolveApprovalBody struct {
	Decision string `json:"decision"`
	Scope    string `json:"scope"`
	Persist  string `json:"persist"`
}

func parseResolveApprovalBody(req resolveApprovalBody) (store.ApprovalStatus, string) {
	var status store.ApprovalStatus
	switch req.Decision {
	case "approve_once":
		status = store.ApprovalApprovedOnce
	case "approve_session":
		status = store.ApprovalApprovedSession
	case "deny":
		status = store.ApprovalDenied
	default:
		return "", "decision must be approve_once, approve_session, or deny."
	}
	if req.Scope != "" && req.Scope != store.ScopeExact && req.Scope != store.ScopeSubcommand {
		return "", "scope must be exact or subcommand."
	}
	if req.Persist != "" && req.Persist != store.PersistSession && req.Persist != store.PersistWorkspace {
		return "", "persist must be session or workspace."
	}
	return status, ""
}

func (s *Server) handleResolveApproval(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req resolveApprovalBody
	if !decodeStrictJSON(w, r, controlMaxBodyBytes, false, &req) {
		return
	}
	status, msg := parseResolveApprovalBody(req)
	if msg != "" {
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", msg, nil)
		return
	}

	resolved, err := s.loop.ResolveApproval(r.Context(), id, status, req.Scope, req.Persist)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "APPROVAL_NOT_FOUND", "Approval not found.", nil)
		case errors.Is(err, loop.ErrApproveSessionNotAllowed):
			writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", "approve_session is not permitted for this tool call.", nil)
		case errors.Is(err, loop.ErrInvalidTurnInput):
			writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", err.Error(), nil)
		case errors.Is(err, loop.ErrApprovalExpired), errors.Is(err, store.ErrApprovalExpired):
			writeAPIError(w, r, http.StatusConflict, "conflict_error", "APPROVAL_EXPIRED", "Approval has expired.", nil)
		case errors.Is(err, store.ErrApprovalAlreadyResolved):
			writeAPIError(w, r, http.StatusConflict, "conflict_error", "APPROVAL_ALREADY_RESOLVED", "Approval was already resolved.", nil)
		default:
			writeAPIError(w, r, http.StatusInternalServerError, "server_error", "APPROVAL_ERROR", "Failed to resolve approval.", nil)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"approval": loop.ToApprovalDTO(resolved),
	})
}

func (s *Server) handleAnswerQuestion(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Answer         string `json:"answer"`
		SelectedOption string `json:"selected_option"`
	}
	if !decodeStrictJSON(w, r, controlMaxBodyBytes, false, &req) {
		return
	}

	resolved, err := s.loop.AnswerQuestion(r.Context(), id, req.Answer, req.SelectedOption)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "QUESTION_NOT_FOUND", "Question not found.", nil)
		case errors.Is(err, loop.ErrInvalidQuestionAnswer):
			writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", err.Error(), nil)
		case errors.Is(err, loop.ErrQuestionExpired), errors.Is(err, store.ErrQuestionExpired):
			writeAPIError(w, r, http.StatusConflict, "conflict_error", "QUESTION_EXPIRED", "Question has expired.", nil)
		case errors.Is(err, loop.ErrQuestionAlreadyAnswered), errors.Is(err, store.ErrQuestionAlreadyAnswered):
			writeAPIError(w, r, http.StatusConflict, "conflict_error", "QUESTION_ALREADY_RESOLVED", "Question was already answered or cancelled.", nil)
		default:
			writeAPIError(w, r, http.StatusInternalServerError, "server_error", "QUESTION_ERROR", "Failed to answer question.", nil)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"question": loop.ToQuestionDTO(resolved),
	})
}

func (s *Server) handleStopSubagent(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct{}
	if !decodeStrictJSON(w, r, controlMaxBodyBytes, true, &req) {
		return
	}
	run, err := s.loop.StopSubagent(r.Context(), id)
	if err != nil {
		if errors.Is(err, loop.ErrSubagentNotFound) || errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "SUBAGENT_NOT_FOUND", "Subagent run not found.", nil)
			return
		}
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "SUBAGENT_STOP_ERROR", "Failed to stop subagent.", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"subagent": loop.ToAgentRunDTO(run),
	})
}

func (s *Server) handleRetrySubagentBranch(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct{}
	if !decodeStrictJSON(w, r, controlMaxBodyBytes, true, &req) {
		return
	}
	res, err := s.loop.RetrySubagentBranch(r.Context(), id)
	if err != nil {
		switch {
		case errors.Is(err, loop.ErrSubagentNotFound), errors.Is(err, store.ErrNotFound):
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "SUBAGENT_NOT_FOUND", "Subagent run not found.", nil)
		case errors.Is(err, loop.ErrSessionBusy):
			writeAPIError(w, r, http.StatusConflict, "conflict_error", "SESSION_BUSY", "Session or subagent group is currently busy.", nil)
		case strings.Contains(err.Error(), "WORKTREE_MISSING"):
			writeAPIError(w, r, http.StatusConflict, "conflict_error", "WORKTREE_MISSING", err.Error(), nil)
		case strings.Contains(err.Error(), "delegate_task:"):
			writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "RETRY_BRANCH_INVALID", err.Error(), nil)
		default:
			writeAPIError(w, r, http.StatusInternalServerError, "server_error", "SUBAGENT_RETRY_ERROR", "Failed to retry subagent branch.", nil)
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"result": res,
	})
}

func (s *Server) handleListProcesses(w http.ResponseWriter, r *http.Request) {
	sessID := r.PathValue("id")
	if _, err := s.store.GetSession(r.Context(), sessID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "SESSION_NOT_FOUND", "Session not found.", nil)
			return
		}
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to verify session.", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"processes": s.loop.ListSessionProcesses(sessID),
	})
}

func (s *Server) handleReadProcessOutput(w http.ResponseWriter, r *http.Request) {
	sessID := r.PathValue("id")
	procID := r.PathValue("procId")
	q := r.URL.Query()
	offset := int64(0)
	if rawOff := strings.TrimSpace(q.Get("offset")); rawOff != "" {
		v, err := strconv.ParseInt(rawOff, 10, 64)
		if err != nil || v < 0 {
			writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", "offset must be a non-negative integer.", nil)
			return
		}
		offset = v
	}
	maxBytes := 16384
	if rawMax := strings.TrimSpace(q.Get("max_bytes")); rawMax != "" {
		v, err := strconv.Atoi(rawMax)
		if err != nil || v < 1 || v > 65536 {
			writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", "max_bytes must be between 1 and 65536.", nil)
			return
		}
		maxBytes = v
	}
	out, err := s.loop.ReadSessionProcessOutput(sessID, procID, offset, maxBytes)
	if err != nil {
		if errors.Is(err, loop.ErrProcessNotFound) {
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "PROCESS_NOT_FOUND", "Background process not found.", nil)
			return
		}
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "PROCESS_READ_ERROR", "Failed to read process output.", nil)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleKillProcess(w http.ResponseWriter, r *http.Request) {
	sessID := r.PathValue("id")
	procID := r.PathValue("procId")
	var req struct{}
	if !decodeStrictJSON(w, r, controlMaxBodyBytes, true, &req) {
		return
	}
	proc, err := s.loop.KillSessionProcess(r.Context(), sessID, procID)
	if err != nil {
		if errors.Is(err, loop.ErrProcessNotFound) {
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "PROCESS_NOT_FOUND", "Background process not found.", nil)
			return
		}
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "PROCESS_KILL_ERROR", "Failed to kill background process.", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"process": proc,
	})
}

func (s *Server) handleSubagentDiff(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	diff, err := s.loop.SubagentDiff(r.Context(), id)
	if err != nil {
		if errors.Is(err, loop.ErrSubagentNotFound) || errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "SUBAGENT_NOT_FOUND", "Subagent run not found.", nil)
			return
		}
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "SUBAGENT_DIFF_ERROR", "Failed to compute subagent diff.", nil)
		return
	}
	writeJSON(w, http.StatusOK, diff)
}

func (s *Server) handleMergeSubagent(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Force bool `json:"force"`
	}
	if !decodeStrictJSON(w, r, controlMaxBodyBytes, true, &req) {
		return
	}
	run, merged, err := s.loop.MergeSubagent(r.Context(), id, req.Force)
	if err != nil {
		writeSubagentWorktreeError(w, r, err, "Failed to merge subagent worktree.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"subagent": loop.ToAgentRunDTO(run),
		"merged":   merged,
	})
}

func (s *Server) handleDiscardSubagent(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct{}
	if !decodeStrictJSON(w, r, controlMaxBodyBytes, true, &req) {
		return
	}
	run, err := s.loop.DiscardSubagent(r.Context(), id)
	if err != nil {
		writeSubagentWorktreeError(w, r, err, "Failed to discard subagent worktree.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"subagent": loop.ToAgentRunDTO(run),
	})
}

func writeSubagentWorktreeError(w http.ResponseWriter, r *http.Request, err error, fallbackMsg string) {
	var conflictErr *loop.WorktreeConflictError
	switch {
	case errors.Is(err, loop.ErrSubagentNotFound), errors.Is(err, store.ErrNotFound):
		writeAPIError(w, r, http.StatusNotFound, "not_found_error", "SUBAGENT_NOT_FOUND", "Subagent run not found.", nil)
	case errors.Is(err, loop.ErrSessionBusy):
		writeAPIError(w, r, http.StatusConflict, "conflict_error", "SESSION_BUSY", "Subagent is still running.", nil)
	case errors.Is(err, loop.ErrNoWorktree):
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "NO_WORKTREE", "Subagent has no isolated worktree.", nil)
	case errors.As(err, &conflictErr):
		writeAPIError(w, r, http.StatusConflict, "conflict_error", "WORKTREE_CONFLICT", conflictErr.Error(), map[string]any{
			"conflicts": conflictErr.Conflicts,
		})
	default:
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "SUBAGENT_WORKTREE_ERROR", fallbackMsg, nil)
	}
}

func (s *Server) handleUndoToolRun(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Force bool `json:"force"`
	}
	if !decodeStrictJSON(w, r, controlMaxBodyBytes, true, &req) {
		return
	}

	res, err := s.loop.UndoToolRun(r.Context(), id, req.Force)
	if err != nil {
		writeUndoError(w, r, err, "TOOL_RUN_NOT_FOUND", "Tool run not found.", "Failed to undo tool run.")
		return
	}

	var restoredBlob *string
	if res.RestoredBlobID != "" {
		b := res.RestoredBlobID
		restoredBlob = &b
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tool_run_id":      res.ToolRunID,
		"rel_path":         res.RelPath,
		"edit_action":      string(res.EditAction),
		"restored_blob_id": restoredBlob,
		"undone_at":        loop.FormatTime(res.UndoneAt),
		"forced":           res.Forced,
	})
}

func (s *Server) handleUndoLastTurn(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Force bool `json:"force"`
	}
	if !decodeStrictJSON(w, r, controlMaxBodyBytes, true, &req) {
		return
	}

	res, err := s.loop.UndoLastTurn(r.Context(), id, req.Force)
	if err != nil {
		writeUndoError(w, r, err, "SESSION_NOT_FOUND", "Session not found.", "Failed to undo last turn.")
		return
	}
	s.triggerAsyncBlobGC()
	writeJSON(w, http.StatusOK, map[string]any{
		"undone":                 true,
		"removed_messages":       res.RemovedMessages,
		"undone_user_message_id": res.UndoneUserMessageID,
		"restored_prompt":        res.RestoredPrompt,
		"restored_context_refs":  res.RestoredContextRefs,
		"reverted_files":         res.RevertedFiles,
	})
}

func writeUndoError(w http.ResponseWriter, r *http.Request, err error, notFoundCode, notFoundMsg, fallbackMsg string) {
	if drift, ok := errors.AsType[*loop.UndoDriftError](err); ok {
		var actual any
		if drift.ActualSHA256 != "" {
			actual = drift.ActualSHA256
		}
		writeAPIError(w, r, http.StatusConflict, "conflict_error", "UNDO_DRIFT_CONFLICT",
			"Workspace file changed since edit; retry with force=true to overwrite.",
			map[string]any{
				"rel_path":        drift.RelPath,
				"expected_sha256": drift.ExpectedSHA256,
				"actual_sha256":   actual,
			},
		)
		return
	}
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeAPIError(w, r, http.StatusNotFound, "not_found_error", notFoundCode, notFoundMsg, nil)
	case errors.Is(err, loop.ErrSessionBusy):
		writeAPIError(w, r, http.StatusConflict, "conflict_error", "SESSION_BUSY", "Cannot undo while session has an active run.", nil)
	case errors.Is(err, loop.ErrUndoUnsupported):
		writeAPIError(w, r, http.StatusConflict, "conflict_error", "UNDO_UNSUPPORTED", err.Error(), nil)
	default:
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "UNDO_ERROR", fallbackMsg, nil)
	}
}

func (s *Server) handleGetBlob(w http.ResponseWriter, r *http.Request) {
	sha := r.PathValue("sha256")
	if !isLowerHex64(sha) {
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", "Invalid blob sha256 digest.", nil)
		return
	}

	q := r.URL.Query()
	download := q.Get("download") == "1" || strings.EqualFold(q.Get("download"), "true")
	offset, limit, err := parseBlobRangeParams(q, download)
	if err != nil {
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", err.Error(), nil)
		return
	}

	blob, data, err := s.store.GetBlobRange(r.Context(), sha, offset, limit)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "BLOB_NOT_FOUND", "Blob not found.", nil)
			return
		}
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to read blob.", nil)
		return
	}

	hasMore := !download && (offset+int64(len(data)) < blob.Bytes)
	baseMIME, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(blob.MIME)), ";")
	disp := "inline"
	if download || !isSafeInlineBlobMIME(baseMIME) {
		disp = fmt.Sprintf(`attachment; filename="%s"`, sanitizeDownloadFilename(blob.Name, sha))
	}

	w.Header().Set("Content-Type", blob.MIME)
	w.Header().Set("Content-Disposition", disp)
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	w.Header().Set("X-Blob-Total-Bytes", strconv.FormatInt(blob.Bytes, 10))
	w.Header().Set("X-Blob-Has-More", strconv.FormatBool(hasMore))
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	//nolint:gosec // G705: blob bytes served with CSP sandbox, nosniff, and forced attachment for non-allowlisted MIME types.
	_, _ = w.Write(data)
}

func parseBlobRangeParams(q map[string][]string, download bool) (offset, limit int64, err error) {
	if download {
		return 0, maxBlobDownloadLimit, nil
	}
	offset = 0
	limit = defaultBlobSliceLimit
	if vals := q["offset"]; len(vals) > 0 && strings.TrimSpace(vals[0]) != "" {
		v, pErr := strconv.ParseInt(strings.TrimSpace(vals[0]), 10, 64)
		if pErr != nil || v < 0 {
			return 0, 0, errors.New("invalid blob offset")
		}
		offset = v
	}
	if vals := q["limit"]; len(vals) > 0 && strings.TrimSpace(vals[0]) != "" {
		v, pErr := strconv.ParseInt(strings.TrimSpace(vals[0]), 10, 64)
		if pErr != nil || v < 1 || v > maxBlobSliceLimit {
			return 0, 0, errors.New("invalid blob limit (1..1048576)")
		}
		limit = v
	}
	return offset, limit, nil
}

func (s *Server) fetchContextBudget(ctx context.Context) int {
	if s.engine == nil {
		return 32768
	}
	probeCtx, cancel := context.WithTimeout(ctx, healthProbeTimeout)
	defer cancel()
	info, err := s.engine.Info(probeCtx)
	if err != nil || info.ContextBudget <= 0 {
		return 32768
	}
	return info.ContextBudget
}

func (s *Server) fetchVaultRoots(ctx context.Context) []string {
	roots := make([]string, 0, 4)
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		ws := filepath.Join(home, ".qwg", "workspaces")
		if canon, err := filepath.EvalSymlinks(ws); err == nil {
			roots = append(roots, filepath.Clean(canon))
		} else {
			roots = append(roots, filepath.Clean(ws))
		}
	}
	if s.engine == nil {
		return roots
	}
	probeCtx, cancel := context.WithTimeout(ctx, healthProbeTimeout)
	defer cancel()
	cfg, err := s.engine.EngineSettings(probeCtx)
	if err != nil {
		return roots
	}
	for _, raw := range cfg.AllowedWorkspaceRoots {
		if resolved := canonicalizeVaultRoot(raw); resolved != "" {
			roots = append(roots, resolved)
		}
	}
	return roots
}

func canonicalizeVaultRoot(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	expanded, expErr := config.ExpandTilde(trimmed)
	if expErr != nil {
		expanded = trimmed
	}
	if canon, err := filepath.EvalSymlinks(expanded); err == nil {
		return filepath.Clean(canon)
	}
	return filepath.Clean(expanded)
}

func (s *Server) isVaultAuthorized(ctx context.Context, canonicalPath string) bool {
	if canonicalPath == "" {
		return false
	}
	return isPathInRoots(canonicalPath, s.fetchVaultRoots(ctx))
}

func isPathInRoots(candidate string, roots []string) bool {
	if candidate == "" {
		return false
	}
	for _, root := range roots {
		if root != "" && config.IsPathContained(candidate, root) {
			return true
		}
	}
	return false
}

func isLowerHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func isSafeInlineBlobMIME(baseMIME string) bool {
	switch baseMIME {
	case "text/plain", "image/png", "image/jpeg", "image/webp", "image/gif", "video/mp4", "video/webm":
		return true
	default:
		return false
	}
}

func sanitizeDownloadFilename(name *string, fallbackSHA string) string {
	raw := fallbackSHA
	if name != nil && strings.TrimSpace(*name) != "" {
		raw = filepath.Base(strings.TrimSpace(*name))
	}
	var sb strings.Builder
	for _, r := range raw {
		if isSafeFilenameRune(r) {
			sb.WriteRune(r)
		}
	}
	if sb.Len() == 0 {
		return fallbackSHA
	}
	return sb.String()
}

func isSafeFilenameRune(r rune) bool {
	if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
		return true
	}
	return r == '.' || r == '_' || r == '-'
}

func isSafeSessionIDSegment(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for i := range len(id) {
		if !isSessionIDByte(id[i]) {
			return false
		}
	}
	return true
}

func isSessionIDByte(c byte) bool {
	if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
		return true
	}
	return c == '-' || c == '_'
}

func requireDeleteConfirmation(w http.ResponseWriter, r *http.Request) bool {
	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("confirm")), "true") {
		return true
	}
	writeAPIError(
		w,
		r,
		http.StatusBadRequest,
		"invalid_request_error",
		"CONFIRMATION_REQUIRED",
		"Explicit deletion confirmation required (?confirm=true).",
		nil,
	)
	return false
}

// removeConfinedDataDirEntry removes only agent-owned entries strictly beneath s.dataDir
// via os.OpenRoot, never touching any user working directory on disk.
func (s *Server) removeConfinedDataDirEntry(subdirParts []string, leafID string) bool {
	if s.dataDir == "" || !isSafeSessionIDSegment(leafID) {
		return false
	}
	parts := make([]string, 0, 1+len(subdirParts))
	parts = append(parts, s.dataDir)
	parts = append(parts, subdirParts...)
	baseDir := filepath.Join(parts...)

	root, err := os.OpenRoot(baseDir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) && s.logger != nil {
			s.logger.Warn("open confined cleanup root failed", "dir", baseDir, "err", err)
		}
		return false
	}
	defer func() { _ = root.Close() }()

	if err := root.RemoveAll(leafID); err != nil && !errors.Is(err, os.ErrNotExist) {
		if errors.Is(err, fs.ErrPermission) || os.IsPermission(err) {
			makeRootTreeWritableNoSymlinks(root, leafID)
			if retryErr := root.RemoveAll(leafID); retryErr == nil || errors.Is(retryErr, os.ErrNotExist) {
				return true
			} else {
				err = retryErr
			}
		}
		if s.logger != nil {
			s.logger.Warn("confined cleanup failed", "dir", baseDir, "id", leafID, "err", err)
		}
		return false
	}
	return true
}

func makeRootTreeWritableNoSymlinks(root *os.Root, leafID string) {
	info, err := root.Lstat(leafID)
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		return
	}
	if !info.IsDir() {
		_ = root.Chmod(leafID, 0o600)
		return
	}
	_ = fs.WalkDir(root.FS(), leafID, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			_ = root.Chmod(p, 0o700)
		} else if d.Type().IsRegular() {
			_ = root.Chmod(p, 0o600)
		}
		return nil
	})
}

func (s *Server) removeSessionScratch(sessionID string) {
	s.removeConfinedDataDirEntry([]string{"scratch"}, sessionID)
	s.removeConfinedDataDirEntry([]string{"artifacts"}, sessionID)
	s.removeConfinedDataDirEntry([]string{"workspaces"}, sessionID)
}

func (s *Server) removeProjectScratchAndWorkspace(projectID string) {
	s.removeConfinedDataDirEntry([]string{"scratch", "projects"}, projectID)
	s.removeConfinedDataDirEntry([]string{"workspaces"}, projectID)
}

func (s *Server) triggerAsyncBlobGC() {
	s.bgWG.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = s.store.SweepUnreferencedBlobs(ctx, s.nowFn().UTC().Add(-60*time.Second))
	})
}
