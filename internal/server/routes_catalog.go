package server

import (
	"context"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/qwegnai/qwegn-agent/internal/config"
)

const mcpCatalogTimeout = 2500 * time.Millisecond

func (s *Server) handleListPresets(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"presets": config.BuiltinPresets(),
	})
}

func (s *Server) handleListSkills(w http.ResponseWriter, r *http.Request) {
	workspace := strings.TrimSpace(r.URL.Query().Get("workspace"))
	skills := config.DiscoverSkills(workspace, s.homeDir)
	writeJSON(w, http.StatusOK, map[string]any{
		"skills": skills,
	})
}

func (s *Server) handleGetSkill(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	workspace := strings.TrimSpace(r.URL.Query().Get("workspace"))
	entry, body, err := config.ReadSkillBody(workspace, s.homeDir, name)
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

	writeMCPServersResponse(w, servers)
}

func writeMCPServersResponse(w http.ResponseWriter, servers []config.MCPServerStatus) {
	readyCount := 0
	for _, srv := range servers {
		if srv.Status == config.MCPStatusConnected || srv.Status == config.MCPStatusDegraded {
			readyCount++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"servers":     servers,
		"ready_count": readyCount,
		"total_count": len(servers),
		"presets":     config.CuratedMCPPresets(),
	})
}

func (s *Server) handleReloadMCPServers(w http.ResponseWriter, r *http.Request) {
	if s.mcpCatalog == nil {
		writeAPIError(w, r, http.StatusNotImplemented, "server_error", "UNSUPPORTED", "MCP server catalog unavailable.", nil)
		return
	}
	externals, err := config.LoadExternalMCPConfig(s.mcpConfigDir)
	if err != nil {
		writeAPIError(w, r, http.StatusBadRequest, "invalid_request_error", "INVALID_MCP_CONFIG", err.Error(), nil)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), mcpCatalogTimeout)
	defer cancel()

	servers := s.mcpCatalog.Reload(ctx, externals)
	writeMCPServersResponse(w, servers)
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
