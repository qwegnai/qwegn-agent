package store_test

import (
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/store"
)

func TestMigrationV15GraphSchemaAndBlobGC(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "v15upgrade")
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
CREATE TABLE sessions (id TEXT PRIMARY KEY, project_id TEXT, preset_id TEXT NOT NULL DEFAULT 'coding-agent', parent_session_id TEXT, fork_from_seq INTEGER, title TEXT NOT NULL, workspace_path TEXT NOT NULL DEFAULT '', approval_mode TEXT NOT NULL CHECK (approval_mode IN ('read-only','ask','sandbox-auto','auto','full-access')), model_id TEXT, system_prompt TEXT NOT NULL DEFAULT '', params_json TEXT NOT NULL DEFAULT '{}', cache_salt TEXT NOT NULL, qwg_session_id TEXT NOT NULL, qwg_node_id TEXT, import_source_id TEXT, enabled_mcps_json TEXT NOT NULL DEFAULT '["qwegn"]', tokens_input INTEGER NOT NULL DEFAULT 0, tokens_output INTEGER NOT NULL DEFAULT 0, tokens_cache_read INTEGER NOT NULL DEFAULT 0, last_prompt_tokens INTEGER NOT NULL DEFAULT 0, summary_files INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL CHECK (status IN ('idle','running','awaiting_approval','paused','error','archived')), origin TEXT NOT NULL DEFAULT 'interactive' CHECK (origin IN ('interactive','automation')), pause_reason TEXT, interrupted_on_restart INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, archived_at INTEGER);
CREATE TABLE messages (id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE, seq INTEGER NOT NULL, role TEXT NOT NULL, compaction_state TEXT NOT NULL DEFAULT 'active', usage_json TEXT, created_at INTEGER NOT NULL, UNIQUE(session_id, seq));
CREATE TABLE message_parts (id TEXT PRIMARY KEY, message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE, seq INTEGER NOT NULL, kind TEXT NOT NULL, text_body TEXT, payload_json TEXT, blob_id TEXT REFERENCES blobs(sha256) ON DELETE SET NULL);
CREATE TABLE tool_runs (id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE, message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE, tool_call_id TEXT NOT NULL, source TEXT NOT NULL, server_name TEXT NOT NULL, tool_name TEXT NOT NULL, args_json TEXT NOT NULL, guard_verdict TEXT NOT NULL, guard_confidence REAL, guard_reason TEXT, guard_red_line INTEGER NOT NULL DEFAULT 0, guard_degraded INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL, exit_code INTEGER, error_code TEXT, output_inline TEXT, output_blob_id TEXT REFERENCES blobs(sha256) ON DELETE SET NULL, output_bytes INTEGER NOT NULL DEFAULT 0, edited_path TEXT, edit_action TEXT, diff_unified TEXT, before_blob_id TEXT REFERENCES blobs(sha256) ON DELETE SET NULL, after_blob_id TEXT REFERENCES blobs(sha256) ON DELETE SET NULL, undoable INTEGER NOT NULL DEFAULT 0, undone_at INTEGER, created_at INTEGER NOT NULL, started_at INTEGER, finished_at INTEGER);
CREATE TABLE automation_steps (run_id TEXT NOT NULL, step_key TEXT NOT NULL, status TEXT NOT NULL, output_json TEXT NOT NULL DEFAULT '{}', output_blob_sha256 TEXT REFERENCES blobs(sha256) ON DELETE SET NULL, error_text TEXT, started_at INTEGER NOT NULL, finished_at INTEGER, PRIMARY KEY (run_id, step_key));
CREATE TABLE session_artifacts (id TEXT PRIMARY KEY, session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE, rel_path TEXT NOT NULL, title TEXT NOT NULL, kind TEXT NOT NULL, mime TEXT NOT NULL, size_bytes INTEGER NOT NULL, mtime_ms INTEGER NOT NULL, sha256 TEXT NOT NULL DEFAULT '', blob_id TEXT REFERENCES blobs(sha256) ON DELETE SET NULL, prev_blob_id TEXT REFERENCES blobs(sha256) ON DELETE SET NULL, version INTEGER NOT NULL DEFAULT 1, origin_turn_id TEXT, origin_msg_id TEXT, origin_tool_run_id TEXT, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, UNIQUE(session_id, rel_path));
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
CREATE TABLE agent_edges (
  id                TEXT PRIMARY KEY,
  parent_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  from_run_id       TEXT NOT NULL REFERENCES agent_runs(id) ON DELETE CASCADE,
  to_run_id         TEXT NOT NULL REFERENCES agent_runs(id) ON DELETE CASCADE,
  edge_kind         TEXT NOT NULL DEFAULT 'depends_on',
  created_at        INTEGER NOT NULL,
  UNIQUE(from_run_id, to_run_id, edge_kind)
);
INSERT INTO sessions (id, title, approval_mode, cache_salt, qwg_session_id, status, origin, created_at, updated_at) VALUES ('p1', 'Parent', 'sandbox-auto', 'salt-p', 'qwg-p', 'idle', 'interactive', 1000, 1000);
INSERT INTO sessions (id, parent_session_id, title, approval_mode, cache_salt, qwg_session_id, status, origin, created_at, updated_at) VALUES ('c1', 'p1', 'Child', 'read-only', 'salt-c', 'qwg-c', 'idle', 'interactive', 1000, 1000);
INSERT INTO agent_runs (id, parent_session_id, child_session_id, group_id, node_key, role, goal, depth, status, created_at) VALUES ('r1', 'p1', 'c1', 'g1', 'scan', 'research', 'Scan repo', 1, 'succeeded', 1001);
INSERT INTO agent_runs (id, parent_session_id, child_session_id, group_id, node_key, role, goal, depth, status, created_at) VALUES ('r2', 'p1', 'c1', 'g1', 'check', 'verifier', 'Check repo', 1, 'succeeded', 1002);
INSERT INTO agent_edges (id, parent_session_id, from_run_id, to_run_id, edge_kind, created_at) VALUES ('e1', 'p1', 'r1', 'r2', 'depends_on', 1003);
PRAGMA user_version = 14;`)
	if err != nil {
		t.Fatalf("seed v14 db: %v", err)
	}
	_ = rawDB.Close()

	st, err := store.Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("store.Open v14->v15: %v", err)
	}
	ver, err := st.QuickCheck(t.Context())
	if err != nil || ver != store.CurrentSchemaVersion {
		t.Fatalf("QuickCheck = (%d, %v), want %d", ver, err, store.CurrentSchemaVersion)
	}
	if _, err := os.Stat(filepath.Join(dir, "state.db.v14.bak")); err != nil {
		t.Fatalf("expected v14 backup file: %v", err)
	}

	// Verify existing rows/edges survived with defaults.
	runs, err := st.ListAgentRunsByGroup(t.Context(), "p1", "g1")
	if err != nil || len(runs) != 2 {
		t.Fatalf("ListAgentRunsByGroup = (%d, %v), want 2", len(runs), err)
	}
	if runs[0].Attempt != 1 || runs[0].MaxAttempts != 1 || runs[0].SpecJSON != "{}" || runs[0].AttemptsJSON != "[]" {
		t.Fatalf("unexpected v15 default fields on preserved row: %+v", runs[0])
	}
	edges, err := st.ListAgentEdges(t.Context(), "p1")
	if err != nil || len(edges) != 1 {
		t.Fatalf("ListAgentEdges = (%d, %v), want 1", len(edges), err)
	}

	// Store a blob and reference it solely from a role='code' run with NULL child_session_id.
	blob, err := st.PutBlob(t.Context(), store.BlobPurposeToolOutput, "text/plain", "gate.log", []byte("test failure output"))
	if err != nil {
		t.Fatalf("PutBlob: %v", err)
	}
	codeRun, err := st.CreateAgentRun(t.Context(), store.AgentRun{
		ParentSessionID: "p1",
		ChildSessionID:  "",
		GroupID:         "g2",
		NodeKey:         "test_gate",
		Role:            store.AgentRoleCode,
		Goal:            "Run go test",
		Depth:           1,
		Status:          store.AgentRunFailed,
		FailureClass:    store.FailureClassVerification,
		SpecJSON:        `{"node_key":"test_gate","role":"code","command":"go test ./..."}`,
		Attempt:         1,
		MaxAttempts:     3,
		OutputBlobID:    &blob.SHA256,
	})
	if err != nil {
		t.Fatalf("CreateAgentRun role=code: %v", err)
	}
	got, err := st.GetAgentRun(t.Context(), codeRun.ID)
	if err != nil {
		t.Fatalf("GetAgentRun code run: %v", err)
	}
	if got.ChildSessionID != "" || got.Role != store.AgentRoleCode || got.FailureClass != store.FailureClassVerification || got.MaxAttempts != 3 {
		t.Fatalf("unexpected code run round-trip: %+v", got)
	}

	// Blob ownership for parent, producing child, AND sibling subagent session.
	owned, err := st.BlobOwnedBySession(t.Context(), "p1", blob.SHA256)
	if err != nil || !owned {
		t.Fatalf("BlobOwnedBySession(parent) = (%v, %v), want true", owned, err)
	}
	if _, err := st.CreateSession(t.Context(), store.Session{ID: "c2", ParentSessionID: new("p1"), Title: "Sibling", ApprovalMode: "read-only"}); err != nil {
		t.Fatalf("CreateSession sibling c2: %v", err)
	}
	ownedChild, err := st.BlobOwnedBySession(t.Context(), "c1", blob.SHA256)
	if err != nil || !ownedChild {
		t.Fatalf("BlobOwnedBySession(child c1) = (%v, %v), want true", ownedChild, err)
	}
	ownedSib, err := st.BlobOwnedBySession(t.Context(), "c2", blob.SHA256)
	if err != nil || !ownedSib {
		t.Fatalf("BlobOwnedBySession(sibling c2) = (%v, %v), want true", ownedSib, err)
	}
	// Archive blob into attempts_json and clear live output_blob_id; GC & ownership must still protect it.
	codeRun.AttemptsJSON = `[{"attempt":1,"status":"failed","output_blob_id":"` + blob.SHA256 + `"}]`
	codeRun.OutputBlobID = nil
	if err := st.UpdateAgentRun(t.Context(), codeRun); err != nil {
		t.Fatalf("UpdateAgentRun archive blob: %v", err)
	}
	ownedArch, err := st.BlobOwnedBySession(t.Context(), "c2", blob.SHA256)
	if err != nil || !ownedArch {
		t.Fatalf("BlobOwnedBySession(archived sibling) = (%v, %v), want true", ownedArch, err)
	}
	removed, err := st.SweepUnreferencedBlobs(t.Context(), time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("SweepUnreferencedBlobs: %v", err)
	}
	for _, sha := range removed {
		if sha == blob.SHA256 {
			t.Fatalf("SweepUnreferencedBlobs deleted archived attempts_json output_blob_id %s", sha)
		}
	}

	// Check failure_class CHECK constraint directly via SQL.
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	rawDB, err = sql.Open("sqlite", rawURI)
	if err != nil {
		t.Fatalf("reopen sqlite: %v", err)
	}
	if _, err := rawDB.ExecContext(t.Context(), `
INSERT INTO agent_runs (id, parent_session_id, role, goal, status, failure_class, created_at)
VALUES ('bad1', 'p1', 'code', 'Bad', 'succeeded', 'failed_verification', 2000)`); err == nil {
		t.Fatal("expected CHECK constraint failure for non-empty failure_class on status='succeeded'")
	}

	// Downgrade user_version only to verify idempotent re-run of applySchemaV15Tx.
	if _, err := rawDB.ExecContext(t.Context(), "PRAGMA user_version = 14"); err != nil {
		t.Fatalf("downgrade user_version: %v", err)
	}
	_ = rawDB.Close()
	st, err = store.Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("re-open idempotent v14->v15: %v", err)
	}
	_ = st.Close()

	// Verify downgrade guard rejects schema newer than binary.
	rawDB, err = sql.Open("sqlite", rawURI)
	if err != nil {
		t.Fatalf("reopen sqlite for v99: %v", err)
	}
	if _, err := rawDB.ExecContext(t.Context(), "PRAGMA user_version = 99"); err != nil {
		t.Fatalf("set user_version=99: %v", err)
	}
	_ = rawDB.Close()
	if _, err := store.Open(t.Context(), dir); !errors.Is(err, store.ErrSchemaNewerThanBinary) {
		t.Fatalf("expected ErrSchemaNewerThanBinary for v99, got %v", err)
	}
}
