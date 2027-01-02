package store_test

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

func TestSchemaV16MigrationAndGraphSpecHash(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	st, err := store.Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	ver, err := st.QuickCheck(t.Context())
	if err != nil || ver != store.CurrentSchemaVersion {
		t.Fatalf("QuickCheck = (%d, %v), want %d", ver, err, store.CurrentSchemaVersion)
	}

	auto, err := st.CreateAutomation(t.Context(), store.Automation{
		Name:              "graph-auto",
		WorkspacePath:     "/tmp/ws",
		TriggerType:       store.TriggerInterval,
		TriggerConfigJSON: `{"every":"10m"}`,
		PolicyMode:        config.ModeSandboxAuto,
		GraphSpecJSON:     `[{"node_key":"chk","role":"code","goal":"Check","command":"go test ./..."}]`,
	}, nil)
	if err != nil {
		t.Fatalf("CreateAutomation: %v", err)
	}
	origHash := auto.SpecSHA256
	if origHash == "" {
		t.Fatal("expected non-empty SpecSHA256")
	}

	// Whitespace differences must produce identical spec_sha256.
	sameCopy := auto
	sameCopy.GraphSpecJSON = `[ { "node_key": "chk", "role": "code", "goal": "Check", "command": "go test ./..." } ]`
	if got := store.ComputeAutomationSpecHash(sameCopy); got != origHash {
		t.Fatalf("whitespace changed spec_sha256: got %s want %s", got, origHash)
	}

	nextMS := time.Now().Add(time.Hour).UnixMilli()
	if _, err := st.EnableAutomation(t.Context(), auto.ID, origHash, &nextMS); err != nil {
		t.Fatalf("EnableAutomation: %v", err)
	}

	// Updating graph_spec_json must recompute spec_sha256 and auto-disable.
	newSpec := `[{"node_key":"chk","role":"code","goal":"Check vet","command":"go vet ./..."}]`
	updated, disarmed, err := st.UpdateAutomation(t.Context(), auto.ID, store.AutomationPatch{
		GraphSpecJSON: &newSpec,
	}, nil)
	if err != nil {
		t.Fatalf("UpdateAutomation: %v", err)
	}
	if !disarmed || updated.Enabled {
		t.Fatalf("expected UpdateAutomation to disarm automation on graph_spec_json edit")
	}
	if updated.SpecSHA256 == origHash {
		t.Fatal("expected spec_sha256 to change when graph_spec_json changes")
	}
	if _, err := st.EnableAutomation(t.Context(), auto.ID, origHash, &nextMS); !errors.Is(err, store.ErrAutomationSpecChanged) {
		t.Fatalf("expected stale hash rejected with ErrAutomationSpecChanged, got %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Downgrade user_version only to verify idempotent re-run of applySchemaV16Tx.
	db, err := sql.Open("sqlite", filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := db.ExecContext(t.Context(), "PRAGMA user_version = 15"); err != nil {
		_ = db.Close()
		t.Fatalf("downgrade user_version: %v", err)
	}
	_ = db.Close()

	st2, err := store.Open(t.Context(), dir)
	if err != nil {
		t.Fatalf("re-open v15->v16: %v", err)
	}
	defer func() { _ = st2.Close() }()
	got, err := st2.GetAutomation(t.Context(), auto.ID)
	if err != nil || !strings.Contains(got.GraphSpecJSON, "go vet") {
		t.Fatalf("expected graph_spec_json preserved across idempotent v16 migration, got %+v err=%v", got, err)
	}
}

func TestParseAndValidateAutomationGraphSpec(t *testing.T) {
	t.Parallel()

	// Empty returns nil/empty cleanly.
	specs, canon, err := store.ParseAndValidateAutomationGraphSpec("  ")
	if err != nil || specs != nil || canon != "" {
		t.Fatalf("empty spec = (%v, %q, %v), want nil/' '/nil", specs, canon, err)
	}

	// Valid coder -> code -> verifier with on_fail promotes coder max_attempts.
	valid := `[
		{"node_key":"fix","role":"coder","goal":"Fix tests","workspace_mode":"worktree"},
		{"node_key":"test","role":"code","goal":"Run tests","command":"go test ./...","depends_on":["fix"],"on_fail":{"retry_target":"fix"}},
		{"node_key":"ver","role":"verifier","goal":"Audit diff","depends_on":["test"],"on_fail":{"retry_target":"fix","max_attempts":2}}
	]`
	specs, canon, err = store.ParseAndValidateAutomationGraphSpec(valid)
	if err != nil {
		t.Fatalf("expected valid graph, got err: %v", err)
	}
	if len(specs) != 3 || canon == "" || specs[0].MaxAttempts != 2 || specs[1].WorkspaceFrom != "fix" || specs[2].WorkspaceFrom != "fix" {
		t.Fatalf("unexpected normalized specs: %+v", specs)
	}

	cases := []struct {
		name string
		raw  string
	}{
		{"fork_rejected", `[{"node_key":"r","role":"research","goal":"Check","fork":true}]`},
		{"unknown_field", `[{"node_key":"r","role":"research","goal":"Check","bogus":1}]`},
		{"empty_array", `[]`},
		{"too_many_nodes", `[{"node_key":"n1","goal":"g"},{"node_key":"n2","goal":"g"},{"node_key":"n3","goal":"g"},{"node_key":"n4","goal":"g"},{"node_key":"n5","goal":"g"},{"node_key":"n6","goal":"g"},{"node_key":"n7","goal":"g"},{"node_key":"n8","goal":"g"},{"node_key":"n9","goal":"g"}]`},
		{"cycle", `[{"node_key":"a","role":"research","goal":"A","depends_on":["b"]},{"node_key":"b","role":"research","goal":"B","depends_on":["a"]}]`},
		{"missing_goal", `[{"node_key":"a","role":"code","command":"true"}]`},
	}
	for _, tc := range cases {
		if _, _, err := store.ParseAndValidateAutomationGraphSpec(tc.raw); !errors.Is(err, store.ErrInvalidGraph) {
			t.Errorf("%s: err = %v, want ErrInvalidGraph", tc.name, err)
		}
	}
}
