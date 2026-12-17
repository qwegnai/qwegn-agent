package store

import (
	"context"
	"database/sql"
	"fmt"
)

// RecoverOnBoot transitions interrupted runs, approvals, and sessions atomically on startup
// without modifying paused, error, or archived sessions.
func (s *Store) RecoverOnBoot(ctx context.Context) (RecoveryReport, error) {
	nowMS := s.nowMS()
	var report RecoveryReport

	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
UPDATE tool_runs
SET status = 'cancelled',
    error_code = COALESCE(error_code, 'DAEMON_RESTARTED'),
    finished_at = COALESCE(finished_at, ?)
WHERE status IN ('running', 'pending_approval')`, nowMS)
		if err != nil {
			return fmt.Errorf("store: recover tool_runs: %w", err)
		}
		if n, err := res.RowsAffected(); err == nil {
			report.CancelledToolRuns = int(n)
		}

		res, err = tx.ExecContext(ctx, `
UPDATE approvals
SET decision = 'expired',
    decided_at = COALESCE(decided_at, ?)
WHERE decision = 'pending'`, nowMS)
		if err != nil {
			return fmt.Errorf("store: recover approvals: %w", err)
		}
		if n, err := res.RowsAffected(); err == nil {
			report.ExpiredApprovals = int(n)
		}

		res, err = tx.ExecContext(ctx, `
UPDATE user_questions
SET status = 'expired',
    answered_at = COALESCE(answered_at, ?)
WHERE status = 'pending'`, nowMS)
		if err != nil {
			return fmt.Errorf("store: recover user_questions: %w", err)
		}
		if n, err := res.RowsAffected(); err == nil {
			report.ExpiredQuestions = int(n)
		}

		res, err = tx.ExecContext(ctx, `
UPDATE agent_runs
SET status = 'cancelled',
    error_text = COALESCE(error_text, 'daemon restarted'),
    finished_at = COALESCE(finished_at, ?)
WHERE status IN ('queued', 'running')`, nowMS)
		if err != nil {
			return fmt.Errorf("store: recover agent_runs: %w", err)
		}
		if n, err := res.RowsAffected(); err == nil {
			report.CancelledAgentRuns = int(n)
		}

		res, err = tx.ExecContext(ctx, `
UPDATE sessions
SET status = 'idle',
    interrupted_on_restart = 1,
    updated_at = ?
WHERE status IN ('running', 'awaiting_approval')`, nowMS)
		if err != nil {
			return fmt.Errorf("store: recover sessions: %w", err)
		}
		if n, err := res.RowsAffected(); err == nil {
			report.ResetSessions = int(n)
		}
		return nil
	})
	if err != nil {
		return RecoveryReport{}, err
	}
	return report, nil
}
