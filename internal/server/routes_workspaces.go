package server

import (
	"context"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
)

const workspacePickerTimeout = 180 * time.Second

func (s *Server) handlePickWorkspace(w http.ResponseWriter, r *http.Request) {
	var req struct {
		InitialPath string `json:"initial_path"`
		Prompt      string `json:"prompt"`
	}
	if !decodeStrictJSON(w, r, controlMaxBodyBytes, true, &req) {
		return
	}
	if !s.pickingDir.CompareAndSwap(false, true) {
		writeAPIError(w, r, http.StatusConflict, "conflict_error", "PICKER_BUSY", "A folder picker dialog is already open.", nil)
		return
	}
	defer s.pickingDir.Store(false)

	settings := s.settings.Get()
	fallbackInit := s.homeDir
	if len(settings.Locked.AllowedWorkspaceRoots) > 0 && strings.TrimSpace(req.InitialPath) == "" {
		fallbackInit = settings.Locked.AllowedWorkspaceRoots[0]
	}
	initialDir := resolvePickerInitialDir(req.InitialPath, fallbackInit)

	picker := s.pickerFn
	if picker == nil {
		picker = pickDirectoryNative
	}
	pickCtx, cancel := context.WithTimeout(r.Context(), workspacePickerTimeout)
	defer cancel()

	picked, cancelled, err := picker(pickCtx, initialDir, req.Prompt)
	if err != nil {
		writeAPIError(w, r, http.StatusBadGateway, "server_error", "PICKER_FAILED", err.Error(), nil)
		return
	}
	if cancelled {
		writeJSON(w, http.StatusOK, map[string]any{"cancelled": true})
		return
	}

	res := config.InspectWorkspace(picked, settings.Locked.AllowedWorkspaceRoots)
	writeJSON(w, http.StatusOK, s.workspaceValidationPayload(r.Context(), res, map[string]any{
		"cancelled": false,
		"path":      picked,
	}))
}

func (s *Server) handleCreateWorkspace(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if !decodeStrictJSON(w, r, controlMaxBodyBytes, false, &req) {
		return
	}
	settings := s.settings.Get()
	res, created := config.CreateWorkspaceDir(req.Path, settings.Locked.AllowedWorkspaceRoots)
	if !res.AgentAllowed {
		writeWorkspaceValidationError(w, r, res)
		return
	}
	writeJSON(w, http.StatusOK, s.workspaceValidationPayload(r.Context(), res, map[string]any{
		"created": created,
	}))
}

func writeWorkspaceValidationError(w http.ResponseWriter, r *http.Request, res config.WorkspaceValidation) {
	if res.CanonicalPath == "" ||
		(res.Exists && !res.IsDir) ||
		strings.Contains(res.DenyReason, "does not exist") ||
		strings.Contains(res.DenyReason, "ancestor") ||
		strings.Contains(res.DenyReason, "failed to create") {
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_WORKSPACE", res.DenyReason, nil)
		return
	}
	writeAPIError(w, r, http.StatusForbidden, "permission_error", "WORKSPACE_DENIED", res.DenyReason, nil)
}

func (s *Server) workspaceValidationPayload(
	ctx context.Context,
	res config.WorkspaceValidation,
	extra map[string]any,
) map[string]any {
	vaultAuthorized := false
	if res.AgentAllowed && res.CanonicalPath != "" {
		vaultAuthorized = s.isVaultAuthorized(ctx, res.CanonicalPath)
	}
	var denyReason *string
	if res.DenyReason != "" {
		d := res.DenyReason
		denyReason = &d
	}
	payload := map[string]any{
		"canonical_path":   res.CanonicalPath,
		"exists":           res.Exists,
		"is_dir":           res.IsDir,
		"agent_allowed":    res.AgentAllowed,
		"vault_authorized": vaultAuthorized,
		"deny_reason":      denyReason,
	}
	maps.Copy(payload, extra)
	return payload
}
