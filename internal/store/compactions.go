package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// CommitCompaction atomically updates messages.compaction_state for summarized and dropped groups
// and inserts the resulting compactions row in one BEGIN IMMEDIATE transaction.
func (s *Store) CommitCompaction(
	ctx context.Context,
	sessionID string,
	summarizedMsgIDs, droppedMsgIDs []string,
	c Compaction,
) (Compaction, error) {
	if c.ID == "" {
		c.ID = NewID()
	}
	c.SessionID = sessionID
	if c.CreatedAt.IsZero() {
		c.CreatedAt = s.nowFn().UTC()
	}

	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		if err := markMessagesCompactionStateTx(ctx, tx, sessionID, summarizedMsgIDs, CompactionSummarized); err != nil {
			return err
		}
		if err := markMessagesCompactionStateTx(ctx, tx, sessionID, droppedMsgIDs, CompactionDropped); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO compactions (
  id, session_id, covers_through_seq, summary_text, fallback_used,
  archived_count, tokens_before, tokens_after, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			c.ID, c.SessionID, c.CoversThroughSeq, c.SummaryText, boolToInt(c.FallbackUsed),
			c.ArchivedCount, c.TokensBefore, c.TokensAfter, c.CreatedAt.UnixMilli(),
		); err != nil {
			return fmt.Errorf("store: insert compaction: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE sessions SET last_prompt_tokens = ?, updated_at = ? WHERE id = ?",
			max(c.TokensAfter, 0), s.nowMS(), sessionID,
		); err != nil {
			return fmt.Errorf("store: update session after compaction: %w", err)
		}
		return nil
	})
	if err != nil {
		return Compaction{}, err
	}
	return c, nil
}

// LatestCompaction returns the most recent compaction row for sessionID.
func (s *Store) LatestCompaction(ctx context.Context, sessionID string) (Compaction, bool, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT id, session_id, covers_through_seq, summary_text, fallback_used,
       archived_count, tokens_before, tokens_after, created_at
FROM compactions
WHERE session_id = ?
ORDER BY covers_through_seq DESC, created_at DESC
LIMIT 1`, sessionID)
	c, err := scanCompaction(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Compaction{}, false, nil
		}
		return Compaction{}, false, fmt.Errorf("store: latest compaction: %w", err)
	}
	return c, true, nil
}

// ListCompactions returns all compaction records for sessionID ordered chronologically.
func (s *Store) ListCompactions(ctx context.Context, sessionID string) ([]Compaction, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, session_id, covers_through_seq, summary_text, fallback_used,
       archived_count, tokens_before, tokens_after, created_at
FROM compactions
WHERE session_id = ?
ORDER BY covers_through_seq ASC, created_at ASC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("store: list compactions: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]Compaction, 0)
	for rows.Next() {
		c, err := scanCompaction(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan compaction: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate compactions: %w", err)
	}
	return out, nil
}

func markMessagesCompactionStateTx(
	ctx context.Context,
	tx *sql.Tx,
	sessionID string,
	msgIDs []string,
	state CompactionState,
) error {
	for _, msgID := range msgIDs {
		if _, err := tx.ExecContext(ctx,
			"UPDATE messages SET compaction_state = ? WHERE id = ? AND session_id = ?",
			string(state), msgID, sessionID,
		); err != nil {
			return fmt.Errorf("store: mark message %s %s: %w", msgID, state, err)
		}
	}
	return nil
}

func scanCompaction(r rowScanner) (Compaction, error) {
	var (
		c            Compaction
		fallbackUsed int
		createdMS    int64
	)
	err := r.Scan(
		&c.ID, &c.SessionID, &c.CoversThroughSeq, &c.SummaryText,
		&fallbackUsed, &c.ArchivedCount, &c.TokensBefore, &c.TokensAfter, &createdMS,
	)
	if err != nil {
		return Compaction{}, err
	}
	c.FallbackUsed = fallbackUsed != 0
	c.CreatedAt = timeFromMS(createdMS)
	return c, nil
}
