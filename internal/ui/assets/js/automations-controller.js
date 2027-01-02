/**
 * Coordinates automation REST hydration, on-demand global SSE (/v1/agent/events),
 * and safe deletion confirmation without exhausting HTTP/1.1 browser sockets.
 */

import { announce } from "./platform.js";

export function createAutomationsController({ store, api, bridge, rootEl, confirmDelete }) {
  let destroyed = false;
  let tabActive = true;
  let globalStream = null;
  let refreshInFlight = false;

  async function refreshAutomations() {
    if (destroyed || refreshInFlight) return;
    refreshInFlight = true;
    try {
      const resp = await api.listAutomations();
      if (destroyed) return;
      if (Array.isArray(resp?.automations)) {
        store.setAutomations(resp.automations, resp.summary || null);
      } else if (resp?.summary) {
        store.setAutomationSummary(resp.summary);
      }
      syncGlobalStream();
    } catch (_) {
      // Non-fatal background sync failure leaves cached state intact.
    } finally {
      refreshInFlight = false;
    }
  }

  function shouldHoldGlobalStream() {
    if (destroyed || !tabActive) return false;
    const st = store.getState();
    return Boolean(st.automationsDrawerOpen) || store.hasActiveAutomationRun();
  }

  function syncGlobalStream() {
    if (shouldHoldGlobalStream()) {
      if (!globalStream) {
        const afterSeq = store.getState().globalWatermarkSeq || 0;
        globalStream = api.openGlobalEvents(afterSeq, {
          onEvent(eventType, payload, seq) {
            if (destroyed) return;
            store.applyAutomationSseEvent(eventType, payload, seq);
            if (eventType === "automation.updated" || eventType === "automation.dry_run.completed" || eventType === "sync.required") {
              refreshAutomations();
            }
            if (eventType === "notification.alert" && payload?.title) {
              bridge?.showToast?.(`${payload.title}: ${payload.body || ""}`, payload.status === "failed");
              announce(rootEl, `${payload.title}. ${payload.body || ""}`);
            }
          },
          onStatus() {
            // Quota or retry backoff handled inside openGlobalEvents.
          },
        });
      }
      return;
    }
    closeGlobalStream();
  }

  function closeGlobalStream() {
    if (globalStream) {
      globalStream.close();
      globalStream = null;
    }
  }

  async function deleteAutomationEntity(autoItem, onDeleted) {
    if (!autoItem?.id) return false;
    const ok = await confirmDelete.confirm({
      kind: "automation",
      name: autoItem.name || "Untitled automation",
      workspacePath: autoItem.workspace_path || "",
      sessionCount: 0,
    });
    if (!ok) return false;
    try {
      await api.deleteAutomation(autoItem.id);
      if (destroyed) return false;
      store.removeAutomation(autoItem.id);
      announce(rootEl, `Automation ${autoItem.name || ""} deleted`);
      onDeleted?.(autoItem.id);
      return true;
    } catch (err) {
      bridge?.showToast?.(err?.message || "Failed to delete automation.", true);
      return false;
    }
  }

  async function enableWithTOCTOU(autoItem) {
    if (!autoItem?.id) return null;
    try {
      const resp = await api.enableAutomation(autoItem.id, autoItem.spec_sha256 || "");
      if (resp?.automation) {
        store.upsertAutomation(resp.automation);
        announce(rootEl, `Enabled ${autoItem.name || "automation"}`);
      }
      return resp?.automation || null;
    } catch (err) {
      if (err?.status === 409) {
        bridge?.showToast?.("Automation changed since preview. Refreshed latest draft.", true);
        await refreshAutomations();
        return null;
      }
      bridge?.showToast?.(err?.message || "Failed to enable automation.", true);
      return null;
    }
  }

  async function disableAutomation(autoItem) {
    if (!autoItem?.id) return null;
    try {
      const resp = await api.disableAutomation(autoItem.id);
      if (resp?.automation) {
        store.upsertAutomation(resp.automation);
        announce(rootEl, `Disabled ${autoItem.name || "automation"}`);
      }
      return resp?.automation || null;
    } catch (err) {
      bridge?.showToast?.(err?.message || "Failed to disable automation.", true);
      return null;
    }
  }

  async function startDryRun(autoItem, onOpenSession) {
    if (!autoItem?.id) return null;
    try {
      const res = await api.dryRunAutomation(autoItem.id);
      if (res?.session_id) {
        const isGraph = Boolean(autoItem?.graph_spec_json && String(autoItem.graph_spec_json).trim());
        bridge?.showToast?.(
          isGraph ? "Graph test run started in unattended Seatbelt sandbox." : "Test run started in interactive Ask mode.",
          false
        );
        await onOpenSession?.(res.session_id);
      }
      return res;
    } catch (err) {
      bridge?.showToast?.(err?.message || "Failed to start dry-run.", true);
      return null;
    }
  }

  async function deleteSessionOrProject(kind, item, { closeStreamOnly, clearSessionDraft, hydrateAndSubscribe }) {
    const isProj = kind === "project";
    const id = isProj ? item?.id : item;
    if (!id) return;
    const st = store.getState();
    const sess = isProj ? null : st.sessions.find((s) => s.id === id);
    const sessionCount = isProj ? st.sessions.filter((s) => s.project_id === id).length : 0;
    const ok = await confirmDelete.confirm({ kind, name: isProj ? item.name || "Untitled project" : sess?.title || "Untitled session", workspacePath: isProj ? item.workspace_root || "" : sess?.workspace_root || "", sessionCount });
    if (!ok) return;
    try {
      const wasActive = isProj ? st.activeSession?.project_id === id : st.activeSessionId === id;
      if (wasActive) closeStreamOnly();
      if (isProj) {
        const resp = await api.deleteProject(id, true);
        if (destroyed) return;
        const deletedIds = new Set([...(resp?.deleted_session_ids || []), ...st.sessions.filter((s) => s.project_id === id).map((s) => s.id)]);
        clearSessionDraft(Array.from(deletedIds));
        store.removeProject(id, resp?.deleted_session_ids || []);
        announce(rootEl, `Project ${item.name || ""} deleted`);
      } else {
        await api.deleteSession(id, true);
        if (destroyed) return;
        clearSessionDraft(id);
        store.removeSession(id);
        announce(rootEl, "Session deleted");
      }
      if (wasActive) {
        const next = store.getState().sessions[0];
        if (next) await hydrateAndSubscribe(next.id);
      }
    } catch (err) {
      bridge?.showToast?.(err?.message || `Failed to delete ${isProj ? "project" : "session"}.`, true);
    }
  }

  return {
    refreshAutomations,
    syncGlobalStream,
    closeGlobalStream,
    deleteAutomationEntity,
    deleteSessionOrProject,
    enableWithTOCTOU,
    disableAutomation,
    startDryRun,
    pause() {
      tabActive = false;
      closeGlobalStream();
    },
    resume() {
      tabActive = true;
      refreshAutomations();
    },
    destroy() {
      destroyed = true;
      closeGlobalStream();
    },
  };
}
