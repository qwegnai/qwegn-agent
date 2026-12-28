/**
 * Compact Accessible Composer Toolbar (Modern Web Guidance toolbar + tooltip + switch).
 * Single tab stop via focusgroup="toolbar wrap" (with roving-tabindex fallback),
 * compact icon buttons for / / @ / Attach, per-session Web toggle (aria-pressed), and Preset menu.
 */

import { h, iconSvg } from "../dom.js";
import { announce } from "../platform.js";
import { resolveHostModeCapability, resolveSessionHostMode } from "./host-mode.js";

/**
 * Resolves whether Web tools (web_search, web_fetch, download_file) are enabled for a session.
 * Disk-locked allow_web_tools=false overrides per-session params and ergonomic defaults.
 * @param {Record<string, any> | null} session
 * @param {Record<string, any> | null} settings
 * @returns {boolean}
 */
function resolveSessionWebEnabled(session, settings) {
  if (settings?.locked?.allow_web_tools === false) return false;
  if (typeof session?.params?.web_enabled === "boolean") {
    return session.params.web_enabled;
  }
  return Boolean(settings?.ergonomic?.default_web_tools);
}

/**
 * Resolves whether read-only Plan Mode is enabled for a session.
 * @param {Record<string, any> | null} session
 * @returns {boolean}
 */
function resolveSessionPlanMode(session) {
  return Boolean(session?.params?.plan_mode);
}

/**
 * Toggles read-only Plan Mode via PATCH /v1/sessions/:id, preserving return approval mode.
 */
export async function toggleSessionPlanMode({ store, api, bridge, rootEl, forceEnable = null, quiet = false }) {
  const sess = store.getState().activeSession;
  if (!sess) return;
  const currentlyOn = resolveSessionPlanMode(sess);
  const nextOn = forceEnable === null ? !currentlyOn : Boolean(forceEnable);
  if (currentlyOn === nextOn && (!nextOn || sess.approval_mode === "read-only")) return;

  const prevParams = sess.params ? { ...sess.params } : {};
  const prevMode = sess.approval_mode || "sandbox-auto";
  const returnMode = nextOn
    ? (prevMode !== "read-only" && prevMode !== "auto" ? prevMode : prevParams.plan_return_mode || "sandbox-auto")
    : (prevParams.plan_return_mode || (prevMode === "read-only" ? "sandbox-auto" : prevMode));
  const nextApproval = nextOn ? "read-only" : returnMode;
  const nextParams = { ...prevParams, plan_mode: nextOn, plan_return_mode: returnMode };
  if (nextOn) nextParams.goal_mode = false;

  store.upsertSessionSummary({ id: sess.id, approval_mode: nextApproval, params: nextParams });
  try {
    const resp = await api.patchSession(sess.id, { approval_mode: nextApproval, params: nextParams });
    if (resp?.session) store.upsertSessionSummary(resp.session);
    if (!quiet) {
      const msg = nextOn ? `Plan mode enabled (read-only, return: ${returnMode})` : `Plan mode exited (mode: ${nextApproval})`;
      announce(rootEl, msg);
      bridge?.showToast?.(msg, false);
    }
  } catch (err) {
    store.upsertSessionSummary({ id: sess.id, approval_mode: prevMode, params: prevParams });
    bridge?.showToast?.(err?.message || "Failed to update Plan mode.", true);
  }
}

/**
 * Activates iterative Goal mode (+ Supervised Autopilot), exiting read-only Plan mode if active.
 */
export async function activateGoalMode({ store, api, bridge, rootEl, quiet = false }) {
  const sess = store.getState().activeSession;
  if (!sess) return;
  const prevParams = sess.params ? { ...sess.params } : {};
  const prevMode = sess.approval_mode || "sandbox-auto";
  const nextMode = prevMode === "auto" ? "auto" : "sandbox-auto";
  const nextParams = { ...prevParams, goal_mode: true, autopilot: true, plan_mode: false };
  if (prevMode === "ask") nextParams.autopilot_return_mode = "ask";

  store.upsertSessionSummary({ id: sess.id, approval_mode: nextMode, params: nextParams });
  try {
    const resp = await api.patchSession(sess.id, { approval_mode: nextMode, params: nextParams });
    if (resp?.session) store.upsertSessionSummary(resp.session);
    if (!quiet) {
      const upgraded = prevMode !== nextMode ? ", mode: Sandbox Auto" : "";
      const msg = `Goal mode enabled (breakdown checklist, verified and supervised${upgraded})`;
      announce(rootEl, msg);
      bridge?.showToast?.(msg, false);
    }
  } catch (err) {
    store.upsertSessionSummary({ id: sess.id, approval_mode: prevMode, params: prevParams });
    bridge?.showToast?.(err?.message || "Failed to enable Goal mode.", true);
  }
}

/**
 * Switches the session system prompt preset, atomically exiting Plan mode first
 * when active (except when selecting "architect-planner") so resolveSystemPrompt
 * does not override the chosen preset.
 */
export async function activateSessionPreset({ store, api, bridge, rootEl, presetId, quiet = false }) {
  const sess = store.getState().activeSession;
  if (!sess || !presetId) return;
  const planOn = resolveSessionPlanMode(sess);
  const exitingPlan = planOn && presetId !== "architect-planner";
  if (!exitingPlan && sess.preset_id === presetId) return;

  const prevPreset = sess.preset_id || "coding-agent";
  const prevMode = sess.approval_mode || "sandbox-auto";
  const prevParams = sess.params ? { ...sess.params } : {};
  const patch = { preset_id: presetId };
  if (exitingPlan) {
    const returnMode = prevParams.plan_return_mode || (prevMode === "read-only" ? "sandbox-auto" : prevMode);
    patch.approval_mode = returnMode;
    patch.params = { ...prevParams, plan_mode: false, plan_return_mode: returnMode };
  }

  store.upsertSessionSummary({ id: sess.id, ...patch });
  try {
    const resp = await api.patchSession(sess.id, patch);
    if (resp?.session) store.upsertSessionSummary(resp.session);
    if (!quiet) {
      const presetName = (store.getState().presets || []).find((p) => p.id === presetId)?.name || presetId;
      const msg = exitingPlan ? `Preset: ${presetName} (exited Plan mode)` : `Preset: ${presetName}`;
      announce(rootEl, msg);
      bridge?.showToast?.(msg, false);
    }
  } catch (err) {
    store.upsertSessionSummary({ id: sess.id, preset_id: prevPreset, approval_mode: prevMode, params: prevParams });
    bridge?.showToast?.(err?.message || `Failed to switch to ${presetId} preset.`, true);
  }
}

/**
 * Resolves whether Supervised Autopilot execution is enabled for a session.
 * @param {Record<string, any> | null} session
 * @returns {boolean}
 */
function resolveSessionAutopilotEnabled(session) {
  return Boolean(session?.params?.autopilot);
}

/**
 * Toggles per-session autopilot via PATCH /v1/sessions/:id with optimistic rollback.
 */
export async function toggleSessionAutopilot({ store, api, bridge, rootEl }) {
  const state = store.getState();
  const sess = state.activeSession;
  if (!sess) return;
  const prevParams = sess.params ? { ...sess.params } : {};
  const prevMode = sess.approval_mode || "sandbox-auto";
  const nextAp = !resolveSessionAutopilotEnabled(sess);
  const nextParams = { ...prevParams, autopilot: nextAp };
  let nextMode = prevMode;
  let modeNote = "";
  if (nextAp) {
    if (prevMode === "ask" || prevMode === "read-only" || prevParams.plan_mode) {
      nextMode = "sandbox-auto";
      nextParams.plan_mode = false;
      nextParams.autopilot_return_mode = prevMode === "ask" ? "ask" : (prevParams.autopilot_return_mode || "");
      modeNote = "switched mode to Sandbox Auto";
    }
  } else if (prevParams.autopilot_return_mode === "ask" && prevMode === "sandbox-auto") {
    nextMode = "ask";
    nextParams.autopilot_return_mode = "";
    modeNote = "restored Ask mode";
  }
  const patchBody = nextMode !== prevMode ? { approval_mode: nextMode, params: nextParams } : { params: nextParams };
  store.upsertSessionSummary({ id: sess.id, approval_mode: nextMode, params: nextParams });
  try {
    const resp = await api.patchSession(sess.id, patchBody);
    if (resp?.session) store.upsertSessionSummary(resp.session);
    const msg = !nextAp
      ? (modeNote ? `Autopilot disabled (${modeNote})` : "Autopilot disabled for this chat")
      : modeNote
        ? `Autopilot enabled (${modeNote})`
        : "Autopilot enabled (unlimited steps and time, runs until goal complete, verified and supervised)";
    announce(rootEl, msg);
    bridge?.showToast?.(msg, false);
  } catch (err) {
    store.upsertSessionSummary({ id: sess.id, approval_mode: prevMode, params: prevParams });
    bridge?.showToast?.(err?.message || "Failed to toggle Autopilot.", true);
  }
}

/**
 * Toggles per-session web_enabled via PATCH /v1/sessions/:id with disk-lock guard.
 */
export async function toggleSessionWebAccess({ store, api, bridge, rootEl }) {
  const state = store.getState();
  const sess = state.activeSession;
  if (!sess) return;
  if (state.settings?.locked?.allow_web_tools === false) {
    bridge?.showToast?.("Web tools are disabled by disk-locked policy (locked.allow_web_tools=false).", true);
    return;
  }
  const prevParams = sess.params ? { ...sess.params } : {};
  const nextWeb = !resolveSessionWebEnabled(sess, state.settings);
  const nextParams = { ...prevParams, web_enabled: nextWeb };
  store.upsertSessionSummary({ id: sess.id, params: nextParams });
  try {
    const resp = await api.patchSession(sess.id, { params: nextParams });
    if (resp?.session) store.upsertSessionSummary(resp.session);
    const msg = nextWeb ? "Web access enabled for this chat" : "Web access disabled for this chat";
    announce(rootEl, msg);
    bridge?.showToast?.(msg, false);
  } catch (err) {
    store.upsertSessionSummary({ id: sess.id, params: prevParams });
    bridge?.showToast?.(err?.message || "Failed to toggle web tools.", true);
  }
}

function isAriaDisabled(btn) {
  return btn.getAttribute("aria-disabled") === "true";
}

function setAriaDisabled(btn, disabled) {
  if (disabled) btn.setAttribute("aria-disabled", "true");
  else btn.removeAttribute("aria-disabled");
}

function installFocusgroupFallback(toolbarEl, items) {
  if ("focusGroup" in HTMLElement.prototype || items.length === 0) return () => {};
  items.forEach((btn, idx) => { btn.tabIndex = idx === 0 ? 0 : -1; });

  const onFocusIn = (ev) => {
    const target = ev.target instanceof HTMLElement ? ev.target : null;
    if (!target || !items.includes(target)) return;
    items.forEach((btn) => { btn.tabIndex = btn === target ? 0 : -1; });
  };

  const onKeyDown = (ev) => {
    const active = ev.target instanceof HTMLElement ? ev.target : null;
    const idx = active ? items.indexOf(active) : -1;
    if (idx < 0) return;

    const rtl = getComputedStyle(toolbarEl).direction === "rtl";
    let nextIdx = -1;
    if (ev.key === "ArrowRight") nextIdx = (idx + (rtl ? -1 : 1) + items.length) % items.length;
    else if (ev.key === "ArrowLeft") nextIdx = (idx + (rtl ? 1 : -1) + items.length) % items.length;
    else if (ev.key === "Home") nextIdx = 0;
    else if (ev.key === "End") nextIdx = items.length - 1;
    else return;

    ev.preventDefault();
    items.forEach((btn, i) => { btn.tabIndex = i === nextIdx ? 0 : -1; });
    items[nextIdx].focus();
  };

  toolbarEl.addEventListener("focusin", onFocusIn);
  toolbarEl.addEventListener("keydown", onKeyDown);
  return () => {
    toolbarEl.removeEventListener("focusin", onFocusIn);
    toolbarEl.removeEventListener("keydown", onKeyDown);
  };
}

function upgradeToolbarHintTooltips(items) {
  if (
    !("interestForElement" in HTMLButtonElement.prototype) ||
    typeof CSS === "undefined" ||
    !CSS.supports("position-area", "block-start")
  ) {
    return () => {};
  }

  const created = [];
  items.forEach((btn, idx) => {
    const tipText = btn.getAttribute("title");
    if (!tipText) return;
    const tipId = `agent-tb-hint-${btn.id || idx}`;
    const tipEl = h("div", { id: tipId, popover: "hint", role: "tooltip", className: "agent-tb-hint", text: tipText });
    btn.setAttribute("interestfor", tipId);
    if (!btn.hasAttribute("aria-describedby") && tipText.trim() !== (btn.getAttribute("aria-label") || "").trim()) {
      btn.setAttribute("aria-describedby", tipId);
    }
    btn.removeAttribute("title");
    document.body.appendChild(tipEl);
    created.push(tipEl);
  });

  return () => {
    for (const el of created) el.remove();
  };
}

export function createComposerToolbar({ inputId, onOpenSlash, onOpenMention, onAttachClick, onToggleWeb, onToggleAutopilot, onTogglePlan, onToggleHost, onOpenPresets }) {
  const slashBtn = h("button", {
    id: "agent-slash-btn",
    type: "button",
    className: "agent-tb-btn agent-tb-icon",
    "aria-label": "Slash commands, skills & MCP",
    title: "Commands, skills & MCP (/)",
    on: { click: () => { if (!isAriaDisabled(slashBtn)) onOpenSlash?.(); } },
  }, iconSvg("slash"));

  const mentionBtn = h("button", {
    id: "agent-mention-btn",
    type: "button",
    className: "agent-tb-btn agent-tb-icon",
    "aria-label": "Reference files & chats",
    title: "Reference files & chats (@)",
    on: { click: () => { if (!isAriaDisabled(mentionBtn)) onOpenMention?.(); } },
  }, iconSvg("at"));

  const attachBtn = h("button", {
    id: "agent-attach-btn",
    type: "button",
    className: "agent-tb-btn agent-tb-icon",
    "aria-label": "Attach image or video",
    title: "Attach image or video",
    on: { click: () => { if (!isAriaDisabled(attachBtn)) onAttachClick?.(); } },
  }, iconSvg("paperclip"));

  const webLabelEl = h("span", { text: "Web" });
  const webBtn = h("button", {
    id: "agent-web-toggle-btn",
    type: "button",
    className: "agent-tb-btn agent-tb-toggle",
    "aria-pressed": "false",
    "aria-label": "Web search & fetch",
    title: "Toggle web search, fetch & download for this chat (/web)",
    on: { click: () => onToggleWeb?.() },
  }, iconSvg("globe"), webLabelEl);

  const autopilotLabelEl = h("span", { text: "Autopilot" });
  const autopilotBtn = h("button", {
    id: "agent-autopilot-toggle-btn",
    type: "button",
    className: "agent-tb-btn agent-tb-toggle",
    "aria-pressed": "false",
    "aria-label": "Supervised Autopilot mode",
    title: "Toggle supervised Autopilot execution (/autopilot)",
    on: { click: () => { if (!isAriaDisabled(autopilotBtn)) onToggleAutopilot?.(); } },
  }, iconSvg("autopilot"), autopilotLabelEl);

  const planBtn = h("button", {
    id: "agent-plan-toggle-btn",
    type: "button",
    className: "agent-tb-btn agent-tb-toggle",
    "aria-pressed": "false",
    "aria-label": "Read-only Plan mode",
    title: "Toggle read-only Plan mode (/plan)",
    on: { click: () => { if (!isAriaDisabled(planBtn)) onTogglePlan?.(); } },
  }, iconSvg("plan"), h("span", { text: "Plan" }));

  const hostBtn = h("button", {
    id: "agent-host-toggle-btn",
    type: "button",
    className: "agent-tb-btn agent-tb-toggle agent-tb-host",
    "aria-pressed": "false",
    "aria-label": "Host Mode: run outside the Seatbelt sandbox",
    title: "Toggle Host Mode (/host): file edits and shell commands may run on the live host; every outside-workspace action is screened by the Decision Model",
    on: { click: () => { if (!isAriaDisabled(hostBtn)) onToggleHost?.(); } },
  }, h("span", { "aria-hidden": "true", className: "agent-inline-icon" }, iconSvg("alert")), h("span", { text: "Host" }));

  const presetLabelEl = h("span", { text: "Coding Agent ▾" });
  const presetBtn = h("button", {
    id: "agent-preset-btn",
    type: "button",
    className: "agent-tb-btn agent-tb-preset",
    "aria-label": "System prompt preset: Coding Agent",
    title: "Switch system prompt preset (/preset)",
    on: { click: () => { if (!isAriaDisabled(presetBtn)) onOpenPresets?.(); } },
  }, presetLabelEl);

  const toolbarEl = h(
    "div",
    {
      className: "agent-composer-toolbar",
      role: "toolbar",
      focusgroup: "toolbar wrap",
      "aria-label": "Composer tools",
      "aria-controls": inputId || "agent-composer-input",
    },
    h("div", { className: "agent-toolbar-group is-inputs", role: "group", "aria-label": "Insert context" }, slashBtn, mentionBtn, attachBtn),
    h("span", { className: "agent-toolbar-sep", role: "separator", "aria-orientation": "vertical" }),
    h("div", { className: "agent-toolbar-group agent-mode-segment", role: "group", "aria-label": "Session capabilities" }, webBtn, planBtn, autopilotBtn, hostBtn),
    h("span", { className: "agent-toolbar-sep", role: "separator", "aria-orientation": "vertical" }),
    presetBtn
  );

  const items = [slashBtn, mentionBtn, attachBtn, webBtn, planBtn, autopilotBtn, hostBtn, presetBtn];
  const cleanupFocus = installFocusgroupFallback(toolbarEl, items);
  const cleanupTips = upgradeToolbarHintTooltips(items);

  return {
    el: toolbarEl,
    webBtn,
    planBtn,
    autopilotBtn,
    hostBtn,
    presetBtn,
    update({ session, settings, presets, storeState }) {
      const noSession = !session;
      const diskBlocked = settings?.locked?.allow_web_tools === false;
      const webOn = !noSession && resolveSessionWebEnabled(session, settings);
      webBtn.setAttribute("aria-pressed", webOn ? "true" : "false");
      setAriaDisabled(webBtn, noSession || diskBlocked);

      const planOn = !noSession && resolveSessionPlanMode(session);
      planBtn.setAttribute("aria-pressed", planOn ? "true" : "false");
      planBtn.classList.toggle("is-active", planOn);
      setAriaDisabled(planBtn, noSession);

      const apOn = !noSession && resolveSessionAutopilotEnabled(session);
      autopilotBtn.setAttribute("aria-pressed", apOn ? "true" : "false");
      autopilotBtn.classList.toggle("is-active", apOn);
      const apMode = session?.approval_mode || "";
      if (apOn && apMode === "ask") {
        autopilotLabelEl.textContent = "Autopilot (Ask)";
        autopilotBtn.setAttribute("aria-label", "Supervised Autopilot mode (approval mode is Ask Every Action)");
      } else if (apOn && apMode === "read-only") {
        autopilotLabelEl.textContent = "Autopilot (RO)";
        autopilotBtn.setAttribute("aria-label", "Supervised Autopilot mode (approval mode is Read-Only)");
      } else {
        autopilotLabelEl.textContent = "Autopilot";
        autopilotBtn.setAttribute("aria-label", "Supervised Autopilot mode");
      }
      setAriaDisabled(autopilotBtn, noSession);

      const hostOn = !noSession && resolveSessionHostMode(session, settings);
      hostBtn.setAttribute("aria-pressed", hostOn ? "true" : "false");
      hostBtn.classList.toggle("is-active", hostOn);
      const cap = resolveHostModeCapability(settings, storeState || null);
      hostBtn.title = cap.allowed
        ? (hostOn
          ? "Host Mode is ON: file edits and shell commands may run on the live host (/host to disable)"
          : "Toggle Host Mode (/host): run outside the Seatbelt sandbox, screened by the Decision Model")
        : cap.reason;
      hostBtn.setAttribute(
        "aria-label",
        hostOn ? "Host Mode is on: actions may run outside the Seatbelt sandbox" : "Host Mode: run outside the Seatbelt sandbox"
      );
      setAriaDisabled(hostBtn, noSession || !cap.allowed);

      const activePreset = (presets || []).find((p) => p.id === (session?.preset_id || "coding-agent"));
      const presetName = planOn ? "Architect / Planner (Plan)" : (activePreset?.name || "Coding Agent");
      presetLabelEl.textContent = `${presetName} ▾`;
      presetBtn.setAttribute(
        "aria-label",
        planOn ? "System prompt preset: Architect / Planner (auto-selected in Plan mode)" : `System prompt preset: ${presetName}`
      );
      setAriaDisabled(presetBtn, noSession);
      setAriaDisabled(slashBtn, noSession);
      setAriaDisabled(mentionBtn, noSession);
      setAriaDisabled(attachBtn, noSession);
    },
    destroy() {
      cleanupFocus();
      cleanupTips();
    },
  };
}
