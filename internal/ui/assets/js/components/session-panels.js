/**
 * Coordinates top-of-transcript session status panels (Plan, Subagents, Background Processes).
 */

import { executePlanPanelAction } from "./composer-actions.js";
import { createPlanPanel } from "./plan-panel.js";
import { createProcessPanel } from "./process-panel.js";
import { createSubagentPanel } from "./subagent-panel.js";

/**
 * Constructs and coordinates the Plan, Subagent, and Background Process panels.
 * @param {{ store: Record<string, any>, api: Record<string, any>, bridge: Record<string, any>, rootEl: HTMLElement }} ctx
 */
export function createSessionPanels({ store, api, bridge, rootEl }) {
  const runPlanAction = (action) => executePlanPanelAction({ action, store, api, bridge, rootEl });
  const planPanel = createPlanPanel({
    onApproveExecute: () => runPlanAction("execute"),
    onApproveGoal: () => runPlanAction("goal"),
    onExitPlan: () => runPlanAction("exit"),
  });
  const subagentPanel = createSubagentPanel({ api, bridge, rootEl });
  const processPanel = createProcessPanel({ api, bridge, rootEl });

  return {
    elements: [planPanel.el, subagentPanel.el, processPanel.el],
    update(state, reason) {
      const full = reason === "init" || reason === "hydrate" || reason === "session";
      if (full || reason === "plan") planPanel.update(state);
      if (full || reason === "subagent") subagentPanel.update(state);
      if (full || reason === "process") processPanel.update(state);
    },
  };
}
