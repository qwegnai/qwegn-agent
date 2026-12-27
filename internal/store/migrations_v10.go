package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// schemaV10RebuildAgentRunsDDL rebuilds agent_runs so the role CHECK constraint
// accepts 'challenger' alongside 'research', 'coder', and 'verifier'.
// migrate() disables foreign_keys enforcement outside the transaction on the
// single SQLite connection; PRAGMA foreign_key_check verifies referential
// consistency (including agent_edges -> agent_runs) before user_version = 10.
const schemaV10RebuildAgentRunsDDL = `
CREATE TABLE agent_runs_v10 (
  id                TEXT PRIMARY KEY,
  parent_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  child_session_id  TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  parent_run_id     TEXT,
  group_id          TEXT NOT NULL DEFAULT '',
  node_key          TEXT NOT NULL DEFAULT '',
  role              TEXT NOT NULL CHECK (role IN ('research','coder','verifier','challenger')),
  goal              TEXT NOT NULL,
  depth             INTEGER NOT NULL DEFAULT 1 CHECK (depth >= 1),
  status            TEXT NOT NULL CHECK (status IN ('queued','running','succeeded','failed','cancelled','blocked')),
  workspace_mode    TEXT NOT NULL DEFAULT 'inherit',
  worktree_path     TEXT NOT NULL DEFAULT '',
  output_summary    TEXT,
  output_blob_id    TEXT REFERENCES blobs(sha256) ON DELETE SET NULL,
  error_text        TEXT,
  steps_used        INTEGER NOT NULL DEFAULT 0 CHECK (steps_used >= 0),
  tokens_input      INTEGER NOT NULL DEFAULT 0 CHECK (tokens_input >= 0),
  tokens_output     INTEGER NOT NULL DEFAULT 0 CHECK (tokens_output >= 0),
  created_at        INTEGER NOT NULL,
  started_at        INTEGER,
  finished_at       INTEGER
);

INSERT INTO agent_runs_v10 (
  id, parent_session_id, child_session_id, parent_run_id, group_id, node_key,
  role, goal, depth, status, workspace_mode, worktree_path, output_summary,
  output_blob_id, error_text, steps_used, tokens_input, tokens_output,
  created_at, started_at, finished_at
)
SELECT
  id, parent_session_id, child_session_id, parent_run_id, group_id, node_key,
  role, goal, depth, status, workspace_mode, worktree_path, output_summary,
  output_blob_id, error_text, steps_used, tokens_input, tokens_output,
  created_at, started_at, finished_at
FROM agent_runs;

DROP TABLE agent_runs;

ALTER TABLE agent_runs_v10 RENAME TO agent_runs;

CREATE INDEX idx_agent_runs_parent ON agent_runs(parent_session_id, created_at ASC, id ASC);
`

const schemaV10FreshAgentRunsDDL = `
CREATE TABLE agent_runs (
  id                TEXT PRIMARY KEY,
  parent_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  child_session_id  TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  parent_run_id     TEXT,
  group_id          TEXT NOT NULL DEFAULT '',
  node_key          TEXT NOT NULL DEFAULT '',
  role              TEXT NOT NULL CHECK (role IN ('research','coder','verifier','challenger')),
  goal              TEXT NOT NULL,
  depth             INTEGER NOT NULL DEFAULT 1 CHECK (depth >= 1),
  status            TEXT NOT NULL CHECK (status IN ('queued','running','succeeded','failed','cancelled','blocked')),
  workspace_mode    TEXT NOT NULL DEFAULT 'inherit',
  worktree_path     TEXT NOT NULL DEFAULT '',
  output_summary    TEXT,
  output_blob_id    TEXT REFERENCES blobs(sha256) ON DELETE SET NULL,
  error_text        TEXT,
  steps_used        INTEGER NOT NULL DEFAULT 0 CHECK (steps_used >= 0),
  tokens_input      INTEGER NOT NULL DEFAULT 0 CHECK (tokens_input >= 0),
  tokens_output     INTEGER NOT NULL DEFAULT 0 CHECK (tokens_output >= 0),
  created_at        INTEGER NOT NULL,
  started_at        INTEGER,
  finished_at       INTEGER
);

CREATE INDEX idx_agent_runs_parent ON agent_runs(parent_session_id, created_at ASC, id ASC);
`

func applySchemaV10Tx(ctx context.Context, tx *sql.Tx) error {
	var tableCount int
	if err := tx.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'agent_runs'",
	).Scan(&tableCount); err != nil {
		return fmt.Errorf("store: inspect agent_runs before v10 migration: %w", err)
	}

	ddl := schemaV10FreshAgentRunsDDL
	if tableCount > 0 {
		ddl = schemaV10RebuildAgentRunsDDL
	}
	if _, err := tx.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("store: apply v10 schema: %w", err)
	}

	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("store: v10 foreign key check: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if rows.Next() {
		return errors.New("store: v10 migration produced foreign key violations")
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("store: v10 foreign key check: %w", err)
	}

	if _, err := tx.ExecContext(ctx, "PRAGMA user_version = 10"); err != nil {
		return fmt.Errorf("store: set user_version: %w", err)
	}
	return nil
}
