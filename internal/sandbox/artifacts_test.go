package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkspaceJailVirtualPrefixesAndSymlinkBlock(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	if canon, err := filepath.EvalSymlinks(base); err == nil {
		base = canon
	}
	artDir := filepath.Join(base, "artifacts", "root-1")
	scDir := filepath.Join(base, "scratch", "sess-1")
	blobsDir := filepath.Join(base, "blobs")

	jail, err := OpenWorkspaceJailWithArtifactRoots("", scDir, artDir, filepath.Join(scDir, "work"), blobsDir, nil, nil, true)
	if err != nil {
		t.Fatalf("OpenWorkspaceJailWithArtifactRoots: %v", err)
	}
	t.Cleanup(func() { _ = jail.Close() })

	// Virtual @artifacts and @scratch resolve even with nil WorkspaceRoot.
	artTarget, err := jail.Resolve("@artifacts/plan.md", true)
	if err != nil || artTarget.Scope != TargetArtifacts || artTarget.RelPath != "plan.md" {
		t.Fatalf("Resolve(@artifacts/plan.md) = (%+v, %v)", artTarget, err)
	}
	rootList, err := jail.Resolve("@artifacts", false)
	if err != nil || rootList.Scope != TargetArtifacts || rootList.RelPath != "." {
		t.Fatalf("Resolve(@artifacts) = (%+v, %v)", rootList, err)
	}
	scTarget, err := jail.Resolve("@scratch/analyze.py", true)
	if err != nil || scTarget.Scope != TargetScratch || scTarget.RelPath != "analyze.py" {
		t.Fatalf("Resolve(@scratch/analyze.py) = (%+v, %v)", scTarget, err)
	}

	// Traversal must fail closed.
	if _, err := jail.Resolve("@artifacts/../secret", false); !errors.Is(err, ErrPathEscaped) {
		t.Fatalf("expected ErrPathEscaped for traversal, got %v", err)
	}

	// Symlink inside artifacts pointing outside MUST fail with ErrSymlinkBlocked instead of falling through to Host Mode.
	outside := filepath.Join(base, "outside.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(artDir, "escape.txt")
	if err := os.Symlink(outside, linkPath); err != nil {
		t.Fatal(err)
	}
	if _, err := jail.Resolve(linkPath, false); !errors.Is(err, ErrSymlinkBlocked) {
		t.Fatalf("expected ErrSymlinkBlocked for symlink inside artifacts, got %v", err)
	}
}

func TestValidateProfileOptionsWorkspaceLessWithArtifacts(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	if canon, err := filepath.EvalSymlinks(base); err == nil {
		base = canon
	}
	agentDir := filepath.Join(base, ".qwg", "agent")
	sessID := "01944b5e-1111-7000-8000-000000000001"
	rootID := "01944b5e-0000-7000-8000-000000000001"
	envDir := filepath.Join(agentDir, "scratch", sessID, "env")
	workDir := filepath.Join(agentDir, "scratch", sessID, "work")
	artDir := filepath.Join(agentDir, "artifacts", rootID, "subagents", "research-01944b5e")
	for _, d := range []string{envDir, workDir, artDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	vp, err := validateProfileOptions(ProfileOptions{
		WorkspaceRoot:  "",
		ScratchEnvDir:  envDir,
		ScratchWorkDir: workDir,
		ArtifactsDir:   artDir,
		AgentDataDir:   agentDir,
		RealHomeDir:    filepath.Join(base, "home"),
	})
	if err != nil {
		t.Fatalf("validateProfileOptions: %v", err)
	}
	if strings.Contains(vp.profileText, `param "WORKSPACE"`) {
		t.Fatalf("empty WorkspaceRoot must omit WORKSPACE param from SBPL")
	}
	if !strings.Contains(vp.profileText, `param "ARTIFACTS_DIR"`) || !strings.Contains(vp.profileText, `param "SCRATCH_WORK"`) {
		t.Fatalf("expected ARTIFACTS_DIR and SCRATCH_WORK carve-outs in SBPL:\n%s", vp.profileText)
	}
	if got := defaultShellCwd(vp); got != workDir {
		t.Fatalf("defaultShellCwd = %q, want %q", got, workDir)
	}

	// Host and scrubbed env both inject daemon-controlled QWG_ARTIFACTS / QWG_SCRATCH.
	scrub := strings.Join(buildScrubbedEnv(envDir, artDir, workDir, nil, []string{"QWG_ARTIFACTS"}, map[string]string{"QWG_SCRATCH": "/evil"}), "\n")
	if !strings.Contains(scrub, "QWG_ARTIFACTS="+artDir) || !strings.Contains(scrub, "QWG_SCRATCH="+workDir) || strings.Contains(scrub, "/evil") {
		t.Fatalf("scrubbed env failed QWG_ARTIFACTS/QWG_SCRATCH guard: %s", scrub)
	}
	host := strings.Join(buildHostEnv(vp, false, nil, map[string]string{"QWG_ARTIFACTS": "/evil"}, map[string]string{"QWG_SCRATCH": "/evil2"}), "\n")
	if !strings.Contains(host, "QWG_ARTIFACTS="+artDir) || !strings.Contains(host, "QWG_SCRATCH="+workDir) {
		t.Fatalf("host env failed QWG_ARTIFACTS/QWG_SCRATCH override: %s", host)
	}
}
