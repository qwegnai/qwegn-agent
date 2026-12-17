/**
 * Compact Accessible Composer Toolbar (Modern Web Guidance toolbar + tooltip + switch).
 * Single tab stop via focusgroup="toolbar wrap" (with roving-tabindex fallback),
 * compact icon buttons for / / @ / Attach, per-session Web toggle (aria-pressed), and Preset menu.
 */

import { h, iconSvg } from "../dom.js";
import { announce } from "../platform.js";

/**
 * Resolves whether Web tools (web_search, web_fetch, download_file) are enabled for a session.
 * Disk-locked allow_web_tools=false overrides per-session params and ergonomic defaults.
 * @param {Record<string, any> | null} session
 * @param {Record<string, any> | null} settings
 * @returns {boolean}
 */
export function resolveSessionWebEnabled(session, settings) {
  if (settings?.locked?.allow_web_tools === false) return false;
  if (typeof session?.params?.web_enabled === "boolean") {
    return session.params.web_enabled;
  }
  return Boolean(settings?.ergonomic?.default_web_tools);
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

export function createComposerToolbar({ inputId, onOpenSlash, onOpenMention, onAttachClick, onToggleWeb, onOpenPresets }) {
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
    h("div", { className: "agent-toolbar-group", role: "group", "aria-label": "Insert context" }, slashBtn, mentionBtn, attachBtn),
    h("span", { className: "agent-toolbar-sep", role: "separator", "aria-orientation": "vertical" }),
    h("div", { className: "agent-toolbar-group", role: "group", "aria-label": "Session capabilities" }, webBtn, presetBtn)
  );

  const items = [slashBtn, mentionBtn, attachBtn, webBtn, presetBtn];
  const cleanupFocus = installFocusgroupFallback(toolbarEl, items);
  const cleanupTips = upgradeToolbarHintTooltips(items);

  return {
    el: toolbarEl,
    webBtn,
    presetBtn,
    update({ session, settings, presets }) {
      const noSession = !session;
      const diskBlocked = settings?.locked?.allow_web_tools === false;
      const webOn = !noSession && resolveSessionWebEnabled(session, settings);
      webBtn.setAttribute("aria-pressed", webOn ? "true" : "false");
      setAriaDisabled(webBtn, noSession || diskBlocked);

      const activePreset = (presets || []).find((p) => p.id === (session?.preset_id || "coding-agent"));
      const presetName = activePreset?.name || "Coding Agent";
      presetLabelEl.textContent = `${presetName} ▾`;
      presetBtn.setAttribute("aria-label", `System prompt preset: ${presetName}`);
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
