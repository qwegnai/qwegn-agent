package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// UpsertSessionArtifact inserts a new artifact row or updates an existing row keyed by
// (session_id, rel_path). When sha256 changes, the previous blob_id shifts into prev_blob_id
// and version increments by 1; existing origin_* fields are preserved when incoming values are nil.
func (s *Store) UpsertSessionArtifact(ctx context.Context, art SessionArtifact) (SessionArtifact, error) {
	if strings.TrimSpace(art.SessionID) == "" || strings.TrimSpace(art.RelPath) == "" {
		return SessionArtifact{}, fmt.Errorf("%w: artifact session_id and rel_path are required", ErrConflict)
	}
	now := s.nowFn().UTC()
	if art.ID == "" {
		art.ID = NewID()
	}
	if art.Version < 1 {
		art.Version = 1
	}
	if art.CreatedAt.IsZero() {
		art.CreatedAt = now
	}
	if art.UpdatedAt.IsZero() {
		art.UpdatedAt = now
	}

	var saved SessionArtifact
	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		existing, found, err := getArtifactByPathTx(ctx, tx, art.SessionID, art.RelPath)
		if err != nil {
			return err
		}
		if !found {
			if err := insertArtifactTx(ctx, tx, art); err != nil {
				return err
			}
			saved = art
			return nil
		}
		next := mergeArtifactUpdate(existing, art)
		if err := updateArtifactTx(ctx, tx, next); err != nil {
			return err
		}
		saved = next
		return nil
	})
	if err != nil {
		return SessionArtifact{}, err
	}
	return saved, nil
}

func insertArtifactTx(ctx context.Context, tx *sql.Tx, art SessionArtifact) error {
	if _, err := tx.ExecContext(ctx, `
INSERT INTO session_artifacts (
  id, session_id, rel_path, title, kind, mime, size_bytes, mtime_ms, sha256,
  blob_id, prev_blob_id, version, origin_turn_id, origin_msg_id, origin_tool_run_id,
  created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		art.ID, art.SessionID, art.RelPath, art.Title, string(art.Kind), art.MIME,
		art.SizeBytes, art.MTimeMS, art.SHA256, art.BlobID, art.PrevBlobID, art.Version,
		art.OriginTurnID, art.OriginMsgID, art.OriginToolRunID,
		art.CreatedAt.UnixMilli(), art.UpdatedAt.UnixMilli(),
	); err != nil {
		return fmt.Errorf("store: insert session_artifact %s: %w", art.RelPath, err)
	}
	return nil
}

func updateArtifactTx(ctx context.Context, tx *sql.Tx, next SessionArtifact) error {
	if _, err := tx.ExecContext(ctx, `
UPDATE session_artifacts
SET title = ?, kind = ?, mime = ?, size_bytes = ?, mtime_ms = ?, sha256 = ?,
    blob_id = ?, prev_blob_id = ?, version = ?, origin_turn_id = ?, origin_msg_id = ?,
    origin_tool_run_id = ?, updated_at = ?
WHERE id = ?`,
		next.Title, string(next.Kind), next.MIME, next.SizeBytes, next.MTimeMS, next.SHA256,
		next.BlobID, next.PrevBlobID, next.Version, next.OriginTurnID, next.OriginMsgID,
		next.OriginToolRunID, next.UpdatedAt.UnixMilli(), next.ID,
	); err != nil {
		return fmt.Errorf("store: update session_artifact %s: %w", next.ID, err)
	}
	return nil
}

func mergeArtifactUpdate(existing, incoming SessionArtifact) SessionArtifact {
	next := existing
	next.Title = incoming.Title
	next.Kind = incoming.Kind
	next.MIME = incoming.MIME
	next.SizeBytes = incoming.SizeBytes
	next.MTimeMS = incoming.MTimeMS
	next.UpdatedAt = incoming.UpdatedAt
	if incoming.SHA256 != existing.SHA256 {
		next.PrevBlobID = pickPrevBlobID(existing.BlobID, incoming.PrevBlobID)
		next.SHA256 = incoming.SHA256
		next.BlobID = incoming.BlobID
		next.Version = existing.Version + 1
	} else if existing.BlobID == nil && incoming.BlobID != nil {
		next.BlobID = incoming.BlobID
	}
	if nonEmptyPtr(incoming.OriginTurnID) {
		next.OriginTurnID = incoming.OriginTurnID
	}
	if nonEmptyPtr(incoming.OriginMsgID) {
		next.OriginMsgID = incoming.OriginMsgID
	}
	if nonEmptyPtr(incoming.OriginToolRunID) {
		next.OriginToolRunID = incoming.OriginToolRunID
	}
	return next
}

func pickPrevBlobID(existingBlobID, incomingPrev *string) *string {
	if nonEmptyPtr(existingBlobID) {
		prev := *existingBlobID
		return &prev
	}
	if nonEmptyPtr(incomingPrev) {
		return incomingPrev
	}
	return nil
}

func nonEmptyPtr(p *string) bool {
	return p != nil && *p != ""
}

// ListSessionArtifacts returns all indexed deliverables for sessionID ordered newest first.
func (s *Store) ListSessionArtifacts(ctx context.Context, sessionID string) ([]SessionArtifact, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, session_id, rel_path, title, kind, mime, size_bytes, mtime_ms, sha256,
       blob_id, prev_blob_id, version, origin_turn_id, origin_msg_id, origin_tool_run_id,
       created_at, updated_at
FROM session_artifacts
WHERE session_id = ?
ORDER BY updated_at DESC, id DESC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("store: list session_artifacts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]SessionArtifact, 0)
	for rows.Next() {
		art, err := scanSessionArtifact(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, art)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: scan session_artifacts: %w", err)
	}
	return out, nil
}

// CountSessionArtifacts returns the number of indexed deliverables for sessionID.
func (s *Store) CountSessionArtifacts(ctx context.Context, sessionID string) (int, error) {
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_artifacts WHERE session_id = ?`, sessionID).Scan(&count); err != nil {
		return 0, fmt.Errorf("store: count session_artifacts: %w", err)
	}
	return count, nil
}

// GetSessionArtifact returns one artifact row by ID and session ownership.
func (s *Store) GetSessionArtifact(ctx context.Context, sessionID, artifactID string) (SessionArtifact, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT id, session_id, rel_path, title, kind, mime, size_bytes, mtime_ms, sha256,
       blob_id, prev_blob_id, version, origin_turn_id, origin_msg_id, origin_tool_run_id,
       created_at, updated_at
FROM session_artifacts
WHERE session_id = ? AND id = ?`, sessionID, artifactID)
	art, err := scanSessionArtifact(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return SessionArtifact{}, ErrNotFound
		}
		return SessionArtifact{}, err
	}
	return art, nil
}

// DeleteSessionArtifact deletes one artifact row by ID and sessionID.
func (s *Store) DeleteSessionArtifact(ctx context.Context, sessionID, artifactID string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM session_artifacts WHERE session_id = ? AND id = ?`, sessionID, artifactID)
	if err != nil {
		return fmt.Errorf("store: delete session_artifact %s: %w", artifactID, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteSessionArtifactByPath removes the row matching (session_id, rel_path) if present.
func (s *Store) DeleteSessionArtifactByPath(ctx context.Context, sessionID, relPath string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM session_artifacts WHERE session_id = ? AND rel_path = ?`, sessionID, relPath)
	if err != nil {
		return fmt.Errorf("store: delete session_artifact path %s: %w", relPath, err)
	}
	return nil
}

type artifactScanner interface {
	Scan(dest ...any) error
}

func getArtifactByPathTx(ctx context.Context, tx *sql.Tx, sessionID, relPath string) (SessionArtifact, bool, error) {
	row := tx.QueryRowContext(ctx, `
SELECT id, session_id, rel_path, title, kind, mime, size_bytes, mtime_ms, sha256,
       blob_id, prev_blob_id, version, origin_turn_id, origin_msg_id, origin_tool_run_id,
       created_at, updated_at
FROM session_artifacts
WHERE session_id = ? AND rel_path = ?`, sessionID, relPath)
	art, err := scanSessionArtifact(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return SessionArtifact{}, false, nil
		}
		return SessionArtifact{}, false, err
	}
	return art, true, nil
}

func scanSessionArtifact(row artifactScanner) (SessionArtifact, error) {
	var (
		art                                             SessionArtifact
		kind                                            string
		blobID, prevBlobID, origTurn, origMsg, origTool sql.NullString
		createdMS, updatedMS                            int64
	)
	if err := row.Scan(
		&art.ID, &art.SessionID, &art.RelPath, &art.Title, &kind, &art.MIME,
		&art.SizeBytes, &art.MTimeMS, &art.SHA256, &blobID, &prevBlobID, &art.Version,
		&origTurn, &origMsg, &origTool, &createdMS, &updatedMS,
	); err != nil {
		return SessionArtifact{}, err
	}
	art.Kind = ArtifactKind(kind)
	art.BlobID = nullStringPtr(blobID)
	art.PrevBlobID = nullStringPtr(prevBlobID)
	art.OriginTurnID = nullStringPtr(origTurn)
	art.OriginMsgID = nullStringPtr(origMsg)
	art.OriginToolRunID = nullStringPtr(origTool)
	art.CreatedAt = timeFromMS(createdMS)
	art.UpdatedAt = timeFromMS(updatedMS)
	return art, nil
}
