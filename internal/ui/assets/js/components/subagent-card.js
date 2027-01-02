/**
 * Single subagent / graph-node card renderer with plain-English labels,
 * unified diff reuse, blob viewer handoff, inline confirms, and live patching.
 */

import { h, replaceContent } from "../dom.js";
import { buildUnifiedDiffEl } from "./artifacts/diff-view.js";

const STATUS_GLYPHS = {
  queued: "○",
  running: "◐",
  succeeded: "✓",
  failed: "✕",
  cancelled: "■",
  blocked: "⊘",
};

export const ROLE_LABELS = {
  code: "Shell Step",
  coder: "Coder",
  verifier: "Verifier",
  challenger: "Challenger",
  research: "Research",
};

const ROLE_HINTS = {
  code: "Deterministic sandbox shell command (0 LLM tokens).",
  coder: "Isolated editing subagent with build/test tools.",
  verifier: "Read-only audit checking diffs, callers, and requirements.",
  challenger: "Read-only falsification checking assumptions and simpler alternatives.",
  research: "Read-only exploration returning path:line citations.",
};

export const FAILURE_LABELS = {
  blocked_env: "Environment error",
  blocked_policy: "Blocked by policy",
  failed_verification: "Checks failed",
  budget_exhausted: "Budget limit reached",
};

const FAILURE_HINTS = {
  blocked_env: "Command timed out, missing binary/worktree, or sandbox profile failed.",
  blocked_policy: "Command requires approval or is disallowed in sandbox mode.",
  failed_verification: "Command exited non-zero or verifier reported failed checks.",
  budget_exhausted: "Max retries, graph node cap, or token budget reached.",
};

export function formatSubagentBadge(runs) {
  let running = 0;
  let failed = 0;
  let blocked = 0;
  let succeeded = 0;
  for (const r of runs) {
    const st = r.status || "queued";
    if (st === "running" || st === "queued") running++;
    else if (st === "failed") failed++;
    else if (st === "blocked") blocked++;
    else if (st === "succeeded") succeeded++;
  }
  if (running > 0) return { text: `${running} active · ${runs.length} total`, tone: "running" };
  const bad = failed + blocked;
  if (bad > 0) {
    const parts = [];
    if (failed > 0) parts.push(`${failed} failed`);
    if (blocked > 0) parts.push(`${blocked} blocked`);
    if (succeeded > 0) parts.push(`${succeeded} succeeded`);
    return { text: parts.join(" · "), tone: "error" };
  }
  if (succeeded === runs.length) return { text: `${runs.length} succeeded`, tone: "ok" };
  return { text: `${runs.length} runs`, tone: "muted" };
}

export function canRetryNode(run, byId, depsByTarget) {
  const st = run?.status || "queued";
  if (st !== "failed" && st !== "cancelled" && st !== "blocked") return false;
  const deps = depsByTarget.get(run.id) || [];
  for (const dep of deps) {
    if (dep.kind === "on_fail") continue;
    const up = byId.get(dep.fromId);
    if (up && up.status !== "succeeded") return false;
  }
  return true;
}

function renderDiffBlock(d, nodeKey, containerEl) {
  if (!d) return;
  const counts = `+${d.created?.length || 0} ~${d.modified?.length || 0} -${d.deleted?.length || 0}`;
  const content = d.diff_unified
    ? buildUnifiedDiffEl(d.diff_unified, nodeKey || "worktree")
    : h("pre", { className: "mono", text: "(no diff content)" });
  replaceContent(containerEl, [
    h("div", { className: "agent-subagent-diff-head mono", text: `Worktree changes (${counts})` }),
    content,
  ]);
}

function formatTranscriptPart(p) {
  if (!p) return "";
  if (p.kind === "text" && p.text_body) return p.text_body;
  if (p.kind === "tool_call") {
    const name = p.payload?.name || p.payload?.function?.name || p.payload?.tool_name || "";
    return name ? `[tool_call: ${name}]` : "[tool_call]";
  }
  if (p.kind === "tool_result") {
    const name = p.payload?.tool_name || "";
    return name ? `[tool_result: ${name}]` : "[tool_result]";
  }
  return `[${p.kind || "message"}]`;
}

function renderTranscriptItems(msgs, bodyEl) {
  if (!msgs.length) {
    replaceContent(bodyEl, [h("div", { className: "mono", text: "(empty transcript)" })]);
    return;
  }
  replaceContent(
    bodyEl,
    msgs.map((m) => {
      const parts = Array.isArray(m.parts) ? m.parts : [];
      const textParts = parts.filter((p) => p.kind === "text" && p.text_body).map((p) => p.text_body);
      const body = textParts.join("\n").trim() || parts.map(formatTranscriptPart).filter(Boolean).join(" ") || "[message]";
      return h(
        "div",
        { className: "agent-subagent-turn" },
        h("span", { className: "agent-subagent-turn-role mono", text: String(m.role || "") }),
        h("span", { className: "agent-subagent-turn-text", text: body })
      );
    })
  );
}

function pinNearBottom(el) {
  return el.scrollHeight - el.scrollTop - el.clientHeight < 28;
}

/**
 * Creates a subagent/node card with lightweight in-place update hooks.
 */
export function createSubagentCard(r, ctx) {
  const { api, bridge, toolDialogs, depsByTarget, groupActive, parentBusy, byId, stateSets, caches, actions } = ctx;
  const st = r.status || "queued";
  const role = r.role || "research";
  const deps = depsByTarget.get(r.id) || [];
  const canStop = st === "running" || st === "queued";
  const busyAction = stateSets.inFlightByRun.get(r.id) || "";
  const cacheKey = `${r.id}:${r.attempt || 1}:${st}`;

  const failLabel = FAILURE_LABELS[r.failure_class] || r.failure_class;
  const metaChildren = [
    h("span", { className: "agent-subagent-glyph", "aria-hidden": "true", text: STATUS_GLYPHS[st] || "○" }),
    h("span", { className: "agent-subagent-key mono", text: r.node_key || String(r.id).slice(0, 8) }),
    h("span", { className: `agent-subagent-role is-${role}`, title: ROLE_HINTS[role] || "", text: ROLE_LABELS[role] || role }),
    r.workspace_mode === "worktree"
      ? h("span", { className: "agent-subagent-wt mono", title: "Isolated copy — changes aren't applied to your workspace until you click Merge", text: "worktree" })
      : null,
    (r.max_attempts || 1) > 1
      ? h("span", { className: "agent-subagent-attempt mono", title: "Current attempt / maximum attempts", text: `${r.attempt || 1}/${r.max_attempts}` })
      : null,
    h("span", { className: "mono", text: st }),
    r.failure_class
      ? h("span", { className: "agent-subagent-fclass", title: FAILURE_HINTS[r.failure_class] || r.failure_class, text: failLabel })
      : null,
  ];
  for (const dep of deps) {
    const isFail = dep.kind === "on_fail";
    metaChildren.push(
      h("span", {
        className: isFail ? "agent-subagent-dep is-on-fail" : "agent-subagent-dep",
        title: isFail ? `Retries ${dep.label} if checks fail` : `Runs after ${dep.label} succeeds`,
        text: isFail ? `Retries on fail: ${dep.label}` : `After: ${dep.label}`,
      })
    );
  }

  const diffBox = h("div", { className: "agent-subagent-diff", hidden: !stateSets.diffOpen.has(r.id) });
  if (stateSets.diffOpen.has(r.id) && caches.diffCache.has(cacheKey)) {
    renderDiffBlock(caches.diffCache.get(cacheKey), r.node_key, diffBox);
  }

  const confirmBox = h("div", { className: "agent-subagent-inline-confirm", hidden: true });
  function hideConfirm() {
    confirmBox.hidden = true;
    confirmBox.replaceChildren();
  }
  function showConfirm(message, confirmLabel, danger, onConfirm) {
    replaceContent(confirmBox, [
      h("span", { className: "agent-subagent-confirm-text", text: message }),
      h(
        "div",
        { className: "agent-row-actions" },
        h("button", { type: "button", className: "btn btn-sm", text: "Cancel", on: { click: hideConfirm } }),
        h("button", {
          type: "button",
          className: danger ? "btn btn-danger btn-sm" : "btn btn-primary btn-sm",
          text: confirmLabel,
          on: { click: () => { hideConfirm(); onConfirm(); } },
        })
      ),
    ]);
    confirmBox.hidden = false;
  }

  const stepsStatEl = role === "code" ? null : h("span", { text: `${r.steps_used || 0} steps` });
  const statsChildren = role === "code"
    ? [h("span", { title: "Shell check uses zero model tokens", text: "0 LLM tok" })]
    : [stepsStatEl, h("span", { text: `${(r.tokens_input || 0) + (r.tokens_output || 0)} tok` })];

  if (canStop) {
    const stopBtn = h("button", {
      type: "button",
      className: "btn btn-sm btn-danger",
      text: busyAction === "stop" ? "Stopping…" : "Stop",
      disabled: busyAction === "stop",
      "aria-busy": busyAction === "stop" ? "true" : null,
      on: { click: () => actions.stopRun(r) },
    });
    statsChildren.push(stopBtn);
  } else {
    if (canRetryNode(r, byId, depsByTarget) && api.retrySubagentBranch) {
      const blockedReason = groupActive
        ? "Wait for running nodes in this batch to finish."
        : (parentBusy ? "Wait for the active turn to finish." : "");
      const retryBtn = h("button", {
        type: "button",
        className: "btn btn-sm",
        text: busyAction === "retry" ? "Retrying…" : "Retry Branch",
        disabled: Boolean(blockedReason) || busyAction === "retry",
        "aria-busy": busyAction === "retry" ? "true" : null,
        title: blockedReason || "Re-run this node and its downstream steps (uses additional tokens).",
        on: {
          click: () => {
            showConfirm(
              `Re-run "${r.node_key || r.id}" and downstream dependents? Passing siblings stay intact; uses additional tokens.`,
              "Retry Branch",
              false,
              () => actions.retryBranchRun(r)
            );
          },
        },
      });
      statsChildren.push(retryBtn);
    }
    if (r.has_worktree && api.mergeSubagent) {
      const conflicts = stateSets.conflictsByRun.get(r.id);
      const hasConflict = Array.isArray(conflicts) && conflicts.length > 0;
      const diffBtn = h("button", {
        type: "button",
        className: "btn btn-sm",
        text: "Diff",
        "aria-expanded": String(stateSets.diffOpen.has(r.id)),
        on: {
          click: async (ev) => {
            const btn = ev.currentTarget;
            if (stateSets.diffOpen.has(r.id)) {
              stateSets.diffOpen.delete(r.id);
              diffBox.hidden = true;
              btn.setAttribute("aria-expanded", "false");
              return;
            }
            stateSets.diffOpen.add(r.id);
            btn.setAttribute("aria-expanded", "true");
            if (!caches.diffCache.has(cacheKey)) {
              btn.disabled = true;
              try {
                caches.diffCache.set(cacheKey, await api.getSubagentDiff(r.id));
              } catch (err) {
                stateSets.diffOpen.delete(r.id);
                btn.setAttribute("aria-expanded", "false");
                bridge?.showToast?.(err?.message || "Failed to load worktree diff.", true);
                return;
              } finally {
                btn.disabled = false;
              }
            }
            renderDiffBlock(caches.diffCache.get(cacheKey), r.node_key, diffBox);
            diffBox.hidden = false;
          },
        },
      });
      const mergeBtn = h("button", {
        type: "button",
        className: "btn btn-sm",
        text: hasConflict ? "Force Merge" : "Merge",
        disabled: Boolean(busyAction),
        on: {
          click: () => {
            if (hasConflict) {
              showConfirm(
                `Overwrite parent workspace conflicts: ${conflicts.join(", ")}?`,
                "Force Merge",
                true,
                () => actions.mergeRun(r, true)
              );
            } else {
              actions.mergeRun(r, false);
            }
          },
        },
      });
      const discardBtn = h("button", {
        type: "button",
        className: "btn btn-sm",
        text: "Discard",
        disabled: Boolean(busyAction),
        on: {
          click: () => {
            showConfirm(
              `Discard isolated worktree changes for "${r.node_key || r.id}"? This cannot be undone.`,
              "Discard Changes",
              true,
              () => actions.discardRun(r)
            );
          },
        },
      });
      statsChildren.push(diffBtn, mergeBtn, discardBtn);
    }
  }

  let liveEl = null;
  if (st === "running") {
    liveEl = h("pre", { className: "agent-subagent-live mono", hidden: !r.live_output, text: r.live_output || "" });
  }

  const attemptsEl = Array.isArray(r.attempts) && r.attempts.length > 0
    ? h(
      "details",
      {
        className: "agent-subagent-out agent-subagent-attempts",
        open: stateSets.attemptsOpen.has(r.id),
        on: { toggle: (ev) => (ev.currentTarget.open ? stateSets.attemptsOpen.add(r.id) : stateSets.attemptsOpen.delete(r.id)) },
      },
      h("summary", { text: `Attempts (${r.attempts.length})` }),
      h(
        "div",
        { className: "agent-subagent-attempt-list" },
        r.attempts.map((a) =>
          h(
            "div",
            { className: "agent-subagent-attempt-row" },
            h(
              "div",
              { className: "agent-subagent-attempt-head mono" },
              h("span", { text: `#${a.attempt || "?"}` }),
              h("span", { text: String(a.status || "") }),
              a.failure_class
                ? h("span", { className: "agent-subagent-fclass", title: FAILURE_HINTS[a.failure_class] || "", text: FAILURE_LABELS[a.failure_class] || a.failure_class })
                : null,
              a.output_blob_id && toolDialogs?.openBlobViewer
                ? h("button", {
                  type: "button",
                  className: "btn btn-sm",
                  text: "View Full Output",
                  on: { click: () => toolDialogs.openBlobViewer({ output_blob_id: a.output_blob_id, tool_name: `${r.node_key || r.role} #${a.attempt}` }) },
                })
                : null
            ),
            a.error_text ? h("div", { className: "agent-subagent-err", text: a.error_text }) : null,
            a.output_summary ? h("pre", { className: "mono", text: a.output_summary }) : null
          )
        )
      )
    )
    : null;

  const outEl = r.output_summary || r.output_blob_id
    ? h(
      "details",
      {
        className: "agent-subagent-out",
        open: stateSets.summaryOpen.has(r.id),
        on: { toggle: (ev) => (ev.currentTarget.open ? stateSets.summaryOpen.add(r.id) : stateSets.summaryOpen.delete(r.id)) },
      },
      h("summary", { text: "Summary" }),
      r.output_summary ? h("pre", { className: "mono", text: r.output_summary }) : null,
      r.output_blob_id && toolDialogs?.openBlobViewer
        ? h("button", {
          type: "button",
          className: "btn btn-sm agent-subagent-blob-btn",
          text: "View Full Output",
          on: { click: () => toolDialogs.openBlobViewer({ output_blob_id: r.output_blob_id, tool_name: r.node_key || r.role }) },
        })
        : null
    )
    : null;

  let txEl = null;
  if (r.child_session_id && api.getSession) {
    const txBody = h("div", { className: "agent-subagent-transcript" });
    const loadTx = async () => {
      if (caches.transcriptCache.has(cacheKey)) {
        renderTranscriptItems(caches.transcriptCache.get(cacheKey), txBody);
        return;
      }
      replaceContent(txBody, [h("div", { className: "mono", text: "Loading transcript…" })]);
      try {
        const snap = await api.getSession(r.child_session_id);
        const msgs = Array.isArray(snap?.messages) ? snap.messages : [];
        caches.transcriptCache.set(cacheKey, msgs);
        renderTranscriptItems(msgs, txBody);
      } catch (err) {
        replaceContent(txBody, [h("div", { className: "agent-subagent-err", text: err?.message || "Failed to load transcript." })]);
      }
    };
    const isTxOpen = stateSets.transcriptOpen.has(r.id);
    if (isTxOpen) void loadTx();
    txEl = h(
      "details",
      {
        className: "agent-subagent-out",
        open: isTxOpen,
        on: {
          toggle: (ev) => {
            if (ev.currentTarget.open) {
              stateSets.transcriptOpen.add(r.id);
              void loadTx();
            } else {
              stateSets.transcriptOpen.delete(r.id);
            }
          },
        },
      },
      h("summary", { text: "Transcript" }),
      txBody
    );
  }

  const errEl = r.error_text ? h("div", { className: "agent-subagent-err", text: r.error_text }) : null;
  const el = h(
    "article",
    { className: `agent-subagent-card is-${st}`, dataset: { subagentId: r.id } },
    h("div", { className: "agent-subagent-card-head" }, h("div", { className: "agent-subagent-meta" }, metaChildren), h("div", { className: "agent-subagent-stats mono" }, statsChildren)),
    h("div", { className: "agent-subagent-goal", text: r.goal || "" }),
    errEl,
    confirmBox,
    liveEl,
    diffBox,
    attemptsEl,
    outEl,
    txEl
  );

  return {
    el,
    updateLiveOutput(text) {
      if (!liveEl) return;
      const shouldStick = pinNearBottom(liveEl);
      liveEl.hidden = !text;
      liveEl.textContent = text || "";
      if (shouldStick && text) liveEl.scrollTop = liveEl.scrollHeight;
    },
    updateStep(step) {
      if (stepsStatEl) stepsStatEl.textContent = `${step || 0} steps`;
    },
  };
}
