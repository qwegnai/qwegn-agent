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
    deleteProject: (projectId, confirm = false) =>
      requestJson("DELETE", `/v1/agent/projects/${encodeURIComponent(projectId)}${confirm ? "?confirm=true" : ""}`),
    listPresets: () => requestJson("GET", "/v1/agent/presets"),
    listSkills: (workspace = "") =>
      requestJson("GET", `/v1/agent/skills${workspace ? `?workspace=${encodeURIComponent(workspace)}` : ""}`),
    reloadSkills: (workspace = "", sessionId = "") =>
      requestJson("POST", "/v1/agent/skills/reload", { workspace, session_id: sessionId }),
    listMcpServers: () => requestJson("GET", "/v1/agent/mcp/servers"),
    reloadMcpServers: () => requestJson("POST", "/v1/agent/mcp/reload", {}),
    enableMcpPreset: (presetId) =>
      requestJson("POST", `/v1/agent/mcp/presets/${encodeURIComponent(presetId)}/enable`, {}),
    setMcpServerEnabled: (name, enabled) =>
      requestJson("PATCH", `/v1/agent/mcp/servers/${encodeURIComponent(name)}`, { enabled: Boolean(enabled) }),
    removeMcpServer: (name) =>
      requestJson("DELETE", `/v1/agent/mcp/servers/${encodeURIComponent(name)}`),
    reconnectMcpServer: (name) =>
      requestJson("POST", `/v1/agent/mcp/servers/${encodeURIComponent(name)}/reconnect`, {}),
    searchSessionFiles: (sessionId, q = "") =>
      requestJson("GET", `/v1/agent/sessions/${encodeURIComponent(sessionId)}/files?q=${encodeURIComponent(q)}`),
    searchMentionSessions: (sessionId, q = "") =>
      requestJson("GET", `/v1/agent/sessions/${encodeURIComponent(sessionId)}/mentions/sessions?q=${encodeURIComponent(q)}`),
    undoLastTurn: (sessionId, force = false) =>
      requestJson("POST", `/v1/agent/sessions/${encodeURIComponent(sessionId)}/undo-last-turn`, { force }),
    answerQuestion: (questionId, payload = {}) =>
      requestJson("POST", `/v1/agent/questions/${encodeURIComponent(questionId)}/answer`, payload),
    stopSubagent: (runId) =>
      requestJson("POST", `/v1/agent/subagents/${encodeURIComponent(runId)}/stop`, {}),
    retrySubagentBranch: (runId) =>
      requestJson("POST", `/v1/agent/subagents/${encodeURIComponent(runId)}/retry-branch`, {}),
    getSubagentDiff: (runId) =>
      requestJson("GET", `/v1/agent/subagents/${encodeURIComponent(runId)}/diff`),
    mergeSubagent: (runId, force = false) =>
      requestJson("POST", `/v1/agent/subagents/${encodeURIComponent(runId)}/merge`, { force: Boolean(force) }),
    discardSubagent: (runId) =>
      requestJson("POST", `/v1/agent/subagents/${encodeURIComponent(runId)}/discard`, {}),
    readProcessOutput: (sessionId, procId, offset = 0, maxBytes = 16384) =>
      requestJson(
        "GET",
        `/v1/agent/sessions/${encodeURIComponent(sessionId)}/processes/${encodeURIComponent(procId)}/output?offset=${Number(offset) || 0}&max_bytes=${Number(maxBytes) || 16384}`
      ),
    killProcess: (sessionId, procId) =>
      requestJson("POST", `/v1/agent/sessions/${encodeURIComponent(sessionId)}/processes/${encodeURIComponent(procId)}/kill`, {}),
    enqueueMessage: (sessionId, payload = {}) =>
      requestJson("POST", `/v1/agent/sessions/${encodeURIComponent(sessionId)}/queue`, payload),
    updateQueuedMessage: (sessionId, itemId, payload = {}) =>
      requestJson("PATCH", `/v1/agent/sessions/${encodeURIComponent(sessionId)}/queue/${encodeURIComponent(itemId)}`, payload),
    deleteQueuedMessage: (sessionId, itemId) =>
      requestJson("DELETE", `/v1/agent/sessions/${encodeURIComponent(sessionId)}/queue/${encodeURIComponent(itemId)}`),
    listSessionAllowRules: (sessionId) =>
      requestJson("GET", `/v1/agent/sessions/${encodeURIComponent(sessionId)}/allow-rules`),
    deleteSessionAllowRule: (sessionId, ruleId) =>
      requestJson("DELETE", `/v1/agent/sessions/${encodeURIComponent(sessionId)}/allow-rules/${encodeURIComponent(ruleId)}`),
    listWorkspaceAllowRules: (sessionId) =>
      requestJson("GET", `/v1/agent/sessions/${encodeURIComponent(sessionId)}/workspace-allow-rules`),
    deleteWorkspaceAllowRule: (sessionId, ruleId) =>
      requestJson("DELETE", `/v1/agent/sessions/${encodeURIComponent(sessionId)}/workspace-allow-rules/${encodeURIComponent(ruleId)}`),
  };
}
