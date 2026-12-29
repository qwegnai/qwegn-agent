package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// ReplaceAutomationGrants replaces all active grants for automationID atomically.
func (s *Store) ReplaceAutomationGrants(ctx context.Context, automationID string, grants []AutomationGrant) error {
	nowMS := s.nowMS()
	return s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM automation_grants WHERE automation_id = ? AND status = 'active'",
			automationID,
		); err != nil {
			return fmt.Errorf("store: clear active grants: %w", err)
		}
		for _, g := range grants {
			if err := upsertGrantTx(ctx, tx, automationID, g, nowMS); err != nil {
				return err
			}
		}
		return nil
	})
}

// UpsertAutomationGrant inserts or updates a grant (never downgrading active -> candidate).
func (s *Store) UpsertAutomationGrant(ctx context.Context, g AutomationGrant) (AutomationGrant, error) {
	nowMS := s.nowMS()
	if g.ID == "" {
		g.ID = NewID()
	}
	if g.Status == "" {
		g.Status = "active"
	}
	if g.HarvestedFrom == "" {
		g.HarvestedFrom = "user_manual"
	}
	if g.CreatedAt.IsZero() {
		g.CreatedAt = timeFromMS(nowMS)
	}
	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		return upsertGrantTx(ctx, tx, g.AutomationID, g, g.CreatedAt.UnixMilli())
	})
	if err != nil {
		return AutomationGrant{}, err
	}
	return g, nil
}

func upsertGrantTx(ctx context.Context, tx *sql.Tx, automationID string, g AutomationGrant, nowMS int64) error {
	id := g.ID
	if id == "" {
		id = NewID()
	}
	status := g.Status
	if status == "" {
		status = "active"
	}
	src := g.HarvestedFrom
	if src == "" {
		src = "user_manual"
	}
	_, err := tx.ExecContext(ctx, `
INSERT INTO automation_grants (id, automation_id, pattern, tool_name, blast_radius, status, harvested_from, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(automation_id, pattern) DO UPDATE SET
  status = CASE WHEN automation_grants.status = 'active' THEN 'active' ELSE excluded.status END,
  blast_radius = excluded.blast_radius`,
		id, automationID, g.Pattern, g.ToolName, g.BlastRadius, status, src, nowMS,
	)
	if err != nil {
		return fmt.Errorf("store: upsert automation_grant: %w", err)
	}
	return nil
}

// PromoteAutomationGrant promotes a candidate grant to active status.
func (s *Store) PromoteAutomationGrant(ctx context.Context, automationID, grantID string) error {
	res, err := s.db.ExecContext(ctx, `
UPDATE automation_grants SET status = 'active'
WHERE automation_id = ? AND id = ?`, automationID, grantID)
	if err != nil {
		return fmt.Errorf("store: promote grant: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteAutomationGrant deletes one grant row.
func (s *Store) DeleteAutomationGrant(ctx context.Context, automationID, grantID string) error {
	res, err := s.db.ExecContext(ctx,
		"DELETE FROM automation_grants WHERE automation_id = ? AND id = ?",
		automationID, grantID,
	)
	if err != nil {
		return fmt.Errorf("store: delete grant: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ListAutomationGrants returns all active and candidate grants for automationID.
func (s *Store) ListAutomationGrants(ctx context.Context, automationID string) ([]AutomationGrant, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, automation_id, pattern, tool_name, blast_radius, status, harvested_from, created_at
FROM automation_grants
WHERE automation_id = ?
ORDER BY CASE WHEN status = 'active' THEN 0 ELSE 1 END, created_at ASC`, automationID)
	if err != nil {
		return nil, fmt.Errorf("store: list automation grants: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]AutomationGrant, 0)
	for rows.Next() {
		var (
			g         AutomationGrant
			createdMS int64
		)
		if err := rows.Scan(&g.ID, &g.AutomationID, &g.Pattern, &g.ToolName, &g.BlastRadius, &g.Status, &g.HarvestedFrom, &createdMS); err != nil {
			return nil, fmt.Errorf("store: scan automation grant: %w", err)
		}
		g.CreatedAt = timeFromMS(createdMS)
		out = append(out, g)
	}
	return out, rows.Err()
}

// UpsertAutomationStep persists a step lifecycle transition for runID.
func (s *Store) UpsertAutomationStep(ctx context.Context, step AutomationStep) error {
	if step.OutputJSON == "" {
		step.OutputJSON = "{}"
	}
	if step.StartedAt.IsZero() {
		step.StartedAt = s.nowFn().UTC()
	}
	var finishedMS *int64
	if step.FinishedAt != nil {
		v := step.FinishedAt.UTC().UnixMilli()
		finishedMS = &v
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO automation_steps (run_id, step_key, status, output_json, output_blob_sha256, error_text, started_at, finished_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(run_id, step_key) DO UPDATE SET
  status = excluded.status,
  output_json = excluded.output_json,
  output_blob_sha256 = COALESCE(excluded.output_blob_sha256, automation_steps.output_blob_sha256),
  error_text = excluded.error_text,
  finished_at = excluded.finished_at`,
		step.RunID, step.StepKey, string(step.Status), step.OutputJSON, step.OutputBlobSHA256,
		step.ErrorText, step.StartedAt.UTC().UnixMilli(), finishedMS,
	)
	if err != nil {
		return fmt.Errorf("store: upsert automation_step %s/%s: %w", step.RunID, step.StepKey, err)
	}
	return nil
}

// ListAutomationSteps returns steps for runID ordered in 4-step pipeline execution order.
func (s *Store) ListAutomationSteps(ctx context.Context, runID string) ([]AutomationStep, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT run_id, step_key, status, output_json, output_blob_sha256, error_text, started_at, finished_at
FROM automation_steps WHERE run_id = ?
ORDER BY CASE step_key
  WHEN 'git_checkpoint' THEN 1
  WHEN 'preflight' THEN 2
  WHEN 'agent_turn' THEN 3
  WHEN 'notify' THEN 4
  ELSE 5
END, started_at ASC`, runID)
	if err != nil {
		return nil, fmt.Errorf("store: list automation steps: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]AutomationStep, 0)
	for rows.Next() {
		var (
			st        AutomationStep
			status    string
			blobSHA   sql.NullString
			errText   sql.NullString
			startedMS int64
			finMS     sql.NullInt64
		)
		if err := rows.Scan(&st.RunID, &st.StepKey, &status, &st.OutputJSON, &blobSHA, &errText, &startedMS, &finMS); err != nil {
			return nil, fmt.Errorf("store: scan automation step: %w", err)
		}
		st.Status = AutomationStepStatus(status)
		st.OutputBlobSHA256 = nullStringPtr(blobSHA)
		st.ErrorText = nullStringPtr(errText)
		st.StartedAt = timeFromMS(startedMS)
		if finMS.Valid {
			t := timeFromMS(finMS.Int64)
			st.FinishedAt = &t
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// GetAutomationRun loads one run by ID.
func (s *Store) GetAutomationRun(ctx context.Context, runID string) (AutomationRun, error) {
	row := s.db.QueryRowContext(ctx, "SELECT "+automationRunCols+" FROM automation_runs WHERE id = ?", runID)
	run, err := scanAutomationRun(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return AutomationRun{}, ErrNotFound
		}
		return AutomationRun{}, fmt.Errorf("store: get automation run %s: %w", runID, err)
	}
	return run, nil
}

// ListAutomationRuns returns recent runs for automationID ordered newest first.
func (s *Store) ListAutomationRuns(ctx context.Context, automationID string, limit int) ([]AutomationRun, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx,
		"SELECT "+automationRunCols+" FROM automation_runs WHERE automation_id = ? ORDER BY created_at DESC, id DESC LIMIT ?",
		automationID, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("store: list automation runs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]AutomationRun, 0)
	for rows.Next() {
		run, err := scanAutomationRun(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan automation run: %w", err)
		}
		out = append(out, run)
	}
	return out, rows.Err()
}

// SetAutomationRunSession links a session_id and optional checkpoint_ref to a running automation run.
func (s *Store) SetAutomationRunSession(ctx context.Context, runID string, sessionID, checkpointRef *string) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE automation_runs
SET session_id = COALESCE(?, session_id),
    checkpoint_ref = COALESCE(?, checkpoint_ref)
WHERE id = ?`, sessionID, checkpointRef, runID)
	if err != nil {
		return fmt.Errorf("store: update automation run session: %w", err)
	}
	return nil
}

// FinalizeAutomationRun marks a run terminal and updates consecutive_failures atomically.
func (s *Store) FinalizeAutomationRun(
	ctx context.Context,
	runID string,
	status AutomationRunStatus,
	summary string,
	errorCode, errorText *string,
) (int, error) {
	nowMS := s.nowMS()
	var consecutiveFailures int
	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		var autoID string
		if err := tx.QueryRowContext(ctx, `
UPDATE automation_runs
SET status = ?, summary = ?, error_code = ?, error_text = ?, finished_at = ?
WHERE id = ?
RETURNING automation_id`,
			string(status), summary, errorCode, errorText, nowMS, runID,
		).Scan(&autoID); err != nil {
			return fmt.Errorf("store: finalize automation run %s: %w", runID, err)
		}
		switch status {
		case AutoRunCompleted, AutoRunSkipped:
			_, err := tx.ExecContext(ctx,
				"UPDATE automations SET consecutive_failures = 0, updated_at = ? WHERE id = ?",
				nowMS, autoID,
			)
			consecutiveFailures = 0
			return err
		case AutoRunFailed:
			return tx.QueryRowContext(ctx, `
UPDATE automations SET consecutive_failures = consecutive_failures + 1, updated_at = ?
WHERE id = ?
RETURNING consecutive_failures`, nowMS, autoID).Scan(&consecutiveFailures)
		case AutoRunQueued, AutoRunRunning, AutoRunCancelled:
			return nil
		}
		return nil
	})
	return consecutiveFailures, err
}

// CancelAutomationRun cancels a queued or running run.
func (s *Store) CancelAutomationRun(ctx context.Context, automationID, runID string) error {
	nowMS := s.nowMS()
	res, err := s.db.ExecContext(ctx, `
UPDATE automation_runs
SET status = 'cancelled', error_code = 'USER_CANCELLED', finished_at = ?
WHERE automation_id = ? AND id = ? AND status IN ('queued','running')`,
		nowMS, automationID, runID,
	)
	if err != nil {
		return fmt.Errorf("store: cancel automation run: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// RequeueAutomationRun returns a failed run to 'queued' for a retry attempt:
// resets started_at/finished_at (satisfying the queued-state CHECK), clears the
// previous attempt's error/summary, schedules the next attempt, and deletes
// the previous attempt's steps so the pipeline recreates them cleanly.
// FinalizeAutomationRun must NOT have been called for this attempt.
func (s *Store) RequeueAutomationRun(ctx context.Context, runID string, nextAttemptAtMS int64) error {
	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
UPDATE automation_runs
SET status = 'queued', started_at = NULL, finished_at = NULL,
    summary = '', error_code = NULL, error_text = NULL,
    next_attempt_at_ms = ?
WHERE id = ? AND status = 'running'`,
			nextAttemptAtMS, runID)
		if err != nil {
			return fmt.Errorf("store: requeue automation run %s: %w", runID, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM automation_steps WHERE run_id = ?", runID); err != nil {
			return fmt.Errorf("store: clear automation run steps for retry: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return nil
}

// PruneAutomationHistory deletes finalized runs past retention_runs and their ephemeral
// origin='automation' sessions, returning pruned session IDs for EventHub and scratch cleanup.
func (s *Store) PruneAutomationHistory(ctx context.Context, automationID string) ([]string, error) {
	var prunedSessionIDs []string
	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		retention, reuseID, found, err := loadPruneConfigTx(ctx, tx, automationID)
		if err != nil || !found {
			return err
		}
		runIDs, sids, err := selectRunsToPruneTx(ctx, tx, automationID, retention, reuseID)
		if err != nil {
			return err
		}
		prunedSessionIDs = sids
		return deletePrunedRunsAndSessionsTx(ctx, tx, runIDs, sids)
	})
	return prunedSessionIDs, err
}

func loadPruneConfigTx(ctx context.Context, tx *sql.Tx, automationID string) (int, sql.NullString, bool, error) {
	var (
		retention int
		reuseID   sql.NullString
	)
	if err := tx.QueryRowContext(ctx,
		"SELECT retention_runs, reuse_session_id FROM automations WHERE id = ?",
		automationID,
	).Scan(&retention, &reuseID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, sql.NullString{}, false, nil
		}
		return 0, sql.NullString{}, false, err
	}
	if retention <= 0 {
		retention = 20
	}
	return retention, reuseID, true, nil
}

func selectRunsToPruneTx(ctx context.Context, tx *sql.Tx, automationID string, retention int, reuseID sql.NullString) (runIDs, sessionIDs []string, err error) {
	rows, err := tx.QueryContext(ctx, `
SELECT r.id, r.session_id
FROM automation_runs r
WHERE r.automation_id = ?
  AND r.status IN ('completed','failed','cancelled','skipped')
ORDER BY r.created_at DESC, r.id DESC
LIMIT -1 OFFSET ?`, automationID, retention)
	if err != nil {
		return nil, nil, fmt.Errorf("store: select prune runs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var rid string
		var sid sql.NullString
		if err := rows.Scan(&rid, &sid); err != nil {
			return nil, nil, err
		}
		runIDs = append(runIDs, rid)
		if sid.Valid && sid.String != "" && (!reuseID.Valid || reuseID.String != sid.String) {
			sessionIDs = append(sessionIDs, sid.String)
		}
	}
	return runIDs, sessionIDs, rows.Err()
}

func deletePrunedRunsAndSessionsTx(ctx context.Context, tx *sql.Tx, runIDs, sessionIDs []string) error {
	for _, rid := range runIDs {
		if _, err := tx.ExecContext(ctx, "DELETE FROM automation_runs WHERE id = ?", rid); err != nil {
			return err
		}
	}
	for _, sid := range sessionIDs {
		if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE id = ? AND origin = 'automation'", sid); err != nil {
			return err
		}
	}
	return nil
}

const automationRunCols = `id, automation_id, trigger_source, scheduled_at_ms, manual_request_id,
       trigger_payload_json, status, attempt, session_id, checkpoint_ref, summary,
       error_code, error_text, created_at, started_at, finished_at, next_attempt_at_ms`

func scanAutomationRun(r rowScanner) (AutomationRun, error) {
	var (
		run                       AutomationRun
		schedMS                   sql.NullInt64
		manualID, sessID, ckptRef sql.NullString
		errCode, errText          sql.NullString
		status                    string
		createdMS                 int64
		startedMS, finMS          sql.NullInt64
		nextAttemptMS             sql.NullInt64
	)
	if err := r.Scan(
		&run.ID, &run.AutomationID, &run.TriggerSource, &schedMS, &manualID,
		&run.TriggerPayloadJSON, &status, &run.Attempt, &sessID, &ckptRef, &run.Summary,
		&errCode, &errText, &createdMS, &startedMS, &finMS, &nextAttemptMS,
	); err != nil {
		return AutomationRun{}, err
	}
	if schedMS.Valid {
		v := schedMS.Int64
		run.ScheduledAtMS = &v
	}
	run.ManualRequestID = nullStringPtr(manualID)
	run.SessionID = nullStringPtr(sessID)
	run.CheckpointRef = nullStringPtr(ckptRef)
	run.ErrorCode = nullStringPtr(errCode)
	run.ErrorText = nullStringPtr(errText)
	run.Status = AutomationRunStatus(status)
	run.CreatedAt = timeFromMS(createdMS)
	if startedMS.Valid {
		t := timeFromMS(startedMS.Int64)
		run.StartedAt = &t
	}
	if finMS.Valid {
		t := timeFromMS(finMS.Int64)
		run.FinishedAt = &t
	}
	if nextAttemptMS.Valid {
		v := nextAttemptMS.Int64
		run.NextAttemptAtMS = &v
	}
	return run, nil
}

func isSQLiteUniqueConstraint(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}
