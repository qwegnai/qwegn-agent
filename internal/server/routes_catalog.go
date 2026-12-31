package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
)

const (
	mcpCatalogTimeout = 2500 * time.Millisecond
	mcpMutateTimeout  = 45 * time.Second
)

func (s *Server) handleListPresets(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"presets": config.BuiltinPresets(),
	})
}

type skillReloader interface {
	ReloadSkills(sessionID, workspacePath string) config.SkillReloadSummary
}

func (s *Server) reloadSkillsSummary(sessionID, workspace string) config.SkillReloadSummary {
	if sr, ok := s.loop.(skillReloader); ok {
		return sr.ReloadSkills(sessionID, workspace)
	}
	return s.skills.Reload(workspace, s.homeDir)
}

func (s *Server) handleListSkills(w http.ResponseWriter, r *http.Request) {
	workspace := strings.TrimSpace(r.URL.Query().Get("workspace"))
	refresh := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("refresh")))
	if refresh == "1" || refresh == "true" {
		sum := s.reloadSkillsSummary("", workspace)
		writeJSON(w, http.StatusOK, map[string]any{
			"skills":   sum.Skills,
			"revision": sum.Revision,
		})
		return
	}
	skills, rev := s.skills.Get(workspace, s.homeDir)
	writeJSON(w, http.StatusOK, map[string]any{
		"skills":   skills,
		"revision": rev,
	})
}

func (s *Server) handleReloadSkills(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Workspace string `json:"workspace"`
		SessionID string `json:"session_id"`
	}
	if r.Body != nil {
		if !decodeStrictJSON(w, r, controlMaxBodyBytes, true, &body) {
			return
		}
	}
	workspace := strings.TrimSpace(body.Workspace)
	if workspace == "" {
		workspace = strings.TrimSpace(r.URL.Query().Get("workspace"))
	}
	sessionID := strings.TrimSpace(body.SessionID)
	if sessionID == "" {
		sessionID = strings.TrimSpace(r.URL.Query().Get("session_id"))
	}
	if workspace == "" && sessionID != "" && s.store != nil {
		if sess, err := s.store.GetSession(r.Context(), sessionID); err == nil {
			workspace = sess.WorkspacePath
		}
	}
	sum := s.reloadSkillsSummary(sessionID, workspace)
	writeJSON(w, http.StatusOK, sum)
}

func (s *Server) handleGetSkill(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	workspace := strings.TrimSpace(r.URL.Query().Get("workspace"))
	entry, body, err := s.skills.ReadBody(workspace, s.homeDir, name)
	if err != nil {
		if os.IsNotExist(err) {
			writeAPIError(w, r, http.StatusNotFound, "not_found_error", "SKILL_NOT_FOUND", "Skill not found.", nil)
			return
		}
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", err.Error(), nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"skill": entry,
		"body":  body,
	})
}

func (s *Server) handleListMCPServers(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), mcpCatalogTimeout)
	defer cancel()

	var servers []config.MCPServerStatus
	switch {
	case s.mcpCatalog != nil:
		servers = s.mcpCatalog.ServerStatuses(ctx)
	case s.mcpProbe != nil:
		ready, tools := s.mcpProbe.Health(ctx)
		st := config.MCPStatusOffline
		if ready {
			st = config.MCPStatusConnected
		}
		items := make([]config.MCPToolSummary, 0, len(tools))
		for _, t := range tools {
			items = append(items, config.MCPToolSummary{Name: t, Available: ready})
		}
		servers = []config.MCPServerStatus{{
			ID:         "qwegn",
			Name:       "qwegn",
			Origin:     "built-in /mcp",
			Transport:  "http",
			Status:     st,
			Tools:      items,
			TotalTools: len(items),
		}}
	default:
		servers = []config.MCPServerStatus{}
	}

	externals, _ := config.LoadExternalMCPConfig(s.mcpConfigDir)
	writeMCPServersResponse(w, servers, externals)
}

func writeMCPServersResponse(w http.ResponseWriter, servers []config.MCPServerStatus, externals []config.ExternalMCPServerConfig) {
	enriched := make([]config.MCPServerStatus, 0, len(servers)+len(externals))
	seen := make(map[string]bool, len(servers))
	for _, srv := range servers {
		srv.Enabled = true
		srv.Removable = strings.ToLower(strings.TrimSpace(srv.Name)) != "qwegn"
		seen[strings.ToLower(strings.TrimSpace(srv.Name))] = true
		enriched = append(enriched, srv)
	}
	for _, ext := range externals {
		if ext.IsEnabled() || seen[strings.ToLower(strings.TrimSpace(ext.Name))] {
			continue
		}
		enriched = append(enriched, config.MCPServerStatus{
			ID:        ext.Name,
			Name:      ext.Name,
			Origin:    "external " + ext.Transport,
			Transport: ext.Transport,
			Status:    config.MCPStatusDisabled,
			Note:      "Disabled",
			Tools:     []config.MCPToolSummary{},
			Enabled:   false,
			Removable: true,
		})
	}
	readyCount := 0
	activeCount := 0
	for _, srv := range enriched {
		if srv.Status != config.MCPStatusDisabled {
			activeCount++
		}
		if srv.Status == config.MCPStatusConnected || srv.Status == config.MCPStatusDegraded {
			readyCount++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"servers":     enriched,
		"ready_count": readyCount,
		"total_count": activeCount,
		"presets":     config.CuratedMCPPresetsWithStatus(),
		"config_path": "~/.qwg/agent-mcp.json",
	})
}

func (s *Server) handleReloadMCPServers(w http.ResponseWriter, r *http.Request) {
	if s.mcpCatalog == nil {
		writeAPIError(w, r, http.StatusNotImplemented, "server_error", "UNSUPPORTED", "MCP server catalog unavailable.", nil)
		return
	}
	s.mcpConfigMu.Lock()
	defer s.mcpConfigMu.Unlock()

	externals, err := config.LoadExternalMCPConfig(s.mcpConfigDir)
	if err != nil {
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_MCP_CONFIG", err.Error(), nil)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), mcpMutateTimeout)
	defer cancel()

	servers := s.mcpCatalog.Reload(ctx, externals)
	writeMCPServersResponse(w, servers, externals)
}

func (s *Server) handleEnableMCPPreset(w http.ResponseWriter, r *http.Request) {
	if s.mcpCatalog == nil {
		writeAPIError(w, r, http.StatusNotImplemented, "server_error", "UNSUPPORTED", "MCP server catalog unavailable.", nil)
		return
	}
	preset, ok := config.FindCuratedMCPPreset(r.PathValue("id"))
	if !ok {
		writeAPIError(w, r, http.StatusNotFound, "not_found_error", "MCP_PRESET_NOT_FOUND", "Unknown curated MCP preset.", nil)
		return
	}
	s.mcpConfigMu.Lock()
	defer s.mcpConfigMu.Unlock()

	enabled := true
	cfg := preset.Config
	cfg.Enabled = &enabled
	externals, err := config.UpsertExternalMCPServer(s.mcpConfigDir, cfg)
	if err != nil {
		writeMCPConfigErr(w, r, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), mcpMutateTimeout)
	defer cancel()

	servers := s.mcpCatalog.Reload(ctx, externals)
	writeMCPServersResponse(w, servers, externals)
}

func (s *Server) handlePatchMCPServer(w http.ResponseWriter, r *http.Request) {
	if s.mcpCatalog == nil {
		writeAPIError(w, r, http.StatusNotImplemented, "server_error", "UNSUPPORTED", "MCP server catalog unavailable.", nil)
		return
	}
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if !decodeStrictJSON(w, r, controlMaxBodyBytes, false, &req) {
		return
	}
	if req.Enabled == nil {
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", "enabled boolean is required.", nil)
		return
	}
	s.mcpConfigMu.Lock()
	defer s.mcpConfigMu.Unlock()

	externals, err := config.SetExternalMCPServerEnabled(s.mcpConfigDir, r.PathValue("name"), *req.Enabled)
	if err != nil {
		writeMCPConfigErr(w, r, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), mcpMutateTimeout)
	defer cancel()

	servers := s.mcpCatalog.Reload(ctx, externals)
	writeMCPServersResponse(w, servers, externals)
}

func (s *Server) handleDeleteMCPServer(w http.ResponseWriter, r *http.Request) {
	if s.mcpCatalog == nil {
		writeAPIError(w, r, http.StatusNotImplemented, "server_error", "UNSUPPORTED", "MCP server catalog unavailable.", nil)
		return
	}
	s.mcpConfigMu.Lock()
	defer s.mcpConfigMu.Unlock()

	externals, err := config.RemoveExternalMCPServer(s.mcpConfigDir, r.PathValue("name"))
	if err != nil {
		writeMCPConfigErr(w, r, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), mcpMutateTimeout)
	defer cancel()

	servers := s.mcpCatalog.Reload(ctx, externals)
	writeMCPServersResponse(w, servers, externals)
}

func writeMCPConfigErr(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, config.ErrMCPServerNotFound):
		writeAPIError(w, r, http.StatusNotFound, "not_found_error", "MCP_SERVER_NOT_FOUND", err.Error(), nil)
	case errors.Is(err, config.ErrMCPServerReserved):
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_REQUEST", err.Error(), nil)
	default:
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_MCP_CONFIG", err.Error(), nil)
	}
}

func (s *Server) handleReconnectMCPServer(w http.ResponseWriter, r *http.Request) {
	if s.mcpCatalog == nil {
		writeAPIError(w, r, http.StatusNotImplemented, "server_error", "UNSUPPORTED", "MCP server catalog unavailable.", nil)
		return
	}
	name := r.PathValue("name")
	ctx, cancel := context.WithTimeout(r.Context(), mcpCatalogTimeout)
	defer cancel()

	st, err := s.mcpCatalog.Reconnect(ctx, name)
	if err != nil {
		writeAPIError(w, r, http.StatusNotFound, "not_found_error", "MCP_SERVER_NOT_FOUND", err.Error(), nil)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"server": st,
	})
}

// handleUpsertMCPServer creates or replaces one external MCP server entry in
// ~/.qwg/agent-mcp.json (UI path). Agent-origin writes go through
// HandleManageMCPServersTool, which adds the strict agent secret gate.
func (s *Server) handleUpsertMCPServer(w http.ResponseWriter, r *http.Request) {
	if s.mcpCatalog == nil {
		writeAPIError(w, r, http.StatusNotImplemented, "server_error", "UNSUPPORTED", "MCP server catalog unavailable.", nil)
		return
	}
	var cfg config.ExternalMCPServerConfig
	if !decodeStrictJSON(w, r, controlMaxBodyBytes, false, &cfg) {
		return
	}
	s.mcpConfigMu.Lock()
	defer s.mcpConfigMu.Unlock()

	externals, err := config.UpsertExternalMCPServer(s.mcpConfigDir, cfg)
	if err != nil {
		writeMCPConfigErr(w, r, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), mcpMutateTimeout)
	defer cancel()

	servers := s.mcpCatalog.Reload(ctx, externals)
	writeMCPServersResponse(w, servers, externals)
}

// HandleManageMCPServersTool executes manage_mcp_servers tool calls originating from
// root interactive sessions. It reuses the same config validation, atomic writes, and
// catalog reload as the HTTP handlers, and applies the agent-origin strict secret
// gate for upserts (spec 09 §3.3). Mutating actions are ask-card gated by the
// policy layer before this runs.
// manageMCPServersRequest is the parsed envelope for a manage_mcp_servers tool call.
type manageMCPServersRequest struct {
	Action   string
	Name     string
	PresetID string
	Enabled  *bool
	Server   config.ExternalMCPServerConfig
}

func parseManageMCPServersRequest(rawArgs json.RawMessage) (manageMCPServersRequest, error) {
	var req struct {
		Action   string                         `json:"action"`
		Name     string                         `json:"name"`
		PresetID string                         `json:"preset_id"`
		Enabled  *bool                          `json:"enabled"`
		Server   config.ExternalMCPServerConfig `json:"server"`
	}
	if err := json.Unmarshal(rawArgs, &req); err != nil {
		return manageMCPServersRequest{}, fmt.Errorf("manage_mcp_servers: invalid arguments: %w", err)
	}
	out := manageMCPServersRequest{
		Action:   strings.ToLower(strings.TrimSpace(req.Action)),
		Name:     req.Name,
		PresetID: req.PresetID,
		Enabled:  req.Enabled,
		Server:   req.Server,
	}
	switch out.Action {
	case "list", "get", "presets", "enable_preset", "upsert", "set_enabled", "remove", "reconnect":
		return out, nil
	default:
		return manageMCPServersRequest{}, fmt.Errorf("manage_mcp_servers: unsupported action %q", req.Action)
	}
}

// manageMCPServersQuery answers read actions (list/get/reconnect) without the config mutex.
func (s *Server) manageMCPServersQuery(ctx context.Context, req manageMCPServersRequest, externals []config.ExternalMCPServerConfig) (json.RawMessage, error) {
	switch req.Action {
	case "list":
		return json.Marshal(map[string]any{
			"servers":     s.mcpCatalog.ServerStatuses(ctx),
			"externals":   externals,
			"presets":     config.CuratedMCPPresetsWithStatus(),
			"config_path": "~/.qwg/agent-mcp.json",
		})
	case "get":
		name := strings.ToLower(strings.TrimSpace(req.Name))
		for _, ext := range externals {
			if ext.Name == name {
				return json.Marshal(map[string]any{"server": ext})
			}
		}
		return nil, fmt.Errorf("manage_mcp_servers: server %q not found", req.Name)
	case "reconnect":
		st, err := s.mcpCatalog.Reconnect(ctx, strings.TrimSpace(req.Name))
		if err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"server": st})
	}
	return nil, fmt.Errorf("manage_mcp_servers: action %q is not a query", req.Action)
}

// applyManageMCPServersMutation runs a mutation under mcpConfigMu with the same
// validation and atomic writes as the HTTP handlers, plus the agent-origin
// strict secret gate for upserts (spec 09 §3.1).
func (s *Server) applyManageMCPServersMutation(req manageMCPServersRequest) ([]config.ExternalMCPServerConfig, error) {
	s.mcpConfigMu.Lock()
	defer s.mcpConfigMu.Unlock()
	switch req.Action {
	case "enable_preset":
		preset, ok := config.FindCuratedMCPPreset(strings.TrimSpace(req.PresetID))
		if !ok {
			return nil, fmt.Errorf("manage_mcp_servers: unknown curated preset %q", req.PresetID)
		}
		cfg := preset.Config
		enabled := true
		cfg.Enabled = &enabled
		return config.UpsertExternalMCPServer(s.mcpConfigDir, cfg)
	case "upsert":
		if err := config.ValidateExternalMCPServerForAgent(&req.Server); err != nil {
			return nil, err
		}
		return config.UpsertExternalMCPServer(s.mcpConfigDir, req.Server)
	case "set_enabled":
		if req.Enabled == nil {
			return nil, fmt.Errorf("manage_mcp_servers: enabled boolean is required for set_enabled")
		}
		return config.SetExternalMCPServerEnabled(s.mcpConfigDir, req.Name, *req.Enabled)
	case "remove":
		return config.RemoveExternalMCPServer(s.mcpConfigDir, req.Name)
	}
	return nil, fmt.Errorf("manage_mcp_servers: unsupported mutation %q", req.Action)
}

// HandleManageMCPServersTool executes manage_mcp_servers tool calls originating from
// root interactive sessions. It reuses the same config validation, atomic writes, and
// catalog reload as the HTTP handlers, and applies the agent-origin strict secret
// gate for upserts (spec 09 §3.1). Mutating actions are ask-card gated by the
// policy layer before this runs.
func (s *Server) HandleManageMCPServersTool(ctx context.Context, sessionID, workspacePath string, rawArgs json.RawMessage) (json.RawMessage, error) {
	req, err := parseManageMCPServersRequest(rawArgs)
	if err != nil {
		return nil, err
	}
	if req.Action == "presets" {
		return json.Marshal(map[string]any{"presets": config.CuratedMCPPresetsWithStatus()})
	}
	externals, loadErr := config.LoadExternalMCPConfig(s.mcpConfigDir)
	if loadErr != nil {
		// Unreadable config yields the empty external list, matching handleListMCPServers.
		externals = nil
	}
	switch req.Action {
	case "list", "get", "reconnect":
		out, qErr := s.manageMCPServersQuery(ctx, req, externals)
		if qErr != nil {
			return nil, qErr
		}
		return out, nil
	}
	next, mutErr := s.applyManageMCPServersMutation(req)
	if mutErr != nil {
		return nil, mutErr
	}
	reloadCtx, cancel := context.WithTimeout(ctx, mcpMutateTimeout)
	defer cancel()
	servers := s.mcpCatalog.Reload(reloadCtx, next)
	s.logger.Info("mcp server mutated via agent tool",
		"session_id", sessionID, "workspace", workspacePath, "action", req.Action, "name", strings.TrimSpace(req.Name))
	return json.Marshal(map[string]any{
		"ok":        true,
		"action":    req.Action,
		"servers":   servers,
		"externals": next,
	})
}
