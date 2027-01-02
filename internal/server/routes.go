package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
	"github.com/qwegnai/qwegn-agent/internal/loop"
	"github.com/qwegnai/qwegn-agent/internal/store"
)

const (
	defaultBlobSliceLimit = 262144
	maxBlobSliceLimit     = 1048576
	maxBlobDownloadLimit  = 16 * 1024 * 1024
	healthProbeTimeout    = 1500 * time.Millisecond
)

func (s *Server) registerRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/agent/health", s.handleHealth)
	mux.HandleFunc("GET /v1/agent/settings", s.handleGetSettings)
	mux.HandleFunc("PATCH /v1/agent/settings", s.handlePatchSettings)
	mux.HandleFunc("POST /v1/agent/workspaces/validate", s.handleValidateWorkspace)
	mux.HandleFunc("POST /v1/agent/workspaces/pick", s.handlePickWorkspace)
	mux.HandleFunc("POST /v1/agent/workspaces/create", s.handleCreateWorkspace)

	mux.HandleFunc("GET /v1/agent/projects", s.handleListProjects)
	mux.HandleFunc("POST /v1/agent/projects", s.handleCreateProject)
	mux.HandleFunc("PATCH /v1/agent/projects/{id}", s.handlePatchProject)
	mux.HandleFunc("DELETE /v1/agent/projects/{id}", s.handleDeleteProject)

	mux.HandleFunc("GET /v1/agent/presets", s.handleListPresets)
	mux.HandleFunc("GET /v1/agent/skills", s.handleListSkills)
	mux.HandleFunc("POST /v1/agent/skills/reload", s.handleReloadSkills)
	mux.HandleFunc("GET /v1/agent/skills/{name}", s.handleGetSkill)
	mux.HandleFunc("GET /v1/agent/mcp/servers", s.handleListMCPServers)
	mux.HandleFunc("POST /v1/agent/mcp/servers", s.handleUpsertMCPServer)
	mux.HandleFunc("POST /v1/agent/mcp/reload", s.handleReloadMCPServers)
	mux.HandleFunc("POST /v1/agent/mcp/presets/{id}/enable", s.handleEnableMCPPreset)
	mux.HandleFunc("PATCH /v1/agent/mcp/servers/{name}", s.handlePatchMCPServer)
	mux.HandleFunc("DELETE /v1/agent/mcp/servers/{name}", s.handleDeleteMCPServer)
	mux.HandleFunc("POST /v1/agent/mcp/servers/{name}/reconnect", s.handleReconnectMCPServer)

	mux.HandleFunc("GET /v1/agent/sessions", s.handleListSessions)
	mux.HandleFunc("POST /v1/agent/sessions", s.handleCreateSession)
	mux.HandleFunc("POST /v1/agent/sessions/import", s.handleImportSessions)
	mux.HandleFunc("GET /v1/agent/sessions/{id}", s.handleGetSession)
	mux.HandleFunc("PATCH /v1/agent/sessions/{id}", s.handlePatchSession)
	mux.HandleFunc("DELETE /v1/agent/sessions/{id}", s.handleDeleteSession)
	mux.HandleFunc("GET /v1/agent/sessions/{id}/files", s.handleSessionFiles)
	mux.HandleFunc("GET /v1/agent/sessions/{id}/mentions/sessions", s.handleMentionSessions)
	mux.HandleFunc("GET /v1/agent/sessions/{id}/allow-rules", s.handleListSessionAllowRules)
	mux.HandleFunc("DELETE /v1/agent/sessions/{id}/allow-rules/{ruleId}", s.handleDeleteSessionAllowRule)
	mux.HandleFunc("GET /v1/agent/sessions/{id}/workspace-allow-rules", s.handleListWorkspaceAllowRules)
	mux.HandleFunc("DELETE /v1/agent/sessions/{id}/workspace-allow-rules/{ruleId}", s.handleDeleteWorkspaceAllowRule)

	mux.HandleFunc("POST /v1/agent/sessions/{id}/turns", s.handleStartTurn)
	mux.HandleFunc("GET /v1/agent/sessions/{id}/queue", s.handleListQueue)
	mux.HandleFunc("POST /v1/agent/sessions/{id}/queue", s.handleEnqueueMessage)
	mux.HandleFunc("PATCH /v1/agent/sessions/{id}/queue/{itemId}", s.handleUpdateQueuedMessage)
	mux.HandleFunc("DELETE /v1/agent/sessions/{id}/queue/{itemId}", s.handleDeleteQueuedMessage)
	mux.HandleFunc("POST /v1/agent/sessions/{id}/continue", s.handleContinueSession)
	mux.HandleFunc("POST /v1/agent/sessions/{id}/stop", s.handleStopSession)
	mux.HandleFunc("GET /v1/agent/sessions/{id}/processes", s.handleListProcesses)
	mux.HandleFunc("GET /v1/agent/sessions/{id}/processes/{procId}/output", s.handleReadProcessOutput)
	mux.HandleFunc("POST /v1/agent/sessions/{id}/processes/{procId}/kill", s.handleKillProcess)
	mux.HandleFunc("POST /v1/agent/sessions/{id}/compact", s.handleCompactSession)
	mux.HandleFunc("POST /v1/agent/sessions/{id}/undo-last-turn", s.handleUndoLastTurn)
	mux.HandleFunc("GET /v1/agent/sessions/{id}/events", s.handleSessionEvents)
	mux.HandleFunc("GET /v1/agent/events", s.handleGlobalEvents)
	s.registerAutomationRoutes(mux)
	s.registerSecretRoutes(mux)
	s.registerArtifactRoutes(mux)

	mux.HandleFunc("POST /v1/agent/approvals/{id}", s.handleResolveApproval)
	mux.HandleFunc("POST /v1/agent/questions/{id}/answer", s.handleAnswerQuestion)
	mux.HandleFunc("POST /v1/agent/subagents/{id}/stop", s.handleStopSubagent)
	mux.HandleFunc("POST /v1/agent/subagents/{id}/retry-branch", s.handleRetrySubagentBranch)
	mux.HandleFunc("POST /v1/agent/subagents/{id}/merge", s.handleMergeSubagent)
	mux.HandleFunc("POST /v1/agent/subagents/{id}/discard", s.handleDiscardSubagent)
	mux.HandleFunc("GET /v1/agent/subagents/{id}/diff", s.handleSubagentDiff)
	mux.HandleFunc("POST /v1/agent/tool-runs/{id}/undo", s.handleUndoToolRun)
	mux.HandleFunc("GET /v1/agent/blobs/{sha256}", s.handleGetBlob)

	mux.HandleFunc("OPTIONS /v1/agent/{rest...}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Allow", "GET, POST, PATCH, DELETE, OPTIONS")
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusNoContent)
	})

	mux.Handle("/ui/agent/", s.uiHandler)
	mux.HandleFunc("/v1/agent/", func(w http.ResponseWriter, r *http.Request) {
		writeAPIError(w, r, http.StatusNotFound, "not_found_error", "ROUTE_NOT_FOUND", "Unknown agent API route.", nil)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	probeCtx, cancel := context.WithTimeout(r.Context(), healthProbeTimeout)
	defer cancel()

	engInfo, sidecar := s.probeHealthEngine(probeCtx)
	sandboxCap := loop.EvaluateSandboxOverrideCapability(probeCtx, s.engine, s.settings.Get())

	mcpReady := false
	curatedTools := []string{}
	if s.mcpProbe != nil {
		ready, tools := s.mcpProbe.Health(probeCtx)
		mcpReady = ready
		if len(tools) > 0 {
			curatedTools = tools
		}
	}

	transport := "tcp"
	if s.listen.Mode == ListenUnixSocket {
		transport = "uds"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":            "ok",
		"version":           s.version,
		"pid":               os.Getpid(),
		"uptime_ms":         max(s.nowFn().Sub(s.startedAt).Milliseconds(), int64(0)),
		"transport":         transport,
		"active_runs":       s.loop.ActiveRunCount(),
		"pending_approvals": s.loop.PendingApprovalCount(),
		"engine":            engInfo,
		"sidecar":           sidecar,
		"sandbox":           sandboxCap,
		"mcp": map[string]any{
			"qwegine_ready": mcpReady,
			"curated_tools": curatedTools,
		},
		"schema_version": store.CurrentSchemaVersion,
	})
}

func (s *Server) probeHealthEngine(ctx context.Context) (engInfo, sidecar map[string]any) {
	engInfo = map[string]any{
		"reachable":      false,
		"model_loaded":   false,
		"model_name":     nil,
		"context_budget": 32768,
	}
	sidecar = map[string]any{
		"loaded":     false,
		"degraded":   true,
		"model_name": nil,
		"reason":     "Decision sidecar not loaded; sandbox-auto falls back to ask for shell commands.",
	}
	if s.engine == nil {
		return engInfo, sidecar
	}
	if info, err := s.engine.Info(ctx); err == nil {
		engInfo["reachable"] = true
		engInfo["model_loaded"] = info.ModelLoaded
		if info.ModelName != "" {
			engInfo["model_name"] = info.ModelName
		}
		engInfo["context_budget"] = info.ContextBudget
	}
	if ds, err := s.engine.DecisionStatus(ctx); err == nil {
		sidecar["loaded"] = ds.Loaded
		sidecar["degraded"] = !ds.Loaded
		sidecar["model_name"] = ds.ModelName
		switch {
		case ds.Loaded:
			sidecar["reason"] = nil
		case ds.FailureDetail != nil && *ds.FailureDetail != "":
			sidecar["reason"] = *ds.FailureDetail
		}
	}
	return engInfo, sidecar
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	cfg := s.settings.Get()
	probeCtx, cancel := context.WithTimeout(r.Context(), healthProbeTimeout)
	defer cancel()
	capState := loop.EvaluateSandboxOverrideCapability(probeCtx, s.engine, cfg)
	writeJSON(w, http.StatusOK, formatSettingsDTO(cfg, capState))
}

func (s *Server) handlePatchSettings(w http.ResponseWriter, r *http.Request) {
	raw, ok := readBoundedBody(w, r, controlMaxBodyBytes)
	if !ok {
		return
	}
	patch, err := config.DecodeSettingsPatch(raw)
	if err != nil {
		if errors.Is(err, config.ErrLockedSetting) {
			writeAPIError(w, r, http.StatusForbidden, "permission_error", "SETTING_LOCKED", err.Error(), nil)
			return
		}
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", err.Error(), nil)
		return
	}
	if patch.SandboxEnabled != nil && !*patch.SandboxEnabled {
		probeCtx, cancel := context.WithTimeout(r.Context(), healthProbeTimeout)
		capState := loop.EvaluateSandboxOverrideCapability(probeCtx, s.engine, s.settings.Get())
		cancel()
		if !capState.OverrideAllowed {
			if capState.ReasonCode == loop.SandboxFallbackDiskLocked {
				writeAPIError(w, r, http.StatusForbidden, "permission_error", "SETTING_LOCKED", capState.Reason, map[string]any{
					"sandbox_capability": capState,
				})
				return
			}
			writeAPIError(w, r, http.StatusConflict, "conflict_error", "DECISION_MODEL_REQUIRED", capState.Reason, map[string]any{
				"sandbox_capability": capState,
			})
			return
		}
	}
	prevFullAccess := s.settings.Get().Locked.AllowFullAccess
	updated, err := s.settings.PatchErgonomic(r.Context(), patch)
	if err != nil {
		if errors.Is(err, config.ErrLockedSetting) {
			writeAPIError(w, r, http.StatusForbidden, "permission_error", "SETTING_LOCKED", err.Error(), nil)
			return
		}
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", err.Error(), nil)
		return
	}
	if patch.AllowFullAccess != nil && *patch.AllowFullAccess != prevFullAccess {
		// Audit trail: allow_full_access is the only PATCH-able locked key and it
		// unlocks unsandboxed execution, so every flip is logged.
		s.logger.Warn("allow_full_access toggled via settings API", "from", prevFullAccess, "to", *patch.AllowFullAccess)
	}
	probeCtx, cancel := context.WithTimeout(r.Context(), healthProbeTimeout)
	defer cancel()
	capState := loop.EvaluateSandboxOverrideCapability(probeCtx, s.engine, updated)
	writeJSON(w, http.StatusOK, formatSettingsDTO(updated, capState))
}

func (s *Server) handleListSessionAllowRules(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.store.GetSession(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "SESSION_NOT_FOUND", "Session not found.", nil)
			return
		}
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to load session.", nil)
		return
	}
	rules, err := s.store.ListSessionAllowRules(r.Context(), id)
	if err != nil {
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to list session allow rules.", nil)
		return
	}
	dto := make([]map[string]any, 0, len(rules))
	for _, rule := range rules {
		dto = append(dto, map[string]any{
			"id":          rule.ID,
			"session_id":  rule.SessionID,
			"tool_name":   rule.ToolName,
			"pattern":     rule.Pattern,
			"scope_level": rule.ScopeLevel,
			"created_at":  loop.FormatTime(rule.CreatedAt),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"rules": dto})
}

func (s *Server) handleDeleteSessionAllowRule(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ruleID := r.PathValue("ruleId")
	if err := s.store.DeleteSessionAllowRule(r.Context(), id, ruleID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "ALLOW_RULE_NOT_FOUND", "Session allow rule not found.", nil)
			return
		}
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to revoke session allow rule.", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": ruleID})
}

func (s *Server) handleListWorkspaceAllowRules(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, err := s.store.GetSession(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "SESSION_NOT_FOUND", "Session not found.", nil)
			return
		}
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to load session.", nil)
		return
	}
	rules, err := s.store.ListWorkspaceAllowRules(r.Context(), sess.WorkspacePath)
	if err != nil {
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to list workspace allow rules.", nil)
		return
	}
	dto := make([]map[string]any, 0, len(rules))
	for _, rule := range rules {
		dto = append(dto, map[string]any{
			"id":             rule.ID,
			"workspace_path": rule.WorkspacePath,
			"tool_name":      rule.ToolName,
			"pattern":        rule.Pattern,
			"scope_level":    rule.ScopeLevel,
			"created_at":     loop.FormatTime(rule.CreatedAt),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"workspace_path": store.NormalizeWorkspaceRulePath(sess.WorkspacePath),
		"rules":          dto,
	})
}

func (s *Server) handleDeleteWorkspaceAllowRule(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ruleID := r.PathValue("ruleId")
	sess, err := s.store.GetSession(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "SESSION_NOT_FOUND", "Session not found.", nil)
			return
		}
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to load session.", nil)
		return
	}
	if err := s.store.DeleteWorkspaceAllowRule(r.Context(), sess.WorkspacePath, ruleID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "ALLOW_RULE_NOT_FOUND", "Workspace allow rule not found.", nil)
			return
		}
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to revoke workspace allow rule.", nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": ruleID})
}

func (s *Server) handleValidateWorkspace(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if !decodeStrictJSON(w, r, controlMaxBodyBytes, false, &req) {
		return
	}
	settings := s.settings.Get()
	res := config.InspectWorkspace(req.Path, settings.Locked.AllowedWorkspaceRoots)
	writeJSON(w, http.StatusOK, s.workspaceValidationPayload(r.Context(), res, nil))
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	includeArchived := strings.EqualFold(q.Get("include_archived"), "true") || q.Get("include_archived") == "1"
	onlyArchived := strings.EqualFold(q.Get("only_archived"), "true") || q.Get("only_archived") == "1"
	includeAutomations := strings.EqualFold(q.Get("include_automations"), "true") || q.Get("include_automations") == "1"
	// project_id is presence-sensitive: absent = no project filter, empty value =
	// project-less sessions only (store maps *ProjectID == "" to project_id IS NULL).
	var projectID *string
	if q.Has("project_id") {
		pid := q.Get("project_id")
		projectID = &pid
	}
	limit := 50
	if rawLim := strings.TrimSpace(q.Get("limit")); rawLim != "" {
		n, err := strconv.Atoi(rawLim)
		if err != nil || n < 1 || n > 200 {
			writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", "limit must be an integer between 1 and 200.", nil)
			return
		}
		limit = n
	}

	page, err := s.store.ListSessions(r.Context(), store.SessionListFilter{
		IncludeArchived:    includeArchived,
		OnlyArchived:       onlyArchived,
		IncludeAutomations: includeAutomations,
		ProjectID:          projectID,
		Limit:              limit,
		Cursor:             q.Get("cursor"),
		Query:              q.Get("q"),
	})
	if err != nil {
		if strings.Contains(err.Error(), "cursor") {
			writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", err.Error(), nil)
			return
		}
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to list sessions.", nil)
		return
	}

	settings := s.settings.Get()
	engineRoots := s.fetchVaultRoots(r.Context())
	budget := s.fetchContextBudget(r.Context())

	summaries := make([]map[string]any, 0, len(page.Sessions))
	for _, sess := range page.Sessions {
		summaries = append(summaries, buildSessionSummaryDTO(sess, settings, budget, 0, isPathInRoots(sess.WorkspacePath, engineRoots), ""))
	}
	var nextCursor *string
	if page.NextCursor != "" {
		c := page.NextCursor
		nextCursor = &c
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sessions":    summaries,
		"next_cursor": nextCursor,
	})
}

type sessionParamsInput struct {
	Temperature         *float64 `json:"temperature"`
	TopP                *float64 `json:"top_p,omitempty"`
	TopK                *int     `json:"top_k,omitempty"`
	RepetitionPenalty   *float64 `json:"repetition_penalty,omitempty"`
	ReasoningEffort     string   `json:"reasoning_effort"`
	MaxTokens           *int     `json:"max_tokens,omitempty"`
	WebEnabled          *bool    `json:"web_enabled,omitempty"`
	Autopilot           *bool    `json:"autopilot,omitempty"`
	AutopilotMaxSteps   *int     `json:"autopilot_max_steps,omitempty"`
	AutopilotReturnMode string   `json:"autopilot_return_mode,omitempty"`
	PlanMode            *bool    `json:"plan_mode,omitempty"`
	PlanReturnMode      string   `json:"plan_return_mode,omitempty"`
	GoalMode            *bool    `json:"goal_mode,omitempty"`
	// ExecutionScope is the Host Mode boundary axis: "sandbox" (default) or "host".
	ExecutionScope string `json:"execution_scope,omitempty"`
	// AdditionalRoots are user-attached extra folders readable/writable inside Seatbelt.
	AdditionalRoots []string `json:"additional_roots,omitempty"`
}

// validateHostScopeInput enforces the Host Mode gates on session params: the scope
// must be a known value, every additional root must pass the workspace denylists,
// and host scope requires the disk opt-in plus a live Decision Model.
func (s *Server) validateHostScopeInput(w http.ResponseWriter, r *http.Request, in *sessionParamsInput, settings config.Settings) bool {
	if in == nil {
		return true
	}
	scope, err := config.ParseExecutionScope(in.ExecutionScope)
	if err != nil {
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", err.Error(), nil)
		return false
	}
	for _, raw := range in.AdditionalRoots {
		if _, rootErr := config.ValidateAdditionalRoot(raw); rootErr != nil {
			writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", config.ErrCodeExternalPathDenied, rootErr.Error(), nil)
			return false
		}
	}
	if !scope.IsHost() {
		return true
	}
	if !settings.Locked.AllowUnsandboxedExec {
		writeAPIError(w, r, http.StatusForbidden, "permission_error", config.ErrCodeHostScopeLocked,
			"Host Mode requires locked.allow_unsandboxed_exec=true in settings.json.", nil)
		return false
	}
	if s.engine == nil {
		writeAPIError(w, r, http.StatusForbidden, "permission_error", config.ErrCodeHostScreenUnavailable,
			"Host Mode requires a live Decision Model; the engine client is not connected.", nil)
		return false
	}
	probeCtx, cancel := context.WithTimeout(r.Context(), healthProbeTimeout)
	defer cancel()
	capState := loop.EvaluateSandboxOverrideCapability(probeCtx, s.engine, settings)
	if !capState.OverrideAllowed {
		writeAPIError(w, r, http.StatusForbidden, "permission_error", capState.ReasonCode, capState.Reason, nil)
		return false
	}
	return true
}

type createSessionRequest struct {
	Title           string              `json:"title"`
	ProjectID       *string             `json:"project_id"`
	PresetID        string              `json:"preset_id"`
	WorkspaceRoot   string              `json:"workspace_root"`
	CreateIfMissing bool                `json:"create_if_missing"`
	ApprovalMode    config.ApprovalMode `json:"approval_mode"`
	SystemPrompt    string              `json:"system_prompt"`
	ModelID         *string             `json:"model_id"`
	Params          *sessionParamsInput `json:"params"`
}

func (s *Server) resolveInheritedProject(w http.ResponseWriter, r *http.Request, projectID *string) (*store.Project, bool) {
	if projectID == nil || strings.TrimSpace(*projectID) == "" {
		return nil, true
	}
	if s.projects == nil {
		writeAPIError(w, r, http.StatusNotFound, "not_found_error", "PROJECT_NOT_FOUND", "Projects store unavailable.", nil)
		return nil, false
	}
	p, err := s.projects.GetProject(r.Context(), strings.TrimSpace(*projectID))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "PROJECT_NOT_FOUND", "Project not found.", nil)
			return nil, false
		}
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to load project.", nil)
		return nil, false
	}
	return &p, true
}

func applyCreateSessionDefaults(req *createSessionRequest, settings config.Settings, proj *store.Project) (rawWS string, mode config.ApprovalMode, presetID, sysPrompt string) {
	rawWS = req.WorkspaceRoot
	mode = req.ApprovalMode
	presetID = strings.TrimSpace(req.PresetID)
	sysPrompt = req.SystemPrompt
	if proj != nil {
		if strings.TrimSpace(rawWS) == "" {
			rawWS = proj.WorkspacePath
		}
		if mode == "" && proj.DefaultApprovalMode.Valid() {
			mode = proj.DefaultApprovalMode
		}
		if presetID == "" {
			presetID = proj.DefaultPresetID
		}
		if strings.TrimSpace(sysPrompt) == "" {
			sysPrompt = proj.DefaultSystemPrompt
		}
	}
	if mode == "" {
		mode = settings.Ergonomic.DefaultApprovalMode
	}
	if presetID == "" {
		presetID = config.DefaultPresetID
	}
	return rawWS, mode, presetID, sysPrompt
}

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	var req createSessionRequest
	if !decodeStrictJSON(w, r, controlMaxBodyBytes, true, &req) {
		return
	}

	settings := s.settings.Get()
	inheritedProj, ok := s.resolveInheritedProject(w, r, req.ProjectID)
	if !ok {
		return
	}
	rawWS, mode, presetID, sysPrompt := applyCreateSessionDefaults(&req, settings, inheritedProj)
	wsPath, ok := validateWorkspaceInputWithCreate(w, r, rawWS, settings.Locked.AllowedWorkspaceRoots, req.CreateIfMissing)
	if !ok || !validateApprovalModeInput(w, r, mode, settings.Locked.AllowAutoMode, settings.Locked.AllowFullAccess) {
		return
	}
	if len(sysPrompt) > config.MaxSystemPromptBytes {
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", "system_prompt exceeds 32 KiB limit.", nil)
		return
	}
	paramsJSON, ok := encodeCreateSessionParams(w, r, req.Params, settings)
	if !ok {
		return
	}
	if !s.validateHostScopeInput(w, r, req.Params, settings) {
		return
	}

	var projIDPtr *string
	if inheritedProj != nil {
		pid := inheritedProj.ID
		projIDPtr = &pid
	}

	created, err := s.store.CreateSession(r.Context(), store.Session{
		ProjectID:     projIDPtr,
		PresetID:      presetID,
		Title:         strings.TrimSpace(req.Title),
		WorkspacePath: wsPath,
		ApprovalMode:  mode,
		ModelID:       req.ModelID,
		SystemPrompt:  sysPrompt,
		ParamsJSON:    paramsJSON,
	})
	if err != nil {
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to create session.", nil)
		return
	}

	budget := s.fetchContextBudget(r.Context())
	vaultOK := wsPath != "" && s.isVaultAuthorized(r.Context(), wsPath)
	writeJSON(w, http.StatusCreated, map[string]any{
		"session":           buildSessionSummaryDTO(created, settings, budget, 0, vaultOK, ""),
		"messages":          []loop.MessageDTO{},
		"tool_runs":         []loop.ToolRunDTO{},
		"pending_approvals": []loop.ApprovalDTO{},
		"pending_questions": []loop.QuestionDTO{},
		"plan":              nil,
		"subagents":         []loop.AgentRunDTO{},
		"agent_edges":       []loop.AgentEdgeDTO{},
		"compactions":       []loop.CompactionDTO{},
		"live_turn":         nil,
		"snapshot_seq":      0,
		"ring_oldest_seq":   0,
		"artifact_count":    0,
	})
}

func validateWorkspaceInputWithCreate(w http.ResponseWriter, r *http.Request, rawWS string, allowedRoots []string, createIfMissing bool) (string, bool) {
	trimmed := strings.TrimSpace(rawWS)
	if trimmed == "" {
		return "", true
	}
	var res config.WorkspaceValidation
	if createIfMissing {
		res, _ = config.CreateWorkspaceDir(trimmed, allowedRoots)
	} else {
		res = config.InspectWorkspace(trimmed, allowedRoots)
	}
	if !res.AgentAllowed {
		writeWorkspaceValidationError(w, r, res)
		return "", false
	}
	return res.CanonicalPath, true
}

func validateApprovalModeInput(w http.ResponseWriter, r *http.Request, mode config.ApprovalMode, allowAuto, allowFullAccess bool) bool {
	if !mode.Valid() {
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_MODE", "Unknown approval_mode.", nil)
		return false
	}
	if mode == config.ModeAuto && !allowAuto {
		writeAPIError(w, r, http.StatusForbidden, "permission_error", "SETTING_LOCKED", "auto approval mode requires disk opt-in (locked.allow_auto_mode=true).", nil)
		return false
	}
	if mode == config.ModeFullAccess && !allowFullAccess {
		writeAPIError(w, r, http.StatusForbidden, "permission_error", "SETTING_LOCKED", "full-access mode requires disk opt-in (locked.allow_full_access=true).", nil)
		return false
	}
	return true
}

func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	snap, err := s.loop.SessionSnapshot(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "SESSION_NOT_FOUND", "Session not found.", nil)
			return
		}
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to load session snapshot.", nil)
		return
	}

	settings := s.settings.Get()
	stepCount := 0
	if snap.LiveTurn != nil {
		stepCount = snap.LiveTurn.Step
	} else if snap.Session.Status == store.SessionPaused && snap.Session.PauseReason == store.PauseReasonMaxSteps {
		stepCount = loop.ResolveEffectiveMaxSteps(snap.Session.ParamsJSON, settings)
	}
	vaultOK := snap.Session.WorkspacePath != "" && s.isVaultAuthorized(r.Context(), snap.Session.WorkspacePath)
	dto := buildSessionSnapshotDTO(snap, settings, stepCount, vaultOK)
	dto["queue"] = s.sessionQueueDTO(id)
	writeJSON(w, http.StatusOK, dto)
}

func buildSessionSnapshotDTO(snap loop.SessionSnapshot, settings config.Settings, stepCount int, vaultOK bool) map[string]any {
	msgs := make([]loop.MessageDTO, 0, len(snap.Messages))
	for _, m := range snap.Messages {
		msgs = append(msgs, loop.ToMessageDTO(m, snap.PartsByMessage[m.ID]))
	}
	runs := make([]loop.ToolRunDTO, 0, len(snap.ToolRuns))
	for _, tr := range snap.ToolRuns {
		runs = append(runs, loop.ToToolRunDTO(tr))
	}
	approvals := make([]loop.ApprovalDTO, 0, len(snap.PendingApprovals))
	for _, ap := range snap.PendingApprovals {
		approvals = append(approvals, loop.ToApprovalDTO(ap))
	}
	questions := make([]loop.QuestionDTO, 0, len(snap.PendingQuestions))
	for _, q := range snap.PendingQuestions {
		questions = append(questions, loop.ToQuestionDTO(q))
	}
	secretReqs := make([]loop.SecretRequestDTO, 0, len(snap.PendingSecretRequests))
	for _, sr := range snap.PendingSecretRequests {
		secretReqs = append(secretReqs, loop.ToSecretRequestDTO(sr))
	}
	subagents := make([]loop.AgentRunDTO, 0, len(snap.Subagents))
	for _, sub := range snap.Subagents {
		subagents = append(subagents, loop.ToAgentRunDTO(sub))
	}
	agentEdges := make([]loop.AgentEdgeDTO, 0, len(snap.AgentEdges))
	for _, edge := range snap.AgentEdges {
		agentEdges = append(agentEdges, loop.ToAgentEdgeDTO(edge))
	}
	compactions := make([]loop.CompactionDTO, 0, len(snap.Compactions))
	for _, c := range snap.Compactions {
		compactions = append(compactions, loop.ToCompactionDTO(c))
	}

	return map[string]any{
		"session":                 buildSessionSummaryDTO(snap.Session, settings, snap.ContextBudget, stepCount, vaultOK, snap.ActiveWorktreePath),
		"messages":                msgs,
		"tool_runs":               runs,
		"pending_approvals":       approvals,
		"pending_questions":       questions,
		"pending_secret_requests": secretReqs,
		"plan":                    loop.ToPlanDTO(snap.Plan),
		"processes":               nonNilProcessesDTO(snap.Processes),
		"subagents":               subagents,
		"agent_edges":             agentEdges,
		"compactions":             compactions,
		"live_turn":               loop.ToLiveTurnDTO(snap.LiveTurn),
		"snapshot_seq":            snap.SnapshotSeq,
		"ring_oldest_seq":         snap.RingOldestSeq,
		"artifact_count":          snap.ArtifactCount,
	}
}

func nonNilProcessesDTO(in []loop.ProcessDTO) []loop.ProcessDTO {
	if in == nil {
		return []loop.ProcessDTO{}
	}
	return in
}

func (s *Server) handlePatchSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req struct {
		Title           *string              `json:"title"`
		ProjectID       *string              `json:"project_id"`
		PresetID        *string              `json:"preset_id"`
		WorkspaceRoot   *string              `json:"workspace_root"`
		CreateIfMissing bool                 `json:"create_if_missing"`
		ApprovalMode    *config.ApprovalMode `json:"approval_mode"`
		SystemPrompt    *string              `json:"system_prompt"`
		Params          *sessionParamsInput  `json:"params"`
		Archived        *bool                `json:"archived"`
	}
	if !decodeStrictJSON(w, r, controlMaxBodyBytes, false, &req) {
		return
	}

	settings := s.settings.Get()
	if !s.validateHostScopeInput(w, r, req.Params, settings) {
		return
	}
	patch, ok := buildValidatedSessionPatch(w, r, settings, req.Title, req.ProjectID, req.PresetID, req.WorkspaceRoot, req.CreateIfMissing, req.ApprovalMode, req.SystemPrompt, req.Params, req.Archived)
	if !ok {
		return
	}

	updated, err := s.store.UpdateSession(r.Context(), id, patch)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "SESSION_NOT_FOUND", "Session not found.", nil)
		case errors.Is(err, store.ErrConflict):
			writeAPIError(w, r, http.StatusConflict, "conflict_error", "SESSION_BUSY", "Session has an active run.", nil)
		default:
			writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to update session.", nil)
		}
		return
	}

	budget := s.fetchContextBudget(r.Context())
	vaultOK := updated.WorkspacePath != "" && s.isVaultAuthorized(r.Context(), updated.WorkspacePath)
	writeJSON(w, http.StatusOK, map[string]any{
		"session": buildSessionSummaryDTO(updated, settings, budget, 0, vaultOK, ""),
	})
}

func buildValidatedSessionPatch(
	w http.ResponseWriter,
	r *http.Request,
	settings config.Settings,
	title, projectID, presetID, workspaceRoot *string,
	createIfMissing bool,
	approvalMode *config.ApprovalMode,
	systemPrompt *string,
	params *sessionParamsInput,
	archived *bool,
) (store.SessionPatch, bool) {
	patch := store.SessionPatch{
		Title:        title,
		ProjectID:    projectID,
		PresetID:     presetID,
		SystemPrompt: systemPrompt,
		Archived:     archived,
	}
	if projectID != nil && strings.TrimSpace(*projectID) == "" {
		patch.ClearProject = true
	}
	if workspaceRoot != nil {
		canon, ok := validateWorkspaceInputWithCreate(w, r, *workspaceRoot, settings.Locked.AllowedWorkspaceRoots, createIfMissing)
		if !ok {
			return store.SessionPatch{}, false
		}
		patch.WorkspacePath = &canon
	}
	if approvalMode != nil {
		if !validateApprovalModeInput(w, r, *approvalMode, settings.Locked.AllowAutoMode, settings.Locked.AllowFullAccess) {
			return store.SessionPatch{}, false
		}
		patch.ApprovalMode = approvalMode
	}
	if systemPrompt != nil && len(*systemPrompt) > config.MaxSystemPromptBytes {
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", "system_prompt exceeds 32 KiB limit.", nil)
		return store.SessionPatch{}, false
	}
	encoded, ok := encodeSessionPatchParams(w, r, params, settings)
	if !ok {
		return store.SessionPatch{}, false
	}
	if encoded != nil {
		patch.ParamsJSON = encoded
	}
	return patch, true
}

func encodeSessionPatchParams(w http.ResponseWriter, r *http.Request, params *sessionParamsInput, settings config.Settings) (*string, bool) {
	if params == nil {
		return nil, true
	}
	if params.WebEnabled != nil && *params.WebEnabled && !settings.Locked.AllowWebTools {
		writeAPIError(w, r, http.StatusForbidden, "permission_error", "SETTING_LOCKED", "web tools are disabled by disk-locked policy (locked.allow_web_tools=false).", nil)
		return nil, false
	}
	encoded, err := encodeValidatedParams(params)
	if err != nil {
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", err.Error(), nil)
		return nil, false
	}
	return &encoded, true
}

func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	if !requireDeleteConfirmation(w, r) {
		return
	}
	id := r.PathValue("id")
	if _, err := s.loop.StopSession(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "SESSION_NOT_FOUND", "Session not found.", nil)
			return
		}
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to stop active session run.", nil)
		return
	}
	res, err := s.store.DeleteSession(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "SESSION_NOT_FOUND", "Session not found.", nil)
			return
		}
		writeAPIError(w, r, http.StatusInternalServerError, "server_error", "STORE_ERROR", "Failed to delete session.", nil)
		return
	}
	s.loop.DropSession(id)
	if res.WorkspaceUnreferenced && res.WorkspacePath != "" {
		s.loop.ReleaseWorkspaceLock(res.WorkspacePath)
	}
	s.removeSessionScratch(id)
	if res.ProjectID != nil && *res.ProjectID != "" && res.ProjectRemainingSessions == 0 {
		s.removeConfinedDataDirEntry([]string{"scratch", "projects"}, *res.ProjectID)
	}
	s.triggerAsyncBlobGC()

	writeJSON(w, http.StatusOK, map[string]any{
		"deleted":                   true,
		"session_id":                id,
		"workspace_unreferenced":    res.WorkspaceUnreferenced,
		"working_directory_touched": false,
	})
}

type ergonomicSettingsDTO struct {
	DefaultApprovalMode      config.ApprovalMode        `json:"default_approval_mode"`
	MaxStepsPerTurn          int                        `json:"max_steps_per_turn"`
	MaxConsecutiveToolErrors int                        `json:"max_consecutive_tool_errors"`
	CompactionThresholdRatio float64                    `json:"compaction_threshold_ratio"`
	ToolTimeoutSeconds       int                        `json:"tool_timeout_seconds"`
	ScratchTTLDays           int                        `json:"scratch_ttl_days"`
	DefaultSystemPrompt      string                     `json:"default_system_prompt"`
	DefaultReasoningEffort   string                     `json:"default_reasoning_effort"`
	DefaultTemperature       *float64                   `json:"default_temperature"`
	DefaultWebTools          bool                       `json:"default_web_tools"`
	WebSearchProvider        string                     `json:"web_search_provider"`
	InterfaceLayout          string                     `json:"interface_layout"`
	DefaultQueueMode         string                     `json:"default_queue_mode"`
	ComposerSendKey          string                     `json:"composer_send_key"`
	SandboxEnabled           bool                       `json:"sandbox_enabled"`
	MaxConcurrentAutomations int                        `json:"max_concurrent_automations"`
	ShellEnvVarsMasked       []config.MaskedShellEnvVar `json:"shell_env_vars_masked"`
}

func formatSettingsDTO(cfg config.Settings, capState loop.SandboxCapability) map[string]any {
	e := cfg.Ergonomic
	ergDTO := ergonomicSettingsDTO{
		DefaultApprovalMode:      e.DefaultApprovalMode,
		MaxStepsPerTurn:          e.MaxStepsPerTurn,
		MaxConsecutiveToolErrors: e.MaxConsecutiveToolErrors,
		CompactionThresholdRatio: e.CompactionThresholdRatio,
		ToolTimeoutSeconds:       e.ToolTimeoutSeconds,
		ScratchTTLDays:           e.ScratchTTLDays,
		DefaultSystemPrompt:      e.DefaultSystemPrompt,
		DefaultReasoningEffort:   e.DefaultReasoningEffort,
		DefaultTemperature:       e.DefaultTemperature,
		DefaultWebTools:          e.DefaultWebTools,
		WebSearchProvider:        e.WebSearchProvider,
		InterfaceLayout:          e.InterfaceLayout,
		DefaultQueueMode:         e.DefaultQueueMode,
		ComposerSendKey:          e.ComposerSendKey,
		SandboxEnabled:           e.SandboxEnabled,
		MaxConcurrentAutomations: e.MaxConcurrentAutomations,
		ShellEnvVarsMasked:       e.MaskedShellEnvVars(),
	}
	return map[string]any{
		"version":            cfg.Version,
		"ergonomic":          ergDTO,
		"locked":             cfg.Locked,
		"locked_keys":        cfg.LockedKeys,
		"sandbox_capability": capState,
		"settings_path":      cfg.SettingsPath,
		"updated_at":         loop.FormatTime(cfg.UpdatedAt),
	}
}

func buildSessionSummaryDTO(
	sess store.Session,
	settings config.Settings,
	contextBudget, stepCount int,
	vaultAuthorized bool,
	activeWorktreePath string,
) map[string]any {
	params := json.RawMessage("{}")
	if sess.ParamsJSON != "" && json.Valid([]byte(sess.ParamsJSON)) {
		params = json.RawMessage(sess.ParamsJSON)
	}
	var pauseReason *string
	if sess.PauseReason != store.PauseReasonNone {
		p := string(sess.PauseReason)
		pauseReason = &p
	}
	var archivedAt any
	if sess.ArchivedAt != nil {
		archivedAt = loop.FormatTime(*sess.ArchivedAt)
	}
	// When the session is actively working inside a linked worktree, report that
	// worktree's branch/name instead of the workspace root's (spec 03 context pill).
	branchPath := sess.WorkspacePath
	if activeWorktreePath != "" {
		if b := config.ReadGitBranch(activeWorktreePath); b != "" {
			branchPath = activeWorktreePath
		}
	}
	origin := string(sess.Origin)
	if origin == "" {
		origin = string(store.SessionOriginInteractive)
	}
	return map[string]any{
		"id":                         sess.ID,
		"origin":                     origin,
		"project_id":                 sess.ProjectID,
		"preset_id":                  sess.PresetID,
		"title":                      sess.Title,
		"workspace_root":             sess.WorkspacePath,
		"git_branch":                 config.ReadGitBranch(branchPath),
		"git_worktree":               config.ReadGitWorktreeName(branchPath),
		"vault_authorized":           vaultAuthorized,
		"approval_mode":              string(sess.ApprovalMode),
		"status":                     string(sess.Status),
		"pause_reason":               pauseReason,
		"interrupted_on_restart":     sess.InterruptedOnRestart,
		"system_prompt":              sess.SystemPrompt,
		"model_id":                   sess.ModelID,
		"params":                     params,
		"cache_salt":                 sess.CacheSalt,
		"qwg_session_id":             sess.QwgSessionID,
		"parent_session_id":          sess.ParentSessionID,
		"fork_from_seq":              sess.ForkFromSeq,
		"qwg_node_id":                sess.QwgNodeID,
		"tokens_input":               sess.TokensInput,
		"tokens_output":              sess.TokensOutput,
		"tokens_cache_read":          sess.TokensCacheRead,
		"last_prompt_tokens":         sess.LastPromptTokens,
		"context_budget":             contextBudget,
		"compaction_threshold_ratio": settings.Ergonomic.CompactionThresholdRatio,
		"step_count":                 stepCount,
		"max_steps":                  loop.ResolveEffectiveMaxSteps(sess.ParamsJSON, settings),
		"summary_files":              sess.SummaryFiles,
		"created_at":                 loop.FormatTime(sess.CreatedAt),
		"updated_at":                 loop.FormatTime(sess.UpdatedAt),
		"archived_at":                archivedAt,
	}
}

func encodeCreateSessionParams(w http.ResponseWriter, r *http.Request, in *sessionParamsInput, settings config.Settings) (string, bool) {
	if in != nil && in.WebEnabled != nil && *in.WebEnabled && !settings.Locked.AllowWebTools {
		writeAPIError(w, r, http.StatusForbidden, "permission_error", "SETTING_LOCKED", "web tools are disabled by disk-locked policy (locked.allow_web_tools=false).", nil)
		return "", false
	}
	var eff sessionParamsInput
	if in != nil {
		eff = *in
	}
	if eff.WebEnabled == nil {
		def := settings.Ergonomic.DefaultWebTools && settings.Locked.AllowWebTools
		eff.WebEnabled = &def
	}
	encoded, err := encodeValidatedParams(&eff)
	if err != nil {
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", err.Error(), nil)
		return "", false
	}
	return encoded, true
}

func encodeValidatedParams(in *sessionParamsInput) (string, error) {
	if in == nil {
		return "{}", nil
	}
	if err := validateSessionNumericParams(in); err != nil {
		return "", err
	}
	if err := validateSessionEnumParams(in); err != nil {
		return "", err
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func validateSamplingRange(temp, topP *float64, topK *int, rep *float64, prefix string) error {
	if temp != nil && (*temp < 0 || *temp > 2) {
		return fmt.Errorf("%stemperature must be between 0.0 and 2.0", prefix)
	}
	if topP != nil && (*topP <= 0 || *topP > 1) {
		return fmt.Errorf("%stop_p must be in (0.0, 1.0]", prefix)
	}
	if topK != nil && (*topK < 0 || *topK > 1000) {
		return fmt.Errorf("%stop_k must be between 0 and 1000", prefix)
	}
	if rep != nil && (*rep < 0.5 || *rep > 2.0) {
		return fmt.Errorf("%srepetition_penalty must be between 0.5 and 2.0", prefix)
	}
	return nil
}

func validateSessionNumericParams(in *sessionParamsInput) error {
	if err := validateSamplingRange(in.Temperature, in.TopP, in.TopK, in.RepetitionPenalty, "params."); err != nil {
		return err
	}
	if in.MaxTokens != nil && (*in.MaxTokens < 1 || *in.MaxTokens > 131072) {
		return errors.New("params.max_tokens must be between 1 and 131072")
	}
	if in.AutopilotMaxSteps != nil && *in.AutopilotMaxSteps != 0 && *in.AutopilotMaxSteps < loop.MinAutopilotMaxSteps {
		return fmt.Errorf("params.autopilot_max_steps must be 0 (unbounded) or at least %d", loop.MinAutopilotMaxSteps)
	}
	return nil
}

func validateSessionEnumParams(in *sessionParamsInput) error {
	if in.ReasoningEffort != "" {
		switch in.ReasoningEffort {
		case "inherit", "auto", "off", "low", "medium", "high", "xhigh":
		default:
			return fmt.Errorf("invalid params.reasoning_effort %q", in.ReasoningEffort)
		}
	}
	if in.PlanReturnMode != "" {
		switch config.ApprovalMode(in.PlanReturnMode) {
		case config.ModeAsk, config.ModeSandboxAuto, config.ModeReadOnly:
		default:
			return fmt.Errorf("invalid params.plan_return_mode %q", in.PlanReturnMode)
		}
	}
	if in.AutopilotReturnMode != "" {
		switch config.ApprovalMode(in.AutopilotReturnMode) {
		case config.ModeAsk, config.ModeSandboxAuto, config.ModeReadOnly:
		default:
			return fmt.Errorf("invalid params.autopilot_return_mode %q", in.AutopilotReturnMode)
		}
	}
	return nil
}
