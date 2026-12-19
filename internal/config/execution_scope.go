package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// ExecutionScope is the orthogonal boundary axis to ApprovalMode: it declares
// where the agent may execute and touch files. ApprovalMode answers "who
// authorizes"; ExecutionScope answers "inside which boundary".
type ExecutionScope string

const (
	// ScopeSandbox confines execution to the Seatbelt jail plus the session
	// workspace and any user-attached additional roots.
	ScopeSandbox ExecutionScope = "sandbox"
	// ScopeHost permits execution and file access on the live host, always
	// screened by the Decision Sidecar and never bypassing hard red-lines.
	ScopeHost ExecutionScope = "host"
)

// Host-scope failure codes surfaced to the UI and tool output.
const (
	ErrCodeHostScopeLocked       = "HOST_SCOPE_LOCKED"
	ErrCodeHostTargetDenied      = "HOST_TARGET_DENIED"
	ErrCodeHostScreenUnavailable = "HOST_SCREEN_UNAVAILABLE"
	ErrCodeExternalPathDenied    = "EXTERNAL_PATH_DENIED"
	ErrCodeHostApprovalRequired  = "HOST_APPROVAL_REQUIRED"
)

var ErrHostScopeLocked = errors.New("config: host scope is locked off")

// Valid reports whether s is one of the two defined execution scopes.
func (s ExecutionScope) Valid() bool {
	switch s {
	case ScopeSandbox, ScopeHost:
		return true
	default:
		return false
	}
}

// IsHost reports whether s is the outside-sandbox Host Mode posture.
func (s ExecutionScope) IsHost() bool { return s == ScopeHost }

// ParseExecutionScope decodes a raw execution_scope value, defaulting to
// ScopeSandbox when empty and failing closed on anything unrecognized.
func ParseExecutionScope(raw string) (ExecutionScope, error) {
	trimmed := strings.TrimSpace(strings.ToLower(raw))
	if trimmed == "" {
		return ScopeSandbox, nil
	}
	scope := ExecutionScope(trimmed)
	if !scope.Valid() {
		return ScopeSandbox, fmt.Errorf("%w: unknown execution_scope %q (want \"sandbox\" or \"host\")", ErrInvalidSetting, raw)
	}
	return scope, nil
}

// SensitiveExternalSuffixes lists home-relative trees that are never eligible
// for Host Mode file access, even with an explicit user approval. These are the
// credential stores and macOS persistence vectors that Host Mode must not touch.
func SensitiveExternalSuffixes() []string {
	return []string{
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
		"Library/LaunchAgents",
		"Library/LaunchDaemons",
		".zshrc",
		".bashrc",
		".zprofile",
		".bash_profile",
		".profile",
		".gitconfig",
		".netrc",
	}
}

// SensitiveExternalFileNames lists file basenames whose Host Mode access always
// requires interactive approval (never a silent auto-allow).
func SensitiveExternalFileNames() []string {
	return []string{
		".env",
		".mcp.json",
		"id_rsa",
		".gitconfig",
		".netrc",
		"credentials",
	}
}

// IsSensitiveExternalPath reports whether a canonical absolute path targets a
// credential store, agent state tree, macOS persistence vector, or shell startup
// file that Host Mode must refuse or force to interactive approval.
func IsSensitiveExternalPath(canonicalPath, realHomeDir string) bool {
	clean := filepath.Clean(canonicalPath)
	if matchesSensitiveSuffix(clean, realHomeDir) {
		return true
	}
	if isPersistencePath(clean) {
		return true
	}
	return matchesSensitiveFileName(clean)
}

// matchesSensitiveSuffix reports whether canonicalPath lands in a credential, agent
// state, or shell-startup tree (by suffix or under realHomeDir).
func matchesSensitiveSuffix(canonicalPath, realHomeDir string) bool {
	clean := filepath.Clean(canonicalPath)
	low := strings.ToLower(clean)
	for _, suffix := range SensitiveExternalSuffixes() {
		s := strings.ToLower(filepath.ToSlash(filepath.Clean(suffix)))
		if strings.HasSuffix(low, "/"+s) || low == s {
			return true
		}
		if realHomeDir != "" {
			joined := strings.ToLower(filepath.ToSlash(filepath.Join(filepath.Clean(realHomeDir), suffix)))
			if IsPathContained(clean, joined) {
				return true
			}
		}
	}
	return false
}

// isPersistencePath reports whether canonicalPath targets a macOS LaunchAgents or
// LaunchDaemons persistence vector.
func isPersistencePath(canonicalPath string) bool {
	low := strings.ToLower(filepath.Clean(canonicalPath))
	return strings.HasPrefix(low, "/library/launchdaemons") || strings.HasPrefix(low, "/library/launchagents")
}

// matchesSensitiveFileName reports whether the basename or extension marks secret
// material (key material, .env files, credentials, SSH key ids).
func matchesSensitiveFileName(canonicalPath string) bool {
	base := strings.ToLower(filepath.Base(filepath.Clean(canonicalPath)))
	for _, name := range SensitiveExternalFileNames() {
		lower := strings.ToLower(name)
		if base == lower || strings.HasPrefix(base, lower+".") {
			return true
		}
	}
	switch strings.ToLower(filepath.Ext(base)) {
	case ".pem", ".key", ".p12", ".pfx":
		return true
	}
	return strings.Contains(base, "credentials") || strings.HasPrefix(base, "id_rsa")
}
