package store

import (
	"context"
	"database/sql"
	"fmt"
)

// AppendMessage inserts a message and its ordered parts atomically, assigning the next contiguous seq when msg.Seq <= 0.
func (s *Store) AppendMessage(ctx context.Context, msg Message, parts []MessagePart) (Message, error) {
	if msg.ID == "" {
		msg.ID = NewID()
	}
	if msg.CompactionState == "" {
		msg.CompactionState = CompactionActive
	}
	if msg.CreatedAt.IsZero() {
		msg.CreatedAt = s.nowFn().UTC()
	}

	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		if msg.Seq <= 0 {
			var maxSeq int
			if err := tx.QueryRowContext(ctx,
				"SELECT COALESCE(MAX(seq), 0) FROM messages WHERE session_id = ?",
				msg.SessionID,
			).Scan(&maxSeq); err != nil {
				return fmt.Errorf("store: next message seq: %w", err)
			}
			msg.Seq = maxSeq + 1
		}
		if err := insertMessageAndPartsTx(ctx, tx, msg, parts); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE sessions SET updated_at = ? WHERE id = ?",
			s.nowMS(), msg.SessionID,
		); err != nil {
			return fmt.Errorf("store: touch session updated_at: %w", err)
		}
		return nil
	})
	if err != nil {
		return Message{}, err
	}
	return msg, nil
}

// ListMessages returns all messages for sessionID ordered by seq ASC alongside parts keyed by message ID.
func (s *Store) ListMessages(ctx context.Context, sessionID string) ([]Message, map[string][]MessagePart, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, session_id, seq, role, qwg_node_id, qwg_response_id, compaction_state, usage_json, created_at
FROM messages
WHERE session_id = ?
ORDER BY seq ASC`, sessionID)
	if err != nil {
		return nil, nil, fmt.Errorf("store: list messages: %w", err)
	}
	defer func() { _ = rows.Close() }()

	msgs := make([]Message, 0)
	for rows.Next() {
		var (
			m         Message
			role      string
			nodeID    sql.NullString
			respID    sql.NullString
			compState string
			usageJSON sql.NullString
			createdMS int64
		)
		if err := rows.Scan(&m.ID, &m.SessionID, &m.Seq, &role, &nodeID, &respID, &compState, &usageJSON, &createdMS); err != nil {
			return nil, nil, fmt.Errorf("store: scan message: %w", err)
		}
		m.Role = MessageRole(role)
		m.QwgNodeID = nullStringPtr(nodeID)
		m.QwgResponseID = nullStringPtr(respID)
		m.CompactionState = CompactionState(compState)
		m.UsageJSON = nullStringPtr(usageJSON)
		m.CreatedAt = timeFromMS(createdMS)
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("store: iterate messages: %w", err)
	}

	partsByMsg, err := s.listPartsForSession(ctx, sessionID)
	if err != nil {
		return nil, nil, err
	}
	return msgs, partsByMsg, nil
}

func (s *Store) listPartsForSession(ctx context.Context, sessionID string) (map[string][]MessagePart, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT p.id, p.message_id, p.seq, p.kind, p.text_body, p.payload_json, p.blob_id
FROM message_parts p
INNER JOIN messages m ON m.id = p.message_id
WHERE m.session_id = ?
ORDER BY m.seq ASC, p.seq ASC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("store: list message_parts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string][]MessagePart)
	for rows.Next() {
		var (
			p       MessagePart
			kind    string
			text    sql.NullString
			payload sql.NullString
			blobID  sql.NullString
		)
		if err := rows.Scan(&p.ID, &p.MessageID, &p.Seq, &kind, &text, &payload, &blobID); err != nil {
			return nil, fmt.Errorf("store: scan message_part: %w", err)
		}
		p.Kind = PartKind(kind)
		p.TextBody = nullStringPtr(text)
		p.PayloadJSON = nullStringPtr(payload)
		p.BlobID = nullStringPtr(blobID)
		out[p.MessageID] = append(out[p.MessageID], p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate message_parts: %w", err)
	}
	return out, nil
}

func insertMessageAndPartsTx(ctx context.Context, tx *sql.Tx, msg Message, parts []MessagePart) error {
	_, err := tx.ExecContext(ctx, `
INSERT INTO messages (
  id, session_id, seq, role, qwg_node_id, qwg_response_id, compaction_state, usage_json, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		msg.ID, msg.SessionID, msg.Seq, string(msg.Role), msg.QwgNodeID,
		msg.QwgResponseID, string(msg.CompactionState), msg.UsageJSON, msg.CreatedAt.UnixMilli(),
	)
	if err != nil {
		return fmt.Errorf("store: insert message %s: %w", msg.ID, err)
	}

	for i, part := range parts {
		if part.ID == "" {
			part.ID = NewID()
		}
		part.MessageID = msg.ID
		if part.Seq <= 0 {
			part.Seq = i + 1
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO message_parts (id, message_id, seq, kind, text_body, payload_json, blob_id)
VALUES (?, ?, ?, ?, ?, ?, ?)`,
			part.ID, part.MessageID, part.Seq, string(part.Kind),
			part.TextBody, part.PayloadJSON, part.BlobID,
		); err != nil {
			return fmt.Errorf("store: insert message_part %s: %w", part.ID, err)
		}
	}
	return nil
}

// DeleteMessagesFromSeq removes all messages from seq >= fromSeq (cascading parts, tool_runs, and approvals),
// removes invalidated compactions, and resets session status to idle.
func (s *Store) DeleteMessagesFromSeq(ctx context.Context, sessionID string, fromSeq int) (int, error) {
	var removed int64
	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			"DELETE FROM messages WHERE session_id = ? AND seq >= ?",
			sessionID, fromSeq,
		)
		if err != nil {
			return fmt.Errorf("store: delete messages from seq %d: %w", fromSeq, err)
		}
		removed, _ = res.RowsAffected()
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM compactions WHERE session_id = ? AND covers_through_seq >= ?",
			sessionID, fromSeq,
		); err != nil {
			return fmt.Errorf("store: delete invalidated compactions: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
UPDATE sessions
SET status = 'idle',
    pause_reason = NULL,
    qwg_node_id = (
      SELECT qwg_node_id FROM messages
      WHERE session_id = ? AND qwg_node_id IS NOT NULL
      ORDER BY seq DESC LIMIT 1
    ),
    updated_at = ?
WHERE id = ?`,
			sessionID, s.nowMS(), sessionID,
		); err != nil {
			return fmt.Errorf("store: reset session after turn undo: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return int(removed), nil
}

// CloneActiveMessages copies active messages and their ordered parts from srcSessionID into dstSessionID
// and records sessions.fork_from_seq on dstSessionID for Radix KV prefix reuse.
func (s *Store) CloneActiveMessages(ctx context.Context, srcSessionID, dstSessionID string) (int, error) {
	msgs, partsByMsg, err := s.ListMessages(ctx, srcSessionID)
	if err != nil {
		return 0, err
	}

	maxSeq := 0
	err = s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		for _, m := range msgs {
			if m.CompactionState != CompactionActive {
				continue
			}
			if m.Seq > maxSeq {
				maxSeq = m.Seq
			}
			srcParts := partsByMsg[m.ID]
			clonedParts := make([]MessagePart, 0, len(srcParts))
			for _, p := range srcParts {
				clonedParts = append(clonedParts, MessagePart{
					ID:          NewID(),
					Seq:         p.Seq,
					Kind:        p.Kind,
					TextBody:    p.TextBody,
					PayloadJSON: p.PayloadJSON,
					BlobID:      p.BlobID,
				})
			}
			clonedMsg := Message{
				ID:              NewID(),
				SessionID:       dstSessionID,
				Seq:             m.Seq,
				Role:            m.Role,
				QwgNodeID:       m.QwgNodeID,
				QwgResponseID:   m.QwgResponseID,
				CompactionState: CompactionActive,
				UsageJSON:       m.UsageJSON,
				CreatedAt:       m.CreatedAt,
			}
			if err := insertMessageAndPartsTx(ctx, tx, clonedMsg, clonedParts); err != nil {
				return err
			}
		}
		if maxSeq > 0 {
			if _, err := tx.ExecContext(ctx,
				"UPDATE sessions SET fork_from_seq = ?, updated_at = ? WHERE id = ?",
				maxSeq, s.nowMS(), dstSessionID,
			); err != nil {
				return fmt.Errorf("store: update fork_from_seq: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return maxSeq, nil
}
