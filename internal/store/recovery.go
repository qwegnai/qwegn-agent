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
		stmts := []struct {
			label string
			query string
			dst   *int
		}{
			{"tool_runs", `UPDATE tool_runs SET status = 'cancelled', error_code = COALESCE(error_code, 'DAEMON_RESTARTED'), finished_at = COALESCE(finished_at, ?) WHERE status IN ('running', 'pending_approval')`, &report.CancelledToolRuns},
			{"approvals", `UPDATE approvals SET decision = 'expired', decided_at = COALESCE(decided_at, ?) WHERE decision = 'pending'`, &report.ExpiredApprovals},
			{"user_questions", `UPDATE user_questions SET status = 'expired', answered_at = COALESCE(answered_at, ?) WHERE status = 'pending'`, &report.ExpiredQuestions},
			{"secret_requests", `UPDATE secret_requests SET status = 'expired', resolved_at = COALESCE(resolved_at, ?) WHERE status = 'pending'`, &report.ExpiredSecretRequests},
			{"agent_runs", `UPDATE agent_runs SET status = 'cancelled', error_text = COALESCE(error_text, 'daemon restarted'), finished_at = COALESCE(finished_at, ?) WHERE status IN ('queued', 'running')`, &report.CancelledAgentRuns},
			{"automation_runs", `UPDATE automation_runs SET status = 'cancelled', error_code = COALESCE(error_code, 'DAEMON_RESTARTED'), error_text = COALESCE(error_text, 'daemon restarted'), finished_at = COALESCE(finished_at, ?) WHERE status = 'running'`, &report.CancelledAutomationRuns},
			{"automation_steps", `UPDATE automation_steps SET status = 'failed', error_text = COALESCE(error_text, 'daemon restarted'), finished_at = COALESCE(finished_at, ?) WHERE status = 'running'`, &report.FailedAutomationSteps},
			{"sessions", `UPDATE sessions SET status = 'idle', interrupted_on_restart = 1, updated_at = ? WHERE status IN ('running', 'awaiting_approval')`, &report.ResetSessions},
		}
		for _, st := range stmts {
			res, err := tx.ExecContext(ctx, st.query, nowMS)
			if err != nil {
				return fmt.Errorf("store: recover %s: %w", st.label, err)
			}
			if n, err := res.RowsAffected(); err == nil {
				*st.dst = int(n)
			}
		}
		return nil
	})
	if err != nil {
		return RecoveryReport{}, err
	}
	return report, nil
}
