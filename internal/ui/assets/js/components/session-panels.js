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
export function createSessionPanels({ store, api, bridge, rootEl, toolDialogs, onOpenAutomations }) {
  let lastAutoId = "";
  const autoBannerText = h("span", { text: "Automation Run" });
  const autoBannerEl = h(
    "div",
    { id: "agent-auto-session-banner", className: "agent-auto-banner", hidden: true },
    autoBannerText,
    h("button", {
      type: "button",
      className: "btn btn-sm",
      text: "Back to Automation",
      on: { click: () => onOpenAutomations?.(lastAutoId) },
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
  const subagentPanel = createSubagentPanel({ api, bridge, rootEl, toolDialogs });
  const processPanel = createProcessPanel({ api, bridge, rootEl });

  function updateAutoBanner(state) {
    const sess = state.activeSession;
    const isAuto = sess?.origin === "automation";
    autoBannerEl.hidden = !isAuto;
    if (!isAuto) return;
    const isDryRun = String(sess.title || "").startsWith("[Dry-Run]");
    const cleanTitle = String(sess.title || "").replace(/^\[Dry-Run\]\s*/i, "").trim().toLowerCase();
    let matched = null;
    if (state.automationsById instanceof Map) {
      for (const a of state.automationsById.values()) {
        if (cleanTitle && String(a.name || "").toLowerCase().startsWith(cleanTitle.slice(0, 20))) {
          matched = a;
          lastAutoId = a.id;
          break;
        }
      }
    }
    const isGraph = Boolean(matched?.graph_spec_json) || ((state.agentEdges?.length || 0) > 0 && (state.messages?.length || 0) === 0);
    if (isDryRun && isGraph) {
      autoBannerText.textContent = "Graph Test Run: executing unattended inside the Seatbelt sandbox.";
    } else if (isDryRun) {
      autoBannerText.textContent = "Test Run Session: approve actions to record automation permissions.";
    } else {
      autoBannerText.textContent = isGraph
        ? "Automation Graph Run: unattended Seatbelt execution history."
        : "Automation Run: unattended sandbox execution history.";
    }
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
