/**
 * Collapsible Background Processes Panel (#15 run_shell background + manage_process).
 */

import { h, replaceContent } from "../dom.js";
import { announce } from "../platform.js";

/**
 * Mounts a collapsible panel displaying session-scoped background processes.
 * @param {{ api: Record<string, any>, bridge: Record<string, any>, rootEl: HTMLElement }} ctx
 */
export function createProcessPanel({ api, bridge, rootEl }) {
  const openBySession = new Map();
  const outputOpen = new Set();
  const outputCache = new Map();
  let currentSessionId = "";
  let programmatic = false;

  const badgeEl = h("span", { className: "agent-subagent-badge mono", text: "0 active" });
  const chevEl = h("span", { className: "agent-pill-chev", "aria-hidden": "true", text: "▸" });
  const summaryEl = h(
    "summary",
    { className: "agent-subagent-summary" },
    h("span", { className: "agent-subagent-summary-left" }, h("span", { className: "agent-subagent-heading", text: "Background Processes" }), badgeEl),
    chevEl
  );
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
    listEl
  );

  async function killProc(proc, btn) {
    btn.disabled = true;
    try {
      await api.killProcess(currentSessionId, proc.id);
      announce(rootEl, `Stopped background process ${proc.label || proc.id}`);
    } catch (err) {
      btn.disabled = false;
      bridge?.showToast?.(err?.message || "Failed to stop process.", true);
    }
  }

  async function refreshOutput(proc, outBox, btn) {
    if (outputOpen.has(proc.id)) {
      outputOpen.delete(proc.id);
      outBox.hidden = true;
      return;
    }
    outputOpen.add(proc.id);
    btn.disabled = true;
    try {
      const res = await api.readProcessOutput(currentSessionId, proc.id, 0, 16384);
      outputCache.set(proc.id, res?.output || "(no output yet)");
    } catch (err) {
      outputOpen.delete(proc.id);
      btn.disabled = false;
      bridge?.showToast?.(err?.message || "Failed to read process output.", true);
      return;
    }
    btn.disabled = false;
    renderOutBox(outBox, outputCache.get(proc.id));
    outBox.hidden = false;
  }

  function renderOutBox(outBox, text) {
    replaceContent(outBox, [h("pre", { className: "mono", text: text || "(no output yet)" })]);
  }

  function renderCard(p) {
    const running = Boolean(p.running);
    const glyph = running ? "◐" : p.exit_code === 0 ? "✓" : "■";
    const statusText = running ? `PID ${p.pid}` : `exited (${p.exit_code ?? "?"})`;
    const outBox = h("div", { className: "agent-subagent-diff", hidden: !outputOpen.has(p.id) });
    if (outputOpen.has(p.id) && outputCache.has(p.id)) {
      renderOutBox(outBox, outputCache.get(p.id));
    }

    const actions = [
      h("span", { text: statusText }),
      h("button", {
        type: "button",
        className: "btn btn-sm",
        text: "Output",
        on: { click: (ev) => refreshOutput(p, outBox, ev.currentTarget) },
      }),
    ];
    if (running) {
      actions.push(
        h("button", {
          type: "button",
          className: "btn btn-sm btn-danger",
          text: "Kill",
          on: { click: (ev) => killProc(p, ev.currentTarget) },
        })
      );
    }

    return h(
      "article",
      { className: `agent-subagent-card ${running ? "is-running" : "is-cancelled"}`, dataset: { processId: p.id } },
      h(
        "div",
        { className: "agent-subagent-card-head" },
        h(
          "div",
          { className: "agent-subagent-meta" },
          h("span", { className: "agent-subagent-glyph", "aria-hidden": "true", text: glyph }),
          h("span", { className: "agent-subagent-key mono", text: p.label || p.id }),
          h("span", { className: "mono", text: running ? "running" : "stopped" })
        ),
        h("div", { className: "agent-subagent-stats mono" }, actions)
      ),
      h("div", { className: "agent-subagent-goal mono", text: p.command || "" }),
      outBox
    );
  }

  function update(state) {
    const procs = Array.isArray(state?.processes) ? state.processes : [];
    currentSessionId = state?.activeSessionId || "";
    if (!currentSessionId || procs.length === 0) {
      detailsEl.hidden = true;
      listEl.replaceChildren();
      return;
    }

    let runningCount = 0;
    for (const p of procs) {
      if (p.running) runningCount++;
    }
    badgeEl.textContent = runningCount > 0 ? `${runningCount} running · ${procs.length} total` : `${procs.length} exited`;

    const shouldOpen = openBySession.has(currentSessionId) ? openBySession.get(currentSessionId) : runningCount > 0;
    if (detailsEl.open !== shouldOpen) {
      programmatic = true;
      detailsEl.open = shouldOpen;
      chevEl.textContent = shouldOpen ? "▾" : "▸";
      programmatic = false;
    }
    detailsEl.hidden = false;
    replaceContent(listEl, procs.map(renderCard));
  }

  return { el: detailsEl, update };
}
