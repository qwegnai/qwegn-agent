package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
)

const (
	defaultListSessionsLimit = 50
	maxListSessionsLimit     = 200
)

// NewCacheSalt returns a random 128-bit hex cache salt prefixed with "cs_".
func NewCacheSalt() string {
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	return "cs_" + hex.EncodeToString(raw[:])
}

// CreateSession inserts a new session row with generated defaults where omitted.
func (s *Store) CreateSession(ctx context.Context, sess Session) (Session, error) {
	applySessionDefaults(&sess, s.nowFn().UTC())
	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		return insertSessionTx(ctx, tx, sess)
	})
	if err != nil {
		return Session{}, err
	}
	return sess, nil
}

func applySessionDefaults(sess *Session, now time.Time) {
	if sess.ID == "" {
		sess.ID = NewID()
	}
	if sess.Title == "" {
		sess.Title = "New Agent Session"
	}
	if !sess.ApprovalMode.Valid() {
		sess.ApprovalMode = config.ModeSandboxAuto
	}
	if sess.PresetID == "" {
		sess.PresetID = config.DefaultPresetID
	}
	if sess.ParamsJSON == "" {
		sess.ParamsJSON = "{}"
	}
	if sess.CacheSalt == "" {
		sess.CacheSalt = NewCacheSalt()
	}
	if sess.QwgSessionID == "" {
		sess.QwgSessionID = sess.ID
	}
	if sess.EnabledMCPsJSON == "" {
		sess.EnabledMCPsJSON = `["qwegn"]`
	}
	if sess.Status == "" {
		sess.Status = SessionIdle
	}
	if sess.Origin == "" {
		sess.Origin = SessionOriginInteractive
	}
	if sess.CreatedAt.IsZero() {
		sess.CreatedAt = now
	}
	if sess.UpdatedAt.IsZero() {
		sess.UpdatedAt = sess.CreatedAt
	}
}

// GetSession returns one session by ID or ErrNotFound.
func (s *Store) GetSession(ctx context.Context, id string) (Session, error) {
	row := s.db.QueryRowContext(ctx, sessionSelectSQL+" WHERE id = ?", id)
	sess, err := scanSession(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Session{}, ErrNotFound
		}
		return Session{}, fmt.Errorf("store: get session %s: %w", id, err)
	}
	return sess, nil
}

func buildSessionListWhere(filter SessionListFilter) ([]string, []any, error) {
	var where []string
	var args []any
	switch {
	case filter.OnlyArchived:
		where = append(where, "status = 'archived'")
	case !filter.IncludeArchived:
		where = append(where, "status != 'archived'")
	}
	if !filter.IncludeSubagents {
		where = append(where, "parent_session_id IS NULL")
	}
	if !filter.IncludeAutomations {
		where = append(where, "origin = 'interactive'")
	}
	if filter.ProjectID != nil {
		if *filter.ProjectID == "" {
			where = append(where, "project_id IS NULL")
		} else {
			where = append(where, "project_id = ?")
			args = append(args, *filter.ProjectID)
		}
	}
	if q := strings.TrimSpace(filter.Query); q != "" {
		escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(strings.ToLower(q))
		where = append(where, `LOWER(title) LIKE ? ESCAPE '\'`)
		args = append(args, "%"+escaped+"%")
	}
	if filter.Cursor != "" {
		ts, id, err := parseSessionCursor(filter.Cursor)
		if err != nil {
			return nil, nil, err
		}
		where = append(where, "(updated_at < ? OR (updated_at = ? AND id < ?))")
		args = append(args, ts, ts, id)
	}
	return where, args, nil
}

// ListSessions returns sessions ordered by (updated_at DESC, id DESC) with keyset pagination.
func (s *Store) ListSessions(ctx context.Context, filter SessionListFilter) (SessionListPage, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = defaultListSessionsLimit
	}
	if limit > maxListSessionsLimit {
		limit = maxListSessionsLimit
	}

	where, args, err := buildSessionListWhere(filter)
	if err != nil {
		return SessionListPage{}, err
	}

	query := sessionSelectSQL
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY updated_at DESC, id DESC LIMIT ?"
	args = append(args, limit+1)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return SessionListPage{}, fmt.Errorf("store: list sessions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	sessions := make([]Session, 0, limit)
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			return SessionListPage{}, fmt.Errorf("store: scan session: %w", err)
		}
		sessions = append(sessions, sess)
	}
	if err := rows.Err(); err != nil {
		return SessionListPage{}, fmt.Errorf("store: iterate sessions: %w", err)
	}

	var nextCursor string
	if len(sessions) > limit {
		sessions = sessions[:limit]
		last := sessions[len(sessions)-1]
		nextCursor = fmt.Sprintf("%d:%s", last.UpdatedAt.UnixMilli(), last.ID)
	}
	return SessionListPage{Sessions: sessions, NextCursor: nextCursor}, nil
}

// UpdateSessionStatus updates lifecycle status, pause reason, and optional restart flag.
func (s *Store) UpdateSessionStatus(
	ctx context.Context,
	id string,
	status SessionStatus,
	pauseReason PauseReason,
	interruptedOnRestart *bool,
) error {
	nowMS := s.nowMS()
	var pauseArg any
	if pauseReason != PauseReasonNone {
		pauseArg = string(pauseReason)
	}

	var res sql.Result
	var err error
	if interruptedOnRestart != nil {
		res, err = s.db.ExecContext(ctx, `
UPDATE sessions
SET status = ?, pause_reason = ?, interrupted_on_restart = ?, updated_at = ?
WHERE id = ?`, string(status), pauseArg, boolToInt(*interruptedOnRestart), nowMS, id)
	} else {
		res, err = s.db.ExecContext(ctx, `
UPDATE sessions
SET status = ?, pause_reason = ?, updated_at = ?
WHERE id = ?`, string(status), pauseArg, nowMS, id)
	}
	if err != nil {
		return fmt.Errorf("store: update session status %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: update session status rows: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateSessionQwgSessionID persists a rotated episodic archive suffix (e.g. <id>_e2).
func (s *Store) UpdateSessionQwgSessionID(ctx context.Context, id, qwgSessionID string) error {
	res, err := s.db.ExecContext(ctx, `
UPDATE sessions SET qwg_session_id = ?, updated_at = ? WHERE id = ?`,
		qwgSessionID, s.nowMS(), id)
	if err != nil {
		return fmt.Errorf("store: update qwg_session_id: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateSessionTokens increments cumulative token counters and updates last_prompt_tokens.
func (s *Store) UpdateSessionTokens(
	ctx context.Context,
	id string,
	inputDelta, outputDelta, cacheReadDelta, lastPromptTokens int,
) error {
	res, err := s.db.ExecContext(ctx, `
UPDATE sessions
SET tokens_input = tokens_input + ?,
    tokens_output = tokens_output + ?,
    tokens_cache_read = tokens_cache_read + ?,
    last_prompt_tokens = ?,
    updated_at = ?
WHERE id = ?`,
		max(inputDelta, 0), max(outputDelta, 0), max(cacheReadDelta, 0),
		max(lastPromptTokens, 0), s.nowMS(), id)
	if err != nil {
		return fmt.Errorf("store: update session tokens: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// IncrementSummaryFiles increments the edited-files summary counter on a session.
func (s *Store) IncrementSummaryFiles(ctx context.Context, id string, delta int) error {
	if delta <= 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE sessions SET summary_files = summary_files + ?, updated_at = ? WHERE id = ?`,
		delta, s.nowMS(), id)
	if err != nil {
		return fmt.Errorf("store: increment summary_files: %w", err)
	}
	return nil
}

// UpdateSession applies validated metadata edits atomically inside BEGIN IMMEDIATE.
func (s *Store) UpdateSession(ctx context.Context, id string, patch SessionPatch) (Session, error) {
	var updated Session
	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		curr, err := scanSession(tx.QueryRowContext(ctx, sessionSelectSQL+" WHERE id = ?", id))
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("store: load session for update: %w", err)
		}

		isBusy := curr.Status == SessionRunning || curr.Status == SessionAwaitingApproval
		if isBusy && (patch.WorkspacePath != nil || patch.SystemPrompt != nil || patch.Archived != nil) {
			return fmt.Errorf("%w: session is busy", ErrConflict)
		}

		applySessionPatch(&curr, patch, s.nowFn().UTC())
		if _, err := tx.ExecContext(ctx, `
UPDATE sessions
SET title = ?, project_id = ?, preset_id = ?, workspace_path = ?, approval_mode = ?, system_prompt = ?,
    params_json = ?, status = ?, pause_reason = ?, updated_at = ?, archived_at = ?
WHERE id = ?`,
			curr.Title, curr.ProjectID, curr.PresetID, curr.WorkspacePath, string(curr.ApprovalMode), curr.SystemPrompt,
			curr.ParamsJSON, string(curr.Status), nullablePause(curr.PauseReason),
			curr.UpdatedAt.UnixMilli(), nullableTimeMS(curr.ArchivedAt), curr.ID,
		); err != nil {
			return fmt.Errorf("store: update session %s: %w", id, err)
		}
		updated = curr
		return nil
	})
	if err != nil {
		return Session{}, err
	}
	return updated, nil
}

// DeleteSession removes a session and cascades all child rows (messages, parts, tool_runs, approvals, rules, compactions).
func (s *Store) DeleteSession(ctx context.Context, id string) (DeleteSessionResult, error) {
	var res DeleteSessionResult
	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		var (
			projectID     sql.NullString
			workspacePath string
		)
		err := tx.QueryRowContext(ctx, "SELECT project_id, workspace_path FROM sessions WHERE id = ?", id).Scan(&projectID, &workspacePath)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("store: load session %s for delete: %w", id, err)
		}

		// Cascade-delete internal subagent child sessions first because sessions.parent_session_id uses ON DELETE SET NULL.
		if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE parent_session_id = ?", id); err != nil {
			return fmt.Errorf("store: delete child sessions of %s: %w", id, err)
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE id = ?", id); err != nil {
			return fmt.Errorf("store: delete session %s: %w", id, err)
		}

		res = DeleteSessionResult{
			SessionID:     id,
			ProjectID:     nullStringPtr(projectID),
			WorkspacePath: workspacePath,
		}
		if res.ProjectID != nil && *res.ProjectID != "" {
			if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions WHERE project_id = ?", *res.ProjectID).Scan(&res.ProjectRemainingSessions); err != nil {
				return fmt.Errorf("store: count remaining project sessions: %w", err)
			}
		}
		unref, err := isWorkspaceUnreferencedTx(ctx, tx, workspacePath)
		if err != nil {
			return err
		}
		res.WorkspaceUnreferenced = unref
		return nil
	})
	if err != nil {
		return DeleteSessionResult{}, err
	}
	return res, nil
}

// ImportChats idempotently imports browser localStorage sessions and messages in one transaction.
func (s *Store) ImportChats(
	ctx context.Context,
	sessions []Session,
	messagesBySession map[string][]Message,
	partsByMsg map[string][]MessagePart,
	skipExisting bool,
) (ImportResult, error) {
	result := ImportResult{
		Imported: make([]ImportedSession, 0),
		Skipped:  make([]SkippedSession, 0),
		Warnings: make([]ImportWarning, 0),
	}

	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		for _, sess := range sessions {
			if err := s.importOneSessionTx(ctx, tx, sess, messagesBySession, partsByMsg, skipExisting, &result); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return ImportResult{}, err
	}
	return result, nil
}

func (s *Store) importOneSessionTx(
	ctx context.Context,
	tx *sql.Tx,
	sess Session,
	messagesBySession map[string][]Message,
	partsByMsg map[string][]MessagePart,
	skipExisting bool,
	result *ImportResult,
) error {
	sourceID := ""
	if sess.ImportSourceID != nil {
		sourceID = *sess.ImportSourceID
	}

	if sourceID != "" {
		existingID, found, err := findExistingImportTx(ctx, tx, sourceID)
		if err != nil {
			return err
		}
		if found {
			if skipExisting {
				result.Skipped = append(result.Skipped, SkippedSession{
					SourceID:  sourceID,
					SessionID: existingID,
					Reason:    "already_imported",
				})
				return nil
			}
			// Non-skipping re-import clears import_source_id to avoid unique constraint collision.
			sess.ImportSourceID = nil
		}
	}

	origKey := sess.ID
	normalizeImportedSession(&sess, s.nowFn().UTC())
	if err := insertSessionTx(ctx, tx, sess); err != nil {
		return err
	}

	msgs := messagesBySession[origKey]
	if len(msgs) == 0 && origKey != sess.ID {
		msgs = messagesBySession[sess.ID]
	}
	if err := insertImportedMessagesTx(ctx, tx, sess, msgs, partsByMsg); err != nil {
		return err
	}

	result.Imported = append(result.Imported, ImportedSession{
		SourceID:     sourceID,
		SessionID:    sess.ID,
		Title:        sess.Title,
		MessageCount: len(msgs),
	})
	return nil
}

func findExistingImportTx(ctx context.Context, tx *sql.Tx, sourceID string) (string, bool, error) {
	var existingID string
	err := tx.QueryRowContext(ctx, "SELECT id FROM sessions WHERE import_source_id = ?", sourceID).Scan(&existingID)
	if err == nil {
		return existingID, true, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return "", false, fmt.Errorf("store: check existing import %s: %w", sourceID, err)
}

func normalizeImportedSession(sess *Session, now time.Time) {
	if sess.ID == "" {
		sess.ID = NewID()
	}
	if sess.CacheSalt == "" {
		sess.CacheSalt = NewCacheSalt()
	}
	if sess.QwgSessionID == "" {
		sess.QwgSessionID = sess.ID
	}
	if sess.ParamsJSON == "" {
		sess.ParamsJSON = "{}"
	}
	if sess.EnabledMCPsJSON == "" {
		sess.EnabledMCPsJSON = `["qwegn"]`
	}
	if sess.Status == "" {
		sess.Status = SessionIdle
	}
	if sess.Origin == "" {
		sess.Origin = SessionOriginInteractive
	}
	if !sess.ApprovalMode.Valid() {
		sess.ApprovalMode = config.ModeSandboxAuto
	}
	if sess.PresetID == "" {
		sess.PresetID = config.DefaultPresetID
	}
	if sess.CreatedAt.IsZero() {
		sess.CreatedAt = now
	}
	if sess.UpdatedAt.IsZero() {
		sess.UpdatedAt = sess.CreatedAt
	}
}

func insertImportedMessagesTx(
	ctx context.Context,
	tx *sql.Tx,
	sess Session,
	msgs []Message,
	partsByMsg map[string][]MessagePart,
) error {
	for i, msg := range msgs {
		origMsgID := msg.ID
		if msg.ID == "" {
			msg.ID = NewID()
		}
		msg.SessionID = sess.ID
		if msg.Seq <= 0 {
			msg.Seq = i + 1
		}
		if msg.CompactionState == "" {
			msg.CompactionState = CompactionActive
		}
		if msg.CreatedAt.IsZero() {
			msg.CreatedAt = sess.CreatedAt
		}
		parts := partsByMsg[origMsgID]
		if len(parts) == 0 && origMsgID != msg.ID {
			parts = partsByMsg[msg.ID]
		}
		if err := insertMessageAndPartsTx(ctx, tx, msg, parts); err != nil {
			return err
		}
	}
	return nil
}

func applySessionPatch(curr *Session, patch SessionPatch, now time.Time) {
	if patch.Title != nil {
		if t := strings.TrimSpace(*patch.Title); t != "" {
			curr.Title = t
		}
	}
	applyProjectAndPresetPatch(curr, patch)
	if patch.WorkspacePath != nil {
		curr.WorkspacePath = *patch.WorkspacePath
	}
	if patch.ApprovalMode != nil {
		curr.ApprovalMode = *patch.ApprovalMode
	}
	if patch.SystemPrompt != nil {
		curr.SystemPrompt = *patch.SystemPrompt
	}
	if patch.ParamsJSON != nil {
		curr.ParamsJSON = *patch.ParamsJSON
	}
	if patch.Archived != nil {
		if *patch.Archived {
			curr.Status = SessionArchived
			curr.PauseReason = PauseReasonNone
			curr.ArchivedAt = &now
		} else if curr.Status == SessionArchived {
			curr.Status = SessionIdle
			curr.ArchivedAt = nil
		}
	}
	curr.UpdatedAt = now
}

func applyProjectAndPresetPatch(curr *Session, patch SessionPatch) {
	if patch.ClearProject {
		curr.ProjectID = nil
	} else if patch.ProjectID != nil {
		if pid := strings.TrimSpace(*patch.ProjectID); pid == "" {
			curr.ProjectID = nil
		} else {
			curr.ProjectID = &pid
		}
	}
	if patch.PresetID != nil {
		if pr := strings.TrimSpace(*patch.PresetID); pr != "" {
			curr.PresetID = pr
		}
	}
}

func nullablePause(p PauseReason) any {
	if p == PauseReasonNone {
		return nil
	}
	return string(p)
}

func parseSessionCursor(cursor string) (int64, string, error) {
	tsStr, id, ok := strings.Cut(cursor, ":")
	if !ok || id == "" {
		return 0, "", errors.New("store: invalid session cursor")
	}
	ts, err := strconv.ParseInt(tsStr, 10, 64)
	if err != nil {
		return 0, "", fmt.Errorf("store: invalid cursor timestamp: %w", err)
	}
	return ts, id, nil
}

const sessionSelectSQL = `
SELECT id, project_id, preset_id, parent_session_id, fork_from_seq, title, workspace_path, approval_mode,
       model_id, system_prompt, params_json, cache_salt, qwg_session_id, qwg_node_id,
       import_source_id, enabled_mcps_json, tokens_input, tokens_output, tokens_cache_read,
       last_prompt_tokens, summary_files, status, origin, pause_reason, interrupted_on_restart,
       created_at, updated_at, archived_at
FROM sessions`

func insertSessionTx(ctx context.Context, tx *sql.Tx, sess Session) error {
	origin := sess.Origin
	if origin == "" {
		origin = SessionOriginInteractive
	}
	_, err := tx.ExecContext(ctx, `
INSERT INTO sessions (
  id, project_id, preset_id, parent_session_id, fork_from_seq, title, workspace_path, approval_mode,
  model_id, system_prompt, params_json, cache_salt, qwg_session_id, qwg_node_id,
  import_source_id, enabled_mcps_json, tokens_input, tokens_output, tokens_cache_read,
  last_prompt_tokens, summary_files, status, origin, pause_reason, interrupted_on_restart,
  created_at, updated_at, archived_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sess.ID, sess.ProjectID, sess.PresetID, sess.ParentSessionID, sess.ForkFromSeq, sess.Title, sess.WorkspacePath,
		string(sess.ApprovalMode), sess.ModelID, sess.SystemPrompt, sess.ParamsJSON,
		sess.CacheSalt, sess.QwgSessionID, sess.QwgNodeID, sess.ImportSourceID,
		sess.EnabledMCPsJSON, sess.TokensInput, sess.TokensOutput, sess.TokensCacheRead,
		sess.LastPromptTokens, sess.SummaryFiles, string(sess.Status), string(origin),
		nullablePause(sess.PauseReason), boolToInt(sess.InterruptedOnRestart),
		sess.CreatedAt.UnixMilli(), sess.UpdatedAt.UnixMilli(), nullableTimeMS(sess.ArchivedAt),
	)
	if err != nil {
		return fmt.Errorf("store: insert session %s: %w", sess.ID, err)
	}
	return nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanSession(r rowScanner) (Session, error) {
	var (
		sess        Session
		projectID   sql.NullString
		parentID    sql.NullString
		forkSeq     sql.NullInt64
		mode        string
		modelID     sql.NullString
		qwgNodeID   sql.NullString
		importID    sql.NullString
		status      string
		origin      string
		pauseReason sql.NullString
		interrupted int
		createdMS   int64
		updatedMS   int64
		archivedMS  sql.NullInt64
	)
	err := r.Scan(
		&sess.ID, &projectID, &sess.PresetID, &parentID, &forkSeq, &sess.Title, &sess.WorkspacePath, &mode,
		&modelID, &sess.SystemPrompt, &sess.ParamsJSON, &sess.CacheSalt, &sess.QwgSessionID, &qwgNodeID,
		&importID, &sess.EnabledMCPsJSON, &sess.TokensInput, &sess.TokensOutput, &sess.TokensCacheRead,
		&sess.LastPromptTokens, &sess.SummaryFiles, &status, &origin, &pauseReason, &interrupted,
		&createdMS, &updatedMS, &archivedMS,
	)
	if err != nil {
		return Session{}, err
	}
	sess.ProjectID = nullStringPtr(projectID)
	sess.ParentSessionID = nullStringPtr(parentID)
	sess.ForkFromSeq = nullIntPtr(forkSeq)
	sess.ApprovalMode = config.ApprovalMode(mode)
	sess.ModelID = nullStringPtr(modelID)
	sess.QwgNodeID = nullStringPtr(qwgNodeID)
	sess.ImportSourceID = nullStringPtr(importID)
	sess.Status = SessionStatus(status)
	sess.Origin = SessionOrigin(origin)
	if pauseReason.Valid {
		sess.PauseReason = PauseReason(pauseReason.String)
	}
	sess.InterruptedOnRestart = interrupted != 0
	sess.CreatedAt = timeFromMS(createdMS)
	sess.UpdatedAt = timeFromMS(updatedMS)
	sess.ArchivedAt = nullTimeFromMS(archivedMS)
	return sess, nil
}
