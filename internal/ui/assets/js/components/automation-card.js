/**
 * Inline light-DOM <automation-card> for succeeded manage_automation tool runs.
 * Also hosts buildToolCardNode extracted from transcript.js so tool-card.js stays untouched at 498 lines.
 */

import { h } from "../dom.js";
import { renderToolCard } from "./tool-card.js";
import { normalizeAutomation } from "../store-automations.js";
import { graphSpecToDagData } from "./subagent-dag.js";

function parseAutomationPayload(run) {
  if (!run?.output_inline) return null;
  try {
    const parsed = JSON.parse(run.output_inline);
    const raw = parsed?.automation;
    return raw ? normalizeAutomation(raw) : null;
  } catch (_) {
    return null;
  }
}

const TRIGGER_LABELS = { interval: "Interval", cron: "Schedule", fs_watch: "File watch", webhook: "Webhook", oneshot: "One-shot" };
const POLICY_LABELS = { "sandbox-auto": "Sandbox (Auto)", "read-only": "Read-Only", ask: "Ask" };

function renderAutomationCard(run, state, opts = {}) {
  const embedded = parseAutomationPayload(run);
  if (!embedded || !embedded.id) return renderToolCard(run, opts);

  const live = state.automationsById instanceof Map ? state.automationsById.get(embedded.id) : null;
  const auto = live || embedded;
  const tone = auto.auto_paused_reason ? "error" : (auto.enabled ? "ok" : "warn");
  const statusLabel = auto.auto_paused_reason ? "Auto-Paused" : (auto.enabled ? "Active" : "Draft");
  const graphData = graphSpecToDagData(auto.graph_spec_json);
  const isGraph = graphData.specs.length > 0;

  const dryRunBtn = h("button", {
    type: "button",
    className: "btn btn-sm",
    text: "Test Run",
    title: isGraph ? "Runs the execution graph unattended inside Seatbelt sandbox." : "Opens an interactive Ask-mode session to record permissions.",
    on: {
      click: async () => {
        dryRunBtn.disabled = true;
        try {
          await opts.onDryRunAutomation?.(auto);
        } finally {
          dryRunBtn.disabled = false;
        }
      },
    },
  });

  const enableBtn = h("button", {
    type: "button",
    className: auto.enabled ? "btn btn-sm" : "btn btn-primary btn-sm",
    text: auto.enabled ? "Disable" : "Enable",
    on: {
      click: async () => {
        enableBtn.disabled = true;
        try {
          if (auto.enabled) await opts.onDisableAutomation?.(auto);
          else await opts.onEnableAutomation?.(auto);
        } finally {
          enableBtn.disabled = false;
        }
      },
    },
  });

  const inspectBtn = h("button", {
    type: "button",
    className: "btn btn-sm",
    text: "Inspect",
    on: { click: () => opts.onInspectAutomation?.(auto.id) },
  });

  return h(
    "article",
    { className: "agent-auto-inline-card", dataset: { automationId: auto.id } },
    h(
      "div",
      { className: "agent-auto-inline-head" },
      h("strong", { text: auto.name || "Untitled Automation" }),
      h(
        "div",
        { className: "agent-row-actions" },
        isGraph ? h("span", { className: "agent-auto-badge", dataset: { tone: "running" }, text: `Graph · ${graphData.specs.length}` }) : null,
        h("span", { className: "agent-auto-badge", dataset: { tone }, text: statusLabel })
      )
    ),
    h(
      "div",
      { className: "agent-auto-card-meta" },
      h("span", { text: `Trigger: ${TRIGGER_LABELS[auto.trigger_type] || auto.trigger_type}` }),
      h("span", { text: POLICY_LABELS[auto.policy_mode] || auto.policy_mode }),
      auto.workspace_path ? h("span", { className: "mono agent-auto-path", title: auto.workspace_path, text: auto.workspace_path }) : null
    ),
    auto.auto_paused_reason ? h("p", { className: "agent-auto-pause-banner", text: auto.auto_paused_reason }) : null,
    h("div", { className: "agent-auto-inline-actions" }, dryRunBtn, enableBtn, inspectBtn)
  );
}

export function buildToolOrAutomationCardNode(run, state, opts) {
  const isSucceededAuto =
    run?.tool_name === "manage_automation" &&
    run?.status === "succeeded" &&
    typeof run?.output_inline === "string" &&
    run.output_inline.includes('"automation"');
  if (isSucceededAuto && opts?.onInspectAutomation) {
    return renderAutomationCard(run, state, opts);
  }
  return renderToolCard(run, opts);
}
