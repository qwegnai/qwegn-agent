/**
 * Independent Agent Settings Slide-Over Drawer (Spec 03 §4.7).
 * Native <dialog class="agent-drawer-dialog" closedby="none">, ergonomic-only PATCH,
 * read-only disk-locked security keys, internal live region, and inert dirty cancel guard.
 */

import { h, replaceContent } from "../dom.js";
import { announce, bindInterestTriggers } from "../platform.js";

const MAX_PROMPT_BYTES = 32768;

const MODE_OPTIONS = [
  ["agent-opt-mode-readonly", "read-only", "Read-Only"],
  ["agent-opt-mode-ask", "ask", "Ask Every Action"],
  ["agent-opt-mode-sandbox", "sandbox-auto", "Sandbox Auto (Default)"],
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

const ERGONOMIC_SPECS = [
  { key: "max_steps_per_turn", id: "agent-set-max-steps", errId: "agent-err-max-steps", label: "Max Steps / Turn (1–100)", tag: "input", attrs: { type: "number", className: "input mono select-sm", min: "1", max: "100", step: "1" }, def: 25, min: 1, max: 100, int: true },
  { key: "max_consecutive_tool_errors", id: "agent-set-max-errors", errId: "agent-err-max-errors", label: "Max Consecutive Tool Errors (1–10)", tag: "input", attrs: { type: "number", className: "input mono select-sm", min: "1", max: "10", step: "1" }, def: 3, min: 1, max: 10, int: true },
  { key: "compaction_threshold_ratio", id: "agent-set-compact-pct", errId: "agent-err-compact-pct", label: "Compaction Threshold (% 50–90)", tag: "input", attrs: { type: "number", className: "input mono select-sm", min: "50", max: "90", step: "1" }, def: 75, min: 50, max: 90, int: true, ratio: true },
  { key: "tool_timeout_seconds", id: "agent-set-timeout", errId: "agent-err-timeout", label: "Tool Timeout (seconds 5–600)", tag: "input", attrs: { type: "number", className: "input mono select-sm", min: "5", max: "600", step: "1" }, def: 60, min: 5, max: 600, int: true },
  { key: "scratch_ttl_days", id: "agent-set-scratch-ttl", errId: "agent-err-scratch-ttl", label: "Scratch TTL (days 1–90)", tag: "input", attrs: { type: "number", className: "input mono select-sm", min: "1", max: "90", step: "1" }, def: 7, min: 1, max: 90, int: true },
  { key: "default_reasoning_effort", id: "agent-set-effort", errId: "agent-err-effort", label: "Default Reasoning Effort", tag: "select", attrs: { className: "select select-sm" }, def: "inherit" },
  { key: "default_temperature", id: "agent-set-temp", errId: "agent-err-temp", label: "Default Temperature (0.0–2.0)", tag: "input", attrs: { type: "number", className: "input mono select-sm", min: "0", max: "2", step: "0.05", placeholder: "Engine default (empty)" }, def: null, nullableFloat: true, min: 0, max: 2 },
  { key: "default_system_prompt", id: "agent-set-prompt", errId: "agent-err-prompt", label: "Default System Prompt (<= 32 KiB)", tag: "textarea", attrs: { rows: "4", className: "input agent-textarea", placeholder: "Optional default system prompt for new Agent sessions…" }, def: "", maxBytes: MAX_PROMPT_BYTES },
];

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

export function createSettingsDrawer(container, store, api, bridge, callbacks) {
  let snapshot = null;
  let isDirty = false;
  let saving = false;
  const touched = new Set();

  const liveEl = h("p", { id: "agent-settings-live", className: "sr-only agent-dialog-live", role: "status", "aria-live": "polite", "aria-atomic": "true" });
  const closeBtn = h("button", { id: "agent-settings-close-btn", type: "button", className: "btn btn-sm", command: "request-close", commandfor: "agent-settings-dialog", autofocus: true, text: "Close" });
  const pathCodeEl = h("code", { id: "agent-settings-path", className: "mono", text: "~/.qwg/agent/settings.json" });
  const autoNoteEl = h(
    "p",
    { id: "agent-settings-auto-note", className: "agent-locked-note mono", hidden: true },
    h("span", { "aria-hidden": "true", text: "🔒" }),
    " Active from disk: auto — select a mode below to downgrade."
  );

  const modeRadios = MODE_OPTIONS.map(([id, val, label]) => {
    const input = h("input", { id, type: "radio", name: "default_approval_mode", value: val });
    return { input, row: h("div", { className: "agent-radio-row" }, input, h("label", { for: id, text: label })) };
  });

  const defaultWebInput = h("input", { id: "agent-set-default-web", type: "checkbox", switch: true });
  if (!("switch" in HTMLInputElement.prototype)) {
    defaultWebInput.setAttribute("role", "switch");
    defaultWebInput.className = "agent-switch-fallback";
  }
  const webLockedNoteEl = h(
    "p",
    { id: "agent-settings-web-locked-note", className: "agent-locked-note mono", hidden: true },
    h("span", { "aria-hidden": "true", text: "🔒" }),
    " Locked off on disk via locked.allow_web_tools=false."
  );
  const webProviderSelect = h(
    "select",
    { id: "agent-set-web-provider", className: "select select-sm" },
    WEB_PROVIDER_OPTIONS.map(([v, t]) => h("option", { value: v, text: t }))
  );
  const webTipBtn = h("button", {
    id: "agent-web-help-btn",
    type: "button",
    className: "agent-info-btn",
    interestfor: "agent-web-help-tip",
    popovertarget: "agent-web-help-tip",
    popovertargetaction: "show",
    "aria-label": "How Web Access and search providers work",
    "aria-expanded": "false",
    text: "?",
  });
  const webTipEl = h("div", {
    id: "agent-web-help-tip",
    popover: "hint",
    role: "tooltip",
    className: "agent-tooltip",
    text: "Toggle Web per chat in the composer. Requests enforce SSRF IP blocking and Qwegn rerank-screen. Search uses EXA_API_KEY, TAVILY_API_KEY, BRAVE_SEARCH_API_KEY, SEARXNG_URL, or DuckDuckGo fallback.",
  });

  const fields = new Map();
  const fieldRows = ERGONOMIC_SPECS.map((spec) => {
    const children = spec.tag === "select" ? EFFORT_OPTIONS.map(([v, t]) => h("option", { value: v, text: t })) : [];
    const input = h(spec.tag, { id: spec.id, ...spec.attrs }, children);
    const err = h("span", { id: spec.errId, className: "agent-field-error", hidden: true });
    fields.set(spec.key, { spec, input, err });
    return h("div", { className: "agent-field-row" }, h("label", { for: spec.id, className: "agent-field-label", text: spec.label }), input, err);
  });

  const lockedListEl = h("dl", { id: "agent-locked-policy-list", className: "agent-locked-dl" });
  const formErrorEl = h("p", { id: "agent-settings-form-error", className: "agent-field-error", role: "alert", hidden: true });
  const dirtyMsgEl = h("span", { id: "agent-settings-dirty-msg", text: "Unsaved changes will be lost." });
  const discardBtn = h("button", { id: "agent-settings-discard-btn", type: "button", className: "btn btn-danger btn-sm", "aria-describedby": "agent-settings-dirty-msg", text: "Discard" });
  const keepBtn = h("button", { id: "agent-settings-keep-btn", type: "button", className: "btn btn-sm", "aria-describedby": "agent-settings-dirty-msg", text: "Keep Editing" });
  const dirtyBarEl = h("div", { id: "agent-settings-dirty-bar", className: "agent-dirty-confirm", dataset: { visible: "false" }, inert: true }, dirtyMsgEl, discardBtn, keepBtn);
  const saveBtn = h("button", { id: "agent-settings-save-btn", type: "submit", className: "btn btn-primary btn-sm", text: "Save Settings" });

  const formEl = h(
    "form",
    { id: "agent-settings-form", novalidate: true },
    h("fieldset", { className: "agent-settings-group" }, h("legend", { text: "Default Tool Mode" }), autoNoteEl, ...modeRadios.map((r) => r.row)),
    h(
      "fieldset",
      { className: "agent-settings-group" },
      h("legend", { className: "agent-legend-inline" }, "Web Access & Search ", webTipBtn, webTipEl),
      webLockedNoteEl,
      h("label", { for: "agent-set-default-web", className: "agent-switch-row" }, h("span", { text: "Enable Web Tools by Default for New Chats" }), defaultWebInput),
      h("div", { className: "agent-field-row" }, h("label", { for: "agent-set-web-provider", className: "agent-field-label", text: "Web Search Provider" }), webProviderSelect)
    ),
    h("fieldset", { className: "agent-settings-group" }, h("legend", { text: "Loop, Compaction & Defaults" }), ...fieldRows),
    h(
      "fieldset",
      { className: "agent-settings-group agent-locked-fieldset" },
      h("legend", { text: "Security Policy (Disk-Locked)" }),
      h(
        "div",
        { className: "agent-locked-head" },
        h("span", { className: "knob-pill mono" }, h("span", { "aria-hidden": "true", text: "🔒" }), " Read-Only"),
        h("button", { id: "agent-locked-info-btn", type: "button", className: "agent-info-btn", interestfor: "agent-locked-tip", popovertarget: "agent-locked-tip", popovertargetaction: "show", "aria-label": "Why security policy keys are locked", "aria-expanded": "false", text: "?" }),
        h("div", { id: "agent-locked-tip", popover: "hint", role: "tooltip", className: "agent-tooltip", text: "Edit ~/.qwg/agent/settings.json on disk or via CLI to change trust policy. Browser HTTP PATCH cannot escalate security keys." })
      ),
      lockedListEl
    ),
    formErrorEl,
    dirtyBarEl,
    h("div", { className: "agent-drawer-foot" }, saveBtn)
  );

  const dialogEl = h(
    "dialog",
    { id: "agent-settings-dialog", className: "agent-drawer-dialog", closedby: "none", "aria-labelledby": "agent-settings-title" },
    h(
      "div",
      { className: "agent-drawer-sheet" },
      liveEl,
      h("div", { className: "agent-drawer-head" }, h("h1", { id: "agent-settings-title", className: "agent-drawer-title", text: "Agent Settings" }), closeBtn),
      h(
        "p",
        { className: "agent-settings-path-row" },
        pathCodeEl,
        h(
          "span",
          { className: "agent-copy-wrap" },
          h("button", { type: "button", className: "btn btn-sm", command: "--copy", commandfor: "agent-settings-path", "aria-label": "Copy Agent settings file path", text: "Copy Path" }),
          h("span", { className: "agent-copy-tip", role: "status" })
        )
      ),
      formEl
    )
  );

  container.replaceChildren(dialogEl);
  bindInterestTriggers(dialogEl);

  function setDirtyBarVisible(visible) {
    dirtyBarEl.dataset.visible = visible ? "true" : "false";
    dirtyBarEl.inert = !visible;
  }

  function setFieldError(key, msg) {
    const entry = fields.get(key);
    if (!entry) return;
    entry.err.hidden = !msg;
    entry.err.textContent = msg || "";
    if (msg) {
      entry.input.setAttribute("aria-invalid", "true");
      entry.input.setAttribute("aria-describedby", entry.err.id);
    } else {
      entry.input.removeAttribute("aria-invalid");
      entry.input.removeAttribute("aria-describedby");
    }
  }

  function validateField(key) {
    const { spec, input } = fields.get(key);
    const val = input.value.trim();
    if (spec.int) {
      const n = Number(val);
      return Number.isInteger(n) && n >= spec.min && n <= spec.max
        ? ""
        : `Enter an integer between ${spec.min} and ${spec.max}.`;
    }
    if (spec.nullableFloat) {
      if (val === "") return "";
      const n = Number(val);
      return Number.isFinite(n) && n >= spec.min && n <= spec.max
        ? ""
        : `Leave empty or enter a value from ${spec.min}.0 to ${spec.max}.0.`;
    }
    if (spec.maxBytes) {
      return new TextEncoder().encode(input.value).byteLength <= spec.maxBytes
        ? ""
        : `Prompt must be <= ${spec.maxBytes.toLocaleString()} bytes.`;
    }
    return "";
  }

  function buildChangedPatch() {
    if (!snapshot?.ergonomic) return {};
    const orig = snapshot.ergonomic;
    const patch = {};

    const checkedRadio = modeRadios.find((r) => r.input.checked)?.input.value || null;
    if (checkedRadio && checkedRadio !== orig.default_approval_mode) {
      patch.default_approval_mode = checkedRadio;
    }
    if (defaultWebInput.checked !== Boolean(orig.default_web_tools)) {
      patch.default_web_tools = defaultWebInput.checked;
    }
    if (webProviderSelect.value !== (orig.web_search_provider || "auto")) {
      patch.web_search_provider = webProviderSelect.value;
    }

    for (const [key, { spec, input }] of fields.entries()) {
      if (spec.ratio) {
        const next = Number((Number(input.value.trim()) / 100).toFixed(2));
        if (Number.isFinite(next) && Math.abs(next - Number(orig[key])) > 0.001) patch[key] = next;
      } else if (spec.int) {
        const next = Number(input.value.trim());
        if (Number.isInteger(next) && next !== orig[key]) patch[key] = next;
      } else if (spec.nullableFloat) {
        const raw = input.value.trim();
        const next = raw === "" ? null : Number(raw);
        const prev = orig[key] === undefined ? null : orig[key];
        if (next !== prev) patch[key] = next;
      } else {
        const next = input.value;
        if (next !== (orig[key] || "")) patch[key] = next;
      }
    }
    return patch;
  }

  function recomputeDirty() {
    isDirty = Object.keys(buildChangedPatch()).length > 0;
    if (!isDirty) setDirtyBarVisible(false);
  }

  function populateFromSettings(settings) {
    if (!settings) return;
    snapshot = settings;
    const erg = settings.ergonomic || {};
    pathCodeEl.textContent = settings.settings_path || "~/.qwg/agent/settings.json";

    const diskIsAuto = erg.default_approval_mode === "auto";
    autoNoteEl.hidden = !diskIsAuto;
    for (const r of modeRadios) r.input.checked = !diskIsAuto && r.input.value === erg.default_approval_mode;

    const webAllowed = settings.locked?.allow_web_tools !== false;
    webLockedNoteEl.hidden = webAllowed;
    defaultWebInput.disabled = !webAllowed;
    defaultWebInput.checked = webAllowed && Boolean(erg.default_web_tools);
    webProviderSelect.value = erg.web_search_provider || "auto";

    for (const [key, { spec, input }] of fields.entries()) {
      if (spec.ratio) input.value = String(Math.round((Number(erg[key]) || 0.75) * 100));
      else if (spec.nullableFloat) input.value = erg[key] === null || erg[key] === undefined ? "" : String(erg[key]);
      else input.value = String(erg[key] ?? spec.def ?? "");
      setFieldError(key, "");
    }
    formErrorEl.hidden = true;
    formErrorEl.textContent = "";
    touched.clear();
    isDirty = false;
    setDirtyBarVisible(false);

    const locked = settings.locked || {};
    const keys = Array.isArray(settings.locked_keys) ? settings.locked_keys : Object.keys(locked);
    const dlNodes = [];
    for (const key of keys) {
      dlNodes.push(h("dt", { className: "mono", text: key }));
      dlNodes.push(h("dd", { className: "mono", text: formatLockedValue(key, locked[key]) }));
    }
    replaceContent(lockedListEl, dlNodes);
  }

  async function refreshOnOpen() {
    try {
      const fresh = await api.getSettings();
      store.setSettings(fresh);
      populateFromSettings(fresh);
    } catch (err) {
      announce(callbacks.rootEl, err?.message || "Could not load Agent settings.", "assertive");
    }
  }

  for (const r of modeRadios) r.input.addEventListener("change", recomputeDirty);
  defaultWebInput.addEventListener("change", recomputeDirty);
  webProviderSelect.addEventListener("change", recomputeDirty);

  const probePopover = document.createElement("div");
  probePopover.popover = "hint";
  const hintUnsupported = probePopover.popover !== "hint";
  const onWebTipBeforeToggle = (ev) => {
    if (hintUnsupported && ev.newState === "open") webTipEl.popover = "auto";
  };
  const onWebTipToggle = (ev) => {
    webTipBtn.setAttribute("aria-expanded", ev.newState === "open" ? "true" : "false");
  };
  webTipEl.addEventListener("beforetoggle", onWebTipBeforeToggle);
  webTipEl.addEventListener("toggle", onWebTipToggle);
  for (const [key, { input }] of fields.entries()) {
    input.addEventListener("input", () => {
      touched.add(key);
      setFieldError(key, "");
      formErrorEl.hidden = true;
      recomputeDirty();
    });
    input.addEventListener("blur", () => {
      if (touched.has(key)) setFieldError(key, validateField(key));
    });
  }

  const onCancel = (ev) => {
    if (!isDirty) return;
    if (ev.cancelable) ev.preventDefault();
    setDirtyBarVisible(true);
    keepBtn.focus();
    announce(callbacks.rootEl, "Unsaved settings changes. Keep editing or discard.");
  };
  dialogEl.addEventListener("cancel", onCancel);

  const onDiscard = () => { populateFromSettings(snapshot); dialogEl.close("discard"); };
  const onKeep = () => { setDirtyBarVisible(false); saveBtn.focus(); };
  discardBtn.addEventListener("click", onDiscard);
  keepBtn.addEventListener("click", onKeep);

  const onSubmit = async (ev) => {
    ev.preventDefault();
    if (saving) return;
    let firstInvalid = null;
    for (const key of fields.keys()) {
      const msg = validateField(key);
      setFieldError(key, msg);
      if (msg && !firstInvalid) firstInvalid = fields.get(key).input;
    }
    if (firstInvalid) {
      firstInvalid.focus();
      announce(callbacks.rootEl, "Fix highlighted validation errors before saving.", "assertive");
      return;
    }
    const patch = buildChangedPatch();
    if (Object.keys(patch).length === 0) {
      announce(callbacks.rootEl, "No changes to save.");
      return;
    }

    saving = true;
    saveBtn.setAttribute("aria-disabled", "true");
    saveBtn.textContent = "Saving…";
    formErrorEl.hidden = true;
    try {
      const updated = await api.patchSettings(patch);
      store.setSettings(updated);
      populateFromSettings(updated);
      announce(callbacks.rootEl, "Agent settings saved.");
      bridge?.showToast?.("Agent settings saved", false);
    } catch (err) {
      const msg =
        err?.code === "SETTING_LOCKED"
          ? "Security policy keys are disk-locked and cannot be changed over HTTP."
          : err?.message || "Failed to save Agent settings.";
      formErrorEl.hidden = false;
      formErrorEl.textContent = msg;
      announce(callbacks.rootEl, msg, "assertive");
    } finally {
      saving = false;
      saveBtn.removeAttribute("aria-disabled");
      saveBtn.textContent = "Save Settings";
    }
  };
  formEl.addEventListener("submit", onSubmit);

  const observer = new MutationObserver(() => {
    if (dialogEl.open && !isDirty) refreshOnOpen();
  });
  observer.observe(dialogEl, { attributes: true, attributeFilter: ["open"] });

  return {
    update(state) {
      if (state.settings && (!snapshot || (!isDirty && state.settings.updated_at !== snapshot.updated_at))) {
        populateFromSettings(state.settings);
      }
    },
    destroy() {
      observer.disconnect();
      webTipEl.removeEventListener("beforetoggle", onWebTipBeforeToggle);
      webTipEl.removeEventListener("toggle", onWebTipToggle);
      dialogEl.removeEventListener("cancel", onCancel);
      discardBtn.removeEventListener("click", onDiscard);
      keepBtn.removeEventListener("click", onKeep);
      formEl.removeEventListener("submit", onSubmit);
      if (dialogEl.open) dialogEl.close();
      container.replaceChildren();
    },
  };
}
