package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// schemaV15RebuildAgentRunsDDL rebuilds agent_runs to support role='code',
// nullable child_session_id (non-LLM nodes), spec_json, failure_class,
// attempt/max_attempts, and attempts_json forensics.
const schemaV15RebuildAgentRunsDDL = `
CREATE TABLE agent_runs_v15 (
  id                TEXT PRIMARY KEY,
  parent_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  child_session_id  TEXT REFERENCES sessions(id) ON DELETE CASCADE,
  parent_run_id     TEXT,
  group_id          TEXT NOT NULL DEFAULT '',
  node_key          TEXT NOT NULL DEFAULT '',
  role              TEXT NOT NULL CHECK (role IN ('research','coder','verifier','challenger','code')),
  goal              TEXT NOT NULL,
  depth             INTEGER NOT NULL DEFAULT 1 CHECK (depth >= 1),
  status            TEXT NOT NULL CHECK (status IN ('queued','running','succeeded','failed','cancelled','blocked')),
  workspace_mode    TEXT NOT NULL DEFAULT 'inherit',
  worktree_path     TEXT NOT NULL DEFAULT '',
  spec_json         TEXT NOT NULL DEFAULT '{}',
  failure_class     TEXT NOT NULL DEFAULT '' CHECK (
                      (status = 'failed' AND failure_class IN ('','blocked_env','blocked_policy','failed_verification','budget_exhausted'))
                      OR (status != 'failed' AND failure_class = '')
                    ),
  attempt           INTEGER NOT NULL DEFAULT 1 CHECK (attempt >= 1),
  max_attempts      INTEGER NOT NULL DEFAULT 1 CHECK (max_attempts >= 1 AND max_attempts <= 3),
  attempts_json     TEXT NOT NULL DEFAULT '[]',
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

INSERT INTO agent_runs_v15 (
  id, parent_session_id, child_session_id, parent_run_id, group_id, node_key,
  role, goal, depth, status, workspace_mode, worktree_path,
  spec_json, failure_class, attempt, max_attempts, attempts_json,
  output_summary, output_blob_id, error_text,
  steps_used, tokens_input, tokens_output,
  created_at, started_at, finished_at
)
SELECT
  id, parent_session_id, child_session_id, parent_run_id, group_id, node_key,
  role, goal, depth, status, workspace_mode, worktree_path,
  '{}', '', 1, 1, '[]',
  output_summary, output_blob_id, error_text,
  steps_used, tokens_input, tokens_output,
  created_at, started_at, finished_at
FROM agent_runs;

DROP TABLE agent_runs;

ALTER TABLE agent_runs_v15 RENAME TO agent_runs;

CREATE INDEX idx_agent_runs_parent ON agent_runs(parent_session_id, created_at ASC, id ASC);
CREATE INDEX idx_agent_runs_group ON agent_runs(parent_session_id, group_id, created_at ASC);
CREATE INDEX idx_agent_runs_output_blob ON agent_runs(output_blob_id) WHERE output_blob_id IS NOT NULL;
`

const schemaV15FreshAgentRunsDDL = `
CREATE TABLE agent_runs (
  id                TEXT PRIMARY KEY,
  parent_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  child_session_id  TEXT REFERENCES sessions(id) ON DELETE CASCADE,
  parent_run_id     TEXT,
  group_id          TEXT NOT NULL DEFAULT '',
  node_key          TEXT NOT NULL DEFAULT '',
  role              TEXT NOT NULL CHECK (role IN ('research','coder','verifier','challenger','code')),
  goal              TEXT NOT NULL,
  depth             INTEGER NOT NULL DEFAULT 1 CHECK (depth >= 1),
  status            TEXT NOT NULL CHECK (status IN ('queued','running','succeeded','failed','cancelled','blocked')),
  workspace_mode    TEXT NOT NULL DEFAULT 'inherit',
  worktree_path     TEXT NOT NULL DEFAULT '',
  spec_json         TEXT NOT NULL DEFAULT '{}',
  failure_class     TEXT NOT NULL DEFAULT '' CHECK (
                      (status = 'failed' AND failure_class IN ('','blocked_env','blocked_policy','failed_verification','budget_exhausted'))
                      OR (status != 'failed' AND failure_class = '')
                    ),
  attempt           INTEGER NOT NULL DEFAULT 1 CHECK (attempt >= 1),
  max_attempts      INTEGER NOT NULL DEFAULT 1 CHECK (max_attempts >= 1 AND max_attempts <= 3),
  attempts_json     TEXT NOT NULL DEFAULT '[]',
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
CREATE INDEX idx_agent_runs_group ON agent_runs(parent_session_id, group_id, created_at ASC);
CREATE INDEX idx_agent_runs_output_blob ON agent_runs(output_blob_id) WHERE output_blob_id IS NOT NULL;
`

func applySchemaV15Tx(ctx context.Context, tx *sql.Tx) error {
	var tableCount int
	if err := tx.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'agent_runs'",
	).Scan(&tableCount); err != nil {
		return fmt.Errorf("store: inspect agent_runs before v15 migration: %w", err)
	}
	if tableCount > 0 {
		hasSpec, err := columnExists(ctx, tx, "agent_runs", "spec_json")
		if err != nil {
			return err
		}
		if hasSpec {
			if _, err := tx.ExecContext(ctx, "PRAGMA user_version = 15"); err != nil {
				return fmt.Errorf("store: set user_version: %w", err)
			}
			return nil
		}
	}

	ddl := schemaV15FreshAgentRunsDDL
	if tableCount > 0 {
		ddl = schemaV15RebuildAgentRunsDDL
	}
	if _, err := tx.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("store: apply v15 schema: %w", err)
	}

	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("store: v15 foreign key check: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if rows.Next() {
		return errors.New("store: v15 migration produced foreign key violations")
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("store: v15 foreign key check: %w", err)
	}

	if _, err := tx.ExecContext(ctx, "PRAGMA user_version = 15"); err != nil {
		return fmt.Errorf("store: set user_version: %w", err)
	}
	return nil
}
