/**
 * Connection & Mode Status Bar component (Spec 03 §4.1).
 * Single post-mount status toolbar with degraded-sidecar toggletip, disk "auto" sentinel,
 * post-mount reconnect/429 quota recovery, and Plain Chat switch.
 */

import { h, iconSvg } from "../dom.js";
import { announce, bindInterestTriggers } from "../platform.js";

const CONNECTION_META = {
  "agent-online": { label: "Agent Online", dotClass: "dot dot-active" },
  reconnecting: { label: "Reconnecting…", dotClass: "dot dot-prefill" },
  disconnected: { label: "Agent Disconnected", dotClass: "dot dot-error" },
  "403-remote": { label: "Localhost Only (403)", dotClass: "dot dot-error" },
  "plain-chat-offline": { label: "Agent Offline", dotClass: "dot" },
};

/**
 * Mounts the Agent Status Bar into container.
 * @param {HTMLElement} container
 * @param {ReturnType<import("../store.js").createAgentStore>} store
 * @param {ReturnType<import("../api.js").createAgentApi>} api
 * @param {Record<string, any>} bridge
 * @param {{ rootEl: HTMLElement, onReconnect: () => void }} callbacks
 */
export function createStatusBar(container, store, api, bridge, callbacks) {
  let prevConnectionState = "";
  let lastArtOpen = false;

  const dotEl = h("span", { className: "dot dot-active", "aria-hidden": "true" });
  const connLabelEl = h("span", { id: "agent-conn-label", text: "Agent Online" });
  const connPillEl = h(
    "span",
    { id: "agent-conn-pill", className: "status-pill agent-conn-pill", dataset: { state: "agent-online" } },
    dotEl,
    connLabelEl
  );

  const reconnectBtn = h("button", {
    id: "agent-reconnect-btn",
    type: "button",
    className: "btn btn-sm",
    hidden: true,
    text: "Retry",
    on: {
      click: () => callbacks.onReconnect(),
    },
  });

  const sidecarTipEl = h("div", {
    id: "agent-sidecar-warn-tip",
    popover: "hint",
    role: "tooltip",
    className: "agent-tooltip",
    text: "Decision Model is not loaded. Sandbox Auto falls back to Ask for shell commands.",
  });

  const sidecarWarnBtn = h(
    "button",
    {
      id: "agent-sidecar-warn-btn",
      type: "button",
      className: "agent-warn-pill",
      interestfor: "agent-sidecar-warn-tip",
      popovertarget: "agent-sidecar-warn-tip",
      popovertargetaction: "show",
      "aria-expanded": "false",
    },
    h("span", { "aria-hidden": "true", className: "agent-inline-icon" }, iconSvg("alert")),
    h("span", { text: "Decision Model Off" }),
    h("span", { className: "agent-warn-pill-sub", text: "Ask fallback" })
  );

  const loadSidecarBtn = h("button", {
    id: "agent-load-sidecar-btn",
    type: "button",
    className: "btn btn-sm",
    hidden: typeof bridge?.openSwitchModelModal !== "function",
    text: "Load Decision…",
    on: {
      click: () => {
        if (typeof bridge?.openSwitchModelModal === "function") {
          bridge.openSwitchModelModal("decision");
        }
      },
    },
  });

  const sidecarWarnWrap = h(
    "span",
    { id: "agent-sidecar-warn-wrap", className: "agent-toggletip-wrap", hidden: true },
    sidecarWarnBtn,
    sidecarTipEl,
    loadSidecarBtn
  );

  const modeSelect = h(
    "select",
    {
      id: "agent-mode-select",
      name: "approval_mode",
      className: "select select-sm",
    },
    h("option", { value: "auto", disabled: true, hidden: true, text: "Auto (Disk)" }),
    h("option", { value: "read-only", text: "Read-Only" }),
    h("option", { value: "ask", text: "Ask Every Action" }),
    h("option", { value: "sandbox-auto", text: "Sandbox Auto" }),
    h("option", { value: "full-access", text: "Full Access" })
  );
  modeSelect.title = "Session approval mode. Full Access requires locked.allow_full_access=true in ~/.qwg/agent/settings.json (disk opt-in).";

  const autoBadgeEl = h("span", {
    id: "agent-status-auto-badge",
    className: "agent-auto-badge",
    dataset: { tone: "muted" },
    "aria-hidden": "true",
    hidden: true,
    text: "0",
  });

  const automationsBtn = h(
    "button",
    {
      id: "agent-open-automations-btn",
      type: "button",
      className: "btn btn-sm",
      on: { click: () => callbacks.onOpenAutomations?.("") },
    },
    "Automations",
    autoBadgeEl
  );

  const settingsBtn = h("button", {
    id: "agent-open-settings-btn",
    type: "button",
    className: "btn btn-sm",
    command: "show-modal",
    commandfor: "agent-settings-dialog",
    text: "Agent Settings",
  });

  const artIconEl = h("span", { className: "agent-inline-icon", "aria-hidden": "true" }, iconSvg("panel-right-open"));
  const artBadgeEl = h("span", {
    id: "agent-status-art-badge",
    className: "agent-auto-badge",
    dataset: { tone: "muted" },
    "aria-hidden": "true",
    text: "0",
  });
  const artifactsBtn = h(
    "button",
    {
      id: "agent-artifacts-toggle-btn",
      type: "button",
      className: "btn btn-sm agent-artifacts-toggle-btn",
      "aria-expanded": "false",
      "aria-controls": "agent-artifact-panel",
      title: "Toggle Artifacts & Scratchpad split panel (Alt+Shift+A)",
      on: { click: () => store.setArtifactPanelOpen(!store.getState().artifactPanelOpen) },
    },
    artIconEl,
    h("span", { text: "Artifacts" }),
    artBadgeEl
  );

  const switchPlainBtn = h("button", {
    id: "agent-switch-plain-btn",
    type: "button",
    className: "btn btn-sm",
    hidden: typeof bridge?.switchToPlainChat !== "function",
    text: "Plain Chat",
    on: {
      click: () => {
        if (typeof bridge?.switchToPlainChat === "function") {
          bridge.switchToPlainChat("user");
        }
      },
    },
  });

  const sseNoticeText = h("span", { className: "agent-sse-notice-text" });
  const sseReconnectBtn = h("button", {
    type: "button",
    className: "btn btn-sm",
    text: "Reconnect",
    on: { click: () => callbacks.onReconnect() },
  });
  const sseNoticeBar = h(
    "div",
    { id: "agent-sse-notice", className: "agent-sse-notice", role: "status", hidden: true },
    sseNoticeText,
    sseReconnectBtn
  );

  const toolbarEl = h(
    "div",
    {
      className: "agent-status-bar",
      role: "toolbar",
      "aria-label": "Agent connection and policy controls",
    },
    h("div", { className: "agent-status-group" }, connPillEl, reconnectBtn, sidecarWarnWrap),
    h(
      "div",
      { className: "agent-status-controls" },
      h("span", { className: "agent-mode-control" }, h("label", { for: "agent-mode-select", className: "agent-field-label", text: "Mode" }), modeSelect),
      automationsBtn,
      settingsBtn,
      artifactsBtn,
      switchPlainBtn
    )
  );

  const wrapEl = h("div", { className: "agent-status-region" }, toolbarEl, sseNoticeBar);
  container.replaceChildren(wrapEl);
  bindInterestTriggers(wrapEl);

  const onModeChange = async () => {
    const state = store.getState();
    const session = state.activeSession;
    if (!session || state.modeUpdating) return;
    const prevMode = session.approval_mode || "sandbox-auto";
    const nextMode = modeSelect.value;
    if (nextMode === "auto" || nextMode === prevMode) {
      modeSelect.value = prevMode;
      return;
    }

    store.setModeUpdating(true);
    try {
      const resp = await api.patchSession(session.id, { approval_mode: nextMode });
      if (resp?.session) {
        store.upsertSessionSummary(resp.session);
      }
      announce(callbacks.rootEl, `Tool mode set to ${nextMode}`);
    } catch (err) {
      modeSelect.value = prevMode;
      const msg = err?.message || "Failed to update approval mode.";
      bridge?.showToast?.(msg, true);
      announce(callbacks.rootEl, msg, "assertive");
    } finally {
      store.setModeUpdating(false);
    }
  };
  modeSelect.addEventListener("change", onModeChange);

  function update(state) {
    const meta = CONNECTION_META[state.connectionState] || CONNECTION_META["agent-online"];
    connPillEl.dataset.state = state.connectionState;
    dotEl.className = meta.dotClass;
    const labelText =
      state.connectionState === "agent-online"
        ? meta.label
        : state.connectionDetail || meta.label;
    connLabelEl.textContent = labelText;

    if (prevConnectionState && prevConnectionState !== state.connectionState) {
      announce(
        callbacks.rootEl,
        labelText,
        state.connectionState === "disconnected" || state.connectionState === "403-remote"
          ? "assertive"
          : "polite"
      );
    }
    prevConnectionState = state.connectionState;

    const showRetry =
      state.connectionState === "disconnected" ||
      state.connectionState === "reconnecting" ||
      state.connectionState === "plain-chat-offline";
    reconnectBtn.hidden = !showRetry;

    const showSseNotice = state.ssePausedReason === "SSE_QUOTA_EXCEEDED";
    sseNoticeBar.hidden = !showSseNotice;
    if (showSseNotice) {
      sseNoticeText.textContent =
        state.connectionDetail || "Live stream paused (max 8 concurrent Agent tabs).";
    }

    const sidecar = state.health?.sidecar;
    const sidecarDegraded =
      state.connectionState === "agent-online" &&
      (Boolean(state.sidecarWarning) || Boolean(sidecar?.degraded) || sidecar?.loaded === false);
    sidecarWarnWrap.hidden = !sidecarDegraded;
    if (sidecarDegraded) {
      sidecarTipEl.textContent =
        state.sidecarWarning?.message ||
        sidecar?.reason ||
        "Decision Model is not loaded. Sandbox Auto falls back to Ask for shell commands.";
    }

    const session = state.activeSession;
    const mode = session?.approval_mode || state.settings?.ergonomic?.default_approval_mode || "sandbox-auto";
    const fullAccessAllowed = state.settings?.locked?.allow_full_access === true;
    const faOpt = modeSelect.querySelector('option[value="full-access"]');
    if (faOpt) faOpt.disabled = !fullAccessAllowed;
    modeSelect.value = mode === "full-access" && !fullAccessAllowed ? "ask" : mode;
    const isBusy = state.modeUpdating || !session;
    modeSelect.disabled = isBusy;

    const enabledAutos = Array.from((state.automationsById || new Map()).values()).filter((a) => a.enabled).length;
    const activeAutoRuns = state.automationSummary?.active_runs || 0;
    autoBadgeEl.textContent = activeAutoRuns > 0 ? `${enabledAutos} / ${activeAutoRuns} active` : String(enabledAutos);
    autoBadgeEl.dataset.tone = activeAutoRuns > 0 || enabledAutos > 0 ? "ok" : "muted";
    autoBadgeEl.hidden = !state.sidebarCollapsed;
    automationsBtn.setAttribute(
      "aria-label",
      state.sidebarCollapsed
        ? `Automations (${enabledAutos} enabled${activeAutoRuns > 0 ? `, ${activeAutoRuns} running` : ""})`
        : "Automations"
    );

    const artOpen = Boolean(state.artifactPanelOpen);
    if (artOpen !== lastArtOpen) {
      lastArtOpen = artOpen;
      artIconEl.replaceChildren(iconSvg(artOpen ? "panel-right-close" : "panel-right-open"));
    }
    const artCount = state.artifactCount || state.artifactsById?.size || 0;
    artifactsBtn.setAttribute("aria-expanded", artOpen ? "true" : "false");
    artifactsBtn.setAttribute("aria-label", `Artifacts (${artCount})`);
    artBadgeEl.textContent = String(artCount);
    artBadgeEl.dataset.tone = artCount > 0 ? "ok" : "muted";
  }

  function destroy() {
    modeSelect.removeEventListener("change", onModeChange);
    container.replaceChildren();
  }

  return { update, destroy };
}
