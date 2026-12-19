/**
 * Collapsible Session Plan Checklist Panel (#9 update_plan).
 */

import { h, replaceContent } from "../dom.js";

const PLAN_GLYPHS = {
  done: "✓",
  in_progress: "◐",
  pending: "○",
  blocked: "✕",
};

/**
 * Mounts the live session plan panel above the transcript.
 * Approval actions render first (top of the panel) so they are reachable without scrolling;
 * when the session is mid-turn they stay visible with a hint + Stop instead of a bare disabled ⛔.
 * @returns {{ el: HTMLElement, update: (state: Record<string, any>) => void }}
 */
export function createPlanPanel(callbacks = {}) {
  const openBySession = new Map();
  let currentSessionId = "";
  let programmaticToggle = false;

  const titleEl = h("span", { className: "agent-plan-title", text: "Plan" });
  const activePreviewEl = h("span", { className: "agent-plan-active-preview" });
  const countEl = h("span", { className: "agent-plan-count mono", text: "0/0" });
  const fillEl = h("div", { className: "agent-plan-fill" });
  const barEl = h(
    "div",
    {
      className: "agent-plan-progress",
      role: "progressbar",
      "aria-valuemin": "0",
      "aria-valuemax": "100",
      "aria-valuenow": "0",
    },
    fillEl
  );
  const chevEl = h("span", { className: "agent-pill-chev", "aria-hidden": "true", text: "▸" });

  const summaryEl = h(
    "summary",
    {
      className: "agent-plan-summary",
      title: "Click to expand or collapse the plan checklist",
      role: "button",
      "aria-expanded": "false",
    },
    h("span", { className: "agent-plan-summary-left" }, titleEl, activePreviewEl),
    h("span", { className: "agent-plan-summary-right" }, countEl, barEl, chevEl)
  );

  const listEl = h("ol", { className: "agent-plan-list" });
  const approveExecBtn = h("button", {
    type: "button", className: "btn btn-primary btn-sm", text: "Approve & Execute",
    title: "Approve the plan, exit read-only Plan mode, and start execution",
    on: { click: () => callbacks.onApproveExecute?.() },
  });
  const approveGoalBtn = h("button", {
    type: "button", className: "btn btn-sm", text: "Approve & Run /goal",
    title: "Approve the plan and send it as a goal for autonomous execution",
    on: { click: () => callbacks.onApproveGoal?.() },
  });
  const exitPlanBtn = h("button", {
    type: "button", className: "btn btn-sm", text: "Exit Plan",
    title: "Leave Plan mode without executing",
    on: { click: () => callbacks.onExitPlan?.() },
  });
  const hintEl = h("span", { className: "agent-plan-hint", role: "status" });
  const actionsEl = h(
    "div", { className: "agent-plan-actions" },
    h("div", { className: "agent-plan-actions-btns" }, approveExecBtn, approveGoalBtn, exitPlanBtn),
    hintEl
  );
  const detailsEl = h(
    "details",
    {
      className: "agent-plan-panel",
      hidden: true,
      on: {
        toggle: () => {
          chevEl.textContent = detailsEl.open ? "▾" : "▸";
          summaryEl.setAttribute("aria-expanded", String(detailsEl.open));
          if (!programmaticToggle && currentSessionId) {
            openBySession.set(currentSessionId, Boolean(detailsEl.open));
          }
        },
      },
    },
    summaryEl,
    actionsEl,
    listEl
  );

  function update(state) {
    const plan = state?.plan;
    const items = Array.isArray(plan?.items) ? plan.items : [];
    const sessId = state?.activeSessionId || plan?.session_id || "";
    currentSessionId = sessId;

    if (!sessId || items.length === 0) {
      detailsEl.hidden = true;
      actionsEl.hidden = true;
      listEl.replaceChildren();
      return;
    }

    const sess = state?.activeSession;
    const isPlanMode = Boolean(sess?.params?.plan_mode);
    const busy = sess?.status === "running" || sess?.status === "awaiting_approval";
    actionsEl.hidden = !isPlanMode;
    approveExecBtn.disabled = busy;
    approveGoalBtn.disabled = busy;
    exitPlanBtn.disabled = busy;
    if (isPlanMode) {
      hintEl.textContent = busy
        ? "Plan approval unlocks when the current turn finishes or is Stopped."
        : "Approve to execute the plan, send it as a /goal, or exit Plan mode.";
    }

    let doneCount = 0;
    let activeTitle = "";
    for (const item of items) {
      if (item.status === "done") doneCount++;
      else if (item.status === "in_progress" && !activeTitle) activeTitle = item.title || "";
    }
    const pct = Math.round((doneCount / items.length) * 100);

    titleEl.textContent = plan.title || "Session Plan";
    countEl.textContent = `${doneCount}/${items.length}`;
    fillEl.style.inlineSize = `${pct}%`;
    barEl.setAttribute("aria-valuenow", String(pct));
    activePreviewEl.textContent = activeTitle ? `· ${activeTitle}` : "";
    activePreviewEl.hidden = detailsEl.open || !activeTitle;

    const shouldOpen = openBySession.has(sessId) ? openBySession.get(sessId) : doneCount < items.length;
    if (detailsEl.open !== shouldOpen) {
      programmaticToggle = true;
      detailsEl.open = shouldOpen;
      chevEl.textContent = shouldOpen ? "▾" : "▸";
      programmaticToggle = false;
    }
    summaryEl.setAttribute("aria-expanded", String(detailsEl.open));
    detailsEl.hidden = false;

    replaceContent(
      listEl,
      items.map((item) => {
        const st = item.status || "pending";
        return h(
          "li",
          { className: `agent-plan-item is-${st}` },
          h("span", { className: "agent-plan-glyph", "aria-hidden": "true", text: PLAN_GLYPHS[st] || "○" }),
          h("span", { className: "agent-plan-item-title", text: item.title || "" }),
          item.note ? h("span", { className: "agent-plan-note", text: item.note, title: item.note }) : null
        );
      })
    );
  }

  return { el: detailsEl, update };
}
