/**
 * Catalog, Project, Skill, MCP, and Mention REST helpers for /v1/agent/*.
 */

export function createCatalogApiMethods(requestJson) {
  return {
    listProjects: () => requestJson("GET", "/v1/agent/projects"),
    createProject: (payload = {}) => requestJson("POST", "/v1/agent/projects", payload),
    pickWorkspace: (initialPath = "", prompt = "") =>
      requestJson("POST", "/v1/agent/workspaces/pick", { initial_path: initialPath, prompt }),
    createWorkspace: (path) => requestJson("POST", "/v1/agent/workspaces/create", { path }),
    patchProject: (projectId, patch = {}) =>
      requestJson("PATCH", `/v1/agent/projects/${encodeURIComponent(projectId)}`, patch),
    deleteProject: (projectId, confirm = false) =>
      requestJson("DELETE", `/v1/agent/projects/${encodeURIComponent(projectId)}${confirm ? "?confirm=true" : ""}`),
    listPresets: () => requestJson("GET", "/v1/agent/presets"),
    listSkills: (workspace = "") =>
      requestJson("GET", `/v1/agent/skills${workspace ? `?workspace=${encodeURIComponent(workspace)}` : ""}`),
    listMcpServers: () => requestJson("GET", "/v1/agent/mcp/servers"),
    reconnectMcpServer: (name) =>
      requestJson("POST", `/v1/agent/mcp/servers/${encodeURIComponent(name)}/reconnect`, {}),
    searchSessionFiles: (sessionId, q = "") =>
      requestJson("GET", `/v1/agent/sessions/${encodeURIComponent(sessionId)}/files?q=${encodeURIComponent(q)}`),
    searchMentionSessions: (sessionId, q = "") =>
      requestJson("GET", `/v1/agent/sessions/${encodeURIComponent(sessionId)}/mentions/sessions?q=${encodeURIComponent(q)}`),
    undoLastTurn: (sessionId, force = false) =>
      requestJson("POST", `/v1/agent/sessions/${encodeURIComponent(sessionId)}/undo-last-turn`, { force }),
  };
}
