package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

func upsertSchedulerJobTx(ctx context.Context, tx *sql.Tx, sj SchedulerJob) error {
	if sj.Timezone == "" {
		sj.Timezone = "UTC"
	}
	if sj.MisfirePolicy == "" {
		sj.MisfirePolicy = "run_once"
	}
	if sj.State == "" {
		sj.State = "paused"
	}
	_, err := tx.ExecContext(ctx, `
INSERT INTO scheduler_jobs (
  automation_id, timezone, schedule_spec, grace_ms, misfire_policy, state,
  next_run_at_ms, last_scheduled_ms, schedule_generation
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(automation_id) DO UPDATE SET
  timezone = excluded.timezone,
  schedule_spec = excluded.schedule_spec,
  grace_ms = excluded.grace_ms,
  misfire_policy = excluded.misfire_policy,
  state = excluded.state,
  next_run_at_ms = excluded.next_run_at_ms,
  schedule_generation = scheduler_jobs.schedule_generation + 1`,
		sj.AutomationID, sj.Timezone, sj.ScheduleSpec, sj.GraceMS, sj.MisfirePolicy,
		sj.State, sj.NextRunAtMS, sj.LastScheduledMS, sj.ScheduleGeneration,
	)
	if err != nil {
		return fmt.Errorf("store: upsert scheduler_job %s: %w", sj.AutomationID, err)
	}
	return nil
}

func pauseSchedulerJobTx(ctx context.Context, tx *sql.Tx, automationID string) error {
	_, err := tx.ExecContext(ctx, `
UPDATE scheduler_jobs SET state = 'paused', next_run_at_ms = NULL
WHERE automation_id = ? AND state = 'active'`, automationID)
	if err != nil {
		return fmt.Errorf("store: pause scheduler_job %s: %w", automationID, err)
	}
	return nil
}

// GetSchedulerJob loads the scheduler_jobs row for automationID, or nil if absent.
func (s *Store) GetSchedulerJob(ctx context.Context, automationID string) (*SchedulerJob, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT automation_id, timezone, schedule_spec, grace_ms, misfire_policy, state,
       next_run_at_ms, last_scheduled_ms, schedule_generation
FROM scheduler_jobs WHERE automation_id = ?`, automationID)
	var (
		sj     SchedulerJob
		nextMS sql.NullInt64
		lastMS sql.NullInt64
	)
	if err := row.Scan(
		&sj.AutomationID, &sj.Timezone, &sj.ScheduleSpec, &sj.GraceMS, &sj.MisfirePolicy,
		&sj.State, &nextMS, &lastMS, &sj.ScheduleGeneration,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("store: get scheduler_job %s: %w", automationID, err)
	}
	if nextMS.Valid {
		v := nextMS.Int64
		sj.NextRunAtMS = &v
	}
	if lastMS.Valid {
		v := lastMS.Int64
		sj.LastScheduledMS = &v
	}
	return &sj, nil
}

// ListDueSchedulerJobs returns active scheduler jobs with next_run_at_ms <= nowMS.
func (s *Store) ListDueSchedulerJobs(ctx context.Context, nowMS int64) ([]SchedulerJob, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT j.automation_id, j.timezone, j.schedule_spec, j.grace_ms, j.misfire_policy,
       j.state, j.next_run_at_ms, j.last_scheduled_ms, j.schedule_generation
FROM scheduler_jobs j
INNER JOIN automations a ON a.id = j.automation_id
WHERE j.state = 'active' AND j.next_run_at_ms <= ? AND a.enabled = 1 AND a.deleted_at IS NULL
ORDER BY j.next_run_at_ms ASC`, nowMS)
	if err != nil {
		return nil, fmt.Errorf("store: list due scheduler_jobs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]SchedulerJob, 0)
	for rows.Next() {
		var (
			sj     SchedulerJob
			nextMS sql.NullInt64
			lastMS sql.NullInt64
		)
		if err := rows.Scan(
			&sj.AutomationID, &sj.Timezone, &sj.ScheduleSpec, &sj.GraceMS, &sj.MisfirePolicy,
			&sj.State, &nextMS, &lastMS, &sj.ScheduleGeneration,
		); err != nil {
			return nil, fmt.Errorf("store: scan due scheduler_job: %w", err)
		}
		if nextMS.Valid {
			v := nextMS.Int64
			sj.NextRunAtMS = &v
		}
		if lastMS.Valid {
			v := lastMS.Int64
			sj.LastScheduledMS = &v
		}
		out = append(out, sj)
	}
	return out, rows.Err()
}

// NextDueSchedulerTimeMS returns the earliest active next_run_at_ms, or nil if none.
func (s *Store) NextDueSchedulerTimeMS(ctx context.Context) (*int64, error) {
	var nextMS sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `
SELECT MIN(j.next_run_at_ms)
FROM scheduler_jobs j
INNER JOIN automations a ON a.id = j.automation_id
WHERE j.state = 'active' AND a.enabled = 1 AND a.deleted_at IS NULL`).Scan(&nextMS); err != nil {
		return nil, fmt.Errorf("store: query next due scheduler time: %w", err)
	}
	if !nextMS.Valid {
		return nil, nil
	}
	v := nextMS.Int64
	return &v, nil
}

// AdvanceSchedulerOnly advances next_run_at_ms (or marks completed/expired) and optionally records a skipped run.
func (s *Store) AdvanceSchedulerOnly(
	ctx context.Context,
	automationID string,
	scheduledAtMS int64,
	nextRunAtMS *int64,
	nextState string,
	recordSkipped bool,
	skipReason string,
) error {
	nowMS := s.nowMS()
	return s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
UPDATE scheduler_jobs SET state = ?, next_run_at_ms = ?, last_scheduled_ms = ?
WHERE automation_id = ?`, nextState, nextRunAtMS, scheduledAtMS, automationID); err != nil {
			return fmt.Errorf("store: advance scheduler_job %s: %w", automationID, err)
		}
		if !recordSkipped {
			return nil
		}
		errCode := "MISFIRE_EXPIRED"
		_, err := tx.ExecContext(ctx, `
INSERT OR IGNORE INTO automation_runs (
  id, automation_id, trigger_source, scheduled_at_ms, trigger_payload_json,
  status, attempt, summary, error_code, error_text, created_at, finished_at
) VALUES (?, ?, 'scheduled', ?, '{}', 'skipped', 0, ?, ?, ?, ?, ?)`,
			NewID(), automationID, scheduledAtMS, skipReason, errCode, skipReason, nowMS, nowMS,
		)
		return err
	})
}

// EnqueueScheduledRunTx atomically advances scheduler_jobs and inserts one queued run (at-most-once).
func (s *Store) EnqueueScheduledRunTx(
	ctx context.Context,
	automationID string,
	scheduledAtMS int64,
	nextRunAtMS *int64,
	nextState string,
	payloadJSON string,
) (AutomationRun, error) {
	if strings.TrimSpace(payloadJSON) == "" {
		payloadJSON = "{}"
	}
	var run AutomationRun
	nowMS := s.nowMS()
	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
UPDATE scheduler_jobs SET state = ?, next_run_at_ms = ?, last_scheduled_ms = ?
WHERE automation_id = ?`, nextState, nextRunAtMS, scheduledAtMS, automationID); err != nil {
			return fmt.Errorf("store: update scheduler_job %s: %w", automationID, err)
		}
		run = AutomationRun{
			ID:                 NewID(),
			AutomationID:       automationID,
			TriggerSource:      "scheduled",
			ScheduledAtMS:      &scheduledAtMS,
			TriggerPayloadJSON: payloadJSON,
			Status:             AutoRunQueued,
			CreatedAt:          timeFromMS(nowMS),
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO automation_runs (
  id, automation_id, trigger_source, scheduled_at_ms, trigger_payload_json,
  status, attempt, created_at
) VALUES (?, ?, 'scheduled', ?, ?, 'queued', 0, ?)`,
			run.ID, run.AutomationID, scheduledAtMS, payloadJSON, nowMS,
		); err != nil {
			if isSQLiteUniqueConstraint(err) {
				return ErrDuplicateTrigger
			}
			return fmt.Errorf("store: enqueue scheduled run: %w", err)
		}
		return nil
	})
	if err != nil {
		return AutomationRun{}, err
	}
	return run, nil
}

// EnqueueEventRunTx inserts a queued run for fs_watch, webhook, manual, or dry_run sources,
// enforcing max_runs_per_hour for automated event triggers.
func (s *Store) EnqueueEventRunTx(
	ctx context.Context,
	automationID, triggerSource string,
	manualReqID *string,
	payloadJSON string,
) (AutomationRun, error) {
	if strings.TrimSpace(payloadJSON) == "" {
		payloadJSON = "{}"
	}
	var run AutomationRun
	nowMS := s.nowMS()
	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		if triggerSource == "fs_watch" || triggerSource == "webhook" {
			var maxPerHour, recentCount int
			if err := tx.QueryRowContext(ctx,
				"SELECT max_runs_per_hour FROM automations WHERE id = ? AND deleted_at IS NULL",
				automationID,
			).Scan(&maxPerHour); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return ErrNotFound
				}
				return fmt.Errorf("store: load max_runs_per_hour: %w", err)
			}
			hourAgoMS := nowMS - 3600*1000
			if err := tx.QueryRowContext(ctx,
				"SELECT COUNT(*) FROM automation_runs WHERE automation_id = ? AND trigger_source IN ('fs_watch','webhook') AND created_at >= ?",
				automationID, hourAgoMS,
			).Scan(&recentCount); err != nil {
				return fmt.Errorf("store: count hourly runs: %w", err)
			}
			if recentCount >= maxPerHour {
				return ErrAutomationRateLimited
			}
		}
		run = AutomationRun{
			ID:                 NewID(),
			AutomationID:       automationID,
			TriggerSource:      triggerSource,
			ManualRequestID:    manualReqID,
			TriggerPayloadJSON: payloadJSON,
			Status:             AutoRunQueued,
			CreatedAt:          timeFromMS(nowMS),
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO automation_runs (
  id, automation_id, trigger_source, manual_request_id, trigger_payload_json,
  status, attempt, created_at
) VALUES (?, ?, ?, ?, ?, 'queued', 0, ?)`,
			run.ID, run.AutomationID, run.TriggerSource, run.ManualRequestID, payloadJSON, nowMS,
		); err != nil {
			if isSQLiteUniqueConstraint(err) {
				return ErrDuplicateTrigger
			}
			return fmt.Errorf("store: enqueue event run: %w", err)
		}
		return nil
	})
	if err != nil {
		return AutomationRun{}, err
	}
	return run, nil
}

// ClaimNextQueuedRunTx atomically claims the oldest queued run whose workspace is idle.
func (s *Store) ClaimNextQueuedRunTx(
	ctx context.Context,
	busyWorkspaces []string,
	allowBackground bool,
) (AutomationRun, Automation, bool, error) {
	var (
		claimed AutomationRun
		auto    Automation
		found   bool
	)
	nowMS := s.nowMS()
	busySet := make(map[string]struct{}, len(busyWorkspaces))
	for _, ws := range busyWorkspaces {
		busySet[ws] = struct{}{}
	}
	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		runningWS, err := loadRunningAutomationWorkspacesTx(ctx, tx)
		if err != nil {
			return err
		}
		for ws := range runningWS {
			busySet[ws] = struct{}{}
		}
		runID, autoID, ok, err := selectNextClaimableRunTx(ctx, tx, busySet, allowBackground, nowMS)
		if err != nil || !ok {
			return err
		}
		auto, err = scanAutomation(tx.QueryRowContext(ctx, automationSelectSQL+" WHERE id = ?", autoID))
		if err != nil {
			return fmt.Errorf("store: load claimed automation: %w", err)
		}
		claimed, err = scanAutomationRun(tx.QueryRowContext(ctx, `
UPDATE automation_runs
SET status = 'running', attempt = attempt + 1, started_at = COALESCE(started_at, ?)
WHERE id = ? AND status = 'queued'
RETURNING `+automationRunCols, nowMS, runID))
		if err != nil {
			return fmt.Errorf("store: mark run running: %w", err)
		}
		found = true
		return nil
	})
	return claimed, auto, found, err
}

func loadRunningAutomationWorkspacesTx(ctx context.Context, tx *sql.Tx) (map[string]struct{}, error) {
	rows, err := tx.QueryContext(ctx, `
SELECT DISTINCT a.workspace_path
FROM automation_runs r
INNER JOIN automations a ON a.id = r.automation_id
WHERE r.status = 'running'`)
	if err != nil {
		return nil, fmt.Errorf("store: query running automation workspaces: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]struct{})
	for rows.Next() {
		var ws string
		if err := rows.Scan(&ws); err != nil {
			return nil, err
		}
		out[ws] = struct{}{}
	}
	return out, rows.Err()
}

func selectNextClaimableRunTx(
	ctx context.Context,
	tx *sql.Tx,
	busy map[string]struct{},
	allowBackground bool,
	nowMS int64,
) (runID, autoID string, ok bool, err error) {
	query := `
SELECT r.id, r.automation_id, a.workspace_path
FROM automation_runs r
INNER JOIN automations a ON a.id = r.automation_id
WHERE r.status = 'queued' AND a.deleted_at IS NULL
  AND (r.next_attempt_at_ms IS NULL OR r.next_attempt_at_ms <= ?)
  AND r.attempt < COALESCE(NULLIF(a.max_attempts, 0), 2)`
	if !allowBackground {
		query += " AND r.trigger_source = 'manual'"
	}
	query += " ORDER BY CASE WHEN r.trigger_source = 'manual' THEN 0 ELSE 1 END, r.created_at ASC, r.id ASC LIMIT 32"
	rows, err := tx.QueryContext(ctx, query, nowMS)
	if err != nil {
		return "", "", false, fmt.Errorf("store: select claimable runs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var rid, aid, ws string
		if err := rows.Scan(&rid, &aid, &ws); err != nil {
			return "", "", false, err
		}
		if _, blocked := busy[ws]; blocked {
			continue
		}
		return rid, aid, true, nil
	}
	return "", "", false, rows.Err()
}
