/**
 * Collapsible Subagent & DAG Execution Panel (#11 delegate_task).
 */

import { h, replaceContent } from "../dom.js";
import { announce } from "../platform.js";

const STATUS_GLYPHS = {
  queued: "○",
  running: "◐",
  succeeded: "✓",
  failed: "✕",
  cancelled: "■",
  blocked: "⊘",
};

/**
 * Mounts the collapsible subagent tree & DAG dependency panel above the transcript.
 * @param {{ api: Record<string, any>, bridge: Record<string, any>, rootEl: HTMLElement }} ctx
 */
export function createSubagentPanel({ api, bridge, rootEl }) {
  const openBySession = new Map();
  const diffCache = new Map();
  const diffOpen = new Set();
  const transcriptCache = new Map();
  const forceConflictIds = new Set();
  let currentSessionId = "";
  let programmatic = false;

  const badgeEl = h("span", { className: "agent-subagent-badge mono", text: "0 subagents" });
  const chevEl = h("span", { className: "agent-pill-chev", "aria-hidden": "true", text: "▸" });

  const summaryEl = h(
    "summary",
    { className: "agent-subagent-summary" },
    h("span", { className: "agent-subagent-summary-left" }, h("span", { className: "agent-subagent-heading", text: "Subagents" }), badgeEl),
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

  async function stopRun(run, btn) {
    btn.setAttribute("aria-disabled", "true");
    btn.disabled = true;
    try {
      await api.stopSubagent(run.id);
      announce(rootEl, `Stopped subagent ${run.node_key || run.id}`);
    } catch (err) {
      btn.removeAttribute("aria-disabled");
      btn.disabled = false;
      bridge?.showToast?.(err?.message || "Failed to stop subagent.", true);
    }
  }

  async function mergeRun(run, btn, force) {
    btn.disabled = true;
    try {
      const res = await api.mergeSubagent(run.id, force);
      forceConflictIds.delete(run.id);
      diffCache.delete(run.id);
      diffOpen.delete(run.id);
      const m = res?.merged || {};
      const total = (m.created?.length || 0) + (m.modified?.length || 0) + (m.deleted?.length || 0);
      bridge?.showToast?.(`Merged ${total} file(s) from ${run.node_key || run.id}.`);
      announce(rootEl, `Merged worktree from ${run.node_key || run.id}`);
    } catch (err) {
      btn.disabled = false;
      if (err?.code === "WORKTREE_CONFLICT") {
        forceConflictIds.add(run.id);
        const files = Array.isArray(err?.details?.conflicts) ? err.details.conflicts.join(", ") : "";
        bridge?.showToast?.(`Conflict on ${files || "parent files"}. Click Force Merge to overwrite.`, true);
        btn.textContent = "Force Merge";
      } else {
        bridge?.showToast?.(err?.message || "Failed to merge worktree.", true);
      }
    }
  }

  async function discardRun(run, btn) {
    btn.disabled = true;
    try {
      await api.discardSubagent(run.id);
      forceConflictIds.delete(run.id);
      diffCache.delete(run.id);
      diffOpen.delete(run.id);
      bridge?.showToast?.(`Discarded worktree for ${run.node_key || run.id}.`);
      announce(rootEl, `Discarded worktree ${run.node_key || run.id}`);
    } catch (err) {
      btn.disabled = false;
      bridge?.showToast?.(err?.message || "Failed to discard worktree.", true);
    }
  }

  async function toggleDiff(run, containerEl, btn) {
    if (diffOpen.has(run.id)) {
      diffOpen.delete(run.id);
      containerEl.hidden = true;
      return;
    }
    diffOpen.add(run.id);
    if (!diffCache.has(run.id)) {
      btn.disabled = true;
      try {
        const res = await api.getSubagentDiff(run.id);
        diffCache.set(run.id, res);
      } catch (err) {
        diffOpen.delete(run.id);
        btn.disabled = false;
        bridge?.showToast?.(err?.message || "Failed to load worktree diff.", true);
        return;
      }
      btn.disabled = false;
    }
    renderDiffBlock(diffCache.get(run.id), containerEl);
    containerEl.hidden = false;
  }

  function renderDiffBlock(d, containerEl) {
    if (!d) return;
    const counts = `+${d.created?.length || 0} ~${d.modified?.length || 0} -${d.deleted?.length || 0}`;
    const body = d.diff_unified || "(no diff content)";
    replaceContent(containerEl, [
      h("div", { className: "agent-subagent-diff-head mono", text: `Worktree changes (${counts})` }),
      h("pre", { className: "mono", text: body }),
    ]);
  }

  async function loadTranscript(run, bodyEl) {
    if (transcriptCache.has(run.id)) {
      renderTranscriptItems(transcriptCache.get(run.id), bodyEl);
      return;
    }
    replaceContent(bodyEl, [h("div", { className: "mono", text: "Loading transcript…" })]);
    try {
      const snap = await api.getSession(run.child_session_id);
      const msgs = Array.isArray(snap?.messages) ? snap.messages : [];
      transcriptCache.set(run.id, msgs);
      renderTranscriptItems(msgs, bodyEl);
    } catch (err) {
      replaceContent(bodyEl, [h("div", { className: "agent-subagent-err", text: err?.message || "Failed to load transcript." })]);
    }
  }

  function renderTranscriptItems(msgs, bodyEl) {
    if (!msgs.length) {
      replaceContent(bodyEl, [h("div", { className: "mono", text: "(empty transcript)" })]);
      return;
    }
    replaceContent(
      bodyEl,
      msgs.map((m) => {
        const texts = (Array.isArray(m.parts) ? m.parts : [])
          .filter((p) => p.kind === "text" && p.text_body)
          .map((p) => p.text_body);
        const body = texts.join("\n").trim() || `[${m.parts?.[0]?.kind || "message"}]`;
        return h(
          "div",
          { className: "agent-subagent-turn" },
          h("span", { className: "agent-subagent-turn-role mono", text: String(m.role || "") }),
          h("span", { className: "agent-subagent-turn-text", text: body })
        );
      })
    );
  }

  function renderCard(r, depsByTarget) {
    const st = r.status || "queued";
    const role = r.role || "research";
    const deps = depsByTarget.get(r.id) || [];
    const canStop = st === "running" || st === "queued";

    const metaChildren = [
      h("span", { className: "agent-subagent-glyph", "aria-hidden": "true", text: STATUS_GLYPHS[st] || "○" }),
      h("span", { className: "agent-subagent-key mono", text: r.node_key || String(r.id).slice(0, 8) }),
      h("span", { className: `agent-subagent-role is-${role}`, text: role }),
      r.workspace_mode === "worktree" ? h("span", { className: "agent-subagent-wt mono", text: "worktree" }) : null,
      (r.max_attempts || 1) > 1 ? h("span", { className: "agent-subagent-attempt mono", text: `${r.attempt || 1}/${r.max_attempts}` }) : null,
      h("span", { className: "mono", text: st }),
      r.failure_class ? h("span", { className: "agent-subagent-fclass mono", text: r.failure_class }) : null,
    ];
    for (const dep of deps) {
      const arrow = dep.kind === "on_fail" ? "↻" : "←";
      const cls = dep.kind === "on_fail" ? "agent-subagent-dep is-on-fail mono" : "agent-subagent-dep mono";
      metaChildren.push(h("span", { className: cls, text: `${arrow} ${dep.label}` }));
    }

    const diffBox = h("div", { className: "agent-subagent-diff", hidden: !diffOpen.has(r.id) });
    if (diffOpen.has(r.id) && diffCache.has(r.id)) {
      renderDiffBlock(diffCache.get(r.id), diffBox);
    }

    const statsChildren = role === "code" ? [] : [
      h("span", { text: `${r.steps_used || 0} steps` }),
      h("span", { text: `${(r.tokens_input || 0) + (r.tokens_output || 0)} tok` }),
    ];
    if (canStop) {
      statsChildren.push(
        h("button", {
          type: "button",
          className: "btn btn-sm btn-danger",
          text: "Stop",
          on: { click: (ev) => stopRun(r, ev.currentTarget) },
        })
      );
    } else if (r.has_worktree && api.mergeSubagent) {
      const needForce = forceConflictIds.has(r.id);
      statsChildren.push(
        h("button", {
          type: "button",
          className: "btn btn-sm",
          text: "Diff",
          on: { click: (ev) => toggleDiff(r, diffBox, ev.currentTarget) },
        }),
        h("button", {
          type: "button",
          className: "btn btn-sm",
          text: needForce ? "Force Merge" : "Merge",
          on: { click: (ev) => mergeRun(r, ev.currentTarget, forceConflictIds.has(r.id)) },
        }),
        h("button", {
          type: "button",
          className: "btn btn-sm",
          text: "Discard",
          on: { click: (ev) => discardRun(r, ev.currentTarget) },
        })
      );
    }

    const outEl = r.output_summary
      ? h("details", { className: "agent-subagent-out" }, h("summary", { text: "Summary" }), h("pre", { className: "mono", text: r.output_summary }))
      : null;

    let txEl = null;
    if (r.child_session_id && api.getSession) {
      const txBody = h("div", { className: "agent-subagent-transcript" });
      txEl = h(
        "details",
        {
          className: "agent-subagent-out",
          on: {
            toggle: (ev) => {
              if (ev.currentTarget.open) loadTranscript(r, txBody);
            },
          },
        },
        h("summary", { text: "Transcript" }),
        txBody
      );
    }

    const errEl = r.error_text ? h("div", { className: "agent-subagent-err", text: r.error_text }) : null;

    return h(
      "article",
      { className: `agent-subagent-card is-${st}`, dataset: { subagentId: r.id } },
      h("div", { className: "agent-subagent-card-head" }, h("div", { className: "agent-subagent-meta" }, metaChildren), h("div", { className: "agent-subagent-stats mono" }, statsChildren)),
      h("div", { className: "agent-subagent-goal", text: r.goal || "" }),
      errEl,
      diffBox,
      outEl,
      txEl
    );
  }

  function update(state) {
    const runs = Array.isArray(state?.subagents) ? state.subagents : [];
    const edges = Array.isArray(state?.agentEdges) ? state.agentEdges : [];
    currentSessionId = state?.activeSessionId || "";

    if (!currentSessionId || runs.length === 0) {
      detailsEl.hidden = true;
      listEl.replaceChildren();
      return;
    }

    const byId = new Map(runs.map((r) => [r.id, r]));
    const depsByTarget = new Map();
    for (const e of edges) {
      const src = byId.get(e.from_run_id);
      const label = src?.node_key || String(e.from_run_id || "").slice(0, 8);
      if (!depsByTarget.has(e.to_run_id)) depsByTarget.set(e.to_run_id, []);
      depsByTarget.get(e.to_run_id).push({ label, kind: e.edge_kind || "depends_on" });
    }

    let runningCount = 0;
    for (const r of runs) {
      if (r.status === "running" || r.status === "queued") runningCount++;
    }
    badgeEl.textContent = runningCount > 0 ? `${runningCount} active, ${runs.length} total` : `${runs.length} completed`;

    const shouldOpen = openBySession.has(currentSessionId) ? openBySession.get(currentSessionId) : runningCount > 0;
    if (detailsEl.open !== shouldOpen) {
      programmatic = true;
      detailsEl.open = shouldOpen;
      chevEl.textContent = shouldOpen ? "▾" : "▸";
      programmatic = false;
    }
    detailsEl.hidden = false;

    replaceContent(listEl, runs.map((r) => renderCard(r, depsByTarget)));
  }

  return { el: detailsEl, update };
}
