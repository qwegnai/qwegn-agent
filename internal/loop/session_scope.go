package loop

import (
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/sandbox"
)

// sessionScopeParams decodes the Host Mode boundary parameters stored in
// sessions.params_json: execution_scope and additional_roots.
type sessionScopeParams struct {
	ExecutionScope  string   `json:"execution_scope"`
	AdditionalRoots []string `json:"additional_roots"`
}

func decodeSessionScopeParams(paramsJSON string) sessionScopeParams {
	var parsed sessionScopeParams
	if strings.TrimSpace(paramsJSON) == "" {
		return parsed
	}
	if err := json.Unmarshal([]byte(paramsJSON), &parsed); err != nil {
		return sessionScopeParams{}
	}
	return parsed
}

// ResolveSessionExecutionScope returns the session's execution boundary. An explicit
// execution_scope param wins; otherwise the deprecated global
// ergonomic.sandbox_enabled=false still selects Host Mode for every session.
func ResolveSessionExecutionScope(paramsJSON string, settings config.Settings) config.ExecutionScope {
	parsed := decodeSessionScopeParams(paramsJSON)
	if strings.TrimSpace(parsed.ExecutionScope) != "" {
		scope, err := config.ParseExecutionScope(parsed.ExecutionScope)
		if err == nil {
			return scope
		}
	}
	if !settings.Ergonomic.SandboxEnabled {
		return config.ScopeHost
	}
	return config.ScopeSandbox
}

// ResolveSessionAdditionalRoots returns canonical user-attached extra roots,
// validated against the same denylists that protect workspace roots.
func ResolveSessionAdditionalRoots(paramsJSON string) []string {
	parsed := decodeSessionScopeParams(paramsJSON)
	if len(parsed.AdditionalRoots) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(parsed.AdditionalRoots))
	out := make([]string, 0, len(parsed.AdditionalRoots))
	for _, raw := range parsed.AdditionalRoots {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		canon, err := config.ValidateAdditionalRoot(trimmed)
		if err != nil {
			continue
		}
		if _, dup := seen[canon]; dup {
			continue
		}
		seen[canon] = struct{}{}
		out = append(out, canon)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// SessionJailBundle is the per-session jail plus the resolved boundary metadata the
// tool execution environment needs.
type SessionJailBundle struct {
	Jail            *sandbox.WorkspaceJail
	Scope           config.ExecutionScope
	AdditionalRoots []string
}

// OpenSessionJailBundle builds the session jail from workspace, scratch, blobs,
// disk-configured extra paths, and per-session additional roots. Host scope lets
// file tools resolve absolute targets through validated parent roots; sandbox scope
// stays confined to the workspace plus attached roots. perCallHostExec widens the
// jail for one call the user explicitly approved outside Seatbelt.
func OpenSessionJailBundle(
	workspacePath, sessionID, dataDir string,
	settings config.Settings,
	paramsJSON string,
	perCallHostExec bool,
) (SessionJailBundle, error) {
	return OpenSessionJailBundleForArtifacts(
		workspacePath,
		sessionID,
		filepath.Join(dataDir, "artifacts", sessionID),
		filepath.Join(dataDir, "scratch", sessionID, "work"),
		dataDir,
		settings,
		paramsJSON,
		perCallHostExec,
	)
}

// OpenSessionJailBundleForArtifacts builds the session jail with explicit persistent artifactsDir
// and scratchWorkDir paths (used for subagent namespaced root-parent sharing).
func OpenSessionJailBundleForArtifacts(
	workspacePath, sessionID, artifactsDir, scratchWorkDir, dataDir string,
	settings config.Settings,
	paramsJSON string,
	perCallHostExec bool,
) (SessionJailBundle, error) {
	extraReads := append([]string{}, settings.Locked.SandboxExtraReadPaths...)
	extraWrites := append([]string{}, settings.Locked.SandboxExtraWritePaths...)
	additionalRoots := ResolveSessionAdditionalRoots(paramsJSON)
	extraWrites = append(extraWrites, additionalRoots...)
	scope := ResolveSessionExecutionScope(paramsJSON, settings)
	hostScope := scope.IsHost() || perCallHostExec
	jail, err := sandbox.OpenWorkspaceJailWithArtifactRoots(
		workspacePath,
		filepath.Join(dataDir, "scratch", sessionID),
		artifactsDir,
		scratchWorkDir,
		filepath.Join(dataDir, "blobs"),
		extraReads,
		extraWrites,
		hostScope,
	)
	if err != nil {
		return SessionJailBundle{}, err
	}
	return SessionJailBundle{
		Jail:            jail,
		Scope:           scope,
		AdditionalRoots: additionalRoots,
	}, nil
}
