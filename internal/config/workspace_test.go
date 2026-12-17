package config

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestValidateWorkspaceRoot(t *testing.T) {
	t.Parallel()

	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}

	// Create a safe temporary directory outside /tmp? Note t.TempDir() on macOS is under
	// /var/folders/... which is NOT blocked (only exact /var and /private/var and /tmp are blocked).
	safeDir := t.TempDir()
	got, err := ValidateWorkspaceRoot(safeDir, nil)
	if err != nil {
		t.Fatalf("ValidateWorkspaceRoot(%s) unexpected error: %v", safeDir, err)
	}
	wantCanon, _ := filepath.EvalSymlinks(safeDir)
	if got != filepath.Clean(wantCanon) {
		t.Errorf("canonical = %q, want %q", got, wantCanon)
	}

	// Regular file must be rejected.
	filePath := filepath.Join(safeDir, "not-a-dir.txt")
	if err := os.WriteFile(filePath, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if _, err := ValidateWorkspaceRoot(filePath, nil); !errors.Is(err, ErrForbiddenWorkspace) {
		t.Errorf("file workspace err = %v, want ErrForbiddenWorkspace", err)
	}

	// .app bundle paths must be rejected.
	appDir := filepath.Join(safeDir, "Fake.app", "Contents")
	if err := os.MkdirAll(appDir, 0o700); err != nil {
		t.Fatalf("mkdir app: %v", err)
	}
	if _, err := ValidateWorkspaceRoot(appDir, nil); !errors.Is(err, ErrForbiddenWorkspace) {
		t.Errorf(".app workspace err = %v, want ErrForbiddenWorkspace", err)
	}

	blocked := []string{
		"",
		"bad\x00path",
		"/",
		"/Users",
		"/Volumes",
		"/tmp",
		"/private/tmp",
		"/var",
		"/private/var",
		"/etc",
		"/System",
		"/Library",
		"/Applications",
		"/usr",
		"/dev",
		home,
		filepath.Join(home, ".qwg"),
		filepath.Join(home, ".ssh"),
	}
	for _, p := range blocked {
		if _, err := ValidateWorkspaceRoot(p, nil); !errors.Is(err, ErrForbiddenWorkspace) {
			t.Errorf("ValidateWorkspaceRoot(%q) = nil/wrong err (%v), want ErrForbiddenWorkspace", p, err)
		}
	}

	// AllowedWorkspaceRoots containment check.
	sub := filepath.Join(safeDir, "repo-a")
	other := t.TempDir()
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatalf("mkdir sub: %v", err)
	}
	if _, err := ValidateWorkspaceRoot(sub, []string{safeDir}); err != nil {
		t.Errorf("contained repo rejected: %v", err)
	}
	if _, err := ValidateWorkspaceRoot(other, []string{safeDir}); !errors.Is(err, ErrForbiddenWorkspace) {
		t.Errorf("outside allowedRoots err = %v, want ErrForbiddenWorkspace", err)
	}
}

func TestValidateLoopbackURLAndListenAddr(t *testing.T) {
	t.Parallel()

	goodURLs := []string{
		"http://127.0.0.1:8080",
		"http://localhost:8080",
		"http://[::1]:8080",
	}
	for _, raw := range goodURLs {
		if _, err := ValidateLoopbackURL(raw); err != nil {
			t.Errorf("ValidateLoopbackURL(%q) unexpected error: %v", raw, err)
		}
	}

	badURLs := []string{
		"https://127.0.0.1:8080",
		"http://0.0.0.0:8080",
		"http://192.168.1.5:8080",
		"http://user:pass@127.0.0.1:8080",
		"http://127.0.0.1:8080?x=1",
		"http://example.com:8080",
	}
	for _, raw := range badURLs {
		if _, err := ValidateLoopbackURL(raw); !errors.Is(err, ErrNonLoopbackURL) {
			t.Errorf("ValidateLoopbackURL(%q) err = %v, want ErrNonLoopbackURL", raw, err)
		}
	}

	if _, _, err := ValidateLoopbackListenAddr("127.0.0.1:8081"); err != nil {
		t.Errorf("ValidateLoopbackListenAddr(127.0.0.1:8081) err = %v", err)
	}
	if _, _, err := ValidateLoopbackListenAddr("[::1]:8081"); err != nil {
		t.Errorf("ValidateLoopbackListenAddr([::1]:8081) err = %v", err)
	}
	for _, bad := range []string{"0.0.0.0:8081", ":8081", "localhost:8081", "10.0.0.1:8081"} {
		if _, _, err := ValidateLoopbackListenAddr(bad); !errors.Is(err, ErrNonLoopbackURL) {
			t.Errorf("ValidateLoopbackListenAddr(%q) err = %v, want ErrNonLoopbackURL", bad, err)
		}
	}
}

func TestCreateWorkspaceDir(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	canonBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatalf("EvalSymlinks(%s): %v", base, err)
	}
	target := filepath.Join(canonBase, "projects", "nested-tmp")

	res, created := CreateWorkspaceDir(target, []string{canonBase})
	if !created || !res.Exists || !res.IsDir || !res.AgentAllowed || res.CanonicalPath != target {
		t.Fatalf("CreateWorkspaceDir(%q) = %+v created=%v", target, res, created)
	}

	// Second call is idempotent (created=false).
	res2, created2 := CreateWorkspaceDir(target, []string{canonBase})
	if created2 || !res2.AgentAllowed || res2.CanonicalPath != target {
		t.Fatalf("second CreateWorkspaceDir(%q) = %+v created=%v", target, res2, created2)
	}

	// Outside allowed_workspace_roots must fail WITHOUT creating the directory on disk.
	outsideRoot := t.TempDir()
	outsideMissing := filepath.Join(outsideRoot, "should-not-exist")
	badRes, badCreated := CreateWorkspaceDir(outsideMissing, []string{canonBase})
	if badCreated || badRes.AgentAllowed {
		t.Fatalf("expected outside root denied, got %+v created=%v", badRes, badCreated)
	}
	if _, statErr := os.Stat(outsideMissing); !os.IsNotExist(statErr) {
		t.Fatalf("denied folder must not be created on disk, stat err=%v", statErr)
	}

	// Sensitive .qwg subdir must also be denied without creation.
	home, _ := os.UserHomeDir()
	sensRes, sensCreated := CreateWorkspaceDir(filepath.Join(home, ".qwg", "nope-test-dir"), nil)
	if sensCreated || sensRes.AgentAllowed {
		t.Fatalf("expected sensitive path denied, got %+v created=%v", sensRes, sensCreated)
	}
}
