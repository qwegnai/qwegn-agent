package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const toolRunSelectSQL = `
SELECT id, tool_call_id, session_id, message_id, source, server_name, tool_name, args_json,
       guard_verdict, guard_confidence, guard_reason, guard_red_line, guard_degraded,
       status, exit_code, error_code, output_inline, output_blob_id, output_bytes,
       edited_path, edit_action, diff_unified, before_blob_id, after_blob_id,
       undone_at, created_at, started_at, finished_at
FROM tool_runs`

// CreateToolRun inserts a new tool_runs row with a generated UUIDv7 ID when empty.
func (s *Store) CreateToolRun(ctx context.Context, run ToolRun) (ToolRun, error) {
	if run.ID == "" {
		run.ID = NewID()
	}
	if run.Source == "" {
		run.Source = ToolSourceBuiltin
	}
	if run.ServerName == "" {
		run.ServerName = "builtin"
	}
	if run.ArgsJSON == "" {
		run.ArgsJSON = "{}"
	}
	if run.GuardVerdict == "" {
		run.GuardVerdict = GuardVerdictSkipped
	}
	if run.CreatedAt.IsZero() {
		run.CreatedAt = s.nowFn().UTC()
	}

	_, err := s.db.ExecContext(ctx, `
INSERT INTO tool_runs (
  id, tool_call_id, session_id, message_id, source, server_name, tool_name, args_json,
  guard_verdict, guard_confidence, guard_reason, guard_red_line, guard_degraded,
  status, exit_code, error_code, output_inline, output_blob_id, output_bytes,
  edited_path, edit_action, diff_unified, before_blob_id, after_blob_id,
  undone_at, created_at, started_at, finished_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		run.ID, run.ToolCallID, run.SessionID, run.MessageID, string(run.Source),
		run.ServerName, run.ToolName, run.ArgsJSON, string(run.GuardVerdict),
		run.GuardConfidence, run.GuardReason, boolToInt(run.GuardRedLine),
		boolToInt(run.GuardDegraded), string(run.Status), run.ExitCode, run.ErrorCode,
		run.OutputInline, run.OutputBlobID, run.OutputBytes, run.EditedPath,
		nullableEditAction(run.EditAction), run.DiffUnified, run.BeforeBlobID,
		run.AfterBlobID, nullableTimeMS(run.UndoneAt), run.CreatedAt.UnixMilli(),
		nullableTimeMS(run.StartedAt), nullableTimeMS(run.FinishedAt),
	)
	if err != nil {
		return ToolRun{}, fmt.Errorf("store: insert tool_run %s: %w", run.ID, err)
	}
	return run, nil
}

// UpdateToolRun updates mutable execution fields of an existing tool_runs row.
func (s *Store) UpdateToolRun(ctx context.Context, run ToolRun) error {
	res, err := s.db.ExecContext(ctx, `
UPDATE tool_runs
SET guard_verdict = ?, guard_confidence = ?, guard_reason = ?, guard_red_line = ?, guard_degraded = ?,
    status = ?, exit_code = ?, error_code = ?, output_inline = ?, output_blob_id = ?, output_bytes = ?,
    edited_path = ?, edit_action = ?, diff_unified = ?, before_blob_id = ?, after_blob_id = ?,
    started_at = ?, finished_at = ?
WHERE id = ?`,
		string(run.GuardVerdict), run.GuardConfidence, run.GuardReason,
		boolToInt(run.GuardRedLine), boolToInt(run.GuardDegraded), string(run.Status),
		run.ExitCode, run.ErrorCode, run.OutputInline, run.OutputBlobID, run.OutputBytes,
		run.EditedPath, nullableEditAction(run.EditAction), run.DiffUnified,
		run.BeforeBlobID, run.AfterBlobID, nullableTimeMS(run.StartedAt),
		nullableTimeMS(run.FinishedAt), run.ID,
	)
	if err != nil {
		return fmt.Errorf("store: update tool_run %s: %w", run.ID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// GetToolRun fetches one tool_runs row by UUIDv7 ID or returns ErrNotFound.
func (s *Store) GetToolRun(ctx context.Context, id string) (ToolRun, error) {
	run, err := scanToolRun(s.db.QueryRowContext(ctx, toolRunSelectSQL+" WHERE id = ?", id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ToolRun{}, ErrNotFound
		}
		return ToolRun{}, fmt.Errorf("store: get tool_run %s: %w", id, err)
	}
	return run, nil
}

// ListToolRuns returns all tool runs for sessionID ordered chronologically.
func (s *Store) ListToolRuns(ctx context.Context, sessionID string) ([]ToolRun, error) {
	rows, err := s.db.QueryContext(ctx, toolRunSelectSQL+" WHERE session_id = ? ORDER BY created_at ASC, id ASC", sessionID)
	if err != nil {
		return nil, fmt.Errorf("store: list tool_runs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	runs := make([]ToolRun, 0)
	for rows.Next() {
		run, err := scanToolRun(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan tool_run: %w", err)
		}
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate tool_runs: %w", err)
	}
	return runs, nil
}

// MarkToolRunUndone atomically marks an edit_file tool run as undone if not already undone.
func (s *Store) MarkToolRunUndone(ctx context.Context, id string, undoneAt time.Time) error {
	res, err := s.db.ExecContext(ctx, `
UPDATE tool_runs SET undone_at = ? WHERE id = ? AND undone_at IS NULL`,
		undoneAt.UTC().UnixMilli(), id)
	if err != nil {
		return fmt.Errorf("store: mark tool_run undone %s: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, err := s.GetToolRun(ctx, id); err != nil {
			return err
		}
		return fmt.Errorf("%w: tool run already undone", ErrConflict)
	}
	return nil
}

func nullableEditAction(a *EditAction) any {
	if a == nil {
		return nil
	}
	return string(*a)
}

func nullableTimeMS(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC().UnixMilli()
}

func scanToolRun(r rowScanner) (ToolRun, error) {
	var (
		run          ToolRun
		source       string
		guardVerdict string
		guardConf    sql.NullFloat64
		guardReason  sql.NullString
		redLine      int
		degraded     int
		status       string
		exitCode     sql.NullInt64
		errorCode    sql.NullString
		outputInline sql.NullString
		outputBlobID sql.NullString
		editedPath   sql.NullString
		editAction   sql.NullString
		diffUnified  sql.NullString
		beforeBlobID sql.NullString
		afterBlobID  sql.NullString
		undoneMS     sql.NullInt64
		createdMS    int64
		startedMS    sql.NullInt64
		finishedMS   sql.NullInt64
	)
	err := r.Scan(
		&run.ID, &run.ToolCallID, &run.SessionID, &run.MessageID, &source,
		&run.ServerName, &run.ToolName, &run.ArgsJSON, &guardVerdict, &guardConf,
		&guardReason, &redLine, &degraded, &status, &exitCode, &errorCode,
		&outputInline, &outputBlobID, &run.OutputBytes, &editedPath, &editAction,
		&diffUnified, &beforeBlobID, &afterBlobID, &undoneMS, &createdMS,
		&startedMS, &finishedMS,
	)
	if err != nil {
		return ToolRun{}, err
	}
	run.Source = ToolSource(source)
	run.GuardVerdict = GuardVerdict(guardVerdict)
	run.GuardConfidence = nullFloatPtr(guardConf)
	run.GuardReason = nullStringPtr(guardReason)
	run.GuardRedLine = redLine != 0
	run.GuardDegraded = degraded != 0
	run.Status = ToolRunStatus(status)
	run.ExitCode = nullIntPtr(exitCode)
	run.ErrorCode = nullStringPtr(errorCode)
	run.OutputInline = nullStringPtr(outputInline)
	run.OutputBlobID = nullStringPtr(outputBlobID)
	run.EditedPath = nullStringPtr(editedPath)
	if editAction.Valid {
		ea := EditAction(editAction.String)
		run.EditAction = &ea
	}
	run.DiffUnified = nullStringPtr(diffUnified)
	run.BeforeBlobID = nullStringPtr(beforeBlobID)
	run.AfterBlobID = nullStringPtr(afterBlobID)
	run.UndoneAt = nullTimeFromMS(undoneMS)
	run.CreatedAt = timeFromMS(createdMS)
	run.StartedAt = nullTimeFromMS(startedMS)
	run.FinishedAt = nullTimeFromMS(finishedMS)
	return run, nil
}
