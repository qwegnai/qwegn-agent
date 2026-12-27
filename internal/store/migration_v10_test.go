package store_test

import (
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

// TestMigrationV10AllowsChallengerRole seeds a v9 database whose agent_runs
// role CHECK omits 'challenger' (including blobs and agent_edges foreign-key
// references), upgrades it to v10, and verifies existing rows/edges survive,
// state.db.v9.bak is written, and 'challenger' runs can be persisted.
func TestMigrationV10AllowsChallengerRole(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "v10upgrade")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	dbPath := filepath.Join(dir, "state.db")
	rawURI := (&url.URL{Scheme: "file", Path: dbPath}).String()
	rawDB, err := sql.Open("sqlite", rawURI)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	_, err = rawDB.ExecContext(t.Context(), `
CREATE TABLE blobs (sha256 TEXT PRIMARY KEY, purpose TEXT NOT NULL, mime TEXT NOT NULL, bytes INTEGER NOT NULL, name TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL);
CREATE TABLE projects (id TEXT PRIMARY KEY, name TEXT NOT NULL, workspace_path TEXT NOT NULL DEFAULT '', default_preset_id TEXT NOT NULL DEFAULT 'coding-agent', default_system_prompt TEXT NOT NULL DEFAULT '', default_approval_mode TEXT NOT NULL DEFAULT 'ask' CHECK (default_approval_mode IN ('read-only','ask','sandbox-auto','auto','full-access')), collapsed INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
CREATE TABLE sessions (id TEXT PRIMARY KEY, project_id TEXT, preset_id TEXT NOT NULL DEFAULT 'coding-agent', parent_session_id TEXT, fork_from_seq INTEGER, title TEXT NOT NULL, workspace_path TEXT NOT NULL DEFAULT '', approval_mode TEXT NOT NULL CHECK (approval_mode IN ('read-only','ask','sandbox-auto','auto','full-access')), model_id TEXT, system_prompt TEXT NOT NULL DEFAULT '', params_json TEXT NOT NULL DEFAULT '{}', cache_salt TEXT NOT NULL, qwg_session_id TEXT NOT NULL, qwg_node_id TEXT, import_source_id TEXT, enabled_mcps_json TEXT NOT NULL DEFAULT '["qwegn"]', tokens_input INTEGER NOT NULL DEFAULT 0, tokens_output INTEGER NOT NULL DEFAULT 0, tokens_cache_read INTEGER NOT NULL DEFAULT 0, last_prompt_tokens INTEGER NOT NULL DEFAULT 0, summary_files INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL CHECK (status IN ('idle','running','awaiting_approval','paused','error','archived')), origin TEXT NOT NULL DEFAULT 'interactive' CHECK (origin IN ('interactive','automation')), pause_reason TEXT, interrupted_on_restart INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, archived_at INTEGER);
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
INSERT INTO blobs (sha256, purpose, mime, bytes, name, created_at) VALUES ('abc123', 'tool_output', 'text/plain', 5, 'out.txt', 1000);
INSERT INTO sessions (id, title, approval_mode, cache_salt, qwg_session_id, status, origin, created_at, updated_at) VALUES ('parent-1', 'Parent', 'ask', 'salt-p', 'qwg-p', 'idle', 'interactive', 1000, 1000);
INSERT INTO sessions (id, parent_session_id, title, approval_mode, cache_salt, qwg_session_id, status, origin, created_at, updated_at) VALUES ('child-1', 'parent-1', 'Child 1', 'read-only', 'salt-c1', 'qwg-c1', 'idle', 'interactive', 1000, 1000);
INSERT INTO sessions (id, parent_session_id, title, approval_mode, cache_salt, qwg_session_id, status, origin, created_at, updated_at) VALUES ('child-2', 'parent-1', 'Child 2', 'read-only', 'salt-c2', 'qwg-c2', 'idle', 'interactive', 1000, 1000);
INSERT INTO agent_runs (id, parent_session_id, child_session_id, group_id, node_key, role, goal, depth, status, output_blob_id, created_at) VALUES ('run-1', 'parent-1', 'child-1', 'grp-1', 'propose', 'research', 'Baseline scan', 1, 'succeeded', 'abc123', 1001);
INSERT INTO agent_runs (id, parent_session_id, child_session_id, group_id, node_key, role, goal, depth, status, created_at) VALUES ('run-2', 'parent-1', 'child-2', 'grp-1', 'verify', 'verifier', 'Verify scan', 1, 'succeeded', 1002);
INSERT INTO agent_edges (id, parent_session_id, from_run_id, to_run_id, edge_kind, created_at) VALUES ('edge-1', 'parent-1', 'run-1', 'run-2', 'depends_on', 1003);
PRAGMA user_version = 9;`)
	if err != nil {
		t.Fatalf("seed legacy v9 db: %v", err)
	}
	_ = rawDB.Close()

	st, err := store.Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("store.Open v9->v10: %v", err)
	}
	defer func() { _ = st.Close() }()

	ver, err := st.QuickCheck(t.Context())
	if err != nil || ver != store.CurrentSchemaVersion {
		t.Fatalf("QuickCheck after v9->v10 = (%d, %v), want %d", ver, err, store.CurrentSchemaVersion)
	}
	if _, err := os.Stat(filepath.Join(dir, "state.db.v9.bak")); err != nil {
		t.Fatalf("expected v9 backup file before upgrade: %v", err)
	}

	runs, err := st.ListAgentRuns(t.Context(), "parent-1")
	if err != nil || len(runs) != 2 {
		t.Fatalf("ListAgentRuns preserved = (%d, %v), want 2", len(runs), err)
	}
	edges, err := st.ListAgentEdges(t.Context(), "parent-1")
	if err != nil || len(edges) != 1 {
		t.Fatalf("ListAgentEdges preserved = (%d, %v), want 1", len(edges), err)
	}

	parentID := "parent-1"
	child3, err := st.CreateSession(t.Context(), store.Session{
		ParentSessionID: &parentID,
		Title:           "Challenger Child",
		ApprovalMode:    config.ModeReadOnly,
	})
	if err != nil {
		t.Fatalf("CreateSession child3: %v", err)
	}
	challengerRun, err := st.CreateAgentRun(t.Context(), store.AgentRun{
		ParentSessionID: "parent-1",
		ChildSessionID:  child3.ID,
		GroupID:         "grp-1",
		NodeKey:         "challenge",
		Role:            store.AgentRoleChallenger,
		Goal:            "Falsify baseline proposal",
		Depth:           1,
		Status:          store.AgentRunQueued,
	})
	if err != nil {
		t.Fatalf("CreateAgentRun challenger after v10 migration: %v", err)
	}
	if challengerRun.Role != store.AgentRoleChallenger {
		t.Fatalf("challenger role = %q, want challenger", challengerRun.Role)
	}
}

// TestFreshStoreChallengerRole verifies a brand-new database accepts the
// challenger subagent role end to end.
func TestFreshStoreChallengerRole(t *testing.T) {
	t.Parallel()

	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "fresh-v10"))
	if err != nil {
		t.Fatalf("store.Open fresh: %v", err)
	}
	defer func() { _ = st.Close() }()

	parent, err := st.CreateSession(t.Context(), store.Session{Title: "Parent", ApprovalMode: config.ModeAsk})
	if err != nil {
		t.Fatalf("CreateSession parent: %v", err)
	}
	child, err := st.CreateSession(t.Context(), store.Session{
		ParentSessionID: &parent.ID,
		Title:           "Challenger",
		ApprovalMode:    config.ModeReadOnly,
	})
	if err != nil {
		t.Fatalf("CreateSession child: %v", err)
	}
	created, err := st.CreateAgentRun(t.Context(), store.AgentRun{
		ParentSessionID: parent.ID,
		ChildSessionID:  child.ID,
		GroupID:         "grp-fresh",
		NodeKey:         "challenge",
		Role:            store.AgentRoleChallenger,
		Goal:            "Falsify design assumptions",
		Depth:           1,
		Status:          store.AgentRunSucceeded,
	})
	if err != nil {
		t.Fatalf("CreateAgentRun challenger on fresh db: %v", err)
	}
	loaded, err := st.GetAgentRun(t.Context(), created.ID)
	if err != nil || loaded.Role != store.AgentRoleChallenger {
		t.Fatalf("GetAgentRun = (%+v, %v), want challenger", loaded, err)
	}
}
