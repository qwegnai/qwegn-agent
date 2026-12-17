package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/config"
)

// WorkspacePickerFunc opens a native OS directory chooser with New Folder support.
type WorkspacePickerFunc func(ctx context.Context, initialDir, prompt string) (selectedPath string, cancelled bool, err error)

const jxaFolderPickerScript = `
ObjC.import("AppKit");
ObjC.import("Foundation");
const env = $.NSProcessInfo.processInfo.environment;
const initDir = ObjC.unwrap(env.objectForKey("QWG_PICKER_INITIAL_DIR")) || "";
const msg = ObjC.unwrap(env.objectForKey("QWG_PICKER_PROMPT")) || "Select working directory";
const app = $.NSApplication.sharedApplication;
app.setActivationPolicy($.NSApplicationActivationPolicyAccessory);
const panel = $.NSOpenPanel.openPanel;
panel.canChooseDirectories = true;
panel.canChooseFiles = false;
panel.allowsMultipleSelection = false;
panel.canCreateDirectories = true;
panel.resolvesAliases = true;
panel.prompt = "Select";
panel.message = msg;
if (initDir) {
  panel.directoryURL = $.NSURL.fileURLWithPathIsDirectory(initDir, true);
}
app.activateIgnoringOtherApps(true);
const res = panel.runModal;
if (res === $.NSModalResponseOK && panel.URL) {
  ObjC.unwrap(panel.URL.path);
} else {
  "";
}
`

func resolvePickerInitialDir(raw, homeFallback string) string {
	candidates := []string{raw, homeFallback}
	for _, cand := range candidates {
		trimmed := strings.TrimSpace(cand)
		if trimmed == "" || strings.ContainsRune(trimmed, '\x00') {
			continue
		}
		expanded, err := config.ExpandTilde(trimmed)
		if err != nil {
			continue
		}
		cur, err := filepath.Abs(expanded)
		if err != nil {
			continue
		}
		for {
			if info, statErr := os.Stat(cur); statErr == nil && info.IsDir() {
				return cur
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		return home
	}
	return "/"
}

func pickDirectoryNative(ctx context.Context, initialDir, prompt string) (string, bool, error) {
	if runtime.GOOS != "darwin" {
		return "", false, errors.New("native OS folder picker is supported on macOS only")
	}
	resolvedInit := resolvePickerInitialDir(initialDir, "")
	cleanPrompt := strings.TrimSpace(strings.ReplaceAll(prompt, "\x00", ""))
	if cleanPrompt == "" {
		cleanPrompt = "Select working directory"
	}

	cmd := exec.CommandContext(ctx, "/usr/bin/osascript", "-l", "JavaScript", "-e", jxaFolderPickerScript)
	cmd.Env = append(
		os.Environ(),
		"QWG_PICKER_INITIAL_DIR="+resolvedInit,
		"QWG_PICKER_PROMPT="+cleanPrompt,
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg == "" {
			errMsg = err.Error()
		}
		return "", false, fmt.Errorf("folder picker failed: %s", errMsg)
	}
	picked := strings.TrimSpace(stdout.String())
	if picked == "" {
		return "", true, nil
	}
	return picked, false, nil
}
