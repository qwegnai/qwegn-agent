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

// TestMigrationV5AllowsFullAccessMode seeds a legacy v4 database whose
// approval_mode CHECK omits 'full-access' (the constraint that made Full
// Access mode updates fail at the SQL level), upgrades it, and verifies the
// rebuilt schema accepts the mode while preserving existing rows.
func TestMigrationV5AllowsFullAccessMode(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "v5upgrade")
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
CREATE TABLE sessions (id TEXT PRIMARY KEY, project_id TEXT, preset_id TEXT NOT NULL DEFAULT 'coding-agent', parent_session_id TEXT, fork_from_seq INTEGER, title TEXT NOT NULL, workspace_path TEXT NOT NULL DEFAULT '', approval_mode TEXT NOT NULL CHECK (approval_mode IN ('read-only','ask','sandbox-auto','auto')), model_id TEXT, system_prompt TEXT NOT NULL DEFAULT '', params_json TEXT NOT NULL DEFAULT '{}', cache_salt TEXT NOT NULL, qwg_session_id TEXT NOT NULL, qwg_node_id TEXT, import_source_id TEXT, enabled_mcps_json TEXT NOT NULL DEFAULT '["qwegn"]', tokens_input INTEGER NOT NULL DEFAULT 0, tokens_output INTEGER NOT NULL DEFAULT 0, tokens_cache_read INTEGER NOT NULL DEFAULT 0, last_prompt_tokens INTEGER NOT NULL DEFAULT 0, summary_files INTEGER NOT NULL DEFAULT 0, status TEXT NOT NULL, pause_reason TEXT, interrupted_on_restart INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
CREATE TABLE projects (id TEXT PRIMARY KEY, name TEXT NOT NULL, workspace_path TEXT NOT NULL DEFAULT '', default_preset_id TEXT NOT NULL DEFAULT 'coding-agent', default_system_prompt TEXT NOT NULL DEFAULT '', default_approval_mode TEXT NOT NULL DEFAULT 'ask' CHECK (default_approval_mode IN ('read-only','ask','sandbox-auto','auto')), collapsed INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
INSERT INTO sessions (id, title, approval_mode, cache_salt, qwg_session_id, status, created_at, updated_at) VALUES ('legacy-1', 'Legacy Session', 'ask', 'salt-1', 'qwg-1', 'idle', 1000, 1000);
PRAGMA user_version = 4;`)
	if err != nil {
		t.Fatalf("seed legacy v4 db: %v", err)
	}
	_ = rawDB.Close()

	st, err := store.Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("store.Open v4->v5: %v", err)
	}
	defer func() { _ = st.Close() }()

	ver, err := st.QuickCheck(t.Context())
	if err != nil || ver != store.CurrentSchemaVersion {
		t.Fatalf("QuickCheck after v4->v5 = (%d, %v), want %d", ver, err, store.CurrentSchemaVersion)
	}
	if _, err := os.Stat(filepath.Join(dir, "state.db.v4.bak")); err != nil {
		t.Fatalf("expected v4 backup file before upgrade: %v", err)
	}

	got, err := st.GetSession(t.Context(), "legacy-1")
	if err != nil {
		t.Fatalf("GetSession legacy row after migration: %v", err)
	}
	if got.Title != "Legacy Session" {
		t.Fatalf("legacy row not preserved: %+v", got)
	}

	mode := config.ModeFullAccess
	if _, err := st.UpdateSession(t.Context(), "legacy-1", store.SessionPatch{ApprovalMode: &mode}); err != nil {
		t.Fatalf("UpdateSession full-access after migration: %v", err)
	}
	updated, err := st.GetSession(t.Context(), "legacy-1")
	if err != nil {
		t.Fatalf("GetSession after mode update: %v", err)
	}
	if updated.ApprovalMode != config.ModeFullAccess {
		t.Fatalf("approval_mode = %q, want full-access", updated.ApprovalMode)
	}

	rawDB2, err := sql.Open("sqlite", rawURI)
	if err != nil {
		t.Fatalf("sql.Open verify: %v", err)
	}
	defer func() { _ = rawDB2.Close() }()
	if _, err := rawDB2.ExecContext(t.Context(), `INSERT INTO projects (id, name, default_approval_mode, created_at, updated_at) VALUES ('proj-fa', 'FA Project', 'full-access', 1, 1)`); err != nil {
		t.Fatalf("projects full-access insert after migration: %v", err)
	}
}

// TestFreshStoreFullAccessMode verifies a brand-new database (all migrations
// applied, including the v5 rebuild) accepts Full Access mode end to end.
func TestFreshStoreFullAccessMode(t *testing.T) {
	t.Parallel()

	dir := filepath.Join(t.TempDir(), "fresh-fa")
	st, err := store.Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("store.Open fresh: %v", err)
	}
	defer func() { _ = st.Close() }()

	sess, err := st.CreateSession(t.Context(), store.Session{Title: "FA Session", ApprovalMode: config.ModeFullAccess})
	if err != nil {
		t.Fatalf("CreateSession full-access on fresh db: %v", err)
	}
	got, err := st.GetSession(t.Context(), sess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if got.ApprovalMode != config.ModeFullAccess {
		t.Fatalf("approval_mode = %q, want full-access", got.ApprovalMode)
	}
}
