/**
 * View B inside #agent-automations-dialog: Inspector for trigger/webhook/preflight,
 * harvested two-tier grants, and recent runs -> ordered 4-step pipeline.
 */

import { h, iconSvg, replaceContent } from "../dom.js";

const TRIGGER_LABELS = { interval: "Interval", cron: "Schedule", fs_watch: "File watch", webhook: "Webhook", oneshot: "One-shot" };

const STEP_LABELS = {
  git_checkpoint: "1. Git Checkpoint",
  preflight: "2. Preflight",
  agent_turn: "3. Agent Turn",
  notify: "4. Notify",
};
const STEP_ORDER = { git_checkpoint: 1, preflight: 2, agent_turn: 3, notify: 4 };

function buildWebhookUrl(bridge, slug) {
  const rawBase = typeof bridge?.getApiBase === "function" ? bridge.getApiBase() : "";
  const base = String(rawBase || window.location.origin || "").replace(/\/+$/, "");
  return `${base}/v1/agent/webhooks/${encodeURIComponent(slug || "")}`;
}

function buildHmacSnippet(url) {
  return [
    'TS=$(date +%s)',
    'BODY=\'{"event":"ping"}\'',
    'SIG=$(printf \'%s.%s\' "$TS" "$BODY" \\',
    '  | openssl dgst -sha256 -hmac "$QWG_WEBHOOK_SECRET" -hex | awk \'{print $2}\')',
    `curl -sS -X POST "${url}" \\`,
    '  -H "Content-Type: application/json" \\',
    '  -H "X-Qwegn-Timestamp: $TS" \\',
    '  -H "X-Qwegn-Signature-256: sha256=$SIG" \\',
    '  -d "$BODY"',
  ].join("\n");
}

function runPill(status) {
  if (status === "completed") return { tone: "ok", label: "✓ Completed" };
  if (status === "failed") return { tone: "error", label: "✕ Failed" };
  if (status === "running") return { tone: "running", label: "◐ Running" };
  if (status === "queued") return { tone: "running", label: "◌ Queued" };
  return { tone: "muted", label: status || "skipped" };
}

export function createAutomationsInspector({ api, bridge, controller, toolDialogs, onBack, onEdit, onDeleted, onOpenSession }) {
  let current = null;
  let detailData = null;

  const pauseBanner = h("div", { className: "agent-auto-pause-banner", hidden: true });
  const headerMeta = h("div", { className: "agent-auto-meta-kv" });
  const triggerBody = h("div", { className: "agent-auto-form-grid" });
  const grantsBody = h("div", { className: "agent-auto-cards" });
  const runsBody = h("div", { className: "agent-auto-cards" });
  const pipelineNote = h("p", { className: "agent-auto-menu-sub", hidden: true });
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
    on: { click: async () => { if (current) await controller.startDryRun(current, onOpenSession); } },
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
    on: { click: (ev) => { if (current) onEdit?.(current, ev.currentTarget); } },
  });

  const deleteBtn = h("button", {
    type: "button",
    className: "btn btn-danger btn-sm",
    text: "Delete",
    on: { click: async () => { if (current) await controller.deleteAutomationEntity(current, () => onDeleted?.(current.id)); } },
  });

  const trigDetails = h("details", { className: "agent-auto-section", open: true }, h("summary", { text: "Trigger, Preflight & Webhook" }), triggerBody);
  const grantsDetails = h("details", { className: "agent-auto-section", open: true }, h("summary", { text: "Permissions & Grants" }), grantsBody);
  const runsDetails = h("details", { className: "agent-auto-section", open: true }, h("summary", { text: "Recent Runs & 4-Step Pipeline" }), runsBody, pipelineNote, pipelineBody);

  const el = h(
    "section",
    { className: "agent-auto-view", dataset: { view: "inspector", active: "false" }, hidden: true },
    h(
      "div",
      { className: "agent-auto-insp-nav" },
      h("button", { type: "button", className: "btn btn-sm", on: { click: () => onBack?.() } }, h("span", { "aria-hidden": "true", className: "agent-inline-icon" }, iconSvg("chevron-left")), "Back"),
      h("div", { className: "agent-row-actions" }, editBtn, deleteBtn)
    ),
    h("div", { className: "agent-auto-insp-actions" }, dryRunBtn, runNowBtn, enableBtn),
    pauseBanner,
    headerMeta,
    trigDetails,
    grantsDetails,
    runsDetails
  );

  async function load(id) {
    // Always clear previous automation & pipeline state so nothing bleeds across selections.
    current = null;
    detailData = null;
    pauseBanner.hidden = true;
    pipelineBody.replaceChildren();
    pipelineNote.hidden = true;
    replaceContent(headerMeta, [h("span", { className: "agent-auto-menu-sub", text: "Loading automation…" })]);
    triggerBody.replaceChildren();
    grantsBody.replaceChildren();
    runsBody.replaceChildren();
    try {
      detailData = await api.getAutomation(id);
      current = detailData?.automation || null;
      render();
    } catch (err) {
      const msg = err?.message || "Failed to load automation.";
      replaceContent(headerMeta, [
        h("p", { className: "agent-auto-error-box", role: "alert", text: msg }),
        h("button", { type: "button", className: "btn btn-sm", text: "Retry", on: { click: () => { void load(id); } } }),
      ]);
      bridge?.showToast?.(msg, true);
    }
  }

  function render() {
    if (!current) return;
    enableBtn.textContent = current.enabled ? "Disable" : "Enable";
    enableBtn.className = current.enabled ? "btn btn-sm" : "btn btn-primary btn-sm";
    pauseBanner.hidden = !current.auto_paused_reason;
    pauseBanner.textContent = current.auto_paused_reason || "";

    let boundSecrets = [];
    try {
      const parsed = JSON.parse(current.secret_bindings_json || "[]");
      if (Array.isArray(parsed)) boundSecrets = parsed;
    } catch (_) {}
    replaceContent(headerMeta, [
      h("span", { text: "Name" }), h("strong", { text: current.name }),
      h("span", { text: "Trigger" }), h("span", { text: TRIGGER_LABELS[current.trigger_type] || current.trigger_type }),
      h("span", { text: "Policy" }), h("span", { className: "mono", text: `${current.policy_mode} (sandbox)` }),
      h("span", { text: "Secrets" }), h("span", { className: "mono", text: boundSecrets.length ? boundSecrets.join(", ") : "(none)" }),
      h("span", { text: "Workspace" }), h("span", { className: "mono agent-auto-path", title: current.workspace_path || "", text: current.workspace_path || "(none)" }),
    ]);

    const trigNodes = [h("pre", { className: "agent-auto-code-snippet mono", text: current.trigger_config_json || "{}" })];
    if (current.preflight_script) {
      trigNodes.push(h("div", null, h("strong", { text: "Preflight: " }), h("code", { className: "mono", text: current.preflight_script })));
    }
    if (current.trigger_type === "webhook" && current.webhook_slug) {
      const url = buildWebhookUrl(bridge, current.webhook_slug);
      const snippet = buildHmacSnippet(url);
      const secret = detailData?.webhook_secret || "";
      trigNodes.push(
        h(
          "div",
          { className: "agent-auto-webhook-box" },
          h("code", { className: "mono agent-auto-url-box", text: url }),
          h(
            "div",
            { className: "agent-row-actions" },
            h("button", { type: "button", className: "btn btn-sm", text: "Copy URL", on: { click: () => navigator.clipboard?.writeText(url).then(() => bridge?.showToast?.("Webhook URL copied.", false)) } }),
            h("button", {
              type: "button",
              className: "btn btn-sm",
              text: "Rotate Secret",
              on: { click: async () => { await api.rotateWebhookSecret(current.id); bridge?.showToast?.("Webhook secret rotated.", false); await load(current.id); } },
            })
          ),
          secret ? h("p", { className: "agent-auto-menu-sub mono", text: `HMAC secret: ${secret.slice(0, 12)}… (gen ${current.webhook_secret_gen})` }) : null,
          h("pre", { className: "agent-auto-code-snippet mono", text: snippet }),
          h(
            "div",
            { className: "agent-row-actions" },
            h("button", { type: "button", className: "btn btn-sm", text: "Copy HMAC Snippet", on: { click: () => navigator.clipboard?.writeText(snippet).then(() => bridge?.showToast?.("HMAC snippet copied.", false)) } })
          )
        )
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
          const isSecretGrant = String(g.pattern || "").startsWith("secret:") || g.tool_name === "vault_http" || g.tool_name === "run_shell_with_secrets";
          const statusLabel = isSecretGrant ? `Secret (${g.status})` : g.status;
          return h(
            "div",
            { className: "agent-auto-card" },
            h("div", { className: "agent-auto-card-head" }, h("code", { className: "mono", title: g.pattern || "", text: g.pattern }), h("span", { className: "agent-auto-badge", dataset: { tone: g.status === "active" ? "ok" : "warn" }, text: statusLabel })),
          h("div", { className: "agent-auto-card-meta" }, h("span", { text: g.blast_radius || g.tool_name }), h("span", { text: g.harvested_from })),
          h("div", { className: "agent-row-actions" }, actions)
        );
      }));
    }

    const runs = Array.isArray(detailData?.runs) ? detailData.runs : [];
    if (runs.length === 0) {
      replaceContent(runsBody, [h("p", { className: "agent-auto-menu-sub", text: "No runs recorded yet." })]);
    } else {
      replaceContent(runsBody, runs.slice(0, 10).map((r) => {
        const pill = runPill(r.status);
        const openBtn = r.session_id ? h("button", { type: "button", className: "btn btn-sm", text: "Open Run", on: { click: () => onOpenSession?.(r.session_id) } }) : null;
        const stepsBtn = h("button", { type: "button", className: "btn btn-sm", text: "Steps", on: { click: () => loadPipeline(r.id) } });
        return h(
          "div",
          { className: "agent-auto-card" },
          h("div", { className: "agent-auto-card-head" }, h("span", { className: "agent-auto-badge", dataset: { tone: pill.tone }, text: pill.label }), h("span", { className: "agent-auto-card-meta", text: r.trigger_source })),
          r.summary ? h("p", { className: "agent-auto-menu-sub", text: r.summary }) : null,
          h("div", { className: "agent-row-actions" }, stepsBtn, openBtn)
        );
      }));
    }
  }

  async function loadPipeline(runId) {
    if (!current) return;
    pipelineBody.replaceChildren();
    pipelineNote.hidden = true;
    try {
      const detail = await api.getAutomationRun(current.id, runId);
      const rawSteps = Array.isArray(detail?.steps) ? detail.steps : [];
      if (rawSteps.length === 0) {
        pipelineNote.textContent = "No pipeline steps recorded for this run (dry-run sessions execute interactively).";
        pipelineNote.hidden = false;
        return;
      }
      const steps = rawSteps.slice().sort((a, b) => (STEP_ORDER[a.step_key] || 99) - (STEP_ORDER[b.step_key] || 99));
      replaceContent(pipelineBody, steps.map((s) => {
        const pill = runPill(s.status);
        const blobBtn = s.output_blob_sha256 ? h("button", {
          type: "button",
          className: "btn btn-sm",
          text: "View Log",
          on: { click: () => toolDialogs?.openBlobViewer?.({ output_blob_id: s.output_blob_sha256, tool_name: STEP_LABELS[s.step_key] || s.step_key }) },
        }) : null;
        return h(
          "div",
          { className: "agent-auto-step" },
          h("strong", { text: STEP_LABELS[s.step_key] || s.step_key }),
          h("span", { className: "agent-auto-badge", dataset: { tone: pill.tone }, text: pill.label }),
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
