/**
 * View B inside #agent-automations-dialog: Inspector for metadata, Phase 3A graph preview,
 * trigger/webhook/preflight, recorded permissions, and recent runs pipeline.
 */

import { h, iconSvg, replaceContent } from "../dom.js";
import { graphSpecToDagData, renderSubagentDag } from "./subagent-dag.js";
import { ROLE_LABELS } from "./subagent-card.js";

const TRIGGER_LABELS = { interval: "Interval", cron: "Schedule", fs_watch: "File watch", webhook: "Webhook", oneshot: "One-shot" };
const POLICY_LABELS = { "sandbox-auto": "Sandbox (Auto)", "read-only": "Read-Only", ask: "Ask" };
const STEP_ORDER = { git_checkpoint: 1, preflight: 2, agent_turn: 3, notify: 4 };

function stepLabel(key, isGraph) {
  if (key === "git_checkpoint") return "1. Git Checkpoint";
  if (key === "preflight") return "2. Preflight";
  if (key === "agent_turn") return isGraph ? "3. Graph Execution" : "3. Agent Turn";
  if (key === "notify") return "4. Notify";
  return String(key || "step").replace(/_/g, " ");
}

function summarizeTriggerConfig(type, rawJson) {
  try {
    const cfg = JSON.parse(rawJson || "{}");
    if (type === "interval" && cfg.every) return `Runs every ${cfg.every}`;
    if (type === "cron" && cfg.expr) return `Schedule "${cfg.expr}" (${cfg.timezone || "UTC"})`;
    if (type === "oneshot" && cfg.run_at) return `Runs once at ${cfg.run_at}`;
    if (type === "fs_watch") {
      const pats = Array.isArray(cfg.include) && cfg.include.length ? cfg.include.join(", ") : "all files";
      return `Watches ${pats}`;
    }
    if (type === "webhook") return cfg.filter_expr ? `Webhook filtered by expression` : "Triggers on authenticated HMAC POST";
  } catch (_) {}
  return TRIGGER_LABELS[type] || type;
}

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
  let loadSeq = 0;
  let pipelineSeq = 0;
  let selectedRunId = "";

  async function withBusy(btn, fn, errMsg) {
    if (!btn || btn.disabled) return;
    btn.disabled = true;
    btn.setAttribute("aria-busy", "true");
    try {
      await fn();
    } catch (err) {
      bridge?.showToast?.(err?.message || errMsg || "Action failed.", true);
    } finally {
      btn.disabled = false;
      btn.removeAttribute("aria-busy");
    }
  }

  const backBtn = h("button", { type: "button", className: "btn btn-sm", on: { click: () => onBack?.() } }, h("span", { "aria-hidden": "true", className: "agent-inline-icon" }, iconSvg("chevron-left")), "Back");
  const pauseBanner = h("div", { className: "agent-auto-pause-banner", hidden: true });
  const headerMeta = h("div", { className: "agent-auto-meta-kv" });
  const graphBody = h("div", { className: "agent-auto-form-grid" });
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
      click: () => withBusy(enableBtn, async () => {
        if (!current) return;
        if (current.enabled) await controller.disableAutomation(current);
        else await controller.enableWithTOCTOU(current);
        await load(current.id);
      }, "Failed to update automation state."),
    },
  });

  const dryRunBtn = h("button", {
    type: "button",
    className: "btn btn-sm",
    text: "Test Run",
    on: { click: () => withBusy(dryRunBtn, async () => { if (current) await controller.startDryRun(current, onOpenSession); }, "Failed to start test run.") },
  });

  const runNowBtn = h("button", {
    type: "button",
    className: "btn btn-sm",
    text: "Run Now",
    title: "Queue an immediate unattended run.",
    on: {
      click: () => withBusy(runNowBtn, async () => {
        if (!current) return;
        await api.runAutomationNow(current.id);
        bridge?.showToast?.("Automation run queued.", false);
        await load(current.id);
      }, "Failed to queue run."),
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
    on: { click: () => withBusy(deleteBtn, async () => { if (current) await controller.deleteAutomationEntity(current, () => onDeleted?.(current.id)); }, "Failed to delete automation.") },
  });

  const headerActions = [enableBtn, dryRunBtn, runNowBtn, editBtn, deleteBtn];
  function setActionsDisabled(disabled) {
    for (const b of headerActions) b.disabled = disabled;
  }

  const graphDetails = h("details", { className: "agent-auto-section", open: true, hidden: true }, h("summary", { text: "Execution Graph (Review before Enable)" }), graphBody);
  const trigDetails = h("details", { className: "agent-auto-section", open: true }, h("summary", { text: "Trigger, Preflight & Webhook" }), triggerBody);
  const grantsDetails = h("details", { className: "agent-auto-section", open: true }, h("summary", { text: "Permissions & Approvals" }), grantsBody);
  const runsDetails = h("details", { className: "agent-auto-section", open: true }, h("summary", { text: "Recent Runs & Pipeline" }), runsBody, pipelineNote, pipelineBody);

  const el = h(
    "section",
    { className: "agent-auto-view", dataset: { view: "inspector", active: "false" }, hidden: true },
    h("div", { className: "agent-auto-insp-nav" }, backBtn, h("div", { className: "agent-row-actions" }, editBtn, deleteBtn)),
    h("div", { className: "agent-auto-insp-actions" }, dryRunBtn, runNowBtn, enableBtn),
    pauseBanner,
    headerMeta,
    graphDetails,
    trigDetails,
    grantsDetails,
    runsDetails
  );

  async function load(id) {
    const seq = ++loadSeq;
    pipelineSeq++;
    current = null;
    detailData = null;
    selectedRunId = "";
    setActionsDisabled(true);
    pauseBanner.hidden = true;
    graphDetails.hidden = true;
    graphBody.replaceChildren();
    pipelineBody.replaceChildren();
    pipelineNote.hidden = true;
    replaceContent(headerMeta, [h("span", { className: "agent-auto-menu-sub", text: "Loading automation…" })]);
    triggerBody.replaceChildren();
    grantsBody.replaceChildren();
    runsBody.replaceChildren();
    try {
      const data = await api.getAutomation(id);
      if (seq !== loadSeq) return;
      detailData = data;
      current = data?.automation || null;
      setActionsDisabled(!current);
      render();
    } catch (err) {
      if (seq !== loadSeq) return;
      const msg = err?.message || "Failed to load automation.";
      replaceContent(headerMeta, [
        h("p", { className: "agent-auto-error-box", role: "alert", text: msg }),
        h("button", { type: "button", className: "btn btn-sm", text: "Retry", on: { click: () => { void load(id); } } }),
      ]);
    }
  }

  function renderGraphSection(graphData) {
    if (graphData.specs.length === 0) {
      graphDetails.hidden = true;
      graphBody.replaceChildren();
      return;
    }
    const dag = renderSubagentDag(graphData.runs, graphData.edges, { readOnly: true });
    const specRows = graphData.specs.map((s) =>
      h(
        "div",
        { className: "agent-auto-card" },
        h(
          "div",
          { className: "agent-auto-card-head" },
          h("strong", { className: "mono", text: s.node_key || "node" }),
          h("span", { className: "agent-auto-badge", dataset: { tone: s.role === "code" ? "muted" : "running" }, text: ROLE_LABELS[s.role] || s.role || "Research" })
        ),
        s.goal ? h("div", { className: "agent-auto-menu-sub", text: s.goal }) : null,
        s.command ? h("code", { className: "agent-auto-code-snippet mono", text: s.command }) : null
      )
    );
    replaceContent(graphBody, [dag, ...specRows]);
    graphDetails.hidden = false;
  }

  function render() {
    if (!current) return;
    const graphData = graphSpecToDagData(current.graph_spec_json);
    const isGraph = graphData.specs.length > 0;
    enableBtn.textContent = current.enabled ? "Disable" : "Enable";
    enableBtn.className = current.enabled ? "btn btn-sm" : "btn btn-primary btn-sm";
    dryRunBtn.title = isGraph ? "Runs the execution graph unattended inside the Seatbelt sandbox." : "Opens an interactive Ask-mode session to record permissions.";
    pauseBanner.hidden = !current.auto_paused_reason;
    pauseBanner.textContent = current.auto_paused_reason || "";

    let boundSecrets = [];
    try {
      const parsed = JSON.parse(current.secret_bindings_json || "[]");
      if (Array.isArray(parsed)) boundSecrets = parsed;
    } catch (_) {}
    replaceContent(headerMeta, [
      h("span", { text: "Name" }), h("strong", { text: current.name }),
      h("span", { text: "Mode" }), h("span", { text: isGraph ? `Execution Graph (${graphData.specs.length} nodes)` : "Single Prompt" }),
      h("span", { text: "Trigger" }), h("span", { text: TRIGGER_LABELS[current.trigger_type] || current.trigger_type }),
      h("span", { text: "Policy" }), h("span", { text: `${POLICY_LABELS[current.policy_mode] || current.policy_mode} · Sandbox` }),
      h("span", { text: "Secrets" }), h("span", { className: "mono", text: boundSecrets.length ? boundSecrets.join(", ") : "(none)" }),
      h("span", { text: "Workspace" }), h("span", { className: "mono agent-auto-path", title: current.workspace_path || "", text: current.workspace_path || "(none)" }),
    ]);

    renderGraphSection(graphData);

    const trigNodes = [
      h("p", { className: "agent-auto-menu-sub", text: summarizeTriggerConfig(current.trigger_type, current.trigger_config_json) }),
      h("details", { className: "agent-subagent-out" }, h("summary", { text: "Raw trigger config" }), h("pre", { className: "agent-auto-code-snippet mono", text: current.trigger_config_json || "{}" })),
    ];
    if (current.preflight_script) {
      trigNodes.push(h("div", null, h("strong", { text: "Preflight: " }), h("code", { className: "mono", text: current.preflight_script })));
    }
    if (current.trigger_type === "webhook" && current.webhook_slug) {
      const url = buildWebhookUrl(bridge, current.webhook_slug);
      const snippet = buildHmacSnippet(url);
      const secret = detailData?.webhook_secret || "";
      const rotateConfirm = h("div", { className: "agent-auto-dirty-bar", hidden: true });
      const rotateBtn = h("button", {
        type: "button",
        className: "btn btn-sm",
        text: "Rotate Secret",
        on: {
          click: () => {
            replaceContent(rotateConfirm, [
              h("span", { text: "Invalidate current webhook secret?" }),
              h("div", { className: "agent-row-actions" },
                h("button", { type: "button", className: "btn btn-sm", text: "Cancel", on: { click: () => { rotateConfirm.hidden = true; } } }),
                h("button", {
                  type: "button",
                  className: "btn btn-danger btn-sm",
                  text: "Rotate",
                  on: {
                    click: (ev) => withBusy(ev.currentTarget, async () => {
                      await api.rotateWebhookSecret(current.id);
                      rotateConfirm.hidden = true;
                      bridge?.showToast?.("Webhook secret rotated.", false);
                      await load(current.id);
                    }, "Failed to rotate webhook secret."),
                  },
                })
              ),
            ]);
            rotateConfirm.hidden = false;
          },
        },
      });
      trigNodes.push(
        h(
          "div",
          { className: "agent-auto-webhook-box" },
          h("code", { className: "mono agent-auto-url-box", text: url }),
          h("div", { className: "agent-row-actions" },
            h("button", { type: "button", className: "btn btn-sm", text: "Copy URL", on: { click: () => navigator.clipboard?.writeText(url).then(() => bridge?.showToast?.("Webhook URL copied.", false)).catch(() => bridge?.showToast?.("Clipboard unavailable.", true)) } }),
            rotateBtn
          ),
          rotateConfirm,
          secret ? h("p", { className: "agent-auto-menu-sub mono", text: `HMAC secret: ${secret.slice(0, 12)}… (gen ${current.webhook_secret_gen})` }) : null,
          h("pre", { className: "agent-auto-code-snippet mono", text: snippet }),
          h("div", { className: "agent-row-actions" },
            h("button", { type: "button", className: "btn btn-sm", text: "Copy HMAC Snippet", on: { click: () => navigator.clipboard?.writeText(snippet).then(() => bridge?.showToast?.("HMAC snippet copied.", false)).catch(() => bridge?.showToast?.("Clipboard unavailable.", true)) } })
          )
        )
      );
    }
    replaceContent(triggerBody, trigNodes);

    const grants = Array.isArray(detailData?.grants) ? detailData.grants : [];
    if (grants.length === 0) {
      replaceContent(grantsBody, [h("p", { className: "agent-auto-menu-sub", text: isGraph ? "Graph automations run strictly inside the Seatbelt sandbox with no interactive prompts." : "No saved permissions yet. Run a Test Run to record permissions safely." })]);
    } else {
      replaceContent(grantsBody, grants.map((g) => {
        const actions = [];
        if (g.status === "candidate") {
          actions.push(h("button", {
            type: "button",
            className: "btn btn-primary btn-sm",
            text: "Approve",
            on: { click: (ev) => withBusy(ev.currentTarget, async () => { await api.promoteAutomationGrant(current.id, g.id); await load(current.id); }, "Failed to approve permission.") },
          }));
        }
        actions.push(h("button", {
          type: "button",
          className: "btn btn-sm",
          text: "Remove",
          on: { click: (ev) => withBusy(ev.currentTarget, async () => { await api.deleteAutomationGrant(current.id, g.id); await load(current.id); }, "Failed to remove permission.") },
        }));
        const isSecretGrant = String(g.pattern || "").startsWith("secret:") || g.tool_name === "vault_http" || g.tool_name === "run_shell_with_secrets";
        const friendlyStatus = g.status === "candidate" ? "Pending approval" : "Active";
        const statusLabel = isSecretGrant ? `Secret · ${friendlyStatus}` : friendlyStatus;
        const sourceLabel = g.harvested_from === "dry_run_session" ? "Recorded from test run" : (g.harvested_from === "dry_run_once" ? "One-time approval" : g.harvested_from);
        return h(
          "div",
          { className: "agent-auto-card" },
          h("div", { className: "agent-auto-card-head" }, h("code", { className: "mono", title: g.pattern || "", text: g.pattern }), h("span", { className: "agent-auto-badge", dataset: { tone: g.status === "active" ? "ok" : "warn" }, text: statusLabel })),
          h("div", { className: "agent-auto-card-meta" }, h("span", { text: g.blast_radius || g.tool_name }), h("span", { text: sourceLabel })),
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
        const openBtn = r.session_id ? h("button", { type: "button", className: "btn btn-sm", text: isGraph ? "Open Graph" : "Open Run", on: { click: () => onOpenSession?.(r.session_id) } }) : null;
        const stepsBtn = h("button", { type: "button", className: "btn btn-sm", dataset: { runStepsId: r.id }, "aria-pressed": String(selectedRunId === r.id), text: "Steps", on: { click: () => loadPipeline(r, isGraph) } });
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

  async function loadPipeline(run, isGraph) {
    if (!current) return;
    const seq = ++pipelineSeq;
    selectedRunId = run.id;
    for (const b of runsBody.querySelectorAll("[data-run-steps-id]")) {
      b.setAttribute("aria-pressed", String(b.dataset.runStepsId === run.id));
    }
    pipelineBody.replaceChildren();
    pipelineNote.textContent = "Loading steps…";
    pipelineNote.hidden = false;
    try {
      const detail = await api.getAutomationRun(current.id, run.id);
      if (seq !== pipelineSeq) return;
      const rawSteps = Array.isArray(detail?.steps) ? detail.steps : [];
      if (rawSteps.length === 0) {
        pipelineNote.textContent = run.trigger_source === "dry_run"
          ? "No pipeline steps recorded for this test run."
          : `No pipeline steps recorded (run status: ${run.status || "unknown"}).`;
        pipelineNote.hidden = false;
        return;
      }
      pipelineNote.hidden = true;
      const steps = rawSteps.slice().sort((a, b) => (STEP_ORDER[a.step_key] || 99) - (STEP_ORDER[b.step_key] || 99));
      replaceContent(pipelineBody, steps.map((s) => {
        const pill = runPill(s.status);
        const label = stepLabel(s.step_key, isGraph);
        const blobBtn = s.output_blob_sha256 ? h("button", {
          type: "button",
          className: "btn btn-sm",
          text: "View Log",
          on: { click: () => toolDialogs?.openBlobViewer?.({ output_blob_id: s.output_blob_sha256, tool_name: label }) },
        }) : null;
        return h(
          "div",
          { className: "agent-auto-step" },
          h("strong", { text: label }),
          h("span", { className: "agent-auto-badge", dataset: { tone: pill.tone }, text: pill.label }),
          s.error_text ? h("div", { className: "agent-auto-menu-sub", text: s.error_text }) : null,
          blobBtn
        );
      }));
    } catch (err) {
      if (seq !== pipelineSeq) return;
      pipelineNote.textContent = err?.message || "Failed to load run steps.";
      pipelineNote.hidden = false;
    }
  }

  return {
    el,
    load,
    focusInitial: () => { if (backBtn.isConnected) backBtn.focus(); },
  };
}
