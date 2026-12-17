package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// UpsertSessionPlan stores or replaces the active plan checklist for plan.SessionID.
func (s *Store) UpsertSessionPlan(ctx context.Context, plan SessionPlan) (SessionPlan, error) {
	if plan.SessionID == "" {
		return SessionPlan{}, fmt.Errorf("%w: empty session_id", ErrNotFound)
	}
	if plan.UpdatedAt.IsZero() {
		plan.UpdatedAt = s.nowFn().UTC()
	}
	if plan.Items == nil {
		plan.Items = []PlanItem{}
	}
	itemsBytes, err := json.Marshal(plan.Items)
	if err != nil {
		return SessionPlan{}, fmt.Errorf("store: marshal plan items: %w", err)
	}
	nowMS := plan.UpdatedAt.UTC().UnixMilli()

	err = s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		var exists int
		if qErr := tx.QueryRowContext(ctx, "SELECT 1 FROM sessions WHERE id = ?", plan.SessionID).Scan(&exists); qErr != nil {
			if errors.Is(qErr, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("store: verify session %s for plan: %w", plan.SessionID, qErr)
		}
		_, execErr := tx.ExecContext(ctx, `
INSERT INTO session_plans (session_id, title, items_json, updated_at)
VALUES (?, ?, ?, ?)
ON CONFLICT(session_id) DO UPDATE SET
  title = excluded.title,
  items_json = excluded.items_json,
  updated_at = excluded.updated_at`,
			plan.SessionID, plan.Title, string(itemsBytes), nowMS,
		)
		if execErr != nil {
			return fmt.Errorf("store: upsert session_plan %s: %w", plan.SessionID, execErr)
		}
		return nil
	})
	if err != nil {
		return SessionPlan{}, err
	}
	return plan, nil
}

// GetSessionPlan returns the persisted plan for sessionID, or (zero, false, nil) if none exists.
func (s *Store) GetSessionPlan(ctx context.Context, sessionID string) (SessionPlan, bool, error) {
	var (
		plan      SessionPlan
		itemsJSON string
		updatedMS int64
	)
	err := s.db.QueryRowContext(ctx, `
SELECT session_id, title, items_json, updated_at
FROM session_plans
WHERE session_id = ?`, sessionID,
	).Scan(&plan.SessionID, &plan.Title, &itemsJSON, &updatedMS)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return SessionPlan{}, false, nil
		}
		return SessionPlan{}, false, fmt.Errorf("store: get session_plan %s: %w", sessionID, err)
	}
	plan.UpdatedAt = timeFromMS(updatedMS)
	if err := json.Unmarshal([]byte(itemsJSON), &plan.Items); err != nil {
		return SessionPlan{}, false, fmt.Errorf("store: decode session_plan items %s: %w", sessionID, err)
	}
	if plan.Items == nil {
		plan.Items = []PlanItem{}
	}
	return plan, true, nil
}
