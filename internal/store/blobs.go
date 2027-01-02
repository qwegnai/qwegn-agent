package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

const (
	// MaxBlobDownloadBytes caps single-request full blob retrieval at 16 MiB.
	MaxBlobDownloadBytes = 16 * 1024 * 1024
	orphanBlobMinAge     = time.Hour
)

// ValidateSHA256 reports whether s is a 64-character lowercase hex SHA-256 digest.
func ValidateSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		isDigit := c >= '0' && c <= '9'
		isHex := c >= 'a' && c <= 'f'
		if !isDigit && !isHex {
			return false
		}
	}
	return true
}

// PutBlob writes data atomically to blobs/<sha[:2]>/<sha> (0o600) and upserts the blobs row,
// refreshing created_at on conflict so concurrent GC never reaps a re-inserted blob.
func (s *Store) PutBlob(ctx context.Context, purpose BlobPurpose, mime, name string, data []byte) (Blob, error) {
	sum := sha256.Sum256(data)
	shaHex := hex.EncodeToString(sum[:])

	// Hold shared lock across atomic disk write + DB upsert so exclusive SweepUnreferencedBlobs
	// cannot unlink a concurrently re-referenced blob file between DB commit and disk removal.
	s.blobMu.RLock()
	defer s.blobMu.RUnlock()

	if err := s.writeBlobFileAtomic(shaHex, data); err != nil {
		return Blob{}, err
	}

	now := s.nowFn().UTC()
	var namePtr *string
	if name != "" {
		n := name
		namePtr = &n
	}
	blob := Blob{
		SHA256:    shaHex,
		Purpose:   purpose,
		MIME:      mime,
		Bytes:     int64(len(data)),
		Name:      namePtr,
		CreatedAt: now,
	}

	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
INSERT INTO blobs (sha256, purpose, mime, bytes, name, created_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(sha256) DO UPDATE SET created_at = excluded.created_at`,
			blob.SHA256, string(blob.Purpose), blob.MIME, blob.Bytes, blob.Name, blob.CreatedAt.UnixMilli(),
		)
		if err != nil {
			return fmt.Errorf("store: upsert blob %s: %w", blob.SHA256, err)
		}
		return nil
	})
	if err != nil {
		return Blob{}, err
	}
	return blob, nil
}

// GetBlob retrieves blob metadata and full contents (up to MaxBlobDownloadBytes).
func (s *Store) GetBlob(ctx context.Context, sha256Hex string) (Blob, []byte, error) {
	return s.GetBlobRange(ctx, sha256Hex, 0, MaxBlobDownloadBytes)
}

// GetBlobRange retrieves blob metadata and a bounded byte slice [offset, offset+limit).
func (s *Store) GetBlobRange(ctx context.Context, sha256Hex string, offset, limit int64) (Blob, []byte, error) {
	if !ValidateSHA256(sha256Hex) {
		return Blob{}, nil, ErrNotFound
	}
	if offset < 0 {
		offset = 0
	}
	if limit < 0 || limit > MaxBlobDownloadBytes {
		limit = MaxBlobDownloadBytes
	}

	blob, err := s.getBlobMeta(ctx, sha256Hex)
	if err != nil {
		return Blob{}, nil, err
	}

	root, err := os.OpenRoot(s.blobsDir)
	if err != nil {
		return Blob{}, nil, fmt.Errorf("store: open blobs root: %w", err)
	}
	defer func() { _ = root.Close() }()

	relPath := filepath.Join(sha256Hex[:2], sha256Hex)
	f, err := root.Open(relPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Blob{}, nil, ErrNotFound
		}
		return Blob{}, nil, fmt.Errorf("store: open blob %s: %w", sha256Hex, err)
	}
	defer func() { _ = f.Close() }()

	if offset >= blob.Bytes || limit == 0 {
		return blob, []byte{}, nil
	}
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return Blob{}, nil, fmt.Errorf("store: seek blob %s: %w", sha256Hex, err)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return Blob{}, nil, fmt.Errorf("store: read blob %s: %w", sha256Hex, err)
	}
	return blob, data, nil
}

// BlobOwnedBySession reports whether sha256Hex is referenced by any message_part, tool_run,
// session_artifact, or agent_run (including archived attempts_json and sibling subagents).
func (s *Store) BlobOwnedBySession(ctx context.Context, sessionID, sha256Hex string) (bool, error) {
	if !ValidateSHA256(sha256Hex) || sessionID == "" {
		return false, nil
	}
	var found int
	err := s.db.QueryRowContext(ctx, `
SELECT 1 FROM tool_runs
WHERE session_id = ? AND (output_blob_id = ? OR before_blob_id = ? OR after_blob_id = ?)
UNION
SELECT 1 FROM message_parts p
INNER JOIN messages m ON m.id = p.message_id
WHERE m.session_id = ? AND p.blob_id = ?
UNION
SELECT 1 FROM session_artifacts
WHERE session_id = ? AND (blob_id = ? OR prev_blob_id = ?)
UNION
SELECT 1 FROM agent_runs
WHERE (parent_session_id = ? OR child_session_id = ? OR parent_session_id = (SELECT parent_session_id FROM sessions WHERE id = ?))
  AND (
    output_blob_id = ?
    OR EXISTS (
      SELECT 1 FROM json_each(agent_runs.attempts_json)
      WHERE json_extract(value, '$.output_blob_id') = ?
    )
  )
LIMIT 1`,
		sessionID, sha256Hex, sha256Hex, sha256Hex,
		sessionID, sha256Hex,
		sessionID, sha256Hex, sha256Hex,
		sessionID, sessionID, sessionID, sha256Hex, sha256Hex,
	).Scan(&found)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("store: check blob ownership: %w", err)
	}
	return found == 1, nil
}

// SweepUnreferencedBlobs deletes unreferenced blobs older than olderThan inside BEGIN IMMEDIATE
// and removes their disk files (plus orphan files older than 1 hour) via os.OpenRoot.
func (s *Store) SweepUnreferencedBlobs(ctx context.Context, olderThan time.Time) ([]string, error) {
	// Exclusive lock serializes DB DELETE + disk unlink + orphan sweep against concurrent PutBlob.
	s.blobMu.Lock()
	defer s.blobMu.Unlock()

	cutoffMS := olderThan.UTC().UnixMilli()
	var removed []string

	err := s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
DELETE FROM blobs
WHERE created_at < ?
  AND NOT EXISTS (SELECT 1 FROM message_parts WHERE blob_id = blobs.sha256)
  AND NOT EXISTS (SELECT 1 FROM tool_runs WHERE output_blob_id = blobs.sha256)
  AND NOT EXISTS (SELECT 1 FROM tool_runs WHERE before_blob_id = blobs.sha256)
  AND NOT EXISTS (SELECT 1 FROM tool_runs WHERE after_blob_id = blobs.sha256)
  AND NOT EXISTS (SELECT 1 FROM automation_steps WHERE output_blob_sha256 = blobs.sha256)
  AND NOT EXISTS (SELECT 1 FROM session_artifacts WHERE blob_id = blobs.sha256 OR prev_blob_id = blobs.sha256)
  AND NOT EXISTS (SELECT 1 FROM agent_runs WHERE output_blob_id = blobs.sha256)
  AND NOT EXISTS (
    SELECT 1 FROM agent_runs, json_each(agent_runs.attempts_json)
    WHERE json_extract(value, '$.output_blob_id') = blobs.sha256
  )
RETURNING sha256`, cutoffMS)
		if err != nil {
			return fmt.Errorf("store: sweep blobs sql: %w", err)
		}
		defer func() { _ = rows.Close() }()

		for rows.Next() {
			var sha string
			if err := rows.Scan(&sha); err != nil {
				return fmt.Errorf("store: scan swept blob: %w", err)
			}
			removed = append(removed, sha)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}

	root, err := os.OpenRoot(s.blobsDir)
	if err != nil {
		return removed, fmt.Errorf("store: open blobs root for GC: %w", err)
	}
	defer func() { _ = root.Close() }()

	for _, sha := range removed {
		if !ValidateSHA256(sha) {
			continue
		}
		rel := filepath.Join(sha[:2], sha)
		if err := root.Remove(rel); err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, fmt.Errorf("store: remove swept blob %s: %w", sha, err)
		}
	}

	if err := s.sweepOrphanBlobFiles(ctx, root); err != nil {
		return removed, err
	}
	return removed, nil
}

func (s *Store) getBlobMeta(ctx context.Context, sha256Hex string) (Blob, error) {
	var (
		b         Blob
		purpose   string
		name      sql.NullString
		createdMS int64
	)
	err := s.db.QueryRowContext(ctx, `
SELECT sha256, purpose, mime, bytes, name, created_at FROM blobs WHERE sha256 = ?`, sha256Hex,
	).Scan(&b.SHA256, &purpose, &b.MIME, &b.Bytes, &name, &createdMS)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Blob{}, ErrNotFound
		}
		return Blob{}, fmt.Errorf("store: get blob meta %s: %w", sha256Hex, err)
	}
	b.Purpose = BlobPurpose(purpose)
	b.Name = nullStringPtr(name)
	b.CreatedAt = timeFromMS(createdMS)
	return b, nil
}

func (s *Store) writeBlobFileAtomic(shaHex string, data []byte) error {
	shardDir := filepath.Join(s.blobsDir, shaHex[:2])
	if err := ensurePrivateDir(shardDir); err != nil {
		return err
	}
	dstPath := filepath.Join(shardDir, shaHex)
	if info, err := os.Lstat(dstPath); err == nil && info.Mode().IsRegular() && info.Size() == int64(len(data)) {
		return nil
	}

	tmp, err := os.CreateTemp(shardDir, ".blob.*.tmp")
	if err != nil {
		return fmt.Errorf("store: create temp blob: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("store: chmod temp blob: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("store: write temp blob: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("store: sync temp blob: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("store: close temp blob: %w", err)
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return fmt.Errorf("store: rename blob %s: %w", shaHex, err)
	}
	cleanup = false
	return syncDir(shardDir)
}

func (s *Store) sweepOrphanBlobFiles(ctx context.Context, root *os.Root) error {
	cutoff := s.nowFn().UTC().Add(-orphanBlobMinAge)
	shards, err := os.ReadDir(s.blobsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("store: read blobs dir: %w", err)
	}
	for _, shard := range shards {
		if !shard.IsDir() || len(shard.Name()) != 2 {
			continue
		}
		entries, err := os.ReadDir(filepath.Join(s.blobsDir, shard.Name()))
		if err != nil {
			continue
		}
		for _, entry := range entries {
			name := entry.Name()
			if !ValidateSHA256(name) {
				continue
			}
			info, err := entry.Info()
			if err != nil || info.ModTime().After(cutoff) {
				continue
			}
			if _, err := s.getBlobMeta(ctx, name); errors.Is(err, ErrNotFound) {
				_ = root.Remove(filepath.Join(shard.Name(), name))
			}
		}
	}
	return nil
}
