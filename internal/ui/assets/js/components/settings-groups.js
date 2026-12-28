/**
 * Usage-grouped primary sections for the Agent Settings drawer:
 * Workspace & Layout, Input Box, Permissions & Sandbox (Decision-Model-gated),
 * Environment & Runtime, Model & Context, and Policy File & Engine.
 */

import { h, iconSvg, replaceContent } from "../dom.js";

const MAX_PROMPT_BYTES = 32768;

const MODE_OPTIONS = [
  ["read-only", "Read-Only"],
  ["ask", "Ask Every Action"],
  ["sandbox-auto", "Sandbox Auto (Default)"],
  ["full-access", "Full Access (Unsandboxed, disk opt-in only)"],
];

const EFFORT_OPTIONS = [
  ["inherit", "Inherit"], ["auto", "Auto"], ["off", "Off"],
  ["low", "Low"], ["medium", "Medium"], ["high", "High"], ["xhigh", "Extra High"],
];

const WEB_PROVIDER_OPTIONS = [
  ["auto", "Auto (Exa → Tavily → Brave → SearXNG → DDG)"],
  ["exa", "Exa (EXA_API_KEY)"],
  ["tavily", "Tavily (TAVILY_API_KEY)"],
  ["brave", "Brave (BRAVE_SEARCH_API_KEY)"],
  ["searxng", "SearXNG (endpoint / SEARXNG_URL)"],
  ["ddg", "DuckDuckGo (keyless)"],
];

const RUNTIME_SPECS = [
  { key: "max_steps_per_turn", id: "agent-set-max-steps", errId: "agent-err-max-steps", label: "Max Steps / Turn (0 = unlimited)", tag: "input", inline: true, attrs: { type: "number", className: "input mono select-sm", min: "0", max: "100", step: "1" }, def: 0, min: 0, max: 100, int: true },
  { key: "max_consecutive_tool_errors", id: "agent-set-max-errors", errId: "agent-err-max-errors", label: "Max Consecutive Tool Errors (1–10)", tag: "input", inline: true, attrs: { type: "number", className: "input mono select-sm", min: "1", max: "10", step: "1" }, def: 3, min: 1, max: 10, int: true },
  { key: "compaction_threshold_ratio", id: "agent-set-compact-pct", errId: "agent-err-compact-pct", label: "Compaction Threshold (% 50–90)", tag: "input", inline: true, attrs: { type: "number", className: "input mono select-sm", min: "50", max: "90", step: "1" }, def: 75, min: 50, max: 90, int: true, ratio: true },
  { key: "tool_timeout_seconds", id: "agent-set-timeout", errId: "agent-err-timeout", label: "Tool Timeout (seconds 5–600)", tag: "input", inline: true, attrs: { type: "number", className: "input mono select-sm", min: "5", max: "600", step: "1" }, def: 60, min: 5, max: 600, int: true },
  { key: "scratch_ttl_days", id: "agent-set-scratch-ttl", errId: "agent-err-scratch-ttl", label: "Scratch TTL (days 1–90)", tag: "input", inline: true, attrs: { type: "number", className: "input mono select-sm", min: "1", max: "90", step: "1" }, def: 7, min: 1, max: 90, int: true },
  { key: "max_concurrent_automations", id: "agent-set-max-autos", errId: "agent-err-max-autos", label: "Max Concurrent Automations (1–8)", tag: "input", inline: true, attrs: { type: "number", className: "input mono select-sm", min: "1", max: "8", step: "1" }, def: 1, min: 1, max: 8, int: true },
];

const MODEL_SPECS = [
  { key: "default_reasoning_effort", id: "agent-set-effort", errId: "agent-err-effort", label: "Default Reasoning Effort", tag: "select", inline: true, attrs: { className: "select select-sm" }, def: "inherit" },
  { key: "default_temperature", id: "agent-set-temp", errId: "agent-err-temp", label: "Default Temperature (0.0–2.0)", tag: "input", inline: true, attrs: { type: "number", className: "input mono select-sm", min: "0", max: "2", step: "0.05", placeholder: "Default" }, def: null, nullableFloat: true, min: 0, max: 2 },
  { key: "default_system_prompt", id: "agent-set-prompt", errId: "agent-err-prompt", label: "Default System Prompt (<= 32 KiB)", tag: "textarea", attrs: { rows: "4", className: "input agent-textarea", placeholder: "Optional default system prompt for new Agent sessions…" }, def: "", maxBytes: MAX_PROMPT_BYTES },
];

export function createSwitchInput(id, describedBy = null) {
  const attrs = { id, type: "checkbox", switch: true };
  if (describedBy) attrs["aria-describedby"] = describedBy;
  const input = h("input", attrs);
  if (!("switch" in HTMLInputElement.prototype)) {
    input.setAttribute("role", "switch");
    input.className = "agent-switch-fallback";
  }
  return input;
}

export function createSegmentedRadios(name, options, labelledById) {
  const inputs = options.map(([id, value, label]) => {
    const input = h("input", { id, type: "radio", name, value, className: "agent-sr-radio" });
    return { input, labelEl: h("label", { for: id, className: "agent-segmented-opt" }, input, h("span", { text: label })) };
  });
  return {
    inputs: inputs.map((x) => x.input),
    groupEl: h("div", { className: "agent-segmented", role: "radiogroup", "aria-labelledby": labelledById }, inputs.map((x) => x.labelEl)),
  };
}

function createTipPair(btnId, tipId, ariaLabel, tipText) {
  const btn = h("button", {
    id: btnId,
    type: "button",
    className: "agent-info-btn",
    interestfor: tipId,
    popovertarget: tipId,
    popovertargetaction: "show",
    "aria-label": ariaLabel,
    "aria-expanded": "false",
    text: "i",
  });
  const tip = h("div", { id: tipId, popover: "hint", role: "tooltip", className: "agent-tooltip", text: tipText });
  return { btn, tip };
}

function formatLockedValue(key, value) {
  if (value === null || value === undefined) return "—";
  if (typeof value === "boolean") return value ? "true" : "false";
  if (typeof value === "number" || typeof value === "string") return String(value);
  if (Array.isArray(value)) return value.length === 0 ? "(none)" : value.join(", ");
  if (key === "tool_rules" && typeof value === "object") {
    const parts = [];
    for (const k of ["deny", "ask", "allow"]) {
      if (Array.isArray(value[k]) && value[k].length) parts.push(`${k}: ${value[k].join(", ")}`);
    }
    return parts.length > 0 ? parts.join(" | ") : "(defaults)";
  }
  return JSON.stringify(value);
}

export function buildMainSettingsGroups({ canLoadDecisionModel = false, onOpenSubview, onLoadDecisionModel, onDirtyChange, onSandboxBlocked, onAnnounce }) {
  const layoutCards = [
    ["agent-layout-kw", "knowledge_work", "Knowledge Work", "Simplified interface for research, writing, and everyday tasks."],
    ["agent-layout-se", "software_engineering", "Software Engineering", "Full interface for coding, developer tools, and managing agents."],
  ].map(([id, value, title, desc]) => {
    const input = h("input", { id, type: "radio", name: "interface_layout", value, className: "agent-sr-radio" });
    return {
      input,
      card: h("label", { for: id, className: "agent-layout-card" }, input, h("span", { className: "agent-layout-card-title", text: title }), h("span", { className: "agent-layout-card-desc", text: desc })),
    };
  });

  const queueSeg = createSegmentedRadios("default_queue_mode", [
    ["agent-queue-opt-queue", "queue", "Queue"],
    ["agent-queue-opt-steer", "steer", "Send Immediately"],
  ], "agent-queue-mode-label");
  const sendKeySeg = createSegmentedRadios("composer_send_key", [
    ["agent-send-opt-enter", "enter", "Enter"],
    ["agent-send-opt-cmd", "cmd_enter", "Cmd+Enter"],
  ], "agent-send-key-label");
  const queueTip = createTipPair(
    "agent-queue-info-btn",
    "agent-queue-tip",
    "Composer keyboard shortcuts",
    "Enter submits with your default queue mode. Cmd/Ctrl+Enter sends immediately when Queue is default. Shift+Enter inserts a newline."
  );

  const autoNoteEl = h(
    "p",
    { id: "agent-settings-auto-note", className: "agent-locked-note mono", hidden: true },
    h("span", { "aria-hidden": "true", className: "agent-inline-icon" }, iconSvg("lock")),
    " Active from disk: auto. Select a mode below to downgrade."
  );
  const modeSelect = h(
    "select",
    { id: "agent-set-approval-mode", className: "select select-sm agent-mode-select" },
    MODE_OPTIONS.map(([v, t]) => h("option", { value: v, text: t }))
  );

  let sandboxLocked = true;
  let sandboxLockReason = "Decision Model is not loaded. Seatbelt remains enforced.";
  const sandboxSwitch = createSwitchInput("agent-set-sandbox-enabled", "agent-sandbox-lock-reason");
  const fullAccessSwitch = createSwitchInput("agent-set-full-access", "agent-full-access-note");
  const askReadonlySwitch = createSwitchInput("agent-set-ask-readonly");
  let fullAccessConfirmed = false;
  const sandboxReasonText = h("p", { id: "agent-sandbox-lock-reason", className: "agent-sandbox-lock-text" });
  const loadDecisionBtn = h("button", {
    id: "agent-sandbox-load-model-btn",
    type: "button",
    className: "btn btn-sm",
    hidden: true,
    text: "Load Decision Model…",
    on: { click: () => onLoadDecisionModel?.() },
  });
  const fullAccessCancelBtn = h("button", { id: "agent-full-access-cancel-btn", type: "button", className: "btn btn-sm", text: "Cancel" });
  const fullAccessConfirmBtn = h("button", { id: "agent-full-access-confirm-btn", type: "button", className: "btn btn-danger btn-sm", text: "Enable Full Access" });
  const fullAccessConfirmBar = h(
    "div",
    { id: "agent-confirm-full-access", className: "agent-sandbox-lock-banner is-caution agent-inline-confirm", role: "region", "aria-label": "Confirm Full Access", hidden: true },
    h("p", {
      className: "agent-sandbox-lock-text",
      text: "This unlocks locked.allow_full_access. Full Access sessions run outside Seatbelt with no Decision Model rails. Destructive commands still ask for approval, and hard red-lines stay enforced.",
    }),
    h("div", { className: "agent-row-actions" }, fullAccessCancelBtn, fullAccessConfirmBtn)
  );
  const sandboxBannerEl = h("div", { id: "agent-sandbox-lock-banner", className: "agent-sandbox-lock-banner" }, sandboxReasonText);
  const sandboxBannerWrap = h("div", { className: "agent-field-row" }, sandboxBannerEl, loadDecisionBtn);

  const remoteSelect = h(
    "select",
    { id: "agent-set-remote-mode", className: "select select-sm agent-mode-select", disabled: true, "aria-describedby": "agent-remote-note" },
    h("option", { value: "local-only", text: "Disabled" })
  );

  const toolCountBadge = h("span", { id: "agent-tool-rules-count", className: "agent-count-badge mono", text: "0" });
  const netCountBadge = h("span", { id: "agent-net-rules-count", className: "agent-count-badge mono", text: "0" });
  const browserCountBadge = h("span", { id: "agent-browser-rules-count", className: "agent-count-badge mono", text: "0" });

  const openToolsBtn = h("button", { id: "agent-open-tools-btn", type: "button", className: "btn btn-sm", text: "View rules", on: { click: (ev) => onOpenSubview("tools", ev.currentTarget) } });
  const openNetBtn = h("button", { id: "agent-open-net-btn", type: "button", className: "btn btn-sm", text: "View rules", on: { click: (ev) => onOpenSubview("network", ev.currentTarget) } });
  const openBrowserBtn = h("button", { id: "agent-open-browser-btn", type: "button", className: "btn btn-sm", text: "View rules", on: { click: (ev) => onOpenSubview("browser", ev.currentTarget) } });

  const advancedDetails = h(
    "details",
    { id: "agent-permissions-advanced", className: "agent-advanced-details" },
    h("summary", {}, h("span", { className: "agent-adv-chev", "aria-hidden": "true", text: "▸" }), "Advanced"),
    h(
      "div",
      { className: "agent-drill-list" },
      h("div", { className: "agent-drill-row" }, h("div", { className: "agent-setting-row-copy" }, h("span", { className: "agent-setting-row-title" }, "Tool permissions ", toolCountBadge), h("span", { className: "agent-setting-row-desc", text: "Disk rules and revocable session approvals." })), openToolsBtn),
      h("div", { className: "agent-drill-row" }, h("div", { className: "agent-setting-row-copy" }, h("span", { className: "agent-setting-row-title" }, "Network access rules ", netCountBadge), h("span", { className: "agent-setting-row-desc", text: "Allowed and denied domains for web tools." })), openNetBtn),
      h("div", { className: "agent-drill-row" }, h("div", { className: "agent-setting-row-copy" }, h("span", { className: "agent-setting-row-title" }, "Browser actuation permissions ", browserCountBadge), h("span", { className: "agent-setting-row-desc", text: "Execute URLs and download rules for browser MCP." })), openBrowserBtn)
    )
  );

  const vaultCountBadge = h("span", { id: "agent-vault-count", className: "agent-count-badge mono", text: "0" });
  const vaultStatusPill = h("span", { id: "agent-vault-status-pill", className: "agent-vault-badge", dataset: { tone: "muted" }, text: "Vault" });
  const manageVaultBtn = h("button", { id: "agent-open-vault-btn", type: "button", className: "btn btn-sm", text: "Manage Vault", on: { click: (ev) => onOpenSubview("vault", ev.currentTarget) } });
  const envCountBadge = h("span", { id: "agent-env-count", className: "agent-count-badge mono", text: "0" });
  const envSummaryEl = h("div", { id: "agent-env-summary", className: "agent-env-empty", text: "No plain environment variables saved yet." });
  const addEnvBtn = h("button", { id: "agent-add-env-btn", type: "button", className: "btn btn-sm", text: "+ Add variable", on: { click: (ev) => onOpenSubview("env", ev.currentTarget, { addNew: true }) } });
  const manageEnvBtn = h("button", { id: "agent-manage-env-btn", type: "button", className: "btn btn-sm", hidden: true, text: "Manage", on: { click: (ev) => onOpenSubview("env", ev.currentTarget) } });

  const defaultWebInput = createSwitchInput("agent-set-default-web");
  const autoCollapseToolsInput = createSwitchInput("agent-set-autocollapse-tools");
  try { autoCollapseToolsInput.checked = window.localStorage?.getItem("qwg.agent.autoCollapseSucceededTools") !== "false"; } catch (_) { autoCollapseToolsInput.checked = true; }
  autoCollapseToolsInput.addEventListener("change", () => {
    try { window.localStorage?.setItem("qwg.agent.autoCollapseSucceededTools", autoCollapseToolsInput.checked ? "true" : "false"); } catch (_) {}
    window.dispatchEvent(new CustomEvent("qwg:ui-pref"));
  });
  const webLockedNoteEl = h("p", { id: "agent-settings-web-locked-note", className: "agent-locked-note mono", hidden: true }, h("span", { "aria-hidden": "true", className: "agent-inline-icon" }, iconSvg("lock")), " Locked off on disk via locked.allow_web_tools=false.");
  const webProviderSelect = h("select", { id: "agent-set-web-provider", className: "select select-sm" }, WEB_PROVIDER_OPTIONS.map(([v, t]) => h("option", { value: v, text: t })));
  const webTip = createTipPair(
    "agent-web-help-btn",
    "agent-web-help-tip",
    "How Web Access and search providers work",
    "Toggle Web per chat in the composer. Requests enforce SSRF IP blocking and Qwegn rerank-screen. Search uses EXA_API_KEY, TAVILY_API_KEY, BRAVE_SEARCH_API_KEY, SEARXNG_URL, or DuckDuckGo fallback."
  );

  const fields = new Map();
  function buildFieldRows(specs) {
    return specs.map((spec) => {
      const children = spec.tag === "select" ? EFFORT_OPTIONS.map(([v, t]) => h("option", { value: v, text: t })) : [];
      const input = h(spec.tag, { id: spec.id, ...spec.attrs }, children);
      const err = h("span", { id: spec.errId, className: "agent-field-error", hidden: true });
      fields.set(spec.key, { spec, input, err });
      return h("div", { className: spec.inline ? "agent-field-row is-inline" : "agent-field-row" }, h("label", { for: spec.id, className: "agent-field-label", text: spec.label }), input, err);
    });
  }

  const runtimeRows = buildFieldRows(RUNTIME_SPECS);
  const modelRows = buildFieldRows(MODEL_SPECS);
  const lockedListEl = h("dl", { id: "agent-locked-policy-list", className: "agent-locked-dl" });
  const lockedTip = createTipPair(
    "agent-locked-info-btn",
    "agent-locked-tip",
    "Why security policy keys are locked",
    "Edit ~/.qwg/agent/settings.json on disk or via CLI to change trust policy. Browser HTTP PATCH cannot escalate locked keys."
  );

  const groups = [
    h("fieldset", { className: "agent-settings-group" }, h("legend", { text: "Workspace & Layout" }), h("div", { className: "agent-layout-cards" }, layoutCards.map((c) => c.card)), h("label", { for: "agent-set-autocollapse-tools", className: "agent-switch-row" }, h("span", { className: "agent-setting-row-copy" }, h("span", { className: "agent-setting-row-title", text: "Auto-collapse succeeded tool calls" }), h("span", { className: "agent-setting-row-desc", text: "Keep completed tool calls compact; keep errors expanded." })), autoCollapseToolsInput)),
    h(
      "fieldset",
      { className: "agent-settings-group" },
      h("legend", { text: "Input Box" }),
      h("div", { className: "agent-setting-row" }, h("div", { className: "agent-setting-row-copy" }, h("span", { className: "agent-setting-row-title" }, h("span", { id: "agent-queue-mode-label", text: "Queued messages" }), queueTip.btn, queueTip.tip), h("span", { className: "agent-setting-row-desc", text: "Choose when follow-up messages are sent." })), queueSeg.groupEl),
      h("div", { className: "agent-setting-row" }, h("div", { className: "agent-setting-row-copy" }, h("span", { id: "agent-send-key-label", className: "agent-setting-row-title", text: "Send message" }), h("span", { className: "agent-setting-row-desc", text: "Choose which key submits in the composer." })), sendKeySeg.groupEl)
    ),
    h(
      "fieldset",
      { className: "agent-settings-group" },
      h("legend", { text: "Permissions & Sandbox" }),
      autoNoteEl,
      h("div", { className: "agent-setting-row" }, h("div", { className: "agent-setting-row-copy" }, h("label", { for: "agent-set-approval-mode", className: "agent-setting-row-title", text: "This computer" }), h("span", { className: "agent-setting-row-desc", text: "Default action posture for new local chats." })), modeSelect),
      h("label", { for: "agent-set-sandbox-enabled", className: "agent-switch-row" }, h("span", { className: "agent-setting-row-copy" }, h("span", { className: "agent-setting-row-title", text: "Enforce Seatbelt Sandbox" }), h("span", { className: "agent-setting-row-desc", text: "Default every chat to the sandbox. Turn off to start new chats in Host Mode (outside Seatbelt), always screened by the Decision Model." })), sandboxSwitch),
      h("label", { for: "agent-set-full-access", className: "agent-switch-row" }, h("span", { className: "agent-setting-row-copy" }, h("span", { className: "agent-setting-row-title", text: "Full Access (Unsandboxed)" }), h("span", { id: "agent-full-access-note", className: "agent-setting-row-desc", text: "Disk policy key locked.allow_full_access. Unlocking it allows Full Access sessions to run commands outside Seatbelt with no Decision Model rails. Destructive commands still require approval; red-lines stay enforced." })), fullAccessSwitch),
      fullAccessConfirmBar,
      h("label", { for: "agent-set-ask-readonly", className: "agent-switch-row" }, h("span", { className: "agent-setting-row-copy" }, h("span", { className: "agent-setting-row-title", text: "Auto-Allow Read-Only Commands in Ask Mode" }), h("span", { className: "agent-setting-row-desc", text: "Skip the approval prompt for commands proven read-only by AST analysis (e.g. git status, ls). Red-lines, deny and ask rules, and sensitive paths still require approval." })), askReadonlySwitch),
      sandboxBannerWrap,
      h("div", { className: "agent-setting-row" }, h("div", { className: "agent-setting-row-copy" }, h("label", { for: "agent-set-remote-mode", className: "agent-setting-row-title", text: "Remote" }), h("span", { id: "agent-remote-note", className: "agent-setting-row-desc", text: "Blocked (403 REMOTE_FORBIDDEN); local loopback/UDS only." })), remoteSelect),
      advancedDetails
    ),
    h(
      "fieldset",
      { className: "agent-settings-group" },
      h("legend", { className: "agent-legend-inline" }, "Environment & Runtime"),
      h("div", { className: "agent-setting-row" }, h("div", { className: "agent-setting-row-copy" }, h("span", { className: "agent-setting-row-title" }, "Secrets Vault ", vaultCountBadge, " ", vaultStatusPill), h("span", { className: "agent-setting-row-desc", text: "Encrypted write-only API keys & tokens (never visible to agent or UI)." })), manageVaultBtn),
      h("div", { className: "agent-setting-row" }, h("div", { className: "agent-setting-row-copy" }, h("span", { className: "agent-setting-row-title" }, "Plain environment variables (non-secret) ", envCountBadge), h("span", { className: "agent-setting-row-desc", text: "Non-secret config injected into commands (masked on read)." })), h("div", { className: "agent-row-actions" }, manageEnvBtn, addEnvBtn)),
      envSummaryEl,
      ...runtimeRows
    ),
    h(
      "fieldset",
      { className: "agent-settings-group" },
      h("legend", { className: "agent-legend-inline" }, "Model & Context ", webTip.btn, webTip.tip),
      webLockedNoteEl,
      h("label", { for: "agent-set-default-web", className: "agent-switch-row" }, h("span", { className: "agent-setting-row-copy" }, h("span", { className: "agent-setting-row-title", text: "Enable Web Tools by Default" }), h("span", { className: "agent-setting-row-desc", text: "Pre-enable web search and fetch for new chats." })), defaultWebInput),
      h("div", { className: "agent-field-row" }, h("label", { for: "agent-set-web-provider", className: "agent-field-label", text: "Web Search Provider" }), webProviderSelect),
      ...modelRows
    ),
    h(
      "fieldset",
      { className: "agent-settings-group agent-locked-fieldset" },
      h("legend", { text: "Policy File & Engine (Disk-Locked)" }),
      h("div", { className: "agent-locked-head" }, h("span", { className: "knob-pill mono" }, h("span", { "aria-hidden": "true", className: "agent-inline-icon" }, iconSvg("lock")), " Read-Only"), lockedTip.btn, lockedTip.tip),
      lockedListEl
    ),
  ];

  sandboxSwitch.addEventListener("click", (ev) => {
    if (sandboxLocked && !sandboxSwitch.checked) {
      ev.preventDefault();
      sandboxSwitch.checked = true;
      sandboxBannerEl.classList.add("is-flash");
      window.setTimeout(() => sandboxBannerEl.classList.remove("is-flash"), 450);
      onSandboxBlocked?.(sandboxLockReason);
    }
  });
  sandboxSwitch.addEventListener("change", () => {
    if (sandboxLocked) {
      sandboxSwitch.checked = true;
      return;
    }
    syncSandboxBannerText(lastCapState, sandboxSwitch.checked);
    onDirtyChange();
  });

  fullAccessCancelBtn.addEventListener("click", () => {
    fullAccessConfirmBar.hidden = true;
    fullAccessSwitch.checked = false;
    fullAccessSwitch.focus();
    onDirtyChange();
  });
  fullAccessConfirmBtn.addEventListener("click", () => {
    fullAccessConfirmed = true;
    fullAccessConfirmBar.hidden = true;
    fullAccessSwitch.checked = true;
    fullAccessSwitch.focus();
    onDirtyChange();
  });

  fullAccessSwitch.addEventListener("change", () => {
    if (!fullAccessSwitch.checked) {
      fullAccessConfirmed = true;
      fullAccessConfirmBar.hidden = true;
      if (modeSelect.value === "full-access") modeSelect.value = "sandbox-auto";
      onDirtyChange();
      return;
    }
    if (fullAccessConfirmed) {
      onDirtyChange();
      return;
    }
    // Keep switch off until the user confirms inline.
    fullAccessSwitch.checked = false;
    fullAccessConfirmBar.hidden = false;
    fullAccessCancelBtn.focus();
    onAnnounce?.("Confirm enabling Full Access below or cancel.");
  });

  let lastCapState = null;
  function syncSandboxBannerText(capState, effectiveChecked) {
    lastCapState = capState;
    const allowed = Boolean(capState?.override_allowed);
    sandboxLocked = !allowed;
    sandboxLockReason = capState?.override_reason || "Decision Model is not loaded. Load a Decision Model before enabling Host Mode.";
    sandboxSwitch.setAttribute("aria-disabled", allowed ? "false" : "true");
    loadDecisionBtn.hidden = !canLoadDecisionModel || allowed || capState?.override_reason_code !== "DECISION_MODEL_NOT_LOADED";
    if (!allowed) {
      sandboxBannerEl.className = "agent-sandbox-lock-banner";
      sandboxReasonText.textContent = `Sandbox locked ON: ${sandboxLockReason}`;
    } else if (!effectiveChecked) {
      sandboxBannerEl.className = "agent-sandbox-lock-banner is-caution";
      sandboxReasonText.textContent = "Host Mode allowed while the Decision Model is loaded (>= 0.85 confidence rail). Seatbelt auto-reenforces if the model unloads or degrades; hard red-lines and AST red-lines stay active.";
    } else {
      sandboxBannerEl.className = "agent-sandbox-lock-banner";
      sandboxReasonText.textContent = "Seatbelt sandbox is enforced. Decision Model is loaded, so you may switch new chats to Host Mode if needed.";
    }
  }

  for (const c of layoutCards) c.input.addEventListener("change", onDirtyChange);
  for (const el of [...queueSeg.inputs, ...sendKeySeg.inputs, modeSelect, defaultWebInput, webProviderSelect, askReadonlySwitch]) {
    el.addEventListener("change", onDirtyChange);
  }

  function populate(settings, liveCap = null) {
    const erg = settings.ergonomic || {};
    const locked = settings.locked || {};
    const cap = liveCap || settings.sandbox_capability || { override_allowed: false, override_reason_code: "DECISION_MODEL_NOT_LOADED", override_reason: "Decision Model is not loaded. Seatbelt remains enforced." };

    for (const c of layoutCards) c.input.checked = c.input.value === (erg.interface_layout || "software_engineering");
    for (const el of queueSeg.inputs) el.checked = el.value === (erg.default_queue_mode || "queue");
    for (const el of sendKeySeg.inputs) el.checked = el.value === (erg.composer_send_key || "enter");

    const diskIsAuto = erg.default_approval_mode === "auto";
    autoNoteEl.hidden = !diskIsAuto;
    modeSelect.value = diskIsAuto ? "sandbox-auto" : (erg.default_approval_mode || "sandbox-auto");
    // Full Access is disk opt-in only (locked.allow_full_access): keep the option
    // disabled unless it is already active from disk, and explain the opt-in.
    const fullAccessOpt = modeSelect.querySelector('option[value="full-access"]');
    if (fullAccessOpt) {
      const faUnlocked = locked.allow_full_access === true;
      fullAccessOpt.disabled = !faUnlocked && erg.default_approval_mode !== "full-access";
      fullAccessOpt.title = faUnlocked
        ? "Unlocked on disk (locked.allow_full_access=true)."
        : "Unlock it with the Full Access toggle above, or set locked.allow_full_access=true in ~/.qwg/agent/settings.json.";
    }
    if (modeSelect.value === "full-access" && fullAccessOpt && fullAccessOpt.disabled) modeSelect.value = "sandbox-auto";

    const checked = !cap.override_allowed || erg.sandbox_enabled !== false;
    sandboxSwitch.checked = checked;
    syncSandboxBannerText(cap, checked);
    askReadonlySwitch.checked = erg.ask_auto_allow_readonly !== false;

    fullAccessSwitch.checked = locked.allow_full_access === true;
    fullAccessConfirmed = fullAccessSwitch.checked;
    fullAccessConfirmBar.hidden = true;

    const webAllowed = locked.allow_web_tools !== false;
    webLockedNoteEl.hidden = webAllowed;
    defaultWebInput.disabled = !webAllowed;
    defaultWebInput.checked = webAllowed && Boolean(erg.default_web_tools);
    webProviderSelect.value = erg.web_search_provider || "auto";

    for (const [key, { spec, input }] of fields.entries()) {
      if (spec.ratio) input.value = String(Math.round((Number(erg[key]) || 0.75) * 100));
      else if (spec.nullableFloat) input.value = erg[key] === null || erg[key] === undefined ? "" : String(erg[key]);
      else input.value = String(erg[key] ?? spec.def ?? "");
    }

    const tr = locked.tool_rules || {};
    toolCountBadge.textContent = String((tr.deny?.length || 0) + (tr.ask?.length || 0) + (tr.allow?.length || 0));
    netCountBadge.textContent = String((locked.web_domain_allowlist?.length || 0) + (locked.web_domain_denylist?.length || 0));
    browserCountBadge.textContent = String((locked.browser_url_allowlist?.length || 0) + (locked.browser_url_denylist?.length || 0));

    const envMasked = Array.isArray(erg.shell_env_vars_masked) ? erg.shell_env_vars_masked : [];
    envCountBadge.textContent = String(envMasked.length);
    manageEnvBtn.hidden = envMasked.length === 0;
    envSummaryEl.textContent = envMasked.length === 0
      ? "No plain environment variables saved yet."
      : `Saved keys: ${envMasked.map((e) => e.key).join(", ")}`;

    const keys = Array.isArray(settings.locked_keys) ? settings.locked_keys : Object.keys(locked);
    const dlNodes = [];
    for (const key of keys) {
      dlNodes.push(h("dt", { className: "mono", text: key }));
      dlNodes.push(h("dd", { className: "mono", text: formatLockedValue(key, locked[key]) }));
    }
    replaceContent(lockedListEl, dlNodes);
  }

  function readPatch(orig, lockedOrig = {}) {
    const patch = {};
    const layout = layoutCards.find((c) => c.input.checked)?.input.value;
    if (layout && layout !== (orig.interface_layout || "software_engineering")) patch.interface_layout = layout;
    const queueMode = queueSeg.inputs.find((el) => el.checked)?.value;
    if (queueMode && queueMode !== (orig.default_queue_mode || "queue")) patch.default_queue_mode = queueMode;
    const sendKey = sendKeySeg.inputs.find((el) => el.checked)?.value;
    if (sendKey && sendKey !== (orig.composer_send_key || "enter")) patch.composer_send_key = sendKey;
    if (orig.default_approval_mode !== "auto" && modeSelect.value !== orig.default_approval_mode) {
      patch.default_approval_mode = modeSelect.value;
    }
    if (!sandboxLocked && sandboxSwitch.checked !== (orig.sandbox_enabled !== false)) {
      patch.sandbox_enabled = sandboxSwitch.checked;
    }
    if (fullAccessSwitch.checked !== Boolean(lockedOrig.allow_full_access)) patch.allow_full_access = fullAccessSwitch.checked;
    if (askReadonlySwitch.checked !== (orig.ask_auto_allow_readonly !== false)) patch.ask_auto_allow_readonly = askReadonlySwitch.checked;
    if (defaultWebInput.checked !== Boolean(orig.default_web_tools)) patch.default_web_tools = defaultWebInput.checked;
    if (webProviderSelect.value !== (orig.web_search_provider || "auto")) patch.web_search_provider = webProviderSelect.value;
    for (const [key, { spec, input }] of fields.entries()) {
      if (spec.ratio) {
        const next = Number((Number(input.value.trim()) / 100).toFixed(2));
        if (Number.isFinite(next) && Math.abs(next - Number(orig[key])) > 0.001) patch[key] = next;
      } else if (spec.int) {
        const next = Number(input.value.trim());
        if (Number.isInteger(next) && next !== (orig[key] ?? spec.def)) patch[key] = next;
      } else if (spec.nullableFloat) {
        const raw = input.value.trim();
        const next = raw === "" ? null : Number(raw);
        if (next !== (orig[key] === undefined ? null : orig[key])) patch[key] = next;
      } else if (input.value !== (orig[key] || "")) {
        patch[key] = input.value;
      }
    }
    return patch;
  }

  return {
    groups,
    fields,
    tipPairs: [queueTip, webTip, lockedTip],
    populate,
    readPatch,
    updateSandboxCapability(capState) {
      syncSandboxBannerText(capState, capState?.override_allowed ? sandboxSwitch.checked : true);
      if (!capState?.override_allowed) sandboxSwitch.checked = true;
    },
    setVaultSummary(vs) {
      if (!vs) return;
      vaultCountBadge.textContent = String(Array.isArray(vs.secrets) ? vs.secrets.length : 0);
      if (vs.locked) { vaultStatusPill.dataset.tone = "error"; vaultStatusPill.textContent = "Locked"; }
      else if (vs.backend === "keychain") { vaultStatusPill.dataset.tone = "ok"; vaultStatusPill.textContent = "Keychain"; }
      else { vaultStatusPill.dataset.tone = "warn"; vaultStatusPill.textContent = "File Key"; }
    },
  };
}
