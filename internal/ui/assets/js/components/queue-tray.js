/**
 * Pending Queue & Mid-Turn Steering Tray above the composer.
 * Supports promoting a queued follow-up to Steer (next tool boundary), editing in-place, or deleting.
 */

import { h, replaceContent } from "../dom.js";
import { announce } from "../platform.js";

/**
 * Mounts the compact queue tray inside composerForm.
 * @param {{ api: any, store: any, bridge: any, rootEl: HTMLElement, onEditItem: (item: any) => void }} opts
 */
export function createQueueTray({ api, store, bridge, rootEl, onEditItem }) {
  const headCountEl = h("span", { className: "agent-queue-head-count mono" });
  const headEl = h("div", { className: "agent-queue-head" }, h("span", { text: "Queued messages" }), headCountEl);
  const listEl = h("div", { className: "agent-queue-list" });
  const trayEl = h("div", { id: "agent-queue-tray", className: "agent-queue-tray", hidden: true }, headEl, listEl);

  async function mutate(fn, errMsg) {
    try { await fn(); }
    catch (err) {
      const msg = err?.message || errMsg;
      bridge?.showToast?.(msg, true);
      announce(rootEl, msg, "assertive");
    }
  }

  function update(state) {
    const sessId = state?.activeSession?.id || "";
    const queue = Array.isArray(state?.queue) ? state.queue : [];
    if (!sessId || queue.length === 0) {
      trayEl.hidden = true;
      listEl.replaceChildren();
      return;
    }

    trayEl.hidden = false;
    const steerCount = queue.filter((q) => q.mode === "steer").length;
    headCountEl.textContent = steerCount > 0 ? `${queue.length} pending (${steerCount} steer)` : `${queue.length} queued`;

    replaceContent(
      listEl,
      queue.map((item) => {
        const isSteer = item.mode === "steer";
        const pill = h("span", {
          className: `agent-queue-pill mono ${isSteer ? "is-steer" : "is-queue"}`,
          text: isSteer ? "⚡ Steer next" : "Queued",
        });
        const text = h("span", { className: "agent-queue-text", text: item.content || "[context attached]", title: item.content || "" });

        const btns = [];
        if (!isSteer) {
          btns.push(h("button", {
            type: "button",
            className: "agent-icon-btn",
            "aria-label": "Steer after current tool",
            title: "Steer right after current tool finishes",
            on: { click: () => mutate(() => api.updateQueuedMessage(sessId, item.id, { mode: "steer" }), "Failed to steer message.") },
          }, "⚡"));
        }
        btns.push(
          h("button", {
            type: "button",
            className: "agent-icon-btn",
            "aria-label": "Edit queued message",
            title: "Move back into composer to edit",
            on: {
              click: () => mutate(async () => {
                await api.deleteQueuedMessage(sessId, item.id);
                onEditItem?.(item);
              }, "Failed to edit queued message."),
            },
          }, "✎"),
          h("button", {
            type: "button",
            className: "agent-icon-btn",
            "aria-label": "Delete queued message",
            title: "Remove from queue",
            on: { click: () => mutate(() => api.deleteQueuedMessage(sessId, item.id), "Failed to remove queued message.") },
          }, "×")
        );

        return h("div", { className: "agent-queue-item", dataset: { itemId: item.id } }, pill, text, h("div", { className: "agent-queue-actions" }, btns));
      })
    );
  }

  return {
    el: trayEl,
    update,
    destroy: () => listEl.replaceChildren(),
  };
}
