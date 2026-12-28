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

func TestSessionAllowRuleScopeLevelRoundTrip(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	st, err := store.Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	ver, err := st.QuickCheck(t.Context())
	if err != nil || ver != store.CurrentSchemaVersion {
		t.Fatalf("QuickCheck = (%d, %v), want %d", ver, err, store.CurrentSchemaVersion)
	}

	sess, err := st.CreateSession(t.Context(), store.Session{Title: "scope", ApprovalMode: config.ModeAsk})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := st.AddSessionAllowRule(t.Context(), store.SessionAllowRule{
		SessionID: sess.ID, ToolName: "run_shell", Pattern: "git status",
	}); err != nil {
		t.Fatalf("AddSessionAllowRule exact: %v", err)
	}
	if err := st.AddSessionAllowRule(t.Context(), store.SessionAllowRule{
		SessionID: sess.ID, ToolName: "run_shell", Pattern: "git push", ScopeLevel: store.ScopeSubcommand,
	}); err != nil {
		t.Fatalf("AddSessionAllowRule subcommand: %v", err)
	}

	rules, err := st.ListSessionAllowRules(t.Context(), sess.ID)
	if err != nil {
		t.Fatalf("ListSessionAllowRules: %v", err)
	}
	if len(rules) != 2 {
		t.Fatalf("rules = %+v, want 2", rules)
	}
	byPattern := map[string]string{}
	for _, r := range rules {
		byPattern[r.Pattern] = r.ScopeLevel
	}
	if byPattern["git status"] != store.ScopeExact {
		t.Fatalf("default scope = %q, want exact", byPattern["git status"])
	}
	if byPattern["git push"] != store.ScopeSubcommand {
		t.Fatalf("subcommand scope = %q, want subcommand", byPattern["git push"])
	}
}

// TestMigrationV11AddsScopeLevel seeds a v10 database whose session_allow_rules
// table lacks the scope_level column, upgrades it, and verifies existing rows
// default to 'exact' while new subcommand-scoped rules persist.
func TestMigrationV11AddsScopeLevel(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	st, err := store.Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	sess, err := st.CreateSession(t.Context(), store.Session{Title: "legacy", ApprovalMode: config.ModeAsk})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := st.AddSessionAllowRule(t.Context(), store.SessionAllowRule{
		SessionID: sess.ID, ToolName: "run_shell", Pattern: "git status",
	}); err != nil {
		t.Fatalf("AddSessionAllowRule: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	rawURI := (&url.URL{Scheme: "file", Path: filepath.Join(dir, "state.db")}).String()
	rawDB, err := sql.Open("sqlite", rawURI)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	_, err = rawDB.ExecContext(t.Context(), `
PRAGMA foreign_keys=OFF;
CREATE TABLE session_allow_rules_legacy (
  id         TEXT PRIMARY KEY,
  session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  tool_name  TEXT NOT NULL,
  pattern    TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  UNIQUE(session_id, tool_name, pattern)
);
INSERT INTO session_allow_rules_legacy (id, session_id, tool_name, pattern, created_at)
SELECT id, session_id, tool_name, pattern, created_at FROM session_allow_rules;
DROP TABLE session_allow_rules;
ALTER TABLE session_allow_rules_legacy RENAME TO session_allow_rules;
PRAGMA user_version = 10;`)
	if err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed legacy v10 db: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw db: %v", err)
	}

	st2, err := store.Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("store.Open v10->v11: %v", err)
	}
	t.Cleanup(func() { _ = st2.Close() })
	if _, err := os.Stat(filepath.Join(dir, "state.db.v10.bak")); err != nil {
		t.Fatalf("expected v10 backup file before upgrade: %v", err)
	}

	ver, err := st2.QuickCheck(t.Context())
	if err != nil || ver != store.CurrentSchemaVersion {
		t.Fatalf("QuickCheck after v10->v11 = (%d, %v), want %d", ver, err, store.CurrentSchemaVersion)
	}
	rules, err := st2.ListSessionAllowRules(t.Context(), sess.ID)
	if err != nil {
		t.Fatalf("ListSessionAllowRules after migration: %v", err)
	}
	if len(rules) != 1 || rules[0].Pattern != "git status" || rules[0].ScopeLevel != store.ScopeExact {
		t.Fatalf("migrated rules = %+v, want single exact rule git status", rules)
	}

	if err := st2.AddSessionAllowRule(t.Context(), store.SessionAllowRule{
		SessionID: sess.ID, ToolName: "run_shell", Pattern: "git push", ScopeLevel: store.ScopeSubcommand,
	}); err != nil {
		t.Fatalf("AddSessionAllowRule after migration: %v", err)
	}
	rules, err = st2.ListSessionAllowRules(t.Context(), sess.ID)
	if err != nil {
		t.Fatalf("ListSessionAllowRules post-insert: %v", err)
	}
	if len(rules) != 2 {
		t.Fatalf("rules after post-migration insert = %+v, want 2", rules)
	}
}

func TestAddSessionAllowRuleUpgradesExactToSubcommandOnly(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	st, err := store.Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	sess, err := st.CreateSession(t.Context(), store.Session{Title: "upgrade", ApprovalMode: config.ModeAsk})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := st.AddSessionAllowRule(t.Context(), store.SessionAllowRule{
		SessionID: sess.ID, ToolName: "run_shell", Pattern: "git push", ScopeLevel: store.ScopeExact,
	}); err != nil {
		t.Fatalf("AddSessionAllowRule exact: %v", err)
	}
	if err := st.AddSessionAllowRule(t.Context(), store.SessionAllowRule{
		SessionID: sess.ID, ToolName: "run_shell", Pattern: "git push", ScopeLevel: store.ScopeSubcommand,
	}); err != nil {
		t.Fatalf("AddSessionAllowRule subcommand upgrade: %v", err)
	}
	rules, err := st.ListSessionAllowRules(t.Context(), sess.ID)
	if err != nil {
		t.Fatalf("ListSessionAllowRules after upgrade: %v", err)
	}
	if len(rules) != 1 || rules[0].ScopeLevel != store.ScopeSubcommand {
		t.Fatalf("rules after upgrade = %+v, want single subcommand rule", rules)
	}

	if err := st.AddSessionAllowRule(t.Context(), store.SessionAllowRule{
		SessionID: sess.ID, ToolName: "run_shell", Pattern: "git push", ScopeLevel: store.ScopeExact,
	}); err != nil {
		t.Fatalf("AddSessionAllowRule exact re-insert: %v", err)
	}
	rules, err = st.ListSessionAllowRules(t.Context(), sess.ID)
	if err != nil {
		t.Fatalf("ListSessionAllowRules after re-insert: %v", err)
	}
	if len(rules) != 1 || rules[0].ScopeLevel != store.ScopeSubcommand {
		t.Fatalf("subcommand rule was downgraded: %+v", rules)
	}
}
