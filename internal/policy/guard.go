package policy

import (
	"path/filepath"
	"strings"
)

// DefaultExtraRedLines returns unambiguous canonical sensitive paths under realHomeDir
// plus exact privileged invocations for POST /v1/cognitive/guard.
// Bare "sudo" or "sudo " are intentionally omitted to avoid substring false positives
// on benign words such as "pseudo" or "sudoku" (Spec 02 §4.3 & §5.3).
func DefaultExtraRedLines(realHomeDir string) []string {
	lines := []string{
		"~/.ssh",
		".ssh/",
		"~/.aws",
		".aws/",
		"~/.gnupg",
		".gnupg/",
		"~/.kube",
		".kube/",
		"~/.config/gcloud",
		"~/.qwg",
		"$HOME/.qwg",
		"${HOME}/.qwg",
		"library/keychains",
		"library/cookies",
		"library/application support/keychain",
		"/usr/bin/sudo",
		"security find-",
	}
	if trimmed := strings.TrimSpace(realHomeDir); trimmed != "" {
		cleanHome := filepath.Clean(trimmed)
		for _, suffix := range []string{
			".ssh",
			".aws",
			".gnupg",
			".kube",
			".config/gcloud",
			".qwg",
			"Library/Keychains",
			"Library/Cookies",
			"Library/Application Support/Keychain",
			"Library/Mail",
			"Library/Messages",
		} {
			lines = append(lines, filepath.Join(cleanHome, suffix))
		}
	}
	return lines
}

// MatchExtraRedLine returns the first case-insensitive DefaultExtraRedLines match found in command.
func MatchExtraRedLine(command, realHomeDir string) string {
	low := strings.ToLower(command)
	for _, needle := range DefaultExtraRedLines(realHomeDir) {
		if needle != "" && strings.Contains(low, strings.ToLower(needle)) {
			return needle
		}
	}
	return ""
}
