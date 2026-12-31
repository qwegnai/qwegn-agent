/**
 * Qwegn Agent Embedded Web UI Entry Module (Spec 03 §2.1–2.2).
 * Exports mountAgentApp, unmountAgentApp, onAgentTabPaused, onAgentTabResumed,
 * and openSmokeProbeHandoff for qwegine's thin lazy loader (agent-mount.js).
 */

import { createAgentApi } from "./js/api.js";
import { createAutomationsController } from "./js/automations-controller.js";
import { createArchivedBanner } from "./js/components/archive-ui.js";
import { createArtifactPanel } from "./js/components/artifacts/artifact-panel.js";
import { createAutomationsDrawer } from "./js/components/automations-drawer.js";
import { createConfirmDeleteDialog } from "./js/components/confirm-delete-dialog.js";
import { createContextMeter } from "./js/components/context-meter.js";
import { createSettingsDrawer } from "./js/components/settings-drawer.js";
import { createSidebar } from "./js/components/sidebar.js";
import { createStatusBar } from "./js/components/status-bar.js";
import { createToolDialogs } from "./js/components/tool-card.js";
import { createTranscript } from "./js/components/transcript.js";
import { createWorkspaceBar } from "./js/components/workspace-bar.js";
import { h, readRequestedSessionId, syncSessionUrlParam } from "./js/dom.js";
import { announce, initPlatformEnhancements } from "./js/platform.js";
import { createAgentStore } from "./js/store.js";

const HEALTH_POLL_INTERVAL_MS = 15_000;

let activeInstance = null;

/**
 * Mounts the full Qwegn Agent UI inside rootEl using the frozen host bridge.
 * @param {HTMLElement} rootEl
 * @param {Record<string, any>} [bridge]
 */
export function mountAgentApp(rootEl, bridge = {}) {
  if (!rootEl) return null;
  if (activeInstance) {
    unmountAgentApp();
  }

  const store = createAgentStore();
  const api = createAgentApi(bridge);

  let destroyed = false;
  let tabActive = true;
  let healthTimer = 0;
  let healthAbort = null;
  let activeStream = null;
  let sseStreamHealthy = false;
  let terminalAuthOrRemote = false;
  let unsubDashboard = null;
  let unsubStore = null;
  let requestedSessionId = readRequestedSessionId();

  // Build root layout slots.
  const livePolite = h("p", { id: "agent-live-polite", className: "sr-only", "aria-live": "polite", "aria-atomic": "true" });
  const liveAssertive = h("p", { id: "agent-live-assertive", className: "sr-only", role: "alert", "aria-atomic": "true" });

  const statusSlot = h("div", { className: "agent-status-slot" });
  const sidebarSlot = h("div", { className: "agent-sidebar-slot" });
  const workspaceSlot = h("div", { className: "agent-workspace-slot" });
  const contextSlot = h("div", { className: "agent-context-slot" });
  const transcriptSlot = h("div", { className: "agent-transcript-slot" });
  const settingsSlot = h("div", { className: "agent-settings-slot" });

  const mainPanel = h("section", { className: "card-panel agent-main", "aria-labelledby": "agent-main-heading" }, workspaceSlot, contextSlot, transcriptSlot);

  const bodyGrid = h("div", { className: "agent-body-grid" }, sidebarSlot, mainPanel);
  rootEl.replaceChildren(livePolite, liveAssertive, statusSlot, bodyGrid, settingsSlot);

  const cleanupPlatform = initPlatformEnhancements(rootEl);
  const toolDialogs = createToolDialogs(rootEl, store, api, bridge);
  const confirmDelete = createConfirmDeleteDialog(rootEl);
  const archivedBanner = createArchivedBanner({ rootEl, api, store, parentEl: mainPanel, anchorEl: transcriptSlot, onUnarchived: () => refreshSessions(false, { q: store.getState().filterQuery.trim() }) });

  function closeStreamOnly() {
    sseStreamHealthy = false;
    if (activeStream) {
      activeStream.close();
      activeStream = null;
    }
  }

  function subscribeToSession(sessionId) {
    if (destroyed || !sessionId || !tabActive) return;
    closeStreamOnly();
    activeStream = api.openSessionEvents(sessionId, {
      getWatermarkSeq: () => store.getState().watermarkSeq,
      onOpen: () => {
        if (destroyed) return;
        sseStreamHealthy = true;
        terminalAuthOrRemote = false;
        store.setConnection("agent-online", "", "");
      },
      onStatus: (connState, detailMsg, pausedReason = "") => {
        if (destroyed) return;
        sseStreamHealthy = false;
        store.setConnection(connState, detailMsg, pausedReason);
      },
      onTerminal: (code, status, detailMsg) => {
        if (destroyed) return;
        closeStreamOnly();
        if (status === 403) {
          terminalAuthOrRemote = true;
          store.setConnection("403-remote", detailMsg);
          bridge?.switchToPlainChat?.("403-remote");
          return;
        }
        if (status === 401) {
          terminalAuthOrRemote = true;
          store.setConnection("disconnected", "Auth required");
          return;
        }
        if (status === 404 || code === "SESSION_NOT_FOUND") {
          store.removeSession(sessionId);
          refreshSessions(false);
        }
      },
      onEvent: (eventName, data) => {
        if (destroyed) return;
        const outcome = store.applySseEvent(eventName, data);
        if (outcome === "sync_required") {
          hydrateAndSubscribe(sessionId);
          return;
        }
        if (eventName === "compaction.completed") {
          if (!data.noop) announce(rootEl, `Context compacted from ${data.prompt_tokens_before} to ${data.prompt_tokens_after} tokens`);
        } else if (eventName === "turn.completed") {
          announce(rootEl, "Agent turn completed");
        } else if (eventName === "turn.stopped") {
          announce(rootEl, `Agent turn stopped (${data.reason || "user"})`);
        } else if (eventName === "error") {
          announce(rootEl, data.message || "Agent turn error", "assertive");
        }
      },
    });
  }

  async function hydrateAndSubscribe(sessionId) {
    if (destroyed || !sessionId) return false;
    closeStreamOnly();
    try {
      const detail = await api.getSession(sessionId);
      if (destroyed) return false;
      store.hydrateSessionDetail(detail);
      syncSessionUrlParam(sessionId);
      subscribeToSession(sessionId);
      return true;
    } catch (err) {
      if (destroyed) return false;
      if (err?.status === 404) { store.removeSession(sessionId); return false; }
      if (err?.status === 403) { terminalAuthOrRemote = true; store.setConnection("403-remote", "Agent is restricted to localhost."); bridge?.switchToPlainChat?.("403-remote"); return false; }
      store.setConnection("disconnected", err?.message || "Agent Disconnected");
      return false;
    }
  }

  async function refreshSessions(autoSelect = true, opts = {}) {
    try {
      const res = await api.listSessions({
        includeArchived: false,
        onlyArchived: store.getState().archivedView,
        includeAutomations: store.getState().includeAutomationRuns,
        limit: 50,
        cursor: opts.cursor || "",
        q: opts.q || "",
      });
      if (destroyed) return;
      store.setSessions(res?.sessions || [], res?.next_cursor || null, Boolean(opts.append));

      const state = store.getState();
      if (autoSelect && !state.activeSessionId) {
        if (requestedSessionId) {
          const reqId = requestedSessionId;
          requestedSessionId = "";
          const ok = await hydrateAndSubscribe(reqId);
          if (!ok && !destroyed && store.getState().sessions.length > 0) {
            bridge?.showToast?.("Requested conversation not found; opened latest.", false);
            await hydrateAndSubscribe(store.getState().sessions[0].id);
          }
        } else if (state.sessions.length > 0) {
          await hydrateAndSubscribe(state.sessions[0].id);
        }
      }
    } catch (err) {
      if (!destroyed) {
        bridge?.showToast?.(err?.message || "Could not load Agent sessions.", true);
      }
    }
  }

  async function createNewSession(initial = {}) {
    try {
      const detail = await api.createSession({ ...initial });
      if (destroyed || !detail?.session) return null;
      store.hydrateSessionDetail(detail);
      syncSessionUrlParam(detail.session.id);
      subscribeToSession(detail.session.id);
      announce(rootEl, "New Agent session created");
      return detail.session;
    } catch (err) {
      bridge?.showToast?.(err?.message || "Failed to create session.", true);
      return null;
    }
  }

  async function refreshCatalog(workspace = "") {
    try {
      const [projRes, presetRes, skillsRes, mcpRes] = await Promise.all([
        api.listProjects().catch(() => null),
        api.listPresets().catch(() => null),
        api.listSkills(workspace).catch(() => null),
        api.listMcpServers().catch(() => null),
      ]);
      if (destroyed) return;
      if (projRes?.projects) store.setProjects(projRes.projects);
      if (presetRes?.presets) store.setPresets(presetRes.presets);
      if (skillsRes?.skills) store.setSkills(skillsRes.skills);
      if (mcpRes?.servers) store.setMcpServers(mcpRes.servers, mcpRes.presets);
    } catch (_) {
      // Non-fatal catalog fetch errors leave previous state intact.
    }
  }

  const automationsController = createAutomationsController({ store, api, bridge, rootEl, confirmDelete });
  const automationsDrawer = createAutomationsDrawer(rootEl, {
    store, api, bridge, controller: automationsController, toolDialogs,
    onSelectSession: (id) => hydrateAndSubscribe(id),
    onGuideAutomation: () => onGuideAutomation(),
  });
  const deleteEntity = (kind, item) => automationsController.deleteSessionOrProject(kind, item, {
    closeStreamOnly, clearSessionDraft: (ids) => transcript.clearSessionDraft(ids), hydrateAndSubscribe,
  });
  const onGuideAutomation = async () => {
    if (!store.getState().activeSession) await createNewSession({});
    transcript.prefillAutomationGuide();
  };

  async function pollHealth() {
    if (destroyed || !tabActive) return;
    if (healthAbort) healthAbort.abort();
    healthAbort = new AbortController();
    try {
      const [health, mcpRes] = await Promise.all([
        api.getHealth(healthAbort.signal),
        api.listMcpServers().catch(() => null),
        automationsController.refreshAutomations(),
      ]);
      if (destroyed) return;
      store.setHealth(health);
      if (mcpRes?.servers) store.setMcpServers(mcpRes.servers, mcpRes.presets);
      const st = store.getState();
      const canMarkOnline =
        !terminalAuthOrRemote &&
        st.connectionState !== "403-remote" &&
        !st.ssePausedReason &&
        (!activeStream || sseStreamHealthy);
      if (canMarkOnline && st.connectionState !== "agent-online") {
        store.setConnection("agent-online", "", "");
      }
    } catch (err) {
      if (destroyed || err?.name === "AbortError") return;
      if (err?.status === 403) {
        terminalAuthOrRemote = true;
        closeStreamOnly();
        store.setConnection("403-remote", "Agent is restricted to localhost.");
        bridge?.switchToPlainChat?.("403-remote");
      } else if (err?.status === 401) {
        terminalAuthOrRemote = true;
        closeStreamOnly();
        store.setConnection("disconnected", "Auth required");
      } else if (!terminalAuthOrRemote) {
        store.setConnection("reconnecting", "Reconnecting…");
      }
    }
  }

  function startHealthPolling() {
    window.clearInterval(healthTimer);
    healthTimer = window.setInterval(pollHealth, HEALTH_POLL_INTERVAL_MS);
  }

  function stopHealthPolling() {
    window.clearInterval(healthTimer);
    healthTimer = 0;
    if (healthAbort) {
      healthAbort.abort();
      healthAbort = null;
    }
  }

  const statusBar = createStatusBar(statusSlot, store, api, bridge, {
    rootEl,
    onOpenAutomations: (id) => automationsDrawer.open(id),
    onReconnect: async () => {
      terminalAuthOrRemote = false;
      await pollHealth();
      const id = store.getState().activeSessionId;
      if (id) {
        await hydrateAndSubscribe(id);
      } else {
        await refreshSessions(true);
      }
    },
  });

  const sidebar = createSidebar(sidebarSlot, store, api, bridge, {
    rootEl,
    onSelectSession: (id) => hydrateAndSubscribe(id),
    onCreateSession: (projectId = "") => createNewSession(projectId ? { project_id: projectId } : {}),
    onDeleteSession: (id) => deleteEntity("session", id),
    onDeleteProject: (proj) => deleteEntity("project", proj),
    onRemoteFilter: (q) => refreshSessions(false, { q }),
    onLoadMore: () => {
      const cursor = store.getState().nextCursor;
      if (cursor) refreshSessions(false, { cursor, append: true, q: store.getState().filterQuery.trim() });
    },
    onImported: () => refreshSessions(true),
    onSelectMcpTool: (serverName, toolName) => transcript.attachMcpTool(serverName, toolName),
    automationsController,
    onOpenAutomations: (id) => automationsDrawer.open(id),
    onNewManualAutomation: () => automationsDrawer.openNewManual(),
    onGuideAutomation,
    onToggleAutomationRuns: () => refreshSessions(false, { q: store.getState().filterQuery.trim() }),
  });

  const workspaceBar = createWorkspaceBar(workspaceSlot, store, api, bridge, { rootEl });

  const transcript = createTranscript(transcriptSlot, store, api, bridge, {
    rootEl,
    toolDialogs,
    onCreateSession: (projectId = "") => createNewSession(projectId ? { project_id: projectId } : {}),
    onSyncSession: (id) => hydrateAndSubscribe(id || store.getState().activeSessionId),
    onOpenAutomations: (id) => automationsDrawer.open(id),
    onOpenVault: () => settingsDrawer.open("vault"),
    onDryRunAutomation: (a) => automationsController.startDryRun(a, (sid) => hydrateAndSubscribe(sid)),
    onEnableAutomation: (a) => automationsController.enableWithTOCTOU(a),
    onDisableAutomation: (a) => automationsController.disableAutomation(a),
  });

  const contextMeter = createContextMeter(contextSlot, store, api, bridge, {
    rootEl,
    onFocusComposer: () => transcript.focusComposer(),
  });

  const settingsDrawer = createSettingsDrawer(settingsSlot, store, api, bridge, { rootEl });
  const artifactPanel = createArtifactPanel({ rootEl, bodyGrid, store, api, bridge });
  const STATUS_REASONS = new Set(["init", "connection", "health", "settings", "sessions", "hydrate", "status", "mode", "turn", "turn-end", "approval", "question", "sidebar", "automations", "artifacts", "artifacts-panel"]);
  const SIDEBAR_REASONS = new Set(["init", "sessions", "projects", "mcp", "filter", "sidebar", "hydrate", "status", "turn", "turn-end", "approval", "question", "automations"]);
  const WORKSPACE_REASONS = new Set(["init", "hydrate", "session", "sessions", "projects", "settings", "sidebar", "status", "workspace", "turn", "turn-end", "approval"]);
  const CONTEXT_REASONS = new Set(["init", "hydrate", "session", "status", "context", "turn", "turn-end", "approval"]);
  const TRANSCRIPT_REASONS = new Set(["init", "hydrate", "session", "sessions", "settings", "projects", "catalog", "mcp", "transcript", "tool", "tool-output", "approval", "question", "plan", "queue", "subagent", "warning", "error", "turn", "turn-end", "delta", "dashboard", "status", "automations", "artifacts"]);

  unsubStore = store.subscribe((state, reason) => {
    if (reason === "sidebar" || reason === "init") bodyGrid.classList.toggle("is-sidebar-collapsed", Boolean(state.sidebarCollapsed));
    if (reason === "settings" || reason === "init") rootEl.dataset.layout = state.settings?.ergonomic?.interface_layout || "software_engineering";
    if (reason === "hydrate" || reason === "workspace") { const ws = state.activeSession?.workspace_root || ""; api.listSkills(ws).then((res) => { if (!destroyed && res?.skills) store.setSkills(res.skills); }).catch(() => {}); }
    if (STATUS_REASONS.has(reason)) statusBar.update(state);
    if (SIDEBAR_REASONS.has(reason)) sidebar.update(state, reason);
    if (WORKSPACE_REASONS.has(reason)) workspaceBar.update(state);
    if (CONTEXT_REASONS.has(reason)) contextMeter.update(state);
    if (TRANSCRIPT_REASONS.has(reason)) transcript.update(state, reason);
    if (reason === "automations" || reason === "init") automationsDrawer.update(state);
    if (reason === "artifacts" || reason === "artifacts-panel" || reason === "hydrate" || reason === "session" || reason === "init") artifactPanel.update(state, reason);
    if (reason === "settings" || reason === "health" || reason === "warning" || reason === "init") settingsDrawer.update(state);
  });

  if (typeof bridge?.getDashboardSnapshot === "function") {
    store.setDashboard(bridge.getDashboardSnapshot());
  }
  if (typeof bridge?.subscribeDashboard === "function") {
    unsubDashboard = bridge.subscribeDashboard((snap) => store.setDashboard(snap));
  }

  const onBeforeUnload = () => {
    closeStreamOnly();
    automationsController.closeGlobalStream();
    stopHealthPolling();
  };
  let lastFocusSkillsAt = 0;
  const onWindowFocus = () => {
    if (destroyed || Date.now() - lastFocusSkillsAt < 5000) return;
    lastFocusSkillsAt = Date.now();
    const ws = store.getState().activeSession?.workspace_root || "";
    api.listSkills(ws).then((res) => { if (!destroyed && Array.isArray(res?.skills)) store.setSkills(res.skills); }).catch(() => {});
  };
  window.addEventListener("beforeunload", onBeforeUnload);
  window.addEventListener("focus", onWindowFocus);

  // Initial sync render and hydration.
  const initialState = store.getState();
  statusBar.update(initialState);
  sidebar.update(initialState);
  workspaceBar.update(initialState);
  contextMeter.update(initialState);
  transcript.update(initialState, "init");
  settingsDrawer.update(initialState);

  Promise.all([
    pollHealth(),
    api.getSettings().then((s) => { if (!destroyed) store.setSettings(s); }).catch(() => {}),
    refreshCatalog(""),
    refreshSessions(true),
  ]);
  startHealthPolling();

  const instance = {
    pause() {
      tabActive = false;
      closeStreamOnly();
      automationsController.pause();
      stopHealthPolling();
    },
    resume() {
      if (destroyed) return;
      tabActive = true;
      pollHealth();
      automationsController.resume();
      startHealthPolling();
      const id = store.getState().activeSessionId;
      if (id) {
        hydrateAndSubscribe(id);
      } else {
        refreshSessions(true);
      }
    },
    async handleSmokeProbe(promptText, probeRaw) {
      if (destroyed) return;
      const active = store.getState().activeSession;
      if (!active || active.status === "running" || active.status === "awaiting_approval") {
        const pid = active ? (active.project_id || "") : (store.getState().activeProjectId || "");
        await createNewSession(pid ? { title: "Smoke Probe Follow-up", project_id: pid } : { title: "Smoke Probe Follow-up" });
      }
      transcript.prefillFromSmokeProbe(promptText, probeRaw);
    },
    destroy() {
      if (destroyed) return;
      destroyed = true;
      closeStreamOnly();
      stopHealthPolling();
      window.removeEventListener("beforeunload", onBeforeUnload);
      window.removeEventListener("focus", onWindowFocus);
      if (typeof unsubDashboard === "function") unsubDashboard();
      if (typeof unsubStore === "function") unsubStore();
      statusBar.destroy();
      sidebar.destroy();
      workspaceBar.destroy();
      contextMeter.destroy();
      transcript.destroy();
      settingsDrawer.destroy();
      artifactPanel.destroy();
      automationsDrawer.destroy();
      automationsController.destroy();
      toolDialogs.destroy();
      confirmDelete.destroy();
      archivedBanner.destroy();
      cleanupPlatform();
      rootEl.replaceChildren();
    },
  };

  activeInstance = instance;
  return instance;
}

/**
 * Cleanly unmounts the mounted Agent UI instance (aborts SSE, never stops active shells).
 */
export function unmountAgentApp() {
  if (!activeInstance) return;
  const inst = activeInstance;
  activeInstance = null;
  inst.destroy();
}

/**
 * Pauses Agent SSE and health polling when user switches away from the Agent tab.
 */
export function onAgentTabPaused() {
  activeInstance?.pause();
}

/**
 * Resumes health polling and re-hydrates active session SSE when returning to the Agent tab.
 */
export function onAgentTabResumed() {
  activeInstance?.resume();
}

/**
 * Forwards Monitor's "Open in Chat ->" Smoke Probe prompt into the Agent composer.
 * @param {string} promptText
 * @param {string} [probeRaw]
 */
export function openSmokeProbeHandoff(promptText, probeRaw = "") {
  return activeInstance?.handleSmokeProbe(promptText, probeRaw);
}
