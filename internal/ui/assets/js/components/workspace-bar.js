/**
 * Workspace Picker, Session Title Editor & 1-Click "Authorize for Engine Vault" Banner (Spec 03 §4.3).
 */

import { buildSessionTabUrl, h, iconSvg, replaceContent } from "../dom.js";
import { announce } from "../platform.js";
import { createAttachedFolders } from "./attached-folders.js";

const MAX_ENGINE_ALLOWED_ROOTS = 32;

/**
 * Mounts the main header (expand-sidebar button + editable session title) and Workspace Bar.
 * @param {HTMLElement} container
 * @param {ReturnType<import("../store.js").createAgentStore>} store
 * @param {ReturnType<import("../api.js").createAgentApi>} api
 * @param {Record<string, any>} bridge
 * @param {{ rootEl: HTMLElement }} callbacks
 */
export function createWorkspaceBar(container, store, api, bridge, callbacks) {
  let authorizing = false;
  let applyingWorkspace = false;
  let lastSyncedSessionId = null;
  let lastSyncedWorkspace = "";
  let lastSyncedTitle = "";
  let lastDatalistKey = "";

  const expandSidebarBtn = h("button", {
    id: "agent-expand-sidebar-btn", type: "button", className: "agent-icon-btn",
    "aria-label": "Expand sessions sidebar", "aria-expanded": "false", "aria-controls": "agent-sidebar", title: "Expand sessions sidebar", hidden: true,
    on: {
      click: () => {
        if (typeof window !== "undefined" && (callbacks.rootEl?.clientWidth || window.innerWidth) <= 900) {
          callbacks.rootEl.classList.add("is-mobile-sidebar-open");
          callbacks.rootEl.querySelector("#agent-collapse-sidebar-btn")?.focus();
          return;
        }
        store.setSidebarCollapsed(false);
        expandSidebarBtn.hidden = true;
        callbacks.rootEl.querySelector("#agent-collapse-sidebar-btn")?.focus();
      },
    },
  }, iconSvg("panel-left-open"));

  const headingEl = h("h1", {
    id: "agent-main-heading",
    className: "sr-only",
    text: "Agent Conversation",
  });

  const titleInput = h("input", {
    id: "agent-session-title-input",
    type: "text",
    className: "agent-title-input",
    placeholder: "Untitled session",
    maxlength: "120",
  });

  const wsInput = h("input", {
    id: "agent-workspace-input",
    name: "workspace_root",
    type: "text",
    list: "agent-workspace-datalist",
    className: "input mono select-sm agent-ws-input",
    placeholder: "/Users/you/Developer/project",
    autocorrect: "off",
    autocapitalize: "none",
    spellcheck: "false",
  });

  const wsDatalist = h("datalist", { id: "agent-workspace-datalist" });

  const applyBtn = h("button", {
    id: "agent-workspace-apply-btn",
    type: "submit",
    className: "btn btn-primary btn-sm",
    hidden: true,
    text: "Apply",
  });

  const browseBtn = h("button", {
    id: "agent-workspace-browse-btn",
    type: "button",
    className: "btn btn-sm",
    text: "Change…",
    title: "Change primary workspace folder (OS picker includes New Folder)",
  });

  const mountVaultBtn = h("button", {
    id: "agent-vault-mount-btn",
    type: "button",
    className: "btn btn-sm",
    hidden: true,
    text: "Memory Pack…",
    title: "Inspect, mount, or index a .qwcache / Vault v2 Memory Pack for this workspace",
    on: {
      click: async () => {
        const session = store.getState().activeSession;
        const ws = session?.workspace_root;
        if (!ws) return;
        if (typeof bridge?.openMemoryPackModal !== "function") {
          bridge?.showToast?.("Open in Qwegn.app (/ui?tab=agent) to inspect, mount, or index Memory Packs, or run: qwg index <folder> -m <model>", false);
          return;
        }
        if (!session.vault_authorized && typeof bridge?.fetchFreshEngineSettings === "function" && typeof bridge?.saveEngineSettings === "function") {
          await onAuthorizeVault();
        }
        if (store.getState().activeSession?.vault_authorized) bridge.openMemoryPackModal(ws);
      },
    },
  });

  const attachedFolders = createAttachedFolders({
    store, api, bridge, rootEl: callbacks.rootEl,
    onError: (msg) => setWsError(msg),
  });

  const wsForm = h(
    "form",
    { id: "agent-workspace-form", className: "agent-workspace-form", "aria-label": "Workspace selection" },
    h("label", { for: "agent-workspace-input", className: "agent-field-label", text: "Workspace" }),
    wsInput,
    wsDatalist,
    h("div", { className: "agent-workspace-picker-btns" }, applyBtn, browseBtn, attachedFolders.button, mountVaultBtn)
  );

  const attachedRootsRow = attachedFolders.rowEl;

  const busyHintEl = h("p", {
    id: "agent-ws-busy-hint",
    className: "agent-ws-busy-note",
    hidden: true,
    text: "Stop the active turn before changing workspace.",
  });

  const wsErrorEl = h("p", {
    id: "agent-ws-error",
    className: "agent-field-error",
    role: "alert",
    hidden: true,
  });

  const authBtn = h("button", {
    id: "agent-vault-auth-btn",
    type: "button",
    className: "btn btn-sm",
    text: "Authorize Memory Pack",
  });

  const vaultAuthBanner = h(
    "div",
    {
      id: "agent-vault-auth-banner",
      className: "agent-vault-auth-banner",
      role: "region",
      "aria-label": "Memory Pack authorization",
      hidden: true,
    },
    h(
      "span",
      { className: "agent-banner-text" },
      h("span", { "aria-hidden": "true", className: "agent-inline-icon" }, iconSvg("alert")),
      " Workspace not authorized in Qwegn Engine for Memory Pack (.qwcache)."
    ),
    authBtn
  );

  const artCountEl = h("span", { className: "agent-art-count", text: "0" });
  const artifactsBtn = h("button", { id: "agent-artifacts-toggle-btn", type: "button", className: "btn btn-sm agent-artifacts-toggle-btn", "aria-expanded": "false", "aria-controls": "agent-artifact-panel", title: "Toggle Artifacts panel (Alt+Shift+A)", hidden: true, on: { click: () => store.setArtifactPanelOpen(!store.getState().artifactPanelOpen) } }, "Artifacts", artCountEl);
  const openTabBtn = h("a", { id: "agent-open-session-tab-btn", className: "btn btn-sm agent-open-tab-btn", target: "_blank", rel: "noopener noreferrer", hidden: true, "aria-label": "Open conversation in new browser tab", title: "Open conversation in new browser tab" }, iconSvg("external-link"), h("span", { text: "New Tab" }));
  const barEl = h("div", { className: "agent-workspace-bar" }, h("div", { className: "agent-main-head" }, expandSidebarBtn, headingEl, h("label", { for: "agent-session-title-input", className: "sr-only", text: "Session title" }), titleInput, artifactsBtn, openTabBtn), wsForm, attachedRootsRow, busyHintEl, wsErrorEl, vaultAuthBanner);

  container.replaceChildren(barEl);

  function setWsError(message) {
    if (!message) {
      wsErrorEl.hidden = true;
      wsErrorEl.textContent = "";
      wsInput.removeAttribute("aria-invalid");
      wsInput.removeAttribute("aria-describedby");
      return;
    }
    wsErrorEl.hidden = false;
    wsErrorEl.textContent = message;
    wsInput.setAttribute("aria-invalid", "true");
    wsInput.setAttribute("aria-describedby", "agent-ws-error");
  }

  const commitTitleRename = async () => {
    const session = store.getState().activeSession;
    if (!session) return;
    const prevTitle = session.title || "";
    const nextTitle = titleInput.value.trim();
    if (!nextTitle || nextTitle === prevTitle) {
      titleInput.value = prevTitle;
      return;
    }

    // Optimistic title update with rollback on PATCH failure (Spec 03 §5.4).
    store.upsertSessionSummary({ id: session.id, title: nextTitle });
    try {
      const resp = await api.patchSession(session.id, { title: nextTitle });
      if (resp?.session) store.upsertSessionSummary(resp.session);
      lastSyncedTitle = nextTitle;
    } catch (err) {
      store.upsertSessionSummary({ id: session.id, title: prevTitle });
      titleInput.value = prevTitle;
      bridge?.showToast?.(err?.message || "Failed to rename session.", true);
    }
  };

  const onTitleKeydown = (ev) => {
    if (ev.key === "Enter") {
      ev.preventDefault();
      titleInput.blur();
    } else if (ev.key === "Escape") {
      titleInput.value = store.getState().activeSession?.title || "";
      titleInput.blur();
    }
  };
  titleInput.addEventListener("blur", commitTitleRename);
  titleInput.addEventListener("keydown", onTitleKeydown);

  function syncApplyVisibility(session = store.getState().activeSession) {
    const dirty = Boolean(session) && wsInput.value.trim() !== lastSyncedWorkspace;
    applyBtn.hidden = !dirty;
  }

  const onWsInput = () => {
    setWsError("");
    syncApplyVisibility();
  };
  wsInput.addEventListener("input", onWsInput);

  const onWsKeydown = (ev) => {
    if (ev.key === "Escape") {
      wsInput.value = lastSyncedWorkspace;
      setWsError("");
      syncApplyVisibility();
      wsInput.blur();
    }
  };
  wsInput.addEventListener("keydown", onWsKeydown);

  async function applyWorkspacePath(rawPath, { createIfMissing = false } = {}) {
    if (applyBtn.getAttribute("aria-disabled") === "true" || applyingWorkspace) {
      return;
    }
    const session = store.getState().activeSession;
    if (!session) return;
    setWsError("");

    applyingWorkspace = true;
    applyBtn.setAttribute("aria-disabled", "true");
    browseBtn.disabled = true;
    try {
      let targetPath = "";
      let vaultAuthorized = false;
      if (rawPath !== "") {
        let res = await api.validateWorkspace(rawPath);
        if (createIfMissing && (!res?.exists || !res?.is_dir) && String(res?.deny_reason || "").includes("does not exist")) {
          res = await api.createWorkspace(rawPath);
        }
        if (!res?.exists || !res?.is_dir || !res?.agent_allowed) {
          setWsError(res?.deny_reason || "Workspace directory is invalid or not allowed.");
          wsInput.focus();
          return;
        }
        targetPath = res.canonical_path || rawPath;
        vaultAuthorized = Boolean(res.vault_authorized);
      }

      const patched = await api.patchSession(session.id, { workspace_root: targetPath });
      if (patched?.session) {
        store.upsertSessionSummary({
          ...patched.session,
          vault_authorized: targetPath ? (patched.session.vault_authorized ?? vaultAuthorized) : false,
        });
      }
      wsInput.value = targetPath;
      lastSyncedWorkspace = targetPath;
      syncApplyVisibility(session);
      announce(
        callbacks.rootEl,
        targetPath ? `Workspace set to ${targetPath}` : "Workspace cleared"
      );
    } catch (err) {
      setWsError(err?.message || "Failed to update workspace.");
      wsInput.focus();
    } finally {
      applyingWorkspace = false;
      update(store.getState());
    }
  }

  const onWsSubmit = async (ev) => {
    ev.preventDefault();
    await applyWorkspacePath(wsInput.value.trim(), { createIfMissing: true });
  };
  wsForm.addEventListener("submit", onWsSubmit);

  const onWsBrowse = async () => {
    if (applyingWorkspace || browseBtn.disabled) return;
    const session = store.getState().activeSession;
    if (!session) return;
    setWsError("");
    browseBtn.disabled = true;
    browseBtn.textContent = "Opening…";
    try {
      const res = await api.pickWorkspace(wsInput.value.trim(), "Select or create working directory");
      if (res?.cancelled) return;
      const chosen = res?.canonical_path || res?.path || "";
      if (chosen) wsInput.value = chosen;
      if (res && res.agent_allowed === false) {
        setWsError(res.deny_reason || "Selected folder is not allowed by workspace policy.");
        return;
      }
      if (chosen) {
        await applyWorkspacePath(chosen, { createIfMissing: false });
      }
    } catch (err) {
      setWsError(err?.message || "Failed to open OS folder picker.");
    } finally {
      browseBtn.textContent = "Change…";
      update(store.getState());
    }
  };
  browseBtn.addEventListener("click", onWsBrowse);

  const onAuthorizeVault = async () => {
    if (authorizing) return;
    const session = store.getState().activeSession;
    const canonicalPath = session?.workspace_root;
    if (!canonicalPath) return;

    if (
      typeof bridge?.fetchFreshEngineSettings !== "function" ||
      typeof bridge?.saveEngineSettings !== "function"
    ) {
      bridge?.showToast?.("Engine Settings bridge unavailable in standalone mode.", true);
      return;
    }

    authorizing = true;
    authBtn.setAttribute("aria-disabled", "true");
    authBtn.textContent = "Authorizing…";

    try {
      const fresh = await bridge.fetchFreshEngineSettings();
      const existing = Array.isArray(fresh?.allowedWorkspaceRoots)
        ? fresh.allowedWorkspaceRoots.filter((r) => typeof r === "string")
        : [];
      const deduped = existing.includes(canonicalPath) ? existing : [...existing, canonicalPath];
      if (deduped.length > MAX_ENGINE_ALLOWED_ROOTS) {
        throw new Error(`Engine allows at most ${MAX_ENGINE_ALLOWED_ROOTS} authorized workspace roots.`);
      }
      await bridge.saveEngineSettings({ ...fresh, allowedWorkspaceRoots: deduped });
      const check = await api.validateWorkspace(canonicalPath);
      if (check?.vault_authorized) {
        store.upsertSessionSummary({ id: session.id, vault_authorized: true });
        announce(callbacks.rootEl, "Workspace authorized for Engine Vault");
        bridge?.showToast?.("Workspace authorized for Engine Vault", false);
      } else {
        throw new Error("Engine did not confirm Vault authorization for this workspace.");
      }
    } catch (err) {
      const msg = err?.message || "Failed to authorize workspace for Engine Vault.";
      bridge?.showToast?.(msg, true);
      announce(callbacks.rootEl, msg, "assertive");
    } finally {
      authorizing = false;
      authBtn.removeAttribute("aria-disabled");
      authBtn.textContent = "Authorize Memory Pack";
    }
  };
  authBtn.addEventListener("click", onAuthorizeVault);

  function update(state) {
    expandSidebarBtn.hidden = !state.sidebarCollapsed;
    expandSidebarBtn.setAttribute("aria-expanded", state.sidebarCollapsed ? "false" : "true");

    const session = state.activeSession;
    const isBusy =
      !session ||
      applyingWorkspace ||
      session.status === "running" ||
      session.status === "awaiting_approval";

    if (session) {
      if (session.id !== lastSyncedSessionId || session.workspace_root !== lastSyncedWorkspace) {
        if (document.activeElement !== wsInput || session.id !== lastSyncedSessionId) {
          wsInput.value = session.workspace_root || "";
          lastSyncedWorkspace = session.workspace_root || "";
        }
        setWsError("");
      }
      if (session.id !== lastSyncedSessionId || session.title !== lastSyncedTitle) {
        if (document.activeElement !== titleInput || session.id !== lastSyncedSessionId) {
          titleInput.value = session.title || "";
          lastSyncedTitle = session.title || "";
        }
      }
      lastSyncedSessionId = session.id;
    } else {
      lastSyncedSessionId = null;
      lastSyncedWorkspace = "";
      lastSyncedTitle = "";
      wsInput.value = "";
      titleInput.value = "";
    }

    syncApplyVisibility(session);
    titleInput.disabled = !session;
    artifactsBtn.hidden = !session;
    artifactsBtn.setAttribute("aria-expanded", state.artifactPanelOpen ? "true" : "false");
    artCountEl.textContent = String(state.artifactCount || state.artifactsById?.size || 0);
    openTabBtn.hidden = !session;
    if (session?.id) openTabBtn.setAttribute("href", buildSessionTabUrl(session.id));
    browseBtn.disabled = isBusy;
    applyBtn.setAttribute("aria-disabled", isBusy ? "true" : "false");
    const showBusyNote = Boolean(isBusy && session);
    busyHintEl.hidden = !showBusyNote;
    if (showBusyNote) {
      applyBtn.setAttribute("aria-describedby", "agent-ws-busy-hint");
      applyBtn.removeAttribute("title");
    } else {
      applyBtn.removeAttribute("aria-describedby");
    }

    const hasWorkspace = Boolean(session?.workspace_root);
    const vaultAuthorized = Boolean(session?.vault_authorized);
    const canAuthVault =
      typeof bridge?.fetchFreshEngineSettings === "function" &&
      typeof bridge?.saveEngineSettings === "function";
    mountVaultBtn.hidden = !hasWorkspace;
    vaultAuthBanner.hidden = !(canAuthVault && hasWorkspace && !vaultAuthorized);
    attachedFolders.update(state);

    const suggestions = Array.from(
      new Set([
        ...(state.recentWorkspaces || []),
        ...(state.settings?.locked?.allowed_workspace_roots || []),
      ])
    );
    const datalistKey = suggestions.join("\0");
    if (datalistKey !== lastDatalistKey) {
      lastDatalistKey = datalistKey;
      replaceContent(
        wsDatalist,
        suggestions.map((p) => h("option", { value: p }))
      );
    }
  }

  function destroy() {
    titleInput.removeEventListener("blur", commitTitleRename);
    titleInput.removeEventListener("keydown", onTitleKeydown);
    wsInput.removeEventListener("input", onWsInput);
    wsInput.removeEventListener("keydown", onWsKeydown);
    wsForm.removeEventListener("submit", onWsSubmit);
    browseBtn.removeEventListener("click", onWsBrowse);
    attachedFolders.destroy();
    authBtn.removeEventListener("click", onAuthorizeVault);
    container.replaceChildren();
  }

  return { update, destroy };
}
