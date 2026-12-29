/**
 * Reactive Agent UI store with snapshot_seq replay watermarks, optimistic turn reconciliation,
 * and deterministic reducers for all 17 /v1/agent/sessions/:id/events SSE event types.
 */

import { applyArtifactsHydration, applyArtifactSseEvent, clearArtifactsState, createArtifactStoreSlice } from "./store-artifacts.js";
import { createAutomationStoreSlice } from "./store-automations.js";
import { applyMessageCreatedSse, applyPlanSse, applyProcessSse, applyQuestionSse, applyQueueSse, applySubagentSse, applyWarningSse, appendLiveOutput, hydratePlanAndQuestions, rebuildRecentWorkspaces, syncActiveSessionFromSettings } from "./store-live.js";

export function createAgentStore() {
  const state = {
    connectionState: "agent-online",
    connectionDetail: "",
    ssePausedReason: "",
    health: null,
    settings: null,
    dashboard: { model: null, connected: false },

    sessions: [],
    projects: [],
    presets: [],
    skills: [],
    mcpServers: [], mcpPresets: [],
    activeProjectId: null,
    nextCursor: null,
    filterQuery: "",
    archivedView: false, sessionsSyncedForArchived: false,
    sidebarCollapsed: false,

    activeSessionId: null,
    activeSession: null,
    messages: [],
    toolRunsById: new Map(),
    approvalsById: new Map(),
    questionsById: new Map(), secretRequestsById: new Map(),
    plan: null, queue: [], processes: [], subagents: [], agentEdges: [],
    compactions: [],
    liveTurn: null,
    liveToolOutputs: new Map(),
    watermarkSeq: 0,
    ringOldestSeq: 0,

    compacting: false,
    modeUpdating: false,
    restartBannerDismissed: false,
    sidecarWarning: null,
    warnings: [], turnError: null, lastTurnCompletedAt: "", recentWorkspaces: [],
  };

  const listeners = new Set();

  function emit(reason = "update") {
    for (const fn of Array.from(listeners)) fn(state, reason);
  }

  function rememberWorkspace(path) {
    const clean = String(path || "").trim();
    if (!clean) return;
    state.recentWorkspaces = [clean, ...state.recentWorkspaces.filter((p) => p !== clean)].slice(0, 16);
  }

  function upsertSessionSummary(summary, silent = false) {
    if (!summary?.id) return;
    const idx = state.sessions.findIndex((s) => s.id === summary.id);
    if (idx >= 0) state.sessions[idx] = { ...state.sessions[idx], ...summary };
    else state.sessions.unshift(summary);
    state.sessions.sort((a, b) => Date.parse(b.updated_at || 0) - Date.parse(a.updated_at || 0));
    if (summary.workspace_root) rememberWorkspace(summary.workspace_root);
    if (state.activeSession?.id === summary.id) {
      state.activeSession = { ...state.activeSession, ...summary };
    }
    if (!silent) emit("sessions");
  }

  function clearActiveSession() {
    Object.assign(state, {
      activeSessionId: null, activeSession: null, messages: [],
      toolRunsById: new Map(), approvalsById: new Map(), questionsById: new Map(), secretRequestsById: new Map(), plan: null, queue: [], subagents: [], agentEdges: [], compactions: [],
      liveTurn: null, liveToolOutputs: new Map(), watermarkSeq: 0, ringOldestSeq: 0,
      compacting: false, restartBannerDismissed: false, warnings: [], turnError: null, lastTurnCompletedAt: "",
    });
    clearArtifactsState(state);
  }

  function hydrateSessionDetail(detail) {
    if (!detail?.session) return;
    const prevId = state.activeSessionId;
    state.activeSessionId = detail.session.id;
    state.activeSession = { ...detail.session };
    if (detail.session.project_id) state.activeProjectId = detail.session.project_id;
    state.messages = Array.isArray(detail.messages) ? detail.messages.slice() : [];
    state.toolRunsById = new Map((Array.isArray(detail.tool_runs) ? detail.tool_runs : []).map((r) => [r.id, { ...r }]));
    state.approvalsById = new Map((Array.isArray(detail.pending_approvals) ? detail.pending_approvals : []).map((a) => [a.id, { ...a }]));
    hydratePlanAndQuestions(state, detail);
    state.compactions = Array.isArray(detail.compactions) ? detail.compactions.slice() : [];
    state.liveTurn = detail.live_turn ? { ...detail.live_turn } : null;
    state.liveToolOutputs = new Map();
    state.watermarkSeq = Number(detail.snapshot_seq) || 0;
    state.ringOldestSeq = Number(detail.ring_oldest_seq) || 0;
    state.compacting = false; state.turnError = null; state.lastTurnCompletedAt = "";
    if (prevId !== detail.session.id) { state.restartBannerDismissed = false; state.warnings = []; clearArtifactsState(state); }
    applyArtifactsHydration(state, detail);
    if (detail.session.workspace_root) rememberWorkspace(detail.session.workspace_root);
    upsertSessionSummary(detail.session, true);
    emit("hydrate");
  }

  function markToolRunUndone(toolRunId, undoneAt) {
    const run = state.toolRunsById.get(toolRunId);
    if (!run) return;
    state.toolRunsById.set(toolRunId, {
      ...run,
      undone_at: undoneAt || new Date().toISOString(),
      undoable: false,
    });
    emit("tool");
  }

  function applyCompactionResult(result) {
    if (!result) return;
    if (result.noop) {
      // Nothing was compacted or persisted: do not badge transcript messages or list a phantom compaction.
      state.compacting = false;
      emit("context");
      return;
    }
    if (result.compaction && !state.compactions.some((c) => c.id === result.compaction.id)) {
      state.compactions.push(result.compaction);
    }
    if (state.activeSession && Number.isFinite(Number(result.prompt_tokens_after))) {
      state.activeSession = { ...state.activeSession, last_prompt_tokens: Number(result.prompt_tokens_after) };
    }
    const coversThrough = Number(result.compaction?.covers_through_seq) || 0;
    let markedTranscript = false;
    if (coversThrough > 0) {
      state.messages = state.messages.map((m) => {
        if ((m.seq || 0) <= coversThrough && (m.compaction_state || "active") === "active") {
          markedTranscript = true;
          return { ...m, compaction_state: "summarized" };
        }
        return m;
      });
    }
    state.compacting = false;
    emit("context");
    if (markedTranscript) emit("transcript");
  }

  function handleWarningEvent(data) {
    for (const reason of applyWarningSse(state, data)) emit(reason);
  }

  function applySseEvent(eventName, data) {
    if (!data || typeof data !== "object") return "ignored";
    if (data.session_id && state.activeSessionId && data.session_id !== state.activeSessionId) {
      return "ignored";
    }
    const seq = Number(data.seq);
    if (eventName !== "sync.required" && Number.isFinite(seq) && seq > 0) {
      if (seq <= state.watermarkSeq) return "ignored";
      state.watermarkSeq = seq;
    }

    switch (eventName) {
      case "sync.required":
        return "sync_required";

      case "session.status":
        if (state.activeSession) {
          state.activeSession = {
            ...state.activeSession,
            status: data.status ?? state.activeSession.status,
            pause_reason: data.pause_reason !== undefined ? data.pause_reason : state.activeSession.pause_reason,
            pause_detail: data.pause_detail !== undefined ? data.pause_detail : (data.status === "running" ? null : state.activeSession.pause_detail),
            step_count: data.step_count ?? state.activeSession.step_count,
            max_steps: data.max_steps ?? state.activeSession.max_steps,
            last_prompt_tokens: data.last_prompt_tokens ?? state.activeSession.last_prompt_tokens,
            context_budget: data.context_budget ?? state.activeSession.context_budget,
            updated_at: data.ts || state.activeSession.updated_at,
          };
          upsertSessionSummary(state.activeSession, true);
        }
        emit("status");
        return "applied";

      case "turn.started":
        state.lastTurnCompletedAt = "";
        if (data.user_message?.id) applyMessageCreatedSse(state, { message: data.user_message });
        state.liveTurn = {
          turn_id: data.turn_id,
          step: data.step || 1,
          reasoning: "",
          content: "",
          active_tool_run_ids: [],
          started_at: data.user_message?.created_at || data.ts || new Date().toISOString(),
        };
        state.turnError = null;
        if (state.activeSession) {
          state.activeSession = {
            ...state.activeSession,
            ...(data.title ? { title: data.title } : {}),
            status: "running", pause_reason: null, pause_detail: null, interrupted_on_restart: false,
          };
          upsertSessionSummary(state.activeSession, true);
        }
        emit("turn");
        return "applied";

      case "assistant.delta":
        if (!state.liveTurn || state.liveTurn.turn_id !== data.turn_id) {
          state.liveTurn = {
            turn_id: data.turn_id,
            step: 1,
            reasoning: "",
            content: "",
            active_tool_run_ids: [],
            started_at: data.ts || new Date().toISOString(),
          };
        }
        if (data.channel === "reasoning") state.liveTurn.reasoning += String(data.delta || "");
        else state.liveTurn.content += String(data.delta || "");
        emit("delta");
        return "applied";

      case "assistant.message":
        if (data.message?.id) {
          const idx = state.messages.findIndex((m) => m.id === data.message.id);
          if (idx >= 0) state.messages[idx] = data.message;
          else {
            state.messages.push(data.message);
            state.messages.sort((a, b) => (a.seq || 0) - (b.seq || 0));
          }
        }
        if (state.liveTurn?.turn_id === data.turn_id) {
          state.liveTurn.reasoning = "";
          state.liveTurn.content = "";
        }
        emit("transcript");
        return "applied";

      case "tool.started": {
        let resumedStatus = false;
        if (data.tool_run?.id) {
          state.toolRunsById.set(data.tool_run.id, { ...data.tool_run });
          if (state.liveTurn) {
            const ids = new Set(state.liveTurn.active_tool_run_ids || []);
            ids.add(data.tool_run.id);
            state.liveTurn.active_tool_run_ids = Array.from(ids);
          }
        }
        if (state.activeSession?.status === "awaiting_approval") {
          state.activeSession = { ...state.activeSession, status: "running" };
          upsertSessionSummary(state.activeSession, true);
          resumedStatus = true;
        }
        emit("tool");
        if (resumedStatus) emit("status");
        return "applied";
      }

      case "tool.output":
        if (data.tool_run_id) {
          const prev = state.liveToolOutputs.get(data.tool_run_id) || null;
          state.liveToolOutputs.set(
            data.tool_run_id,
            appendLiveOutput(prev, data.chunk || "", data.truncated)
          );
        }
        emit("tool-output");
        return "applied";

      case "tool.completed":
        if (data.tool_run?.id) {
          state.toolRunsById.set(data.tool_run.id, { ...data.tool_run });
          state.liveToolOutputs.delete(data.tool_run.id);
          if (state.liveTurn?.active_tool_run_ids) {
            state.liveTurn.active_tool_run_ids = state.liveTurn.active_tool_run_ids.filter(
              (id) => id !== data.tool_run.id
            );
          }
        }
        emit("tool");
        return "applied";

      case "tool.undone":
        if (data.tool_run_id) markToolRunUndone(data.tool_run_id, data.undone_at);
        return "applied";

      case "approval.requested":
        if (data.approval?.id) {
          state.approvalsById.set(data.approval.id, { ...data.approval });
          if (state.activeSession) {
            state.activeSession = { ...state.activeSession, status: "awaiting_approval" };
            upsertSessionSummary(state.activeSession, true);
          }
        }
        emit("approval");
        return "applied";

      case "approval.resolved":
        if (data.approval_id && state.approvalsById.has(data.approval_id)) {
          const prev = state.approvalsById.get(data.approval_id);
          state.approvalsById.set(data.approval_id, {
            ...prev,
            decision: data.decision || prev.decision,
            decided_at: data.resolved_at || new Date().toISOString(),
          });
        }
        if (state.activeSession?.status === "awaiting_approval" && state.liveTurn) {
          const hasPending = Array.from(state.approvalsById.values()).some((a) => (a.decision || "pending") === "pending");
          if (!hasPending) {
            state.activeSession = { ...state.activeSession, status: "running" };
            upsertSessionSummary(state.activeSession, true);
          }
        }
        emit("approval");
        return "applied";

      case "plan.updated": applyPlanSse(state, data); emit("plan"); return "applied";
      case "skills.updated": if (Array.isArray(data.skills)) { state.skills = data.skills.slice(); emit("catalog"); } return "applied";
      case "queue.updated": applyQueueSse(state, data); emit("queue"); return "applied";
      case "process.updated": applyProcessSse(state, data); emit("process"); return "applied";
      case "session.context":
        if (state.activeSession) {
          state.activeSession = {
            ...state.activeSession,
            git_branch: data.git_branch || "",
            git_worktree: data.git_worktree || "",
          };
          upsertSessionSummary(state.activeSession, true);
          emit("context");
        }
        return "applied";
      case "message.created": applyMessageCreatedSse(state, data); emit("transcript"); return "applied";
      case "subagent.started": case "subagent.progress": case "subagent.completed": applySubagentSse(state, eventName, data); emit("subagent"); return "applied";
      case "question.requested": case "question.resolved": case "tool.secret_request": case "secret_request.resolved": applyQuestionSse(state, eventName, data, upsertSessionSummary); emit("question"); return "applied";
      case "compaction.started":
        state.compacting = true;
        emit("context");
        return "applied";

      case "compaction.completed":
        applyCompactionResult(data);
        return "applied";

      case "turn.completed":
        state.liveTurn = null;
        state.lastTurnCompletedAt = data.ts || new Date().toISOString();
        if (state.activeSession) {
          const isPaused = data.finish_reason === "max_steps" || data.finish_reason === "repeated_tool_errors" || data.finish_reason === "autopilot_escalated" || data.finish_reason === "autopilot_compaction_limit";
          state.activeSession = {
            ...state.activeSession,
            status: isPaused ? "paused" : data.finish_reason === "error" ? "error" : "idle",
            pause_reason: isPaused ? (data.finish_reason === "max_steps" || data.finish_reason === "autopilot_compaction_limit" ? "max_steps" : "repeated_tool_errors") : null,
            pause_detail: isPaused ? (data.pause_detail || null) : null,
            step_count: data.step_count ?? state.activeSession.step_count,
          };
          upsertSessionSummary(state.activeSession, true);
        }
        emit("turn-end");
        return "applied";

      case "turn.stopped":
        state.liveTurn = null;
        state.lastTurnCompletedAt = data.ts || new Date().toISOString();
        if (state.activeSession) {
          state.activeSession = { ...state.activeSession, status: "idle" };
          upsertSessionSummary(state.activeSession, true);
        }
        emit("turn-end");
        return "applied";

      case "warning": handleWarningEvent(data); return "applied";
      case "artifact.upserted":
      case "artifact.deleted": {
        const r = applyArtifactSseEvent(state, eventName, data); if (r) emit(r); return "applied";
      }
      case "error": state.turnError = { code: data.code || "ERROR", message: data.message || "Agent turn failed.", retryable: Boolean(data.retryable), ts: data.ts || new Date().toISOString() }; emit("error"); return "applied";
      default: return "ignored";
    }
  }

  return {
    subscribe(fn) { listeners.add(fn); return () => listeners.delete(fn); },
    getState: () => state,
    setConnection(connectionState, detail = "", ssePausedReason = "") {
      state.connectionState = connectionState;
      state.connectionDetail = detail;
      state.ssePausedReason = ssePausedReason;
      emit("connection");
    },
    setHealth(health) {
      state.health = health || null;
      if (health?.sidecar && !health.sidecar.degraded && health.sidecar.loaded) state.sidecarWarning = null;
      emit("health");
    },
    setSettings(settings) {
      state.settings = settings || null;
      for (const root of settings?.locked?.allowed_workspace_roots || []) rememberWorkspace(root);
      if (syncActiveSessionFromSettings(state, settings, upsertSessionSummary)) emit("context");
      emit("settings");
    },
    setDashboard(snapshot) { state.dashboard = snapshot || { model: null, connected: false }; emit("dashboard"); },
    setSessions(sessions, nextCursor = null, append = false) {
      const incoming = Array.isArray(sessions) ? sessions : [];
      if (append) {
        const seen = new Set(state.sessions.map((s) => s.id));
        for (const s of incoming) if (!seen.has(s.id)) state.sessions.push(s);
      } else { state.sessions = incoming.slice(); }
      state.nextCursor = nextCursor || null; state.sessionsSyncedForArchived = state.archivedView;
      for (const s of state.sessions) if (s.workspace_root) rememberWorkspace(s.workspace_root);
      emit("sessions");
    },
    setProjects(projects) {
      state.projects = Array.isArray(projects) ? projects.slice() : [];
      for (const p of state.projects) if (p.workspace_root) rememberWorkspace(p.workspace_root);
      if (!state.activeProjectId && state.projects.length > 0) state.activeProjectId = state.projects[0].id;
      emit("projects");
    },
    upsertProject(project) {
      if (!project?.id) return;
      const idx = state.projects.findIndex((p) => p.id === project.id);
      if (idx >= 0) state.projects[idx] = { ...state.projects[idx], ...project };
      else state.projects.unshift(project);
      if (project.workspace_root) rememberWorkspace(project.workspace_root);
      emit("projects");
    },
    removeProject(projectId, deletedSessionIds = []) {
      const deletedSet = new Set(Array.isArray(deletedSessionIds) ? deletedSessionIds : []);
      const activeDeleted = state.activeSessionId && (deletedSet.has(state.activeSessionId) || state.activeSession?.project_id === projectId);
      state.projects = state.projects.filter((p) => p.id !== projectId);
      state.sessions = state.sessions.filter((s) => s.project_id !== projectId && !deletedSet.has(s.id));
      if (state.activeProjectId === projectId) state.activeProjectId = state.projects[0]?.id || null;
      if (activeDeleted) clearActiveSession();
      const wsChanged = rebuildRecentWorkspaces(state);
      emit("projects");
      emit("sessions");
      if (activeDeleted) emit("session");
      if (wsChanged) emit("workspace");
    },
    setActiveProjectId(projectId) { state.activeProjectId = projectId || null; emit("projects"); },
    setPresets(presets) { state.presets = Array.isArray(presets) ? presets.slice() : []; emit("catalog"); },
    setSkills(skills) { state.skills = Array.isArray(skills) ? skills.slice() : []; emit("catalog"); },
    setMcpServers(servers, presets) { state.mcpServers = Array.isArray(servers) ? servers.slice() : []; if (Array.isArray(presets)) state.mcpPresets = presets.slice(); emit("mcp"); },
    upsertMcpServer(server) {
      if (!server?.id) return;
      const idx = state.mcpServers.findIndex((s) => s.id === server.id || s.name === server.name);
      if (idx >= 0) state.mcpServers[idx] = server; else state.mcpServers.push(server);
      emit("mcp");
    },
    upsertSessionSummary,
    removeSession(sessionId) {
      const wasActive = state.activeSessionId === sessionId;
      state.sessions = state.sessions.filter((s) => s.id !== sessionId);
      if (wasActive) clearActiveSession();
      const wsChanged = rebuildRecentWorkspaces(state);
      emit("sessions");
      if (wasActive) emit("session");
      if (wsChanged) emit("workspace");
    },
    hydrateSessionDetail,
    setFilterQuery(q) { state.filterQuery = String(q || ""); emit("filter"); },
    setArchivedView(next) { state.archivedView = Boolean(next); emit("sessions"); },
    setSidebarCollapsed(collapsed) { state.sidebarCollapsed = Boolean(collapsed); emit("sidebar"); },
    setModeUpdating(updating) { state.modeUpdating = Boolean(updating); emit("mode"); },
    dismissRestartBanner() { state.restartBannerDismissed = true; emit("context"); },
    dismissWarning(warning) { const next = state.warnings.filter((w) => w !== warning); if (next.length !== state.warnings.length) { state.warnings = next; emit("warning"); } },
    addOptimisticUserMessage(tempId, content, attachments = [], contextRefs = []) {
      const parts = [];
      const payload = Array.isArray(contextRefs) && contextRefs.length > 0 ? { context_refs: contextRefs } : null;
      if (content || payload) parts.push({ id: `${tempId}-t`, seq: 1, kind: "text", text_body: content || "", payload, blob_id: null });
      attachments.forEach((a, i) => parts.push({ id: `${tempId}-a-${i}`, seq: parts.length + 1, kind: "blob", text_body: null, payload: { mime: a.mime, name: a.name, preview_url: a.dataUrl }, blob_id: null }));
      state.messages.push({ id: tempId, seq: Number.MAX_SAFE_INTEGER, role: "user", compaction_state: "active", parts, usage: null, created_at: new Date().toISOString(), _optimistic: true });
      state.turnError = null;
      emit("transcript");
    },
    reconcileOptimisticMessage(tempId, serverMessage) {
      const idx = state.messages.findIndex((m) => m.id === tempId);
      if (serverMessage) {
        const dupIdx = state.messages.findIndex((m) => m.id === serverMessage.id);
        if (idx >= 0 && dupIdx >= 0 && dupIdx !== idx) state.messages.splice(idx, 1);
        else if (idx >= 0) state.messages[idx] = serverMessage;
        else if (dupIdx < 0) state.messages.push(serverMessage);
        state.messages.sort((a, b) => (a.seq || 0) - (b.seq || 0));
      } else if (idx >= 0) { state.messages[idx] = { ...state.messages[idx], _optimistic: false }; }
      emit("transcript");
    },
    rollbackOptimisticMessage(tempId) { state.messages = state.messages.filter((m) => m.id !== tempId); emit("transcript"); },
    updateApproval(approval) { if (!approval?.id) return; state.approvalsById.set(approval.id, { ...approval }); emit("approval"); },
    updateQuestion(q) { if (!q?.id) return; state.questionsById.set(q.id, { ...q }); emit("question"); },
    markToolRunUndone,
    applyCompactionResult,
    applySseEvent,
    ...createAutomationStoreSlice(state, emit),
    ...createArtifactStoreSlice(state, emit),
  };
}
