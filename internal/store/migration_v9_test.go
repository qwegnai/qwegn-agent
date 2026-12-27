package store_test

import (
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/store"
)

// TestMigrationV9AddsArchivedAt seeds a legacy v8 database whose sessions
// table lacks archived_at (with one archived and one idle row), upgrades it,
// and verifies the new column, the archived_at backfill from updated_at,
// the v8 backup file, and user_version 9.
func TestMigrationV9AddsArchivedAt(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "v9upgrade")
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
CREATE TABLE sessions (id TEXT PRIMARY KEY, project_id TEXT, preset_id TEXT NOT NULL DEFAULT 'coding-agent', parent_session_id TEXT, fork_from_seq INTEGER, title TEXT NOT NULL, workspace_path TEXT NOT NULL DEFAULT '', approval_mode TEXT NOT NULL CHECK (approval_mode IN ('read-only','ask','sandbox-auto','auto','full-access')), model_id TEXT, system_prompt TEXT NOT NULL DEFAULT '', params_json TEXT NOT NULL DEFAULT '{}', cache_salt TEXT NOT NULL, qwg_session_id TEXT NOT NULL, qwg_node_id TEXT, import_source_id TEXT, enabled_mcps_json TEXT NOT NULL DEFAULT '["qwegn"]', tokens_input INTEGER NOT NULL DEFAULT 0, tokens_output INTEGER NOT NULL DEFAULT 0, tokens_cache_read INTEGER NOT NULL DEFAULT 0, last_prompt_tokens INTEGER NOT NULL DEFAULT 0, summary_files INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL CHECK (status IN ('idle','running','awaiting_approval','paused','error','archived')), origin TEXT NOT NULL DEFAULT 'interactive' CHECK (origin IN ('interactive','automation')), pause_reason TEXT, interrupted_on_restart INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
CREATE TABLE projects (id TEXT PRIMARY KEY, name TEXT NOT NULL, workspace_path TEXT NOT NULL DEFAULT '', default_preset_id TEXT NOT NULL DEFAULT 'coding-agent', default_system_prompt TEXT NOT NULL DEFAULT '', default_approval_mode TEXT NOT NULL DEFAULT 'ask' CHECK (default_approval_mode IN ('read-only','ask','sandbox-auto','auto','full-access')), collapsed INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
INSERT INTO sessions (id, title, approval_mode, cache_salt, qwg_session_id, status, origin, created_at, updated_at) VALUES ('legacy-1', 'Legacy Archived', 'ask', 'salt-1', 'qwg-1', 'archived', 'interactive', 1000, 4321);
INSERT INTO sessions (id, title, approval_mode, cache_salt, qwg_session_id, status, origin, created_at, updated_at) VALUES ('legacy-2', 'Legacy Idle', 'ask', 'salt-2', 'qwg-2', 'idle', 'interactive', 1000, 2000);
PRAGMA user_version = 8;`)
	if err != nil {
		t.Fatalf("seed legacy v8 db: %v", err)
	}
	_ = rawDB.Close()

	st, err := store.Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("store.Open v8->v9: %v", err)
	}
	defer func() { _ = st.Close() }()

	ver, err := st.QuickCheck(t.Context())
	if err != nil || ver != store.CurrentSchemaVersion {
		t.Fatalf("QuickCheck after v8->v9 = (%d, %v), want %d", ver, err, store.CurrentSchemaVersion)
	}
	if _, err := os.Stat(filepath.Join(dir, "state.db.v8.bak")); err != nil {
		t.Fatalf("expected v8 backup file before upgrade: %v", err)
	}

	arch, err := st.GetSession(t.Context(), "legacy-1")
	if err != nil {
		t.Fatalf("GetSession legacy-1: %v", err)
	}
	if arch.Status != store.SessionArchived || arch.ArchivedAt == nil || arch.ArchivedAt.UnixMilli() != 4321 {
		t.Fatalf("legacy archived row not backfilled from updated_at: %+v", arch)
	}

	idle, err := st.GetSession(t.Context(), "legacy-2")
	if err != nil {
		t.Fatalf("GetSession legacy-2: %v", err)
	}
	if idle.ArchivedAt != nil {
		t.Fatalf("idle row must not receive archived_at: %+v", idle)
	}
}
