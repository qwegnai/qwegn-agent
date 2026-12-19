package server

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

func (s *Server) handleListProjects(w http.ResponseWriter, r *http.Request) {
	if s.projects == nil {
		writeJSON(w, http.StatusOK, map[string]any{"projects": []any{}})
		return
	}
	list, err := s.projects.ListProjects(r.Context())
	if err != nil {
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to list projects.", nil)
		return
	}
	out := make([]map[string]any, 0, len(list))
	for _, item := range list {
		out = append(out, buildProjectDTO(item.Project, item.SessionCount))
	}
	writeJSON(w, http.StatusOK, map[string]any{"projects": out})
}

func (s *Server) handleCreateProject(w http.ResponseWriter, r *http.Request) {
	if s.projects == nil {
		writeAPIError(w, r, http.StatusNotImplemented, "server_error", "UNSUPPORTED", "Projects store unavailable.", nil)
		return
	}
	var req struct {
		Name                string              `json:"name"`
		WorkspaceRoot       string              `json:"workspace_root"`
		CreateIfMissing     bool                `json:"create_if_missing"`
		DefaultPresetID     string              `json:"default_preset_id"`
		DefaultSystemPrompt string              `json:"default_system_prompt"`
		DefaultApprovalMode config.ApprovalMode `json:"default_approval_mode"`
	}
	if !decodeStrictJSON(w, r, controlMaxBodyBytes, false, &req) {
		return
	}

	settings := s.settings.Get()
	wsPath, ok := validateWorkspaceInputWithCreate(w, r, req.WorkspaceRoot, settings.Locked.AllowedWorkspaceRoots, req.CreateIfMissing)
	if !ok {
		return
	}
	mode := req.DefaultApprovalMode
	if mode == "" {
		mode = settings.Ergonomic.DefaultApprovalMode
	}
	if !validateApprovalModeInput(w, r, mode, settings.Locked.AllowAutoMode, settings.Locked.AllowFullAccess) {
		return
	}
	if len(req.DefaultSystemPrompt) > config.MaxSystemPromptBytes {
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", "default_system_prompt exceeds 32 KiB limit.", nil)
		return
	}

	created, err := s.projects.CreateProject(r.Context(), store.Project{
		Name:                strings.TrimSpace(req.Name),
		WorkspacePath:       wsPath,
		DefaultPresetID:     strings.TrimSpace(req.DefaultPresetID),
		DefaultSystemPrompt: req.DefaultSystemPrompt,
		DefaultApprovalMode: mode,
	})
	if err != nil {
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to create project.", nil)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"project": buildProjectDTO(created, 0),
	})
}

func (s *Server) handlePatchProject(w http.ResponseWriter, r *http.Request) {
	if s.projects == nil {
		writeAPIError(w, r, http.StatusNotImplemented, "server_error", "UNSUPPORTED", "Projects store unavailable.", nil)
		return
	}
	id := r.PathValue("id")
	var req struct {
		Name                *string              `json:"name"`
		WorkspaceRoot       *string              `json:"workspace_root"`
		CreateIfMissing     bool                 `json:"create_if_missing"`
		DefaultPresetID     *string              `json:"default_preset_id"`
		DefaultSystemPrompt *string              `json:"default_system_prompt"`
		DefaultApprovalMode *config.ApprovalMode `json:"default_approval_mode"`
		Collapsed           *bool                `json:"collapsed"`
	}
	if !decodeStrictJSON(w, r, controlMaxBodyBytes, false, &req) {
		return
	}

	settings := s.settings.Get()
	patch := store.ProjectPatch{
		Name:                req.Name,
		DefaultPresetID:     req.DefaultPresetID,
		DefaultSystemPrompt: req.DefaultSystemPrompt,
		Collapsed:           req.Collapsed,
	}
	if req.WorkspaceRoot != nil {
		canon, ok := validateWorkspaceInputWithCreate(w, r, *req.WorkspaceRoot, settings.Locked.AllowedWorkspaceRoots, req.CreateIfMissing)
		if !ok {
			return
		}
		patch.WorkspacePath = &canon
	}
	if req.DefaultApprovalMode != nil {
		if !validateApprovalModeInput(w, r, *req.DefaultApprovalMode, settings.Locked.AllowAutoMode, settings.Locked.AllowFullAccess) {
			return
		}
		patch.DefaultApprovalMode = req.DefaultApprovalMode
	}
	if req.DefaultSystemPrompt != nil && len(*req.DefaultSystemPrompt) > config.MaxSystemPromptBytes {
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", "default_system_prompt exceeds 32 KiB limit.", nil)
		return
	}

	updated, err := s.projects.UpdateProject(r.Context(), id, patch)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "PROJECT_NOT_FOUND", "Project not found.", nil)
			return
		}
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to update project.", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"project": buildProjectDTO(updated, 0),
	})
}

func (s *Server) handleDeleteProject(w http.ResponseWriter, r *http.Request) {
	if s.projects == nil {
		writeAPIError(w, r, http.StatusNotImplemented, "server_error", "UNSUPPORTED", "Projects store unavailable.", nil)
		return
	}
	if !requireDeleteConfirmation(w, r) {
		return
	}
	id := r.PathValue("id")
	if !s.stopProjectSessions(w, r, id) {
		return
	}

	res, err := s.projects.DeleteProject(r.Context(), id)
	if err != nil {
		s.writeDeleteProjectError(w, r, err)
		return
	}

	for _, sid := range res.DeletedSessionIDs {
		s.loop.DropSession(sid)
		s.removeSessionScratch(sid)
	}
	s.removeProjectScratchAndWorkspace(id)
	if res.WorkspaceUnreferenced && res.WorkspacePath != "" {
		s.loop.ReleaseWorkspaceLock(res.WorkspacePath)
	}
	s.triggerAsyncBlobGC()

	writeJSON(w, http.StatusOK, map[string]any{
		"deleted":                   true,
		"project_id":                id,
		"deleted_session_ids":       res.DeletedSessionIDs,
		"workspace_unreferenced":    res.WorkspaceUnreferenced,
		"working_directory_touched": false,
	})
}

func (s *Server) stopProjectSessions(w http.ResponseWriter, r *http.Request, projectID string) bool {
	sessionIDs, err := s.projects.ListProjectSessionIDs(r.Context(), projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "PROJECT_NOT_FOUND", "Project not found.", nil)
			return false
		}
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to list project sessions.", nil)
		return false
	}
	ctx := context.WithoutCancel(r.Context())
	for _, sid := range sessionIDs {
		if _, stopErr := s.loop.StopSession(ctx, sid); stopErr != nil && !errors.Is(stopErr, store.ErrNotFound) {
			writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to stop active session run.", nil)
			return false
		}
	}
	return true
}

func (s *Server) writeDeleteProjectError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeAPIError(w, r, http.StatusNotFound, "not_found_error", "PROJECT_NOT_FOUND", "Project not found.", nil)
	case errors.Is(err, store.ErrConflict):
		writeAPIError(w, r, http.StatusConflict, "conflict_error", "PROJECT_BUSY", "Project has an active session.", nil)
	default:
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to delete project.", nil)
	}
}

func buildProjectDTO(p store.Project, sessionCount int) map[string]any {
	return map[string]any{
		"id":                    p.ID,
		"name":                  p.Name,
		"workspace_root":        p.WorkspacePath,
		"git_branch":            config.ReadGitBranch(p.WorkspacePath),
		"default_preset_id":     p.DefaultPresetID,
		"default_system_prompt": p.DefaultSystemPrompt,
		"default_approval_mode": string(p.DefaultApprovalMode),
		"collapsed":             p.Collapsed,
		"session_count":         sessionCount,
		"created_at":            loop.FormatTime(p.CreatedAt),
		"updated_at":            loop.FormatTime(p.UpdatedAt),
	}
}
