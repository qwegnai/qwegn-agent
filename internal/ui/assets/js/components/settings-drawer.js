/**
 * Usage-Grouped Agent Settings Slide-Over Drawer.
 * Native <dialog class="agent-drawer-dialog" closedby="none"> with in-dialog
 * view-transition drill-downs, Decision-Model-gated sandbox controls, masked env vars,
 * internal live region, and inert dirty cancel guard.
 */

import { h } from "../dom.js";
import { announce, bindInterestTriggers } from "../platform.js";
import { buildMainSettingsGroups } from "./settings-groups.js";
import { createSettingsSubviews } from "./settings-subviews.js";

export function createSettingsDrawer(container, store, api, bridge, callbacks) {
  let fullAccessConfirmOnConfirm = null;
  let fullAccessConfirmOnCancel = null;
  let snapshot = null;
  let isDirty = false;
  let saving = false;
  let activeView = "main";
  let envDelta = { set: {}, del: [], hasErrors: false };
  const touched = new Set();
  const focusReturnMap = new WeakMap();

  const liveEl = h("p", { id: "agent-settings-live", className: "sr-only agent-dialog-live", role: "status", "aria-live": "polite", "aria-atomic": "true" });
  const closeBtn = h("button", {
    id: "agent-settings-close-btn",
    type: "button",
    className: "btn btn-sm",
    autofocus: true,
    text: "Close",
    on: {
      click: () => {
        if (isDirty) {
          setDirtyBarVisible(true);
          keepBtn.focus();
          return;
        }
        setActiveViewInstant("main");
        if (dialogEl.open) dialogEl.close();
      },
    },
  });
  const pathCodeEl = h("code", { id: "agent-settings-path", className: "mono", text: "~/.qwg/agent/settings.json" });
  const formErrorEl = h("p", { id: "agent-settings-form-error", className: "agent-field-error", role: "alert", hidden: true });
  const dirtyMsgEl = h("span", { id: "agent-settings-dirty-msg", text: "Unsaved changes will be lost." });
  const discardBtn = h("button", { id: "agent-settings-discard-btn", type: "button", className: "btn btn-danger btn-sm", "aria-describedby": "agent-settings-dirty-msg", text: "Discard" });
  const keepBtn = h("button", { id: "agent-settings-keep-btn", type: "button", className: "btn btn-sm", "aria-describedby": "agent-settings-dirty-msg", text: "Keep Editing" });
  const dirtyBarEl = h("div", { id: "agent-settings-dirty-bar", className: "agent-dirty-confirm", dataset: { visible: "false" }, inert: true }, dirtyMsgEl, discardBtn, keepBtn);
  const saveBtn = h("button", { id: "agent-settings-save-btn", type: "submit", className: "btn btn-primary btn-sm", text: "Save Agent Settings" });

  function announceLocal(msg, politeness = "polite") {
    liveEl.setAttribute("aria-live", politeness);
    liveEl.textContent = "";
    window.setTimeout(() => { liveEl.textContent = msg; }, 10);
    announce(callbacks.rootEl, msg, politeness);
  }

  function currentCapFromStore(settings = snapshot) {
    const hCap = store.getState().health?.sandbox;
    if (hCap && typeof hCap.override_allowed === "boolean") return hCap;
    return settings?.sandbox_capability || null;
  }

  function setActiveViewInstant(nextView, focusFn) {
    mainViewEl.dataset.active = nextView === "main" ? "true" : "false";
    mainViewEl.inert = nextView !== "main";
    for (const [key, v] of Object.entries(subviews.views)) {
      const isAct = key === nextView;
      v.root.dataset.active = isAct ? "true" : "false";
      v.root.inert = !isAct;
    }
    activeView = nextView;
    saveBtn.hidden = nextView === "vault";
    focusFn?.();
  }

  function runViewSwitch(nextView, dir, focusFn) {
    const apply = () => setActiveViewInstant(nextView, focusFn);
    const reduced = window.matchMedia?.("(prefers-reduced-motion: reduce)")?.matches;
    if (!reduced && typeof document.startViewTransition === "function") {
      try {
        document.startViewTransition({ update: apply, types: [dir] });
        return;
      } catch (_) {
        // Fallback when types option is unsupported.
      }
    }
    apply();
  }

  const subviews = createSettingsSubviews({
    api,
    store,
    onBack: () => {
      const origin = focusReturnMap.get(dialogEl) || null;
      runViewSwitch("main", "backward", () => {
        if (origin?.isConnected) origin.focus({ preventScroll: true });
        else closeBtn.focus({ preventScroll: true });
      });
      announceLocal("Returned to Agent Settings.");
    },
    onEnvDeltaChange: (delta) => {
      envDelta = delta;
      recomputeDirty();
    },
    onOpenVault: () => {
      subviews.open("vault", snapshot);
      runViewSwitch("vault", "forward", () => subviews.views.vault?.heading.focus({ preventScroll: true }));
      announceLocal("Opened Secrets Vault.");
    },
    onVaultSummaryChange: (vs) => mainGroups.setVaultSummary(vs),
    onAnnounce: announceLocal,
  });

  const mainGroups = buildMainSettingsGroups({
    canLoadDecisionModel: typeof bridge?.openSwitchModelModal === "function",
    onOpenSubview: (name, triggerBtn, opts = {}) => {
      if (triggerBtn) focusReturnMap.set(dialogEl, triggerBtn);
      subviews.open(name, snapshot, opts);
      runViewSwitch(name, "forward", () => subviews.views[name]?.heading.focus({ preventScroll: true }));
      announceLocal(`Opened ${subviews.views[name]?.heading.textContent || name}.`);
    },
    onLoadDecisionModel: () => {
      if (typeof bridge?.openSwitchModelModal === "function") {
        bridge.openSwitchModelModal("decision");
      } else {
        announceLocal("Open the Engine Model Switcher to load a Decision Model.", "assertive");
      }
    },
    onDirtyChange: () => {
      formErrorEl.hidden = true;
      recomputeDirty();
    },
    onSandboxBlocked: (reason) => {
      formErrorEl.hidden = false;
      formErrorEl.textContent = reason;
      announceLocal(reason, "assertive");
    },
    onRequestFullAccessConfirm: (onConfirm, onCancel) => {
      fullAccessConfirmOnConfirm = onConfirm;
      fullAccessConfirmOnCancel = onCancel;
      fullAccessConfirmDialog.returnValue = "";
      fullAccessConfirmDialog.showModal();
    },
  });

  const mainViewEl = h("div", { id: "agent-settings-main-view", className: "agent-settings-view", dataset: { active: "true" } }, ...mainGroups.groups);
  const stackEl = h(
    "div",
    { className: "agent-settings-dialog-stack" },
    mainViewEl,
    ...Object.values(subviews.views).map((v) => v.root)
  );

  const formEl = h("form", { id: "agent-settings-form", novalidate: true }, stackEl, formErrorEl, dirtyBarEl, h("div", { className: "agent-drawer-foot" }, saveBtn));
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

  // Full Access escalation confirmation (nested modal inside the drawer dialog).
  const fullAccessConfirmDialog = h(
    "dialog",
    {
      id: "agent-confirm-full-access",
      className: "agent-dialog agent-confirm-full-access-dialog",
      closedby: "closerequest",
      "aria-labelledby": "agent-confirm-full-access-title",
    },
    h("h1", { id: "agent-confirm-full-access-title", className: "agent-modal-title", text: "Enable Full Access?" }),
    h("p", {
      className: "agent-modal-body",
      text: "This unlocks the disk policy key locked.allow_full_access. Full Access sessions run commands outside Seatbelt with no Decision Model rails. Destructive commands (rm -rf, git push, sudo) still raise approval cards, and hard red-lines stay enforced. Any local process can change this key through the settings API.",
    }),
    h(
      "form",
      { method: "dialog", className: "agent-modal-foot" },
      h("button", { type: "submit", value: "cancel", className: "btn btn-sm", autofocus: true, text: "Cancel" }),
      h("button", { type: "submit", value: "confirm", className: "btn btn-danger btn-sm", text: "Enable Full Access" })
    )
  );
  dialogEl.appendChild(fullAccessConfirmDialog);
  fullAccessConfirmDialog.addEventListener("close", () => {
    if (fullAccessConfirmDialog.returnValue === "confirm") fullAccessConfirmOnConfirm?.();
    else fullAccessConfirmOnCancel?.();
  });

  const probePopover = document.createElement("div");
  probePopover.popover = "hint";
  const hintUnsupported = probePopover.popover !== "hint";
  const tipCleanups = mainGroups.tipPairs.map(({ btn, tip }) => {
    const onBefore = (ev) => { if (hintUnsupported && ev.newState === "open") tip.popover = "auto"; };
    const onToggle = (ev) => { btn.setAttribute("aria-expanded", ev.newState === "open" ? "true" : "false"); };
    tip.addEventListener("beforetoggle", onBefore);
    tip.addEventListener("toggle", onToggle);
    return () => { tip.removeEventListener("beforetoggle", onBefore); tip.removeEventListener("toggle", onToggle); };
  });

  function setDirtyBarVisible(visible) {
    dirtyBarEl.dataset.visible = visible ? "true" : "false";
    dirtyBarEl.inert = !visible;
  }

  function setFieldError(key, msg) {
    const entry = mainGroups.fields.get(key);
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
    const { spec, input } = mainGroups.fields.get(key);
    const val = input.value.trim();
    if (spec.int) {
      const n = Number(val);
      return Number.isInteger(n) && n >= spec.min && n <= spec.max ? "" : `Enter an integer between ${spec.min} and ${spec.max}.`;
    }
    if (spec.nullableFloat) {
      if (val === "") return "";
      const n = Number(val);
      return Number.isFinite(n) && n >= spec.min && n <= spec.max ? "" : `Leave empty or enter a value from ${spec.min}.0 to ${spec.max}.0.`;
    }
    if (spec.maxBytes) {
      return new TextEncoder().encode(input.value).byteLength <= spec.maxBytes ? "" : `Prompt must be <= ${spec.maxBytes.toLocaleString()} bytes.`;
    }
    return "";
  }

  function buildChangedPatch() {
    if (!snapshot?.ergonomic) return {};
    const patch = mainGroups.readPatch(snapshot.ergonomic, snapshot.locked || {});
    if (Object.keys(envDelta.set).length > 0) patch.shell_env_vars_set = envDelta.set;
    if (envDelta.del.length > 0) patch.shell_env_vars_delete = envDelta.del;
    return patch;
  }

  function recomputeDirty() {
    isDirty = Object.keys(buildChangedPatch()).length > 0 || envDelta.hasErrors;
    if (!isDirty) setDirtyBarVisible(false);
  }

  function populateFromSettings(settings) {
    if (!settings) return;
    snapshot = settings;
    pathCodeEl.textContent = settings.settings_path || "~/.qwg/agent/settings.json";
    mainGroups.populate(settings, currentCapFromStore(settings));
    subviews.resetEnvDrafts(settings);
    for (const key of mainGroups.fields.keys()) setFieldError(key, "");
    formErrorEl.hidden = true;
    formErrorEl.textContent = "";
    touched.clear();
    isDirty = false;
    setDirtyBarVisible(false);
  }

  async function refreshOnOpen() {
    try {
      const fresh = await api.getSettings();
      store.setSettings(fresh);
      populateFromSettings(fresh);
      if (activeView !== "main") subviews.open(activeView, fresh);
    } catch (err) {
      announceLocal(err?.message || "Could not load Agent settings.", "assertive");
    }
    api.listSecrets?.().then((vs) => mainGroups.setVaultSummary(vs)).catch(() => {});
  }

  for (const [key, { input }] of mainGroups.fields.entries()) {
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
    if (activeView !== "main") {
      if (ev.cancelable) ev.preventDefault();
      runViewSwitch("main", "backward", () => closeBtn.focus({ preventScroll: true }));
      return;
    }
    if (!isDirty) return;
    if (ev.cancelable) ev.preventDefault();
    setDirtyBarVisible(true);
    keepBtn.focus();
    announceLocal("Unsaved settings changes. Keep editing or discard.");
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
    for (const key of mainGroups.fields.keys()) {
      const msg = validateField(key);
      setFieldError(key, msg);
      if (msg && !firstInvalid) firstInvalid = mainGroups.fields.get(key).input;
    }
    if (firstInvalid) {
      if (activeView !== "main") runViewSwitch("main", "backward", () => firstInvalid.focus());
      else firstInvalid.focus();
      announceLocal("Fix highlighted validation errors before saving.", "assertive");
      return;
    }
    if (subviews.getEnvDelta().hasErrors) {
      announceLocal("Fix highlighted environment variable errors before saving.", "assertive");
      return;
    }
    const patch = buildChangedPatch();
    if (Object.keys(patch).length === 0) {
      announceLocal("No changes to save.");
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
      if (activeView === "env") subviews.open("env", updated);
      announceLocal("Agent settings saved.");
      bridge?.showToast?.("Agent settings saved", false);
    } catch (err) {
      const msg =
        err?.code === "DECISION_MODEL_REQUIRED"
          ? err?.message || "Load a Decision Model before disabling the Seatbelt sandbox."
          : err?.code === "SETTING_LOCKED"
            ? err?.message || "Security policy keys are disk-locked and cannot be changed over HTTP."
            : err?.message || "Failed to save Agent settings.";
      if (err?.details?.sandbox_capability) mainGroups.updateSandboxCapability(err.details.sandbox_capability);
      formErrorEl.hidden = false;
      formErrorEl.textContent = msg;
      announceLocal(msg, "assertive");
    } finally {
      saving = false;
      saveBtn.removeAttribute("aria-disabled");
      saveBtn.textContent = "Save Agent Settings";
    }
  };
  formEl.addEventListener("submit", onSubmit);

  const observer = new MutationObserver(() => {
    if (dialogEl.open && !isDirty) refreshOnOpen();
  });
  observer.observe(dialogEl, { attributes: true, attributeFilter: ["open"] });

  return {
    open(viewName = "main", opts = {}) {
      if (!dialogEl.open) dialogEl.showModal();
      refreshOnOpen().then(() => {
        if (viewName && viewName !== "main" && subviews.views[viewName]) {
          subviews.open(viewName, snapshot, opts);
          runViewSwitch(viewName, "forward", () => subviews.views[viewName].heading.focus({ preventScroll: true }));
        }
      });
    },
    update(state) {
      if (state.settings && (!snapshot || (!isDirty && state.settings.updated_at !== snapshot.updated_at))) {
        populateFromSettings(state.settings);
      } else if (state.health?.sandbox) {
        mainGroups.updateSandboxCapability(state.health.sandbox);
      }
    },
    destroy() {
      observer.disconnect();
      for (const cleanup of tipCleanups) cleanup();
      dialogEl.removeEventListener("cancel", onCancel);
      discardBtn.removeEventListener("click", onDiscard);
      keepBtn.removeEventListener("click", onKeep);
      formEl.removeEventListener("submit", onSubmit);
      if (dialogEl.open) dialogEl.close();
      container.replaceChildren();
    },
  };
}
