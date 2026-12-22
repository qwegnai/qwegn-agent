/**
 * Coordinates top-of-transcript session status panels (Plan, Subagents, Background Processes).
 */

import { h } from "../dom.js";
import { announce } from "../platform.js";
import { executePlanPanelAction } from "./composer-actions.js";
import { createPlanPanel } from "./plan-panel.js";
import { createProcessPanel } from "./process-panel.js";
import { createSubagentPanel } from "./subagent-panel.js";

/**
 * Constructs and coordinates the Plan, Subagent, Background Process, and Automation banners.
 * @param {{ store: Record<string, any>, api: Record<string, any>, bridge: Record<string, any>, rootEl: HTMLElement, onOpenAutomations?: (id: string) => void }} ctx
 */
export function createSessionPanels({ store, api, bridge, rootEl, onOpenAutomations }) {
  const autoBannerText = h("span", { text: "Automation Run" });
  const autoBannerEl = h(
    "div",
    { id: "agent-auto-session-banner", className: "agent-auto-banner", hidden: true },
    autoBannerText,
    h("button", {
      type: "button",
      className: "btn btn-sm",
      text: "Back to Automation",
      on: { click: () => onOpenAutomations?.("") },
    })
  );

  const runPlanAction = (action) => executePlanPanelAction({ action, store, api, bridge, rootEl });
  const planPanel = createPlanPanel({
    onApproveExecute: () => runPlanAction("execute"),
    onApproveGoal: () => runPlanAction("goal"),
    onExitPlan: () => runPlanAction("exit"),
    onStop: async () => {
      const sess = store.getState().activeSession;
      if (!sess) return;
      try {
        await api.stopSession(sess.id);
        announce(rootEl, "Turn stopped; plan approval is now available", "assertive");
      } catch (err) {
        bridge?.showToast?.(err?.message || "Failed to stop the turn.", true);
      }
    },
  });
  const subagentPanel = createSubagentPanel({ api, bridge, rootEl });
  const processPanel = createProcessPanel({ api, bridge, rootEl });

  function updateAutoBanner(state) {
    const sess = state.activeSession;
    const isAuto = sess?.origin === "automation";
    autoBannerEl.hidden = !isAuto;
    if (!isAuto) return;
    const isDryRun = String(sess.title || "").startsWith("[Dry-Run]");
    autoBannerText.textContent = isDryRun
      ? "Dry-Run Session · Approve actions to harvest automation grants."
      : "Automation Run · Unattended sandbox execution history.";
  }

  return {
    elements: [autoBannerEl, planPanel.el, subagentPanel.el, processPanel.el],
    update(state, reason) {
      const full = reason === "init" || reason === "hydrate" || reason === "session";
      if (full || reason === "automations") updateAutoBanner(state);
      if (full || reason === "plan") planPanel.update(state);
      if (full || reason === "subagent") subagentPanel.update(state);
      if (full || reason === "process") processPanel.update(state);
    },
  };
}
