package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const schemaV1DDL = `
CREATE TABLE sessions (
  id                     TEXT PRIMARY KEY,
  parent_session_id      TEXT REFERENCES sessions(id) ON DELETE SET NULL,
  fork_from_seq          INTEGER,
  title                  TEXT NOT NULL,
  workspace_path         TEXT NOT NULL DEFAULT '',
  approval_mode          TEXT NOT NULL CHECK (approval_mode IN ('read-only','ask','sandbox-auto','auto','full-access')),
  model_id               TEXT,
  system_prompt          TEXT NOT NULL DEFAULT '',
  params_json            TEXT NOT NULL DEFAULT '{}',
  cache_salt             TEXT NOT NULL,
  qwg_session_id         TEXT NOT NULL,
  qwg_node_id            TEXT,
  import_source_id       TEXT,
  enabled_mcps_json      TEXT NOT NULL DEFAULT '["qwegn"]',
  tokens_input           INTEGER NOT NULL DEFAULT 0 CHECK (tokens_input >= 0),
  tokens_output          INTEGER NOT NULL DEFAULT 0 CHECK (tokens_output >= 0),
  tokens_cache_read      INTEGER NOT NULL DEFAULT 0 CHECK (tokens_cache_read >= 0),
  last_prompt_tokens     INTEGER NOT NULL DEFAULT 0 CHECK (last_prompt_tokens >= 0),
  summary_files          INTEGER NOT NULL DEFAULT 0 CHECK (summary_files >= 0),
  status                 TEXT NOT NULL CHECK (status IN ('idle','running','awaiting_approval','paused','error','archived')),
  pause_reason           TEXT CHECK (pause_reason IS NULL OR pause_reason IN ('max_steps','repeated_tool_errors')),
  interrupted_on_restart INTEGER NOT NULL DEFAULT 0 CHECK (interrupted_on_restart IN (0, 1)),
  created_at             INTEGER NOT NULL,
  updated_at             INTEGER NOT NULL
);

CREATE TABLE blobs (
  sha256     TEXT PRIMARY KEY CHECK (length(sha256) = 64),
  purpose    TEXT NOT NULL CHECK (purpose IN ('media','edit_before','edit_after','tool_output')),
  mime       TEXT NOT NULL,
  bytes      INTEGER NOT NULL CHECK (bytes >= 0),
  name       TEXT,
  created_at INTEGER NOT NULL
);

CREATE TABLE messages (
  id               TEXT PRIMARY KEY,
  session_id       TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  seq              INTEGER NOT NULL CHECK (seq >= 1),
  role             TEXT NOT NULL CHECK (role IN ('system','user','assistant','tool')),
  qwg_node_id      TEXT,
  qwg_response_id  TEXT,
  compaction_state TEXT NOT NULL DEFAULT 'active' CHECK (compaction_state IN ('active','summarized','dropped')),
  usage_json       TEXT,
  created_at       INTEGER NOT NULL,
  UNIQUE(session_id, seq)
);

CREATE TABLE message_parts (
  id           TEXT PRIMARY KEY,
  message_id   TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
  seq          INTEGER NOT NULL CHECK (seq >= 1),
  kind         TEXT NOT NULL CHECK (kind IN ('text','reasoning','tool_call','tool_result','blob','error')),
  text_body    TEXT,
  payload_json TEXT,
  blob_id      TEXT REFERENCES blobs(sha256) ON DELETE SET NULL,
  UNIQUE(message_id, seq)
);

CREATE TABLE tool_runs (
  id               TEXT PRIMARY KEY,
  tool_call_id     TEXT NOT NULL,
  session_id       TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  message_id       TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
  source           TEXT NOT NULL CHECK (source IN ('builtin','mcp')),
  server_name      TEXT NOT NULL DEFAULT 'builtin',
  tool_name        TEXT NOT NULL,
  args_json        TEXT NOT NULL,
  guard_verdict    TEXT NOT NULL CHECK (guard_verdict IN ('allow','confirm','deny','skipped')),
  guard_confidence REAL,
  guard_reason     TEXT,
  guard_red_line   INTEGER NOT NULL DEFAULT 0 CHECK (guard_red_line IN (0, 1)),
  guard_degraded   INTEGER NOT NULL DEFAULT 0 CHECK (guard_degraded IN (0, 1)),
  status           TEXT NOT NULL CHECK (status IN ('pending_approval','running','succeeded','failed','denied','cancelled','timed_out')),
  exit_code        INTEGER,
  error_code       TEXT,
  output_inline    TEXT CHECK (output_inline IS NULL OR length(CAST(output_inline AS BLOB)) <= 65536),
  output_blob_id   TEXT REFERENCES blobs(sha256) ON DELETE SET NULL,
  output_bytes     INTEGER NOT NULL DEFAULT 0 CHECK (output_bytes >= 0),
  edited_path      TEXT,
  edit_action      TEXT CHECK (edit_action IS NULL OR edit_action IN ('create','modify','delete')),
  diff_unified     TEXT CHECK (diff_unified IS NULL OR length(CAST(diff_unified AS BLOB)) <= 65536),
  before_blob_id   TEXT REFERENCES blobs(sha256) ON DELETE SET NULL,
  after_blob_id    TEXT REFERENCES blobs(sha256) ON DELETE SET NULL,
  undone_at        INTEGER,
  created_at       INTEGER NOT NULL,
  started_at       INTEGER,
  finished_at      INTEGER
);

CREATE TABLE approvals (
  id           TEXT PRIMARY KEY,
  session_id   TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  tool_run_id  TEXT NOT NULL UNIQUE REFERENCES tool_runs(id) ON DELETE CASCADE,
  decision     TEXT NOT NULL CHECK (decision IN ('pending','approved_once','approved_session','denied','expired')),
  risk_summary TEXT NOT NULL,
  created_at   INTEGER NOT NULL,
  decided_at   INTEGER,
  expires_at   INTEGER NOT NULL
);

CREATE TABLE session_allow_rules (
  id         TEXT PRIMARY KEY,
  session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  tool_name  TEXT NOT NULL,
  pattern    TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  UNIQUE(session_id, tool_name, pattern)
);

CREATE TABLE compactions (
  id                 TEXT PRIMARY KEY,
  session_id         TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  covers_through_seq INTEGER NOT NULL CHECK (covers_through_seq >= 1),
  summary_text       TEXT NOT NULL,
  fallback_used      INTEGER NOT NULL DEFAULT 0 CHECK (fallback_used IN (0, 1)),
  archived_count     INTEGER NOT NULL DEFAULT 0 CHECK (archived_count >= 0),
  tokens_before      INTEGER NOT NULL DEFAULT 0 CHECK (tokens_before >= 0),
  tokens_after       INTEGER NOT NULL DEFAULT 0 CHECK (tokens_after >= 0),
  created_at         INTEGER NOT NULL
);

CREATE INDEX idx_sessions_updated        ON sessions(updated_at DESC, id DESC);
CREATE UNIQUE INDEX idx_sessions_import  ON sessions(import_source_id) WHERE import_source_id IS NOT NULL;
CREATE INDEX idx_messages_active         ON messages(session_id, compaction_state, seq);
CREATE INDEX idx_parts_message_seq       ON message_parts(message_id, seq);
CREATE INDEX idx_parts_blob              ON message_parts(blob_id) WHERE blob_id IS NOT NULL;
CREATE INDEX idx_tool_runs_session       ON tool_runs(session_id, created_at);
CREATE INDEX idx_tool_runs_call_id       ON tool_runs(session_id, tool_call_id);
CREATE INDEX idx_tool_runs_output_blob   ON tool_runs(output_blob_id) WHERE output_blob_id IS NOT NULL;
CREATE INDEX idx_tool_runs_before_blob   ON tool_runs(before_blob_id) WHERE before_blob_id IS NOT NULL;
CREATE INDEX idx_tool_runs_after_blob    ON tool_runs(after_blob_id) WHERE after_blob_id IS NOT NULL;
CREATE INDEX idx_approvals_pending       ON approvals(session_id, decision) WHERE decision = 'pending';
CREATE INDEX idx_compactions_session_seq ON compactions(session_id, covers_through_seq DESC);
`

const schemaV2DDL = `
CREATE TABLE projects (
  id                    TEXT PRIMARY KEY,
  name                  TEXT NOT NULL,
  workspace_path        TEXT NOT NULL DEFAULT '',
  default_preset_id     TEXT NOT NULL DEFAULT 'coding-agent',
  default_system_prompt TEXT NOT NULL DEFAULT '',
  default_approval_mode TEXT NOT NULL DEFAULT 'ask' CHECK (default_approval_mode IN ('read-only','ask','sandbox-auto','auto','full-access')),
  collapsed             INTEGER NOT NULL DEFAULT 0 CHECK (collapsed IN (0, 1)),
  created_at            INTEGER NOT NULL,
  updated_at            INTEGER NOT NULL
);

CREATE INDEX idx_projects_updated ON projects(updated_at DESC, id DESC);

ALTER TABLE sessions ADD COLUMN project_id TEXT REFERENCES projects(id) ON DELETE SET NULL;
ALTER TABLE sessions ADD COLUMN preset_id TEXT NOT NULL DEFAULT 'coding-agent';

CREATE INDEX idx_sessions_project ON sessions(project_id, updated_at DESC);
`

const schemaV3DDL = `
CREATE TABLE session_plans (
  session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
  title      TEXT NOT NULL DEFAULT '',
  items_json TEXT NOT NULL DEFAULT '[]',
  updated_at INTEGER NOT NULL
);

CREATE TABLE user_questions (
  id             TEXT PRIMARY KEY,
  session_id     TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  tool_run_id    TEXT NOT NULL UNIQUE REFERENCES tool_runs(id) ON DELETE CASCADE,
  question       TEXT NOT NULL,
  options_json   TEXT NOT NULL DEFAULT '[]',
  allow_freeform INTEGER NOT NULL DEFAULT 1 CHECK (allow_freeform IN (0, 1)),
  status         TEXT NOT NULL CHECK (status IN ('pending','answered','cancelled','expired')),
  answer_text    TEXT,
  selected_opt   TEXT,
  created_at     INTEGER NOT NULL,
  answered_at    INTEGER,
  expires_at     INTEGER NOT NULL
);

CREATE INDEX idx_user_questions_pending ON user_questions(session_id, status) WHERE status = 'pending';
`

const schemaV4DDL = `
CREATE TABLE agent_runs (
  id                TEXT PRIMARY KEY,
  parent_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  child_session_id  TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  parent_run_id     TEXT,
  group_id          TEXT NOT NULL DEFAULT '',
  node_key          TEXT NOT NULL DEFAULT '',
  role              TEXT NOT NULL CHECK (role IN ('research','coder','verifier')),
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

CREATE TABLE agent_edges (
  id                TEXT PRIMARY KEY,
  parent_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  from_run_id       TEXT NOT NULL REFERENCES agent_runs(id) ON DELETE CASCADE,
  to_run_id         TEXT NOT NULL REFERENCES agent_runs(id) ON DELETE CASCADE,
  edge_kind         TEXT NOT NULL DEFAULT 'depends_on',
  created_at        INTEGER NOT NULL,
  UNIQUE(from_run_id, to_run_id, edge_kind)
);

CREATE INDEX idx_agent_edges_parent ON agent_edges(parent_session_id);
`

// schemaV5DDL rebuilds sessions and projects so the approval_mode CHECK accepts
// 'full-access' (the v1/v2 DDL omitted it, making Full Access mode updates fail
// at the SQL level). The DROP/RENAME requires foreign_keys enforcement OFF,
// which migrate() sets outside the transaction; PRAGMA foreign_key_check then
// verifies referential consistency before user_version is bumped.
const schemaV5DDL = `
CREATE TABLE sessions_v5 (
  id                     TEXT PRIMARY KEY,
  parent_session_id      TEXT REFERENCES sessions(id) ON DELETE SET NULL,
  fork_from_seq          INTEGER,
  title                  TEXT NOT NULL,
  workspace_path         TEXT NOT NULL DEFAULT '',
  approval_mode          TEXT NOT NULL CHECK (approval_mode IN ('read-only','ask','sandbox-auto','auto','full-access')),
  model_id               TEXT,
  system_prompt          TEXT NOT NULL DEFAULT '',
  params_json            TEXT NOT NULL DEFAULT '{}',
  cache_salt             TEXT NOT NULL,
  qwg_session_id         TEXT NOT NULL,
  qwg_node_id            TEXT,
  import_source_id       TEXT,
  enabled_mcps_json      TEXT NOT NULL DEFAULT '["qwegn"]',
  tokens_input           INTEGER NOT NULL DEFAULT 0 CHECK (tokens_input >= 0),
  tokens_output          INTEGER NOT NULL DEFAULT 0 CHECK (tokens_output >= 0),
  tokens_cache_read      INTEGER NOT NULL DEFAULT 0 CHECK (tokens_cache_read >= 0),
  last_prompt_tokens     INTEGER NOT NULL DEFAULT 0 CHECK (last_prompt_tokens >= 0),
  summary_files          INTEGER NOT NULL DEFAULT 0 CHECK (summary_files >= 0),
  status                 TEXT NOT NULL CHECK (status IN ('idle','running','awaiting_approval','paused','error','archived')),
  pause_reason           TEXT CHECK (pause_reason IS NULL OR pause_reason IN ('max_steps','repeated_tool_errors')),
  interrupted_on_restart INTEGER NOT NULL DEFAULT 0 CHECK (interrupted_on_restart IN (0, 1)),
  created_at             INTEGER NOT NULL,
  updated_at             INTEGER NOT NULL,
  project_id             TEXT REFERENCES projects(id) ON DELETE SET NULL,
  preset_id              TEXT NOT NULL DEFAULT 'coding-agent'
);

INSERT INTO sessions_v5 (id, parent_session_id, fork_from_seq, title, workspace_path, approval_mode, model_id, system_prompt, params_json, cache_salt, qwg_session_id, qwg_node_id, import_source_id, enabled_mcps_json, tokens_input, tokens_output, tokens_cache_read, last_prompt_tokens, summary_files, status, pause_reason, interrupted_on_restart, created_at, updated_at, project_id, preset_id)
SELECT id, parent_session_id, fork_from_seq, title, workspace_path, approval_mode, model_id, system_prompt, params_json, cache_salt, qwg_session_id, qwg_node_id, import_source_id, enabled_mcps_json, tokens_input, tokens_output, tokens_cache_read, last_prompt_tokens, summary_files, status, pause_reason, interrupted_on_restart, created_at, updated_at, project_id, preset_id
FROM sessions;

DROP TABLE sessions;

ALTER TABLE sessions_v5 RENAME TO sessions;

CREATE INDEX idx_sessions_updated       ON sessions(updated_at DESC, id DESC);
CREATE UNIQUE INDEX idx_sessions_import ON sessions(import_source_id) WHERE import_source_id IS NOT NULL;
CREATE INDEX idx_sessions_project       ON sessions(project_id, updated_at DESC);

CREATE TABLE projects_v5 (
  id                    TEXT PRIMARY KEY,
  name                  TEXT NOT NULL,
  workspace_path        TEXT NOT NULL DEFAULT '',
  default_preset_id     TEXT NOT NULL DEFAULT 'coding-agent',
  default_system_prompt TEXT NOT NULL DEFAULT '',
  default_approval_mode TEXT NOT NULL DEFAULT 'ask' CHECK (default_approval_mode IN ('read-only','ask','sandbox-auto','auto','full-access')),
  collapsed             INTEGER NOT NULL DEFAULT 0 CHECK (collapsed IN (0, 1)),
  created_at            INTEGER NOT NULL,
  updated_at            INTEGER NOT NULL
);

INSERT INTO projects_v5 (id, name, workspace_path, default_preset_id, default_system_prompt, default_approval_mode, collapsed, created_at, updated_at)
SELECT id, name, workspace_path, default_preset_id, default_system_prompt, default_approval_mode, collapsed, created_at, updated_at
FROM projects;

DROP TABLE projects;

ALTER TABLE projects_v5 RENAME TO projects;

CREATE INDEX idx_projects_updated ON projects(updated_at DESC, id DESC);
`

func (s *Store) migrate(ctx context.Context) error {
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("store: read user_version: %w", err)
	}
	if version > CurrentSchemaVersion {
		return fmt.Errorf("%w: state.db schema version %d exceeds supported version %d", ErrSchemaNewerThanBinary, version, CurrentSchemaVersion)
	}
	if version == CurrentSchemaVersion {
		return nil
	}

	if version > 0 {
		if err := s.backupBeforeUpgrade(ctx, version); err != nil {
			return err
		}
	}

	// The v5 rebuild drops and renames tables; SQLite requires foreign_keys
	// enforcement OFF outside the transaction for that. SetMaxOpenConns(1) makes
	// this pragma apply to the migration transaction's single connection.
	if _, err := s.db.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		return fmt.Errorf("store: disable foreign keys for migration: %w", err)
	}
	defer func() { _, _ = s.db.ExecContext(ctx, "PRAGMA foreign_keys=ON") }()

	return s.withImmediateTx(ctx, func(tx *sql.Tx) error {
		return s.applyPendingMigrationsTx(ctx, tx, version)
	})
}

func (s *Store) applyPendingMigrationsTx(ctx context.Context, tx *sql.Tx, version int) error {
	steps := []struct {
		from int
		fn   func(context.Context, *sql.Tx) error
	}{
		{0, func(c context.Context, t *sql.Tx) error { return execMigrationDDL(c, t, "v1", schemaV1DDL) }},
		{1, func(c context.Context, t *sql.Tx) error {
			if err := execMigrationDDL(c, t, "v2", schemaV2DDL); err != nil {
				return err
			}
			return s.migrateSessionsToProjectsTx(c, t)
		}},
		{2, func(c context.Context, t *sql.Tx) error { return execMigrationDDL(c, t, "v3", schemaV3DDL) }},
		{3, func(c context.Context, t *sql.Tx) error {
			if err := execMigrationDDL(c, t, "v4", schemaV4DDL); err != nil {
				return err
			}
			return execMigrationDDL(c, t, "user_version=4", "PRAGMA user_version = 4")
		}},
		{4, applySchemaV5Tx},
		{5, applySchemaV6Tx},
		{6, applySchemaV7Tx},
		{7, applySchemaV8Tx},
		{8, applySchemaV9Tx},
		{9, applySchemaV10Tx},
		{10, applySchemaV11Tx},
		{11, applySchemaV12Tx},
		{12, applySchemaV13Tx},
		{13, applySchemaV14Tx},
		{14, applySchemaV15Tx},
		{15, applySchemaV16Tx},
	}
	for _, st := range steps {
		if version == st.from {
			if err := st.fn(ctx, tx); err != nil {
				return err
			}
			version = st.from + 1
		}
	}
	return nil
}

func execMigrationDDL(ctx context.Context, tx *sql.Tx, label, ddl string) error {
	if _, err := tx.ExecContext(ctx, ddl); err != nil {
		return fmt.Errorf("store: apply %s schema: %w", label, err)
	}
	return nil
}

const schemaV6DDL = `
ALTER TABLE sessions ADD COLUMN origin TEXT NOT NULL DEFAULT 'interactive' CHECK (origin IN ('interactive','automation'));

CREATE TABLE automations (
  id                       TEXT PRIMARY KEY,
  name                     TEXT NOT NULL,
  description              TEXT NOT NULL DEFAULT '',
  enabled                  INTEGER NOT NULL DEFAULT 0 CHECK (enabled IN (0, 1)),
  project_id               TEXT REFERENCES projects(id) ON DELETE SET NULL,
  workspace_path           TEXT NOT NULL,
  trigger_type             TEXT NOT NULL CHECK (trigger_type IN ('cron','interval','oneshot','fs_watch','webhook')),
  trigger_config_json      TEXT NOT NULL CHECK (json_valid(trigger_config_json)),
  prompt                   TEXT NOT NULL,
  session_mode             TEXT NOT NULL DEFAULT 'ephemeral' CHECK (session_mode IN ('ephemeral','reuse')),
  reuse_session_id         TEXT REFERENCES sessions(id) ON DELETE SET NULL,
  policy_mode              TEXT NOT NULL DEFAULT 'sandbox-auto' CHECK (policy_mode IN ('read-only','sandbox-auto')),
  execution_scope          TEXT NOT NULL DEFAULT 'sandbox' CHECK (execution_scope IN ('sandbox')),
  model_id                 TEXT,
  reasoning_effort         TEXT,
  preflight_script         TEXT NOT NULL DEFAULT '',
  no_agent                 INTEGER NOT NULL DEFAULT 0 CHECK (no_agent IN (0, 1)),
  checkpoint_git           INTEGER NOT NULL DEFAULT 0 CHECK (checkpoint_git IN (0, 1)),
  allow_unscreened_webhook INTEGER NOT NULL DEFAULT 0 CHECK (allow_unscreened_webhook IN (0, 1)),
  idle_timeout_sec         INTEGER NOT NULL DEFAULT 600 CHECK (idle_timeout_sec >= 0),
  retention_runs           INTEGER NOT NULL DEFAULT 20 CHECK (retention_runs BETWEEN 1 AND 200),
  max_runs_per_hour        INTEGER NOT NULL DEFAULT 12 CHECK (max_runs_per_hour BETWEEN 1 AND 120),
  notify_policy            TEXT NOT NULL DEFAULT 'always' CHECK (notify_policy IN ('always','on_error','never')),
  allow_on_battery         INTEGER NOT NULL DEFAULT 1 CHECK (allow_on_battery IN (0, 1)),
  webhook_slug             TEXT,
  webhook_secret_gen       INTEGER NOT NULL DEFAULT 0 CHECK (webhook_secret_gen >= 0),
  spec_sha256              TEXT NOT NULL,
  consecutive_failures     INTEGER NOT NULL DEFAULT 0 CHECK (consecutive_failures >= 0),
  auto_paused_reason       TEXT,
  revision                 INTEGER NOT NULL DEFAULT 1 CHECK (revision >= 1),
  created_at               INTEGER NOT NULL,
  updated_at               INTEGER NOT NULL,
  deleted_at               INTEGER
);

CREATE UNIQUE INDEX idx_automations_active_name
  ON automations(name) WHERE deleted_at IS NULL;
CREATE UNIQUE INDEX idx_automations_webhook_slug
  ON automations(webhook_slug) WHERE webhook_slug IS NOT NULL AND deleted_at IS NULL;
CREATE INDEX idx_automations_workspace
  ON automations(workspace_path) WHERE deleted_at IS NULL;

CREATE TABLE automation_grants (
  id             TEXT PRIMARY KEY,
  automation_id  TEXT NOT NULL REFERENCES automations(id) ON DELETE CASCADE,
  pattern        TEXT NOT NULL,
  tool_name      TEXT NOT NULL,
  blast_radius   TEXT NOT NULL,
  status         TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','candidate')),
  harvested_from TEXT NOT NULL CHECK (harvested_from IN ('dry_run_session','dry_run_once','user_manual')),
  created_at     INTEGER NOT NULL,
  UNIQUE(automation_id, pattern)
);

CREATE TABLE scheduler_jobs (
  automation_id       TEXT PRIMARY KEY REFERENCES automations(id) ON DELETE CASCADE,
  timezone            TEXT NOT NULL DEFAULT 'UTC',
  schedule_spec       TEXT NOT NULL,
  grace_ms            INTEGER NOT NULL DEFAULT 900000 CHECK (grace_ms >= 0),
  misfire_policy      TEXT NOT NULL DEFAULT 'run_once' CHECK (misfire_policy IN ('skip','run_once')),
  state               TEXT NOT NULL CHECK (state IN ('active','paused','completed','expired')),
  next_run_at_ms      INTEGER,
  last_scheduled_ms   INTEGER,
  schedule_generation INTEGER NOT NULL DEFAULT 0,
  CHECK (
    (state = 'active' AND next_run_at_ms IS NOT NULL)
    OR (state IN ('paused','completed','expired') AND next_run_at_ms IS NULL)
  )
);

CREATE INDEX idx_scheduler_jobs_due
  ON scheduler_jobs(next_run_at_ms) WHERE state = 'active';

CREATE TABLE automation_runs (
  id                   TEXT PRIMARY KEY,
  automation_id        TEXT NOT NULL REFERENCES automations(id) ON DELETE CASCADE,
  trigger_source       TEXT NOT NULL CHECK (trigger_source IN ('scheduled','fs_watch','webhook','manual','dry_run')),
  scheduled_at_ms      INTEGER,
  manual_request_id    TEXT,
  trigger_payload_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(trigger_payload_json)),
  status               TEXT NOT NULL CHECK (status IN ('queued','running','completed','failed','cancelled','skipped')),
  attempt              INTEGER NOT NULL DEFAULT 0 CHECK (attempt >= 0),
  session_id           TEXT REFERENCES sessions(id) ON DELETE SET NULL,
  checkpoint_ref       TEXT,
  summary              TEXT NOT NULL DEFAULT '',
  error_code           TEXT,
  error_text           TEXT,
  created_at           INTEGER NOT NULL,
  started_at           INTEGER,
  finished_at          INTEGER,
  CHECK (
    (status = 'queued' AND finished_at IS NULL)
    OR (status = 'running' AND started_at IS NOT NULL AND finished_at IS NULL)
    OR (status IN ('completed','failed','cancelled','skipped') AND finished_at IS NOT NULL)
  )
);

CREATE UNIQUE INDEX idx_automation_runs_occurrence
  ON automation_runs(automation_id, scheduled_at_ms) WHERE scheduled_at_ms IS NOT NULL;
CREATE UNIQUE INDEX idx_automation_runs_manual_idemp
  ON automation_runs(automation_id, manual_request_id) WHERE manual_request_id IS NOT NULL;
CREATE INDEX idx_automation_runs_claimable
  ON automation_runs(status, created_at, id) WHERE status = 'queued';
CREATE INDEX idx_automation_runs_history
  ON automation_runs(automation_id, created_at DESC, id DESC);

CREATE TABLE automation_steps (
  run_id             TEXT NOT NULL REFERENCES automation_runs(id) ON DELETE CASCADE,
  step_key           TEXT NOT NULL,
  status             TEXT NOT NULL CHECK (status IN ('running','completed','failed','skipped')),
  output_json        TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(output_json)),
  output_blob_sha256 TEXT REFERENCES blobs(sha256) ON DELETE SET NULL,
  error_text         TEXT,
  started_at         INTEGER NOT NULL,
  finished_at        INTEGER,
  PRIMARY KEY (run_id, step_key)
);
`

const schemaV7DDL = `
CREATE TABLE vault_secrets (
  id                 TEXT PRIMARY KEY,
  name               TEXT NOT NULL UNIQUE CHECK (length(name) BETWEEN 1 AND 64 AND name GLOB '[A-Z]*' AND name NOT GLOB '*[^A-Z0-9_]*'),
  description        TEXT NOT NULL DEFAULT '' CHECK (length(description) <= 512),
  exposure_mode      TEXT NOT NULL DEFAULT 'http' CHECK (exposure_mode IN ('http','pipe_fd','env')),
  scope              TEXT NOT NULL DEFAULT 'global' CHECK (scope IN ('global','workspace')),
  workspace_path     TEXT NOT NULL DEFAULT '',
  allowed_hosts_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(allowed_hosts_json) AND json_type(allowed_hosts_json) = 'array'),
  allowed_bins_json  TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(allowed_bins_json) AND json_type(allowed_bins_json) = 'array'),
  header_name        TEXT NOT NULL DEFAULT 'Authorization',
  header_format      TEXT NOT NULL DEFAULT 'Bearer {secret}',
  ciphertext         BLOB NOT NULL,
  nonce              BLOB NOT NULL CHECK (length(nonce) = 12),
  key_version        INTEGER NOT NULL DEFAULT 1 CHECK (key_version >= 1),
  created_at         INTEGER NOT NULL,
  updated_at         INTEGER NOT NULL,
  last_used_at       INTEGER,
  CHECK (scope = 'global' OR workspace_path != '')
);

CREATE INDEX idx_vault_secrets_scope ON vault_secrets(scope, workspace_path);

CREATE TABLE secret_requests (
  id            TEXT PRIMARY KEY,
  session_id    TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  tool_run_id   TEXT NOT NULL REFERENCES tool_runs(id) ON DELETE CASCADE,
  secret_name   TEXT NOT NULL,
  exposure_mode TEXT NOT NULL CHECK (exposure_mode IN ('http','pipe_fd','env')),
  target_hint   TEXT NOT NULL DEFAULT '',
  reason        TEXT NOT NULL DEFAULT '',
  status        TEXT NOT NULL CHECK (status IN ('pending','granted_once','granted_session','denied','expired')),
  created_at    INTEGER NOT NULL,
  expires_at    INTEGER NOT NULL,
  resolved_at   INTEGER
);

CREATE INDEX idx_secret_requests_session ON secret_requests(session_id, status);

CREATE TABLE vault_audit_log (
  id          TEXT PRIMARY KEY,
  secret_id   TEXT REFERENCES vault_secrets(id) ON DELETE SET NULL,
  secret_name TEXT NOT NULL,
  actor_kind  TEXT NOT NULL CHECK (actor_kind IN ('user','session','automation','mcp')),
  actor_id    TEXT NOT NULL DEFAULT '',
  action      TEXT NOT NULL CHECK (action IN ('create','rotate','update_meta','delete','inject_http','inject_pipe','inject_env','denied','grant_harvested')),
  target      TEXT NOT NULL DEFAULT '',
  reason      TEXT NOT NULL DEFAULT '',
  created_at  INTEGER NOT NULL
);

CREATE INDEX idx_vault_audit_secret_ts ON vault_audit_log(secret_id, created_at DESC);
CREATE INDEX idx_vault_audit_ts ON vault_audit_log(created_at DESC);

ALTER TABLE automations
  ADD COLUMN secret_bindings_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(secret_bindings_json) AND json_type(secret_bindings_json) = 'array');
`

func applySchemaV7Tx(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, schemaV7DDL); err != nil {
		return fmt.Errorf("store: apply v7 schema: %w", err)
	}
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("store: v7 foreign key check: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if rows.Next() {
		return errors.New("store: v7 migration produced foreign key violations")
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("store: v7 foreign key check: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "PRAGMA user_version = 7"); err != nil {
		return fmt.Errorf("store: set user_version: %w", err)
	}
	return nil
}

const schemaV8DDL = `
CREATE TABLE vault_secrets_v8 (
  id                 TEXT PRIMARY KEY,
  name               TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 64 AND name GLOB '[A-Z]*' AND name NOT GLOB '*[^A-Z0-9_]*'),
  description        TEXT NOT NULL DEFAULT '' CHECK (length(description) <= 512),
  exposure_mode      TEXT NOT NULL DEFAULT 'http' CHECK (exposure_mode IN ('http','http_basic','http_hmac','pipe_fd','env','totp')),
  scope              TEXT NOT NULL DEFAULT 'global' CHECK (scope IN ('global','workspace','session')),
  workspace_path     TEXT NOT NULL DEFAULT '',
  session_id         TEXT REFERENCES sessions(id) ON DELETE CASCADE,
  allowed_hosts_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(allowed_hosts_json) AND json_type(allowed_hosts_json) = 'array'),
  allowed_bins_json  TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(allowed_bins_json) AND json_type(allowed_bins_json) = 'array'),
  header_name        TEXT NOT NULL DEFAULT 'Authorization',
  header_format      TEXT NOT NULL DEFAULT 'Bearer {{secret}}',
  ciphertext         BLOB NOT NULL,
  nonce              BLOB NOT NULL CHECK (length(nonce) = 12),
  key_version        INTEGER NOT NULL DEFAULT 1 CHECK (key_version >= 1),
  created_at         INTEGER NOT NULL,
  updated_at         INTEGER NOT NULL,
  last_used_at       INTEGER,
  CHECK (
    (scope = 'global' AND session_id IS NULL)
    OR (scope = 'workspace' AND workspace_path != '' AND session_id IS NULL)
    OR (scope = 'session' AND session_id IS NOT NULL AND session_id != '')
  )
);

INSERT INTO vault_secrets_v8 (
  id, name, description, exposure_mode, scope, workspace_path, session_id,
  allowed_hosts_json, allowed_bins_json, header_name, header_format,
  ciphertext, nonce, key_version, created_at, updated_at, last_used_at
)
SELECT
  id, name, description, exposure_mode, scope, workspace_path, NULL,
  allowed_hosts_json, allowed_bins_json, header_name, header_format,
  ciphertext, nonce, key_version, created_at, updated_at, last_used_at
FROM vault_secrets;

DROP TABLE vault_secrets;
ALTER TABLE vault_secrets_v8 RENAME TO vault_secrets;

CREATE UNIQUE INDEX idx_vault_secrets_name_shared ON vault_secrets(name) WHERE scope != 'session';
CREATE UNIQUE INDEX idx_vault_secrets_name_session ON vault_secrets(session_id, name) WHERE scope = 'session';
CREATE INDEX idx_vault_secrets_scope ON vault_secrets(scope, workspace_path);
CREATE INDEX idx_vault_secrets_session ON vault_secrets(session_id) WHERE session_id IS NOT NULL;

CREATE TABLE secret_requests_v8 (
  id            TEXT PRIMARY KEY,
  session_id    TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  tool_run_id   TEXT NOT NULL REFERENCES tool_runs(id) ON DELETE CASCADE,
  secret_name   TEXT NOT NULL,
  exposure_mode TEXT NOT NULL CHECK (exposure_mode IN ('http','http_basic','http_hmac','pipe_fd','env','totp')),
  target_hint   TEXT NOT NULL DEFAULT '',
  reason        TEXT NOT NULL DEFAULT '',
  status        TEXT NOT NULL CHECK (status IN ('pending','granted_once','granted_session','denied','expired')),
  created_at    INTEGER NOT NULL,
  expires_at    INTEGER NOT NULL,
  resolved_at   INTEGER
);

INSERT INTO secret_requests_v8 (id, session_id, tool_run_id, secret_name, exposure_mode, target_hint, reason, status, created_at, expires_at, resolved_at)
SELECT id, session_id, tool_run_id, secret_name, exposure_mode, target_hint, reason, status, created_at, expires_at, resolved_at
FROM secret_requests;

DROP TABLE secret_requests;
ALTER TABLE secret_requests_v8 RENAME TO secret_requests;

CREATE INDEX idx_secret_requests_session ON secret_requests(session_id, status);

CREATE TABLE vault_audit_log_v8 (
  id          TEXT PRIMARY KEY,
  secret_id   TEXT REFERENCES vault_secrets(id) ON DELETE SET NULL,
  secret_name TEXT NOT NULL,
  actor_kind  TEXT NOT NULL CHECK (actor_kind IN ('user','session','automation','mcp')),
  actor_id    TEXT NOT NULL DEFAULT '',
  action      TEXT NOT NULL CHECK (action IN ('create','rotate','update_meta','delete','inject_http','inject_pipe','inject_env','mint_totp','denied','grant_harvested')),
  target      TEXT NOT NULL DEFAULT '',
  reason      TEXT NOT NULL DEFAULT '',
  created_at  INTEGER NOT NULL
);

INSERT INTO vault_audit_log_v8 (id, secret_id, secret_name, actor_kind, actor_id, action, target, reason, created_at)
SELECT id, secret_id, secret_name, actor_kind, actor_id, action, target, reason, created_at
FROM vault_audit_log;

DROP TABLE vault_audit_log;
ALTER TABLE vault_audit_log_v8 RENAME TO vault_audit_log;

CREATE INDEX idx_vault_audit_secret_ts ON vault_audit_log(secret_id, created_at DESC);
CREATE INDEX idx_vault_audit_ts ON vault_audit_log(created_at DESC);
`

func applySchemaV8Tx(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, schemaV8DDL); err != nil {
		return fmt.Errorf("store: apply v8 schema: %w", err)
	}
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("store: v8 foreign key check: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if rows.Next() {
		return errors.New("store: v8 migration produced foreign key violations")
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("store: v8 foreign key check: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "PRAGMA user_version = 8"); err != nil {
		return fmt.Errorf("store: set user_version: %w", err)
	}
	return nil
}

// schemaV9DDL adds the nullable archived_at timestamp to sessions, backfills
// it from updated_at for sessions already archived under schema v8, and creates
// a partial index backing the archived-sessions panel query.
const schemaV9DDL = `
ALTER TABLE sessions ADD COLUMN archived_at INTEGER;

UPDATE sessions SET archived_at = updated_at WHERE status = 'archived' AND archived_at IS NULL;

CREATE INDEX idx_sessions_archived ON sessions(updated_at DESC, id DESC) WHERE status = 'archived';
`

func applySchemaV9Tx(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, schemaV9DDL); err != nil {
		return fmt.Errorf("store: apply v9 schema: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "PRAGMA user_version = 9"); err != nil {
		return fmt.Errorf("store: set user_version: %w", err)
	}
	return nil
}

// schemaV11DDL adds the scope_level column to session_allow_rules so approval
// cards can persist subcommand-scoped session rules alongside exact-canonical ones.
const schemaV11DDL = `
ALTER TABLE session_allow_rules ADD COLUMN scope_level TEXT NOT NULL DEFAULT 'exact' CHECK (scope_level IN ('exact','subcommand'));
`

// applySchemaV11Tx adds scope_level when session_allow_rules exists. Partial
// legacy test databases may omit intermediate tables (see applySchemaV10Tx's
// sqlite_master guard), so the ALTER is skipped when the table is absent.
func applySchemaV11Tx(ctx context.Context, tx *sql.Tx) error {
	var tableCount int
	if err := tx.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'session_allow_rules'",
	).Scan(&tableCount); err != nil {
		return fmt.Errorf("store: inspect session_allow_rules before v11 migration: %w", err)
	}
	if tableCount > 0 {
		if _, err := tx.ExecContext(ctx, schemaV11DDL); err != nil {
			return fmt.Errorf("store: apply v11 schema: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, "PRAGMA user_version = 11"); err != nil {
		return fmt.Errorf("store: set user_version: %w", err)
	}
	return nil
}

// schemaV12DDL adds workspace_allow_rules for explicit, revocable repo-scoped
// approval grants bound to a canonical workspace_path.
const schemaV12DDL = `
CREATE TABLE IF NOT EXISTS workspace_allow_rules (
  id             TEXT PRIMARY KEY,
  workspace_path TEXT NOT NULL,
  tool_name      TEXT NOT NULL,
  pattern        TEXT NOT NULL,
  scope_level    TEXT NOT NULL DEFAULT 'exact' CHECK (scope_level IN ('exact','subcommand')),
  created_at     INTEGER NOT NULL,
  UNIQUE(workspace_path, tool_name, pattern)
);
CREATE INDEX IF NOT EXISTS idx_workspace_allow_rules_ws ON workspace_allow_rules(workspace_path, created_at ASC);
`

func applySchemaV12Tx(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, schemaV12DDL); err != nil {
		return fmt.Errorf("store: apply v12 schema: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "PRAGMA user_version = 12"); err != nil {
		return fmt.Errorf("store: set user_version: %w", err)
	}
	return nil
}

// schemaV14AutomationsDDL rebuilds automations with the widened notify_policy
// CHECK (always|on_error|on_change|silent|never — the tool already advertised
// on_change/silent while the DB rejected them) and the budget columns
// (max_steps, max_tokens_in, max_tokens_out, max_attempts).
const schemaV14AutomationsDDL = `
CREATE TABLE automations_new (
  id                       TEXT PRIMARY KEY,
  name                     TEXT NOT NULL,
  description              TEXT NOT NULL DEFAULT '',
  enabled                  INTEGER NOT NULL DEFAULT 0 CHECK (enabled IN (0, 1)),
  project_id               TEXT REFERENCES projects(id) ON DELETE SET NULL,
  workspace_path           TEXT NOT NULL,
  trigger_type             TEXT NOT NULL CHECK (trigger_type IN ('cron','interval','oneshot','fs_watch','webhook')),
  trigger_config_json      TEXT NOT NULL CHECK (json_valid(trigger_config_json)),
  prompt                   TEXT NOT NULL,
  session_mode             TEXT NOT NULL DEFAULT 'ephemeral' CHECK (session_mode IN ('ephemeral','reuse')),
  reuse_session_id         TEXT REFERENCES sessions(id) ON DELETE SET NULL,
  policy_mode              TEXT NOT NULL DEFAULT 'sandbox-auto' CHECK (policy_mode IN ('read-only','sandbox-auto')),
  execution_scope          TEXT NOT NULL DEFAULT 'sandbox' CHECK (execution_scope IN ('sandbox')),
  model_id                 TEXT,
  reasoning_effort         TEXT,
  preflight_script         TEXT NOT NULL DEFAULT '',
  no_agent                 INTEGER NOT NULL DEFAULT 0 CHECK (no_agent IN (0, 1)),
  checkpoint_git           INTEGER NOT NULL DEFAULT 0 CHECK (checkpoint_git IN (0, 1)),
  allow_unscreened_webhook INTEGER NOT NULL DEFAULT 0 CHECK (allow_unscreened_webhook IN (0, 1)),
  idle_timeout_sec         INTEGER NOT NULL DEFAULT 600 CHECK (idle_timeout_sec >= 0),
  retention_runs           INTEGER NOT NULL DEFAULT 20 CHECK (retention_runs BETWEEN 1 AND 200),
  max_runs_per_hour        INTEGER NOT NULL DEFAULT 12 CHECK (max_runs_per_hour BETWEEN 1 AND 120),
  notify_policy            TEXT NOT NULL DEFAULT 'always' CHECK (notify_policy IN ('always','on_error','on_change','silent','never')),
  allow_on_battery         INTEGER NOT NULL DEFAULT 1 CHECK (allow_on_battery IN (0, 1)),
  webhook_slug             TEXT,
  webhook_secret_gen       INTEGER NOT NULL DEFAULT 0 CHECK (webhook_secret_gen >= 0),
  spec_sha256              TEXT NOT NULL,
  consecutive_failures     INTEGER NOT NULL DEFAULT 0 CHECK (consecutive_failures >= 0),
  auto_paused_reason       TEXT,
  revision                 INTEGER NOT NULL DEFAULT 1 CHECK (revision >= 1),
  created_at               INTEGER NOT NULL,
  updated_at               INTEGER NOT NULL,
  deleted_at               INTEGER,
  secret_bindings_json     TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(secret_bindings_json) AND json_type(secret_bindings_json) = 'array'),
  max_steps                INTEGER NOT NULL DEFAULT 0 CHECK (max_steps BETWEEN 0 AND 100),
  max_tokens_in            INTEGER NOT NULL DEFAULT 0 CHECK (max_tokens_in >= 0),
  max_tokens_out           INTEGER NOT NULL DEFAULT 0 CHECK (max_tokens_out >= 0),
  max_attempts             INTEGER NOT NULL DEFAULT 2 CHECK (max_attempts BETWEEN 0 AND 5)
);
INSERT INTO automations_new (
  id, name, description, enabled, project_id, workspace_path, trigger_type, trigger_config_json,
  prompt, session_mode, reuse_session_id, policy_mode, execution_scope, model_id, reasoning_effort,
  preflight_script, no_agent, checkpoint_git, allow_unscreened_webhook, idle_timeout_sec,
  retention_runs, max_runs_per_hour, notify_policy, allow_on_battery, webhook_slug,
  webhook_secret_gen, spec_sha256, consecutive_failures, auto_paused_reason, revision,
  created_at, updated_at, deleted_at, secret_bindings_json
) SELECT
  id, name, description, enabled, project_id, workspace_path, trigger_type, trigger_config_json,
  prompt, session_mode, reuse_session_id, policy_mode, execution_scope, model_id, reasoning_effort,
  preflight_script, no_agent, checkpoint_git, allow_unscreened_webhook, idle_timeout_sec,
  retention_runs, max_runs_per_hour, notify_policy, allow_on_battery, webhook_slug,
  webhook_secret_gen, spec_sha256, consecutive_failures, auto_paused_reason, revision,
  created_at, updated_at, deleted_at, secret_bindings_json
FROM automations;
DROP TABLE automations;
ALTER TABLE automations_new RENAME TO automations;
CREATE UNIQUE INDEX idx_automations_active_name
  ON automations(name) WHERE deleted_at IS NULL;
CREATE UNIQUE INDEX idx_automations_webhook_slug
  ON automations(webhook_slug) WHERE webhook_slug IS NOT NULL AND deleted_at IS NULL;
CREATE INDEX idx_automations_workspace
  ON automations(workspace_path) WHERE deleted_at IS NULL;
ALTER TABLE automation_runs ADD COLUMN next_attempt_at_ms INTEGER;
`

func columnExists(ctx context.Context, tx *sql.Tx, table, column string) (bool, error) {
	rows, err := tx.QueryContext(ctx, "PRAGMA table_info("+table+")")
	if err != nil {
		return false, fmt.Errorf("store: inspect %s columns: %w", table, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notNull int
		var dflt any
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			return false, fmt.Errorf("store: scan %s columns: %w", table, err)
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

func applySchemaV14Tx(ctx context.Context, tx *sql.Tx) error {
	// Partial legacy test databases may omit intermediate tables (see
	// applySchemaV11Tx's sqlite_master guard), so the rebuild is skipped
	// when the tables it rebuilds are absent.
	var autoTables int
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN ('automations','automation_runs')",
	).Scan(&autoTables); err != nil {
		return fmt.Errorf("store: inspect automation tables before v14 migration: %w", err)
	}
	if autoTables < 2 {
		if _, err := tx.ExecContext(ctx, "PRAGMA user_version = 14"); err != nil {
			return fmt.Errorf("store: set user_version: %w", err)
		}
		return nil
	}
	// Legacy migration tests downgrade only user_version (not the physical
	// schema), so re-applying v14 must be a no-op when the columns exist.
	hasBudgets, err := columnExists(ctx, tx, "automations", "max_steps")
	if err != nil {
		return err
	}
	if hasBudgets {
		if _, err := tx.ExecContext(ctx, "PRAGMA user_version = 14"); err != nil {
			return fmt.Errorf("store: set user_version: %w", err)
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx, schemaV14AutomationsDDL); err != nil {
		return fmt.Errorf("store: apply v14 schema: %w", err)
	}
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("store: v14 foreign key check: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if rows.Next() {
		return errors.New("store: v14 migration produced foreign key violations")
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("store: v14 foreign key check: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "PRAGMA user_version = 14"); err != nil {
		return fmt.Errorf("store: set user_version: %w", err)
	}
	return nil
}

func applySchemaV6Tx(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, schemaV6DDL); err != nil {
		return fmt.Errorf("store: apply v6 schema: %w", err)
	}
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("store: v6 foreign key check: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if rows.Next() {
		return errors.New("store: v6 migration produced foreign key violations")
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("store: v6 foreign key check: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "PRAGMA user_version = 6"); err != nil {
		return fmt.Errorf("store: set user_version: %w", err)
	}
	return nil
}

// applySchemaV5Tx rebuilds sessions/projects with the corrected approval_mode
// CHECK, verifies referential consistency, and stamps user_version 5.
func applySchemaV5Tx(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, schemaV5DDL); err != nil {
		return fmt.Errorf("store: apply v5 schema: %w", err)
	}
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("store: v5 foreign key check: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if rows.Next() {
		return errors.New("store: v5 rebuild produced foreign key violations")
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("store: v5 foreign key check: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "PRAGMA user_version = 5"); err != nil {
		return fmt.Errorf("store: set user_version: %w", err)
	}
	return nil
}

type workspaceGroup struct {
	path      string
	createdMS int64
	updatedMS int64
}

func scanWorkspaceGroupsTx(ctx context.Context, tx *sql.Tx) ([]workspaceGroup, error) {
	rows, err := tx.QueryContext(ctx, `
SELECT DISTINCT workspace_path, MIN(created_at), MAX(updated_at)
FROM sessions
WHERE workspace_path != ''
GROUP BY workspace_path
ORDER BY MAX(updated_at) DESC`)
	if err != nil {
		return nil, fmt.Errorf("store: scan existing workspaces for v2 migration: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var groups []workspaceGroup
	for rows.Next() {
		var g workspaceGroup
		if err := rows.Scan(&g.path, &g.createdMS, &g.updatedMS); err != nil {
			return nil, fmt.Errorf("store: scan workspace group: %w", err)
		}
		groups = append(groups, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate workspace groups: %w", err)
	}
	return groups, nil
}

func (s *Store) migrateSessionsToProjectsTx(ctx context.Context, tx *sql.Tx) error {
	groups, err := scanWorkspaceGroupsTx(ctx, tx)
	if err != nil {
		return err
	}

	for _, g := range groups {
		projID := NewID()
		name := filepath.Base(filepath.Clean(g.path))
		if name == "" || name == "." || name == "/" {
			name = g.path
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO projects (
  id, name, workspace_path, default_preset_id, default_system_prompt,
  default_approval_mode, collapsed, created_at, updated_at
) VALUES (?, ?, ?, 'coding-agent', '', 'ask', 0, ?, ?)`,
			projID, name, g.path, g.createdMS, g.updatedMS,
		); err != nil {
			return fmt.Errorf("store: insert migrated project for %s: %w", g.path, err)
		}
		if _, err := tx.ExecContext(ctx, `
UPDATE sessions SET project_id = ? WHERE workspace_path = ? AND project_id IS NULL`,
			projID, g.path,
		); err != nil {
			return fmt.Errorf("store: link sessions to migrated project %s: %w", projID, err)
		}
	}
	return nil
}

func (s *Store) backupBeforeUpgrade(ctx context.Context, fromVersion int) error {
	if _, err := s.db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		return fmt.Errorf("store: wal checkpoint before backup: %w", err)
	}
	dst := filepath.Join(s.dataDir, fmt.Sprintf("state.db.v%d.bak", fromVersion))
	if err := copyFileAtomic(s.dbPath, dst, 0o600); err != nil {
		return fmt.Errorf("store: backup state.db before upgrade: %w", err)
	}
	return nil
}

func copyFileAtomic(srcPath, dstPath string, mode os.FileMode) error {
	src, err := os.Open(srcPath) //nolint:gosec // paths are internal dataDir files constructed by Store
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()

	dir := filepath.Dir(dstPath)
	tmp, err := os.CreateTemp(dir, ".state.bak.*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := io.Copy(tmp, src); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return err
	}
	cleanup = false
	return syncDir(dir)
}

func syncDir(dir string) error {
	f, err := os.Open(dir) //nolint:gosec // syncing internal data directory
	if err != nil {
		return err
	}
	err = f.Sync()
	closeErr := f.Close()
	if err != nil {
		return err
	}
	return closeErr
}
