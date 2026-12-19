package mcp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildEnrichedStdioPathAndResolveCommand(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	localBin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(localBin, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeTool := filepath.Join(localBin, "fake-mcp-cli")
	if err := os.WriteFile(fakeTool, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	nvmBin := filepath.Join(home, ".nvm", "versions", "node", "v22.14.0", "bin")
	if err := os.MkdirAll(nvmBin, 0o755); err != nil {
		t.Fatal(err)
	}

	enriched := buildEnrichedStdioPath("", "/usr/bin:/bin", home)
	if !strings.Contains(enriched, localBin) {
		t.Fatalf("expected enriched PATH to include %q, got %q", localBin, enriched)
	}
	if !strings.Contains(enriched, nvmBin) {
		t.Fatalf("expected enriched PATH to include %q, got %q", nvmBin, enriched)
	}

	resolved := resolveStdioCommand("fake-mcp-cli", enriched)
	if resolved != fakeTool {
		t.Fatalf("resolveStdioCommand = %q, want %q", resolved, fakeTool)
	}
}

func TestStderrTailBoundedAndSanitized(t *testing.T) {
	t.Parallel()
	tail := newStderrTail(32)
	_, _ = tail.Write([]byte("prefix-that-overflows-the-ring-buffer\nfinal   error\nline"))
	got := tail.String()
	if len(got) > 32 {
		t.Fatalf("expected tail <= 32 bytes, got %d (%q)", len(got), got)
	}
	if !strings.Contains(got, "final error line") {
		t.Fatalf("expected trimmed tail to contain 'final error line', got %q", got)
	}
}
