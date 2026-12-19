package loop

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/qwegnai/qwegn-agent/internal/config"
)

func TestResolveSessionExecutionScope(t *testing.T) {
	t.Parallel()

	settings := config.DefaultSettings(t.TempDir())

	if got := ResolveSessionExecutionScope("", settings); got != config.ScopeSandbox {
		t.Fatalf("empty params scope = %q, want sandbox", got)
	}
	if got := ResolveSessionExecutionScope("{\"plan_mode\":true}", settings); got != config.ScopeSandbox {
		t.Fatalf("params without execution_scope = %q, want sandbox", got)
	}
	if got := ResolveSessionExecutionScope(`{"execution_scope":"host"}`, settings); got != config.ScopeHost {
		t.Fatalf("execution_scope=host = %q, want host", got)
	}
	if got := ResolveSessionExecutionScope(`{"execution_scope":"sandbox"}`, settings); got != config.ScopeSandbox {
		t.Fatalf("execution_scope=sandbox = %q, want sandbox", got)
	}

	// Unknown values fail closed to sandbox.
	if got := ResolveSessionExecutionScope(`{"execution_scope":"turbo"}`, settings); got != config.ScopeSandbox {
		t.Fatalf("invalid execution_scope = %q, want sandbox", got)
	}

	// Deprecated global alias: sandbox_enabled=false still selects Host Mode.
	legacy := settings
	legacy.Ergonomic.SandboxEnabled = false
	if got := ResolveSessionExecutionScope("", legacy); got != config.ScopeHost {
		t.Fatalf("legacy sandbox_enabled=false = %q, want host", got)
	}
	// An explicit param wins over the deprecated alias.
	if got := ResolveSessionExecutionScope(`{"execution_scope":"sandbox"}`, legacy); got != config.ScopeSandbox {
		t.Fatalf("explicit sandbox overrides legacy alias = %q, want sandbox", got)
	}
}

func TestResolveSessionAdditionalRoots(t *testing.T) {
	t.Parallel()

	existing := t.TempDir()
	missing := filepath.Join(t.TempDir(), "does-not-exist")

	got := ResolveSessionAdditionalRoots("")
	if got != nil {
		t.Fatalf("empty params roots = %v, want nil", got)
	}
	got = ResolveSessionAdditionalRoots(`{"additional_roots":[]}`)
	if got != nil {
		t.Fatalf("empty roots array = %v, want nil", got)
	}

	onlyValid := ResolveSessionAdditionalRoots(`{"additional_roots":["` + filepath.ToSlash(existing) + `"]}`)
	if len(onlyValid) != 1 || onlyValid[0] != canonicalTestPath(existing) {
		t.Fatalf("roots = %v, want [%s]", onlyValid, canonicalTestPath(existing))
	}

	mixed := ResolveSessionAdditionalRoots(`{"additional_roots":["` + filepath.ToSlash(existing) + `","` + filepath.ToSlash(missing) + `",""]}`)
	if len(mixed) != 1 {
		t.Fatalf("mixed roots = %v, want only the existing folder", mixed)
	}

	// Duplicate and workspace-root entries collapse to one canonical path.
	dupes := ResolveSessionAdditionalRoots(`{"additional_roots":["` + filepath.ToSlash(existing) + `","` + filepath.ToSlash(existing) + `/"]}`)
	if len(dupes) != 1 {
		t.Fatalf("duplicate roots = %v, want 1", dupes)
	}
}

func TestOpenSessionJailBundleHostScope(t *testing.T) {
	t.Parallel()

	dataDir := t.TempDir()
	wsDir := filepath.Join(dataDir, "repo")
	sharedDir := filepath.Join(dataDir, "shared")
	for _, dir := range []string{wsDir, sharedDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	settings := config.DefaultSettings(dataDir)
	params := `{"execution_scope":"host","additional_roots":["` + filepath.ToSlash(sharedDir) + `"]}`

	bundle, err := OpenSessionJailBundle(wsDir, "sess-1", dataDir, settings, params, false)
	if err != nil {
		t.Fatalf("OpenSessionJailBundle: %v", err)
	}
	defer func() { _ = bundle.Jail.Close() }()

	if bundle.Scope != config.ScopeHost {
		t.Fatalf("scope = %q, want host", bundle.Scope)
	}
	if len(bundle.AdditionalRoots) != 1 {
		t.Fatalf("additional roots = %v", bundle.AdditionalRoots)
	}

	target, err := bundle.Jail.Resolve(filepath.Join(sharedDir, "note.txt"), true)
	if err != nil {
		t.Fatalf("resolve attached root: %v", err)
	}
	if !target.External || target.RelPath != "note.txt" || !target.Writable {
		t.Fatalf("unexpected target %+v", target)
	}

	// Sandbox scope refuses unattached external paths.
	sandboxBundle, err := OpenSessionJailBundle(wsDir, "sess-2", dataDir, settings, "{}", false)
	if err != nil {
		t.Fatalf("OpenSessionJailBundle sandbox: %v", err)
	}
	defer func() { _ = sandboxBundle.Jail.Close() }()
	if sandboxBundle.Scope != config.ScopeSandbox {
		t.Fatalf("scope = %q, want sandbox", sandboxBundle.Scope)
	}
}

func canonicalTestPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(path)
}
