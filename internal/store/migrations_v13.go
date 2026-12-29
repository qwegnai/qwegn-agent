package store

import (
	"context"
	"database/sql"
	"fmt"
)

// schemaV13DDL adds session_artifacts for persistent per-conversation deliverables
// stored under <data_dir>/artifacts/<root_session_id>/ (reusing blobs.purpose='edit_after').
const schemaV13DDL = `
CREATE TABLE IF NOT EXISTS session_artifacts (
  id                 TEXT PRIMARY KEY,
  session_id         TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  rel_path           TEXT NOT NULL,
  title              TEXT NOT NULL,
  kind               TEXT NOT NULL CHECK (kind IN ('markdown','code','svg','image','media','diff','json','xml','csv','html','text','binary')),
  mime               TEXT NOT NULL,
  size_bytes         INTEGER NOT NULL CHECK (size_bytes >= 0),
  mtime_ms           INTEGER NOT NULL,
  sha256             TEXT NOT NULL DEFAULT '',
  blob_id            TEXT REFERENCES blobs(sha256) ON DELETE SET NULL,
  prev_blob_id       TEXT REFERENCES blobs(sha256) ON DELETE SET NULL,
  version            INTEGER NOT NULL DEFAULT 1 CHECK (version >= 1),
  origin_turn_id     TEXT,
  origin_msg_id      TEXT,
  origin_tool_run_id TEXT,
  created_at         INTEGER NOT NULL,
  updated_at         INTEGER NOT NULL,
  UNIQUE(session_id, rel_path)
);

CREATE INDEX IF NOT EXISTS idx_session_artifacts_session
  ON session_artifacts(session_id, updated_at DESC);
CREATE INDEX IF NOT EXISTS idx_session_artifacts_blob
  ON session_artifacts(blob_id) WHERE blob_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_session_artifacts_prev_blob
  ON session_artifacts(prev_blob_id) WHERE prev_blob_id IS NOT NULL;
`

func applySchemaV13Tx(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, schemaV13DDL); err != nil {
		return fmt.Errorf("store: apply v13 schema: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "PRAGMA user_version = 13"); err != nil {
		return fmt.Errorf("store: set user_version: %w", err)
	}
	return nil
}
