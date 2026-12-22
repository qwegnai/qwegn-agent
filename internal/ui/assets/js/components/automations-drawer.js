/**
 * Slide-over <dialog id="agent-automations-dialog"> coordinating View A (List),
 * View B (Inspector), and View C (Manual Form) with a 3-level focus-return stack.
 */

import { h, replaceContent } from "../dom.js";
import { createAutomationsInspector } from "./automations-inspector.js";
import { createAutomationsForm } from "./automations-form.js";

const FILTERS = [
  ["all", "All"],
  ["enabled", "Enabled"],
  ["disabled", "Disabled"],
  ["paused", "Paused"],
];

export function createAutomationsDrawer(rootEl, { store, api, bridge, controller, toolDialogs, onSelectSession }) {
  let activeView = "list"; // "list" | "inspector" | "form"
  let activeFilter = "all";
  let searchQuery = "";
  let selectedId = "";
  let openerEl = null;
  let lastListCardId = "";

  const liveEl = h("div", { className: "agent-dialog-live sr-only", role: "status", "aria-live": "polite" });
  const titleEl = h("h1", { id: "agent-automations-title", className: "agent-modal-title", text: "Automations" });
  const summaryEl = h("p", { className: "agent-auto-card-meta", text: "" });
  const listContainer = h("div", { className: "agent-auto-cards" });

  const searchInput = h("input", {
    type: "search",
    className: "input select-sm",
    placeholder: "Search automations…",
    "aria-label": "Search automations",
  });
  searchInput.addEventListener("input", () => {
    searchQuery = searchInput.value.trim().toLowerCase();
    renderList(store.getState());
  });

  const chipEls = FILTERS.map(([key, label]) => {
    const btn = h("button", {
      type: "button",
      className: "agent-auto-filter-chip",
      "aria-pressed": key === activeFilter ? "true" : "false",
      text: label,
      on: {
        click: () => {
          activeFilter = key;
          for (const c of chipEls) c.btn.setAttribute("aria-pressed", c.key === activeFilter ? "true" : "false");
          renderList(store.getState());
        },
      },
    });
    return { key, btn };
  });

  const newManualBtn = h("button", {
    type: "button",
    className: "btn btn-primary btn-sm",
    text: "+ New Manual",
    on: { click: () => openForm(null) },
  });

  const closeBtn = h("button", {
    type: "button",
    className: "btn btn-sm",
    "aria-label": "Close Automations drawer",
    text: "Close",
    on: { click: () => attemptClose() },
  });

  const viewListEl = h(
    "section",
    { className: "agent-auto-view", dataset: { view: "list", active: "true" } },
    h(
      "div",
      { className: "agent-auto-toolbar" },
      h("div", { className: "agent-auto-chips", role: "toolbar", "aria-label": "Filter automations" }, chipEls.map((c) => c.btn)),
      h("search", null, searchInput)
    ),
    summaryEl,
    listContainer
  );

  const inspector = createAutomationsInspector({
    api,
    bridge,
    controller,
    toolDialogs,
    onBack: () => switchView("list"),
    onEdit: (auto) => openForm(auto),
    onDeleted: () => switchView("list"),
    onOpenSession: async (sessionId) => {
      close();
      await onSelectSession?.(sessionId);
    },
  });

  const form = createAutomationsForm({
    store,
    api,
    bridge,
    onCancel: () => {
      if (selectedId) switchView("inspector");
      else switchView("list");
    },
    onSaved: async (saved) => {
      store.upsertAutomation(saved);
      selectedId = saved.id;
      await openInspector(saved.id);
    },
  });

  const dialog = h(
    "dialog",
    {
      id: "agent-automations-dialog",
      className: "agent-dialog agent-drawer-dialog",
      closedby: "any",
      "aria-labelledby": "agent-automations-title",
    },
    liveEl,
    h(
      "header",
      { className: "agent-modal-head" },
      titleEl,
      h("div", { className: "agent-row-actions" }, newManualBtn, closeBtn)
    ),
    viewListEl,
    inspector.el,
    form.el
  );
  rootEl.appendChild(dialog);

  dialog.addEventListener("cancel", (ev) => {
    if (activeView === "form" && form.isDirty()) {
      ev.preventDefault();
      form.requestDiscardConfirm();
      return;
    }
    if (activeView !== "list") {
      ev.preventDefault();
      switchView("list");
    }
  });

  dialog.addEventListener("close", () => {
    store.setAutomationsDrawerOpen(false);
    controller.syncGlobalStream();
    if (openerEl && openerEl.isConnected) openerEl.focus();
  });

  function switchView(next) {
    activeView = next;
    const isList = next === "list";
    const isInsp = next === "inspector";
    const isForm = next === "form";
    viewListEl.hidden = !isList;
    inspector.el.hidden = !isInsp;
    form.el.hidden = !isForm;
    viewListEl.dataset.active = isList ? "true" : "false";
    inspector.el.dataset.active = isInsp ? "true" : "false";
    form.el.dataset.active = isForm ? "true" : "false";
    dialog.setAttribute("closedby", isForm ? "closerequest" : "any");
    titleEl.textContent = isForm ? "Edit Automation" : (isInsp ? "Automation Inspector" : "Automations");
    newManualBtn.hidden = !isList;
    if (isList) {
      renderList(store.getState());
      const ret = lastListCardId ? listContainer.querySelector(`[data-auto-id="${lastListCardId}"]`) : null;
      if (ret) ret.focus();
    }
  }

  function renderList(state) {
    const sum = state.automationSummary;
    if (sum) {
      summaryEl.textContent = `Workers: ${sum.active_runs}/${sum.max_concurrency} · Watches: ${sum.watched_dirs}/${sum.global_watch_budget}${sum.low_power ? " · Low Power" : ""}${sum.interactive_busy ? " · Yielding to chat" : ""}`;
    } else {
      summaryEl.textContent = "";
    }
    const items = Array.from((state.automationsById || new Map()).values())
      .filter((a) => {
        if (activeFilter === "enabled" && !a.enabled) return false;
        if (activeFilter === "disabled" && (a.enabled || a.auto_paused_reason)) return false;
        if (activeFilter === "paused" && !a.auto_paused_reason) return false;
        if (searchQuery && !a.name.toLowerCase().includes(searchQuery) && !a.trigger_type.toLowerCase().includes(searchQuery)) return false;
        return true;
      })
      .sort((a, b) => a.name.localeCompare(b.name));

    if (items.length === 0) {
      replaceContent(listContainer, [h("p", { className: "agent-auto-menu-sub", text: "No automations match this filter." })]);
      return;
    }
    replaceContent(listContainer, items.map((a) => {
      const tone = a.auto_paused_reason ? "error" : (a.enabled ? "ok" : "muted");
      const badgeText = a.auto_paused_reason ? "⚠ Auto-Paused" : (a.enabled ? "● Enabled" : "○ Disabled");
      return h(
        "article",
        { className: "agent-auto-card" },
        h(
          "div",
          { className: "agent-auto-card-head" },
          h("button", {
            type: "button",
            className: "agent-auto-dock-row-btn agent-auto-row-focus",
            dataset: { autoId: a.id },
            on: { click: () => { lastListCardId = a.id; openInspector(a.id); } },
          }, h("strong", { text: a.name || "Untitled" })),
          h("span", { className: "agent-auto-badge", dataset: { tone }, text: badgeText })
        ),
        h(
          "div",
          { className: "agent-auto-card-meta" },
          h("span", { text: a.trigger_type }),
          h("span", { text: a.policy_mode }),
          a.workspace_path ? h("span", { className: "mono", text: a.workspace_path }) : null
        )
      );
    }));
  }

  async function openInspector(id) {
    selectedId = id;
    switchView("inspector");
    await inspector.load(id);
  }

  function openForm(existing) {
    form.load(existing);
    switchView("form");
  }

  function showDialog() {
    if (!dialog.open) {
      openerEl = document.activeElement instanceof HTMLElement ? document.activeElement : null;
      if (typeof dialog.showModal === "function") dialog.showModal();
      else dialog.setAttribute("open", "");
    }
    store.setAutomationsDrawerOpen(true);
    controller.syncGlobalStream();
    controller.refreshAutomations();
  }

  function attemptClose() {
    if (activeView === "form" && form.isDirty()) {
      form.requestDiscardConfirm();
      return;
    }
    close();
  }

  function close() {
    if (dialog.open) {
      if (typeof dialog.close === "function") dialog.close("cancel");
      else dialog.removeAttribute("open");
    }
  }

  return {
    open(automationId = "") {
      showDialog();
      if (automationId) openInspector(automationId);
      else switchView("list");
    },
    openNewManual() {
      showDialog();
      openForm(null);
    },
    close,
    update(state) {
      if (dialog.open && activeView === "list") renderList(state);
    },
    destroy() {
      close();
      dialog.remove();
    },
  };
}
