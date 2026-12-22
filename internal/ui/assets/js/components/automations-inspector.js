/**
 * View B inside #agent-automations-dialog: Inspector for trigger/webhook/preflight,
 * harvested two-tier grants, and recent runs -> 4-step pipeline.
 */

import { h, replaceContent } from "../dom.js";

function buildWebhookUrl(bridge, slug) {
  const rawBase = typeof bridge?.getApiBase === "function" ? bridge.getApiBase() : "";
  const base = String(rawBase || window.location.origin || "").replace(/\/+$/, "");
  return `${base}/v1/agent/webhooks/${encodeURIComponent(slug || "")}`;
}

export function createAutomationsInspector({ api, bridge, controller, toolDialogs, onBack, onEdit, onDeleted, onOpenSession }) {
  let current = null;
  let detailData = null;

  const pauseBanner = h("div", { className: "agent-auto-pause-banner", hidden: true });
  const headerMeta = h("div", { className: "agent-auto-meta-kv" });
  const triggerBody = h("div", { className: "agent-auto-form-grid" });
  const grantsBody = h("div", { className: "agent-auto-cards" });
  const runsBody = h("div", { className: "agent-auto-cards" });
  const pipelineBody = h("div", { className: "agent-auto-pipeline" });

  const enableBtn = h("button", {
    type: "button",
    className: "btn btn-primary btn-sm",
    text: "Enable",
    on: {
      click: async () => {
        if (!current) return;
        enableBtn.disabled = true;
        try {
          if (current.enabled) await controller.disableAutomation(current);
          else await controller.enableWithTOCTOU(current);
          await load(current.id);
        } finally {
          enableBtn.disabled = false;
        }
      },
    },
  });

  const dryRunBtn = h("button", {
    type: "button",
    className: "btn btn-sm",
    text: "Run Dry-Run",
    on: {
      click: async () => {
        if (!current) return;
        await controller.startDryRun(current, onOpenSession);
      },
    },
  });

  const runNowBtn = h("button", {
    type: "button",
    className: "btn btn-sm",
    text: "Run Now",
    on: {
      click: async () => {
        if (!current) return;
        try {
          await api.runAutomationNow(current.id);
          bridge?.showToast?.("Automation run queued.", false);
          await load(current.id);
        } catch (err) {
          bridge?.showToast?.(err?.message || "Failed to queue run.", true);
        }
      },
    },
  });

  const editBtn = h("button", {
    type: "button",
    className: "btn btn-sm",
    text: "Edit",
    on: { click: () => { if (current) onEdit?.(current); } },
  });

  const deleteBtn = h("button", {
    type: "button",
    className: "btn btn-danger btn-sm",
    text: "Delete",
    on: {
      click: async () => {
        if (!current) return;
        await controller.deleteAutomationEntity(current, () => onDeleted?.(current.id));
      },
    },
  });

  const el = h(
    "section",
    { className: "agent-auto-view", dataset: { view: "inspector", active: "false" }, hidden: true },
    h(
      "div",
      { className: "agent-auto-toolbar" },
      h("button", { type: "button", className: "btn btn-sm", text: "← Back", on: { click: () => onBack?.() } }),
      h("div", { className: "agent-row-actions" }, dryRunBtn, runNowBtn, enableBtn, editBtn, deleteBtn)
    ),
    pauseBanner,
    headerMeta,
    h("details", { className: "agent-auto-section", open: true }, h("summary", { text: "Trigger, Preflight & Webhook" }), triggerBody),
    h("details", { className: "agent-auto-section", open: true }, h("summary", { text: "Permissions & Grants" }), grantsBody),
    h("details", { className: "agent-auto-section", open: true }, h("summary", { text: "Recent Runs & 4-Step Pipeline" }), runsBody, pipelineBody)
  );

  async function load(id) {
    try {
      detailData = await api.getAutomation(id);
      current = detailData?.automation || null;
      render();
    } catch (err) {
      bridge?.showToast?.(err?.message || "Failed to load automation.", true);
    }
  }

  function render() {
    if (!current) return;
    enableBtn.textContent = current.enabled ? "Disable" : "Enable";
    enableBtn.className = current.enabled ? "btn btn-sm" : "btn btn-primary btn-sm";
    pauseBanner.hidden = !current.auto_paused_reason;
    pauseBanner.textContent = current.auto_paused_reason || "";

    replaceContent(headerMeta, [
      h("span", { text: "Name" }), h("strong", { text: current.name }),
      h("span", { text: "Trigger" }), h("span", { className: "mono", text: current.trigger_type }),
      h("span", { text: "Policy" }), h("span", { className: "mono", text: `${current.policy_mode} (sandbox)` }),
      h("span", { text: "Workspace" }), h("span", { className: "mono", text: current.workspace_path || "(none)" }),
    ]);

    const trigNodes = [
      h("pre", { className: "mono", text: current.trigger_config_json || "{}" }),
    ];
    if (current.preflight_script) {
      trigNodes.push(h("div", null, h("strong", { text: "Preflight: " }), h("code", { className: "mono", text: current.preflight_script })));
    }
    if (current.trigger_type === "webhook" && current.webhook_slug) {
      const url = buildWebhookUrl(bridge, current.webhook_slug);
      const secret = detailData?.webhook_secret || "";
      const copyBtn = h("button", {
        type: "button",
        className: "btn btn-sm",
        text: "Copy URL",
        on: { click: () => navigator.clipboard?.writeText(url).then(() => bridge?.showToast?.("Webhook URL copied.", false)) },
      });
      const rotateBtn = h("button", {
        type: "button",
        className: "btn btn-sm",
        text: "Rotate Secret",
        on: {
          click: async () => {
            await api.rotateWebhookSecret(current.id);
            bridge?.showToast?.("Webhook secret rotated.", false);
            await load(current.id);
          },
        },
      });
      trigNodes.push(
        h("div", { className: "agent-copy-wrap" }, h("code", { className: "mono", text: url }), copyBtn, rotateBtn),
        secret ? h("div", { className: "agent-auto-menu-sub mono", text: `HMAC secret: ${secret.slice(0, 12)}… (gen ${current.webhook_secret_gen})` }) : null
      );
    }
    replaceContent(triggerBody, trigNodes);

    const grants = Array.isArray(detailData?.grants) ? detailData.grants : [];
    if (grants.length === 0) {
      replaceContent(grantsBody, [h("p", { className: "agent-auto-menu-sub", text: "No grants harvested yet. Run a Dry-Run to harvest permissions safely." })]);
    } else {
      replaceContent(grantsBody, grants.map((g) => {
        const actions = [];
        if (g.status === "candidate") {
          actions.push(h("button", {
            type: "button",
            className: "btn btn-primary btn-sm",
            text: "Approve Grant",
            on: { click: async () => { await api.promoteAutomationGrant(current.id, g.id); await load(current.id); } },
          }));
        }
        actions.push(h("button", {
          type: "button",
          className: "btn btn-sm",
          text: "Remove",
          on: { click: async () => { await api.deleteAutomationGrant(current.id, g.id); await load(current.id); } },
        }));
        return h(
          "div",
          { className: "agent-auto-card" },
          h("div", { className: "agent-auto-card-head" }, h("code", { className: "mono", text: g.pattern }), h("span", { className: "agent-auto-badge", dataset: { tone: g.status === "active" ? "ok" : "warn" }, text: g.status })),
          h("div", { className: "agent-auto-card-meta" }, h("span", { text: g.blast_radius || g.tool_name }), h("span", { text: g.harvested_from })),
          h("div", { className: "agent-row-actions" }, actions)
        );
      }));
    }

    const runs = Array.isArray(detailData?.runs) ? detailData.runs : [];
    if (runs.length === 0) {
      replaceContent(runsBody, [h("p", { className: "agent-auto-menu-sub", text: "No runs recorded yet." })]);
      pipelineBody.replaceChildren();
    } else {
      replaceContent(runsBody, runs.slice(0, 10).map((r) => {
        const tone = r.status === "completed" ? "ok" : (r.status === "failed" ? "error" : "muted");
        const openBtn = r.session_id ? h("button", {
          type: "button",
          className: "btn btn-sm",
          text: "Open Run",
          on: { click: () => onOpenSession?.(r.session_id) },
        }) : null;
        const stepsBtn = h("button", {
          type: "button",
          className: "btn btn-sm",
          text: "Steps",
          on: { click: () => loadPipeline(r.id) },
        });
        return h(
          "div",
          { className: "agent-auto-card" },
          h("div", { className: "agent-auto-card-head" }, h("span", { className: "agent-auto-badge", dataset: { tone }, text: r.status }), h("span", { className: "agent-auto-card-meta", text: `${r.trigger_source} · ${r.summary || ""}` })),
          h("div", { className: "agent-row-actions" }, stepsBtn, openBtn)
        );
      }));
    }
  }

  async function loadPipeline(runId) {
    if (!current) return;
    try {
      const detail = await api.getAutomationRun(current.id, runId);
      const steps = Array.isArray(detail?.steps) ? detail.steps : [];
      replaceContent(pipelineBody, steps.map((s) => {
        const blobBtn = s.output_blob_sha256 ? h("button", {
          type: "button",
          className: "btn btn-sm",
          text: "View Log",
          on: { click: () => toolDialogs?.openBlobViewer?.({ output_blob_id: s.output_blob_sha256, tool_name: s.step_key }) },
        }) : null;
        return h(
          "div",
          { className: "agent-auto-step" },
          h("strong", { text: s.step_key }),
          h("div", { className: "agent-auto-card-meta", text: s.status }),
          s.error_text ? h("div", { className: "agent-auto-menu-sub", text: s.error_text }) : null,
          blobBtn
        );
      }));
    } catch (err) {
      bridge?.showToast?.(err?.message || "Failed to load run steps.", true);
    }
  }

  return { el, load };
}
