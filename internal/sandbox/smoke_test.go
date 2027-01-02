//go:build integration

package sandbox

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSeatbeltSmoke(t *testing.T) {
	t.Parallel()

	runner, err := NewSeatbeltRunner()
	if err != nil {
		t.Fatalf("NewSeatbeltRunner: %v", err)
	}

	// 1. Run built-in SmokeTest (used by qwg-agent doctor).
	if err := runner.SmokeTest(t.Context(), t.TempDir()); err != nil {
		t.Fatalf("SmokeTest failed: %v", err)
	}

	// 2. Run extended Apple Silicon toolchain probes (git status, python3, go test, clang link).
	base := t.TempDir()
	wsDir := filepath.Join(base, "repo")
	agentRoot := filepath.Join(base, "qwg-root")
	scratchDir := filepath.Join(agentRoot, "agent", "scratch", smokeUUIDv7)
	blobsDir := filepath.Join(agentRoot, "agent", "blobs")
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		t.Fatalf("mkdir ws: %v", err)
	}

	// Initialize tiny git repo + pure stdlib Go package + tiny C program inside wsDir.
	if err := os.WriteFile(filepath.Join(wsDir, "go.mod"), []byte("module example.com/smoke\n\ngo 1.27\n"), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "add_test.go"), []byte("package smoke\nimport \"testing\"\nfunc TestAdd(t *testing.T) { if 1+1 != 2 { t.Fatal() } }\n"), 0o600); err != nil {
		t.Fatalf("write add_test.go: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(wsDir, "csrc"), 0o700); err != nil {
		t.Fatalf("mkdir csrc: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wsDir, "csrc", "hello.c"), []byte("#include <stdio.h>\nint main(void){ puts(\"ok\"); return 0; }\n"), 0o600); err != nil {
		t.Fatalf("write hello.c: %v", err)
	}

	jail, err := OpenWorkspaceJail(wsDir, scratchDir, blobsDir)
	if err != nil {
		t.Fatalf("OpenWorkspaceJail: %v", err)
	}
	t.Cleanup(func() { _ = jail.Close() })

	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}

	baseReq := ShellRequest{
		WorkspaceRoot: jail.WorkspacePath(),
		ScratchEnvDir: jail.ScratchEnvDir(),
		AgentDataDir:  agentRoot,
		RealHomeDir:   home,
		Timeout:       30 * time.Second,
	}

	probes := []struct {
		name string
		bin  string
		cmd  string
	}{
		{name: "git_init_and_status", bin: "git", cmd: "git init -q && git status --short"},
		{name: "python3", bin: "python3", cmd: `python3 -c "print('py-ok')"`},
		{name: "go_test", bin: "go", cmd: "go test ./..."},
		{name: "clang_link", bin: "clang", cmd: "clang csrc/hello.c -o csrc/hello && ./csrc/hello"},
	}

	for _, p := range probes {
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			binPath, err := exec.LookPath(p.bin)
			if err != nil {
				t.Skipf("%s not installed", p.bin)
			}
			req := baseReq
			req.Command = p.cmd
			configureExternalToolchain(t, &req, p.bin, binPath)
			res, runErr := runner.RunShell(t.Context(), req)
			if runErr != nil || res.ExitCode != 0 {
				t.Fatalf("%s failed (rc=%d err=%v stdout=%q stderr=%q)", p.name, res.ExitCode, runErr, strings.TrimSpace(string(res.Stdout)), strings.TrimSpace(string(res.Stderr)))
			}
		})
	}

	t.Run("readonly_workspace", func(t *testing.T) {
		t.Parallel()
		binPath, err := exec.LookPath("go")
		if err != nil {
			t.Skip("go not installed")
		}
		req := baseReq
		req.ReadOnlyWorkspace = true
		req.Command = "if touch ro-probe-should-fail 2>/dev/null; then exit 42; fi; touch \"$TMPDIR/scratch-ok\" && go test ./..."
		configureExternalToolchain(t, &req, "go", binPath)
		res, runErr := runner.RunShell(t.Context(), req)
		if runErr != nil || res.ExitCode != 0 {
			t.Fatalf("readonly_workspace failed (rc=%d err=%v stdout=%q stderr=%q)", res.ExitCode, runErr, strings.TrimSpace(string(res.Stdout)), strings.TrimSpace(string(res.Stderr)))
		}
		if _, statErr := os.Stat(filepath.Join(wsDir, "ro-probe-should-fail")); !os.IsNotExist(statErr) {
			t.Fatalf("expected ro-probe-should-fail to be denied in ReadOnlyWorkspace mode")
		}
	})
}

func configureExternalToolchain(t *testing.T, req *ShellRequest, binName, binPath string) {
	t.Helper()

	binDir := filepath.Dir(binPath)
	if resolved, err := filepath.EvalSymlinks(binDir); err == nil {
		binDir = resolved
	}
	if slices.Contains(strings.Split(sandboxPATH, ":"), binDir) {
		return
	}

	req.Command = fmt.Sprintf("export PATH=%s:\"$PATH\"; %s", shellSingleQuote(binDir), req.Command)

	readRoot := binDir
	if binName == "go" {
		if out, err := exec.CommandContext(t.Context(), binPath, "env", "GOROOT").Output(); err == nil {
			if goroot := strings.TrimSpace(string(out)); goroot != "" {
				readRoot = goroot
			} else {
				readRoot = filepath.Dir(binDir)
			}
		} else {
			readRoot = filepath.Dir(binDir)
		}
	}
	if !slices.Contains(req.SandboxExtraReadPaths, readRoot) {
		req.SandboxExtraReadPaths = append(req.SandboxExtraReadPaths, readRoot)
	}
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
