/**
 * Collapsible Subagent & Execution Graph Panel (#11 delegate_task & Phase 3A).
 * Features master-detail Graph mode, multi-group batch scoping, and in-place live patching.
 */

import { h, replaceContent } from "../dom.js";
import { announce } from "../platform.js";
import { renderSubagentDag } from "./subagent-dag.js";
import { createSubagentCard, formatSubagentBadge } from "./subagent-card.js";

function structuralSignature(runs, edges, opts) {
  const rPart = runs
    .map((r) => `${r.id}|${r.status}|${r.attempt}|${r.max_attempts}|${r.attempts?.length || 0}|${r.failure_class || ""}|${r.has_worktree ? 1 : 0}|${r.error_text || ""}|${r.output_summary ? r.output_summary.length : 0}|${r.output_blob_id || ""}`)
    .join(";");
  const ePart = edges.map((e) => `${e.id}:${e.edge_kind}`).join(";");
  return `${opts.groupId}::${opts.viewMode}::${opts.selectedId}::${opts.parentBusy ? 1 : 0}::${opts.inFlightKey}::${rPart}::${ePart}`;
}

export function createSubagentPanel({ api, bridge, rootEl, toolDialogs }) {
  const openBySession = new Map();
  const viewBySession = new Map();
  const groupBySession = new Map();
  const selectedBySession = new Map();
  const stateSets = {
    diffOpen: new Set(),
    summaryOpen: new Set(),
    attemptsOpen: new Set(),
    transcriptOpen: new Set(),
    conflictsByRun: new Map(),
    inFlightByRun: new Map(),
  };
  const caches = { diffCache: new Map(), transcriptCache: new Map() };
  let cardHandles = new Map();
  let currentSessionId = "";
  let lastSig = "";
  let lastState = null;
  let programmatic = false;

  const badgeEl = h("span", { className: "agent-subagent-badge mono", text: "0 runs" });
  const chevEl = h("span", { className: "agent-pill-chev", "aria-hidden": "true", text: "▸" });
  const summaryEl = h(
    "summary",
    { className: "agent-subagent-summary" },
    h("span", { className: "agent-subagent-summary-left" }, h("span", { className: "agent-subagent-heading", text: "Subagents" }), badgeEl),
    chevEl
  );

  const listToggleBtn = h("button", {
    type: "button",
    className: "agent-subagent-view-btn",
    text: "List",
    "aria-pressed": "true",
    on: {
      click: () => {
        if (currentSessionId) viewBySession.set(currentSessionId, "list");
        lastSig = "";
        if (lastState) update(lastState);
      },
    },
  });
  const graphToggleBtn = h("button", {
    type: "button",
    className: "agent-subagent-view-btn",
    text: "Graph",
    "aria-pressed": "false",
    on: {
      click: () => {
        if (currentSessionId) viewBySession.set(currentSessionId, "graph");
        lastSig = "";
        if (lastState) update(lastState);
      },
    },
  });
  const toggleGroupEl = h(
    "span",
    { className: "agent-subagent-view-toggle", hidden: true, role: "group", "aria-label": "Subagent view mode" },
    listToggleBtn,
    graphToggleBtn
  );
  const batchChipsEl = h("div", { className: "agent-subagent-batch-chips", hidden: true, role: "toolbar", "aria-label": "Execution batches" });
  const toolbarEl = h("div", { className: "agent-subagent-toolbar", hidden: true }, batchChipsEl, toggleGroupEl);

  const dagEl = h("div", { className: "agent-subagent-dag-host", hidden: true });
  const selectedCardEl = h("div", { className: "agent-subagent-selected-host", hidden: true });
  const listEl = h("div", { className: "agent-subagent-list" });
  const detailsEl = h(
    "details",
    {
      className: "agent-subagent-panel",
      hidden: true,
      on: {
        toggle: () => {
          chevEl.textContent = detailsEl.open ? "▾" : "▸";
          if (!programmatic && currentSessionId) openBySession.set(currentSessionId, Boolean(detailsEl.open));
        },
      },
    },
    summaryEl,
    toolbarEl,
    dagEl,
    selectedCardEl,
    listEl
  );

  function refresh() {
    lastSig = "";
    if (lastState) update(lastState);
  }

  function clearRunCaches(runId) {
    const prefix = `${runId}:`;
    for (const k of Array.from(caches.diffCache.keys())) if (k.startsWith(prefix)) caches.diffCache.delete(k);
    for (const k of Array.from(caches.transcriptCache.keys())) if (k.startsWith(prefix)) caches.transcriptCache.delete(k);
  }

  const actions = {
    async stopRun(run) {
      stateSets.inFlightByRun.set(run.id, "stop");
      refresh();
      try {
        await api.stopSubagent(run.id);
        announce(rootEl, `Stopped subagent ${run.node_key || run.id}`);
      } catch (err) {
        bridge?.showToast?.(err?.message || "Failed to stop subagent.", true);
      } finally {
        stateSets.inFlightByRun.delete(run.id);
        refresh();
      }
    },
    async retryBranchRun(run) {
      stateSets.inFlightByRun.set(run.id, "retry");
      clearRunCaches(run.id);
      stateSets.conflictsByRun.delete(run.id);
      refresh();
      try {
        await api.retrySubagentBranch(run.id);
        bridge?.showToast?.(`Retrying branch from ${run.node_key || run.id}.`);
        announce(rootEl, `Retrying subagent branch ${run.node_key || run.id}`);
      } catch (err) {
        bridge?.showToast?.(err?.message || "Failed to retry subagent branch.", true);
      } finally {
        stateSets.inFlightByRun.delete(run.id);
        refresh();
      }
    },
    async mergeRun(run, force) {
      stateSets.inFlightByRun.set(run.id, "merge");
      refresh();
      try {
        const res = await api.mergeSubagent(run.id, force);
        stateSets.conflictsByRun.delete(run.id);
        clearRunCaches(run.id);
        stateSets.diffOpen.delete(run.id);
        const m = res?.merged || {};
        const total = (m.created?.length || 0) + (m.modified?.length || 0) + (m.deleted?.length || 0);
        bridge?.showToast?.(`Merged ${total} file(s) from ${run.node_key || run.id}.`);
        announce(rootEl, `Merged worktree from ${run.node_key || run.id}`);
      } catch (err) {
        if (err?.code === "WORKTREE_CONFLICT") {
          const files = Array.isArray(err?.details?.conflicts) ? err.details.conflicts : ["parent files"];
          stateSets.conflictsByRun.set(run.id, files);
          bridge?.showToast?.(`Conflict on ${files.join(", ")}. Click Force Merge to review and overwrite.`, true);
        } else {
          bridge?.showToast?.(err?.message || "Failed to merge worktree.", true);
        }
      } finally {
        stateSets.inFlightByRun.delete(run.id);
        refresh();
      }
    },
    async discardRun(run) {
      stateSets.inFlightByRun.set(run.id, "discard");
      refresh();
      try {
        await api.discardSubagent(run.id);
        stateSets.conflictsByRun.delete(run.id);
        clearRunCaches(run.id);
        stateSets.diffOpen.delete(run.id);
        bridge?.showToast?.(`Discarded worktree for ${run.node_key || run.id}.`);
        announce(rootEl, `Discarded worktree ${run.node_key || run.id}`);
      } catch (err) {
        bridge?.showToast?.(err?.message || "Failed to discard worktree.", true);
      } finally {
        stateSets.inFlightByRun.delete(run.id);
        refresh();
      }
    },
  };

  function pickDefaultNodeId(groupRuns) {
    const running = groupRuns.find((r) => r.status === "running" || r.status === "queued");
    if (running) return running.id;
    const failed = groupRuns.find((r) => r.status === "failed" || r.status === "blocked");
    if (failed) return failed.id;
    return groupRuns[0]?.id || "";
  }

  function update(state) {
    lastState = state;
    const allRuns = Array.isArray(state?.subagents) ? state.subagents : [];
    const allEdges = Array.isArray(state?.agentEdges) ? state.agentEdges : [];
    const nextSessionId = state?.activeSessionId || "";

    if (nextSessionId !== currentSessionId) {
      currentSessionId = nextSessionId;
      caches.diffCache.clear();
      caches.transcriptCache.clear();
      stateSets.diffOpen.clear();
      stateSets.summaryOpen.clear();
      stateSets.attemptsOpen.clear();
      stateSets.transcriptOpen.clear();
      stateSets.conflictsByRun.clear();
      lastSig = "";
      cardHandles = new Map();
    }

    if (!currentSessionId || allRuns.length === 0) {
      detailsEl.hidden = true;
      dagEl.hidden = true;
      selectedCardEl.hidden = true;
      dagEl.replaceChildren();
      selectedCardEl.replaceChildren();
      listEl.replaceChildren();
      cardHandles = new Map();
      lastSig = "";
      return;
    }

    const badge = formatSubagentBadge(allRuns);
    badgeEl.textContent = badge.text;
    badgeEl.classList.toggle("is-error", badge.tone === "error");
    badgeEl.classList.toggle("is-ok", badge.tone === "ok");

    const groups = [];
    const seenGroups = new Set();
    for (const r of allRuns) {
      const gid = r.group_id || "default";
      if (!seenGroups.has(gid)) {
        seenGroups.add(gid);
        groups.push(gid);
      }
    }
    const activeGroupId = groups.includes(groupBySession.get(currentSessionId))
      ? groupBySession.get(currentSessionId)
      : groups[groups.length - 1];
    groupBySession.set(currentSessionId, activeGroupId);

    const groupRuns = allRuns.filter((r) => (r.group_id || "default") === activeGroupId);
    const groupIds = new Set(groupRuns.map((r) => r.id));
    const groupEdges = allEdges.filter((e) => groupIds.has(e.from_run_id) && groupIds.has(e.to_run_id));
    const hasGraph = groupEdges.length > 0;

    const isGraphOnlySession = (state?.messages?.length || 0) === 0 && allRuns.length > 0;
    const defaultView = hasGraph || isGraphOnlySession ? "graph" : "list";
    const viewMode = hasGraph ? (viewBySession.get(currentSessionId) || defaultView) : "list";
    const isGraph = viewMode === "graph";

    let selectedId = selectedBySession.get(currentSessionId) || "";
    if (!groupIds.has(selectedId)) {
      selectedId = pickDefaultNodeId(groupRuns);
      selectedBySession.set(currentSessionId, selectedId);
    }

    const hasAttention = allRuns.some((r) => r.status === "running" || r.status === "queued" || r.status === "failed" || r.status === "blocked");
    const shouldOpen = openBySession.has(currentSessionId)
      ? openBySession.get(currentSessionId)
      : (hasAttention || isGraphOnlySession);
    if (detailsEl.open !== shouldOpen) {
      programmatic = true;
      detailsEl.open = shouldOpen;
      chevEl.textContent = shouldOpen ? "▾" : "▸";
      programmatic = false;
    }
    detailsEl.hidden = false;

    const sessStatus = state?.activeSession?.status || "idle";
    const parentBusy = sessStatus === "running" || sessStatus === "awaiting_approval";
    const inFlightKey = Array.from(stateSets.inFlightByRun.entries()).map(([k, v]) => `${k}=${v}`).join(",");
    const sig = structuralSignature(groupRuns, groupEdges, { groupId: activeGroupId, viewMode, selectedId, parentBusy, inFlightKey });

    if (sig === lastSig) {
      for (const r of groupRuns) {
        const handle = cardHandles.get(r.id);
        if (!handle) continue;
        handle.updateLiveOutput(r.live_output || "");
        handle.updateStep(r.steps_used || 0);
      }
      return;
    }
    lastSig = sig;

    toggleGroupEl.hidden = !hasGraph;
    listToggleBtn.classList.toggle("is-active", !isGraph);
    listToggleBtn.setAttribute("aria-pressed", String(!isGraph));
    graphToggleBtn.classList.toggle("is-active", isGraph);
    graphToggleBtn.setAttribute("aria-pressed", String(isGraph));

    if (groups.length > 1) {
      replaceContent(batchChipsEl, groups.map((gid, idx) => h("button", {
        type: "button",
        className: `agent-subagent-batch-chip${gid === activeGroupId ? " is-active" : ""}`,
        "aria-pressed": String(gid === activeGroupId),
        text: `Batch ${idx + 1}`,
        title: gid,
        on: {
          click: () => {
            groupBySession.set(currentSessionId, gid);
            refresh();
          },
        },
      })));
      batchChipsEl.hidden = false;
    } else {
      batchChipsEl.hidden = true;
      batchChipsEl.replaceChildren();
    }
    toolbarEl.hidden = !hasGraph && groups.length <= 1;

    const byId = new Map(groupRuns.map((r) => [r.id, r]));
    const depsByTarget = new Map();
    for (const e of groupEdges) {
      const src = byId.get(e.from_run_id);
      const label = src?.node_key || String(e.from_run_id || "").slice(0, 8);
      if (!depsByTarget.has(e.to_run_id)) depsByTarget.set(e.to_run_id, []);
      depsByTarget.get(e.to_run_id).push({ fromId: e.from_run_id, label, kind: e.edge_kind || "depends_on" });
    }
    const groupActive = groupRuns.some((r) => r.status === "running" || r.status === "queued");
    const cardCtx = { api, bridge, toolDialogs, depsByTarget, groupActive, parentBusy, byId, stateSets, caches, actions };

    cardHandles = new Map();
    if (isGraph) {
      listEl.hidden = true;
      listEl.replaceChildren();
      replaceContent(dagEl, renderSubagentDag(groupRuns, groupEdges, {
        selectedRunId: selectedId,
        onSelectRun: (run) => {
          selectedBySession.set(currentSessionId, run.id);
          refresh();
        },
      }));
      dagEl.hidden = false;
      const selRun = byId.get(selectedId) || groupRuns[0];
      if (selRun) {
        const handle = createSubagentCard(selRun, cardCtx);
        cardHandles.set(selRun.id, handle);
        replaceContent(selectedCardEl, handle.el);
        selectedCardEl.hidden = false;
      } else {
        selectedCardEl.hidden = true;
        selectedCardEl.replaceChildren();
      }
    } else {
      dagEl.hidden = true;
      selectedCardEl.hidden = true;
      dagEl.replaceChildren();
      selectedCardEl.replaceChildren();
      const els = groupRuns.map((r) => {
        const handle = createSubagentCard(r, cardCtx);
        cardHandles.set(r.id, handle);
        return handle.el;
      });
      replaceContent(listEl, els);
      listEl.hidden = false;
    }
  }

  return { el: detailsEl, update };
}
