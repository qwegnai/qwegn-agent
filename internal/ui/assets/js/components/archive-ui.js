/**
 * Conversation archiving UI primitives (Spec 03 §4.2):
 * shared PATCH helper, ephemeral undo toast, and the read-only banner
 * mounted above the transcript while the active session is archived.
 */

import { h, formatRelativeTime } from "../dom.js";
import { announce } from "../platform.js";

/**
 * Patches a session's archived flag and merges the server summary into the store.
 * @param {ReturnType<import("../api.js").createAgentApi>} api
 * @param {ReturnType<import("../store.js").createAgentStore>} store
 * @param {string} sessionId
 * @param {boolean} archived
 * @returns {Promise<{ ok: boolean, session?: Record<string, any> | null, message?: string }>}
 */
export async function patchSessionArchived(api, store, sessionId, archived) {
  try {
    const res = await api.patchSession(sessionId, { archived });
    const session = res?.session || null;
    if (session) store.upsertSessionSummary(session);
    return { ok: true, session };
  } catch (err) {
    return { ok: false, message: err?.message || (archived ? "Failed to archive session." : "Failed to unarchive session.") };
  }
}

/**
 * Ephemeral bottom-right toast with a single action button (Undo archive).
 * @param {HTMLElement} rootEl
 */
export function createArchiveToast(rootEl) {
  let el = null;
  let timer = 0;
  function hide() {
    window.clearTimeout(timer);
    timer = 0;
    if (el) { el.remove(); el = null; }
  }
  function show(message, actionLabel, onAction, timeoutMs = 6000) {
    hide();
    const actionBtn = h("button", {
      type: "button",
      className: "btn btn-sm agent-archive-toast-action",
      text: actionLabel,
      on: { click: () => { hide(); onAction?.(); } },
    });
    el = h("div", { className: "agent-archive-toast", role: "status" },
      h("span", { className: "agent-archive-toast-text", text: message }),
      actionBtn
    );
    rootEl.appendChild(el);
    timer = window.setTimeout(hide, timeoutMs);
  }
  return {
    show,
    hide,
    destroy() { hide(); },
  };
}

/**
 * Read-only banner shown above the transcript while the active session is archived.
 * @param {{
 *   rootEl: HTMLElement,
 *   parentEl: HTMLElement,
 *   anchorEl: HTMLElement,
 *   api: ReturnType<import("../api.js").createAgentApi>,
 *   store: ReturnType<import("../store.js").createAgentStore>,
 *   onUnarchived?: (session: Record<string, any>) => void,
 * }} opts
 */
export function createArchivedBanner(opts) {
  const { rootEl, parentEl, anchorEl, api, store, onUnarchived } = opts;
  const textEl = h("span", { className: "agent-archive-banner-text", text: "" });
  const unarchiveBtn = h("button", {
    type: "button",
    className: "btn btn-sm agent-archive-banner-unarchive",
    text: "Unarchive",
    on: {
      click: async () => {
        const id = store.getState().activeSessionId;
        if (!id) return;
        const res = await patchSessionArchived(api, store, id, false);
        if (!res.ok) {
          announce(rootEl, res.message || "Failed to unarchive session.", "assertive");
          return;
        }
        announce(rootEl, "Conversation restored to active sessions");
        onUnarchived?.(res.session);
      },
    },
  });
  const el = h("div", { className: "agent-archive-banner", role: "status", hidden: true }, textEl, unarchiveBtn);
  parentEl.insertBefore(el, anchorEl);

  function update(state) {
    const session = state.activeSession;
    const isArchived = Boolean(session && session.status === "archived");
    el.hidden = !isArchived;
    if (isArchived) {
      const when = session.archived_at ? formatRelativeTime(session.archived_at) : "";
      textEl.textContent = when
        ? `This conversation was archived ${when} — unarchive to continue.`
        : "This conversation is archived — unarchive to continue.";
    }
  }

  const unsub = store.subscribe((state, reason) => {
    if (reason === "sessions" || reason === "session" || reason === "hydrate" || reason === "init") update(state);
  });
  update(store.getState());

  return {
    update,
    destroy() {
      unsub();
      el.remove();
    },
  };
}