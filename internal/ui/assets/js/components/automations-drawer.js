/**
 * Slide-over <dialog id="agent-automations-dialog"> coordinating View A (List),
 * View B (Inspector), and View C (Manual Form) inside .agent-drawer-sheet
 * with view transitions, a 3-level focus-return stack, and selector fallback.
 */

import { h, replaceContent } from "../dom.js";
import { createAutomationsInspector } from "./automations-inspector.js";
import { createAutomationsForm } from "./automations-form.js";
import { graphSpecToDagData } from "./subagent-dag.js";

const FILTERS = [
  ["all", "All"],
  ["enabled", "Active"],
  ["disabled", "Draft"],
  ["paused", "Auto-Paused"],
];

function shortWorkspace(p) {
  if (!p) return "";
  const parts = String(p).replace(/\/+$/, "").split("/").filter(Boolean);
  return parts.length > 2 ? `…/${parts.slice(-2).join("/")}` : p;
}

const TRIGGER_LABELS = {
  interval: "Interval",
  cron: "Schedule",
  fs_watch: "File watch",
  webhook: "Webhook",
  oneshot: "One-shot",
};

const POLICY_LABELS = { "sandbox-auto": "Sandbox (Auto)", "read-only": "Read-Only", ask: "Ask" };

function autoStatePill(auto) {
  if (auto.auto_paused_reason) return { tone: "error", label: "Auto-Paused" };
  if (auto.enabled) return { tone: "ok", label: "Active" };
  return { tone: "warn", label: "Draft" };
}

export function createAutomationsDrawer(rootEl, { store, api, bridge, controller, toolDialogs, onSelectSession, onGuideAutomation }) {
  let activeView = "list"; // "list" | "inspector" | "form"
  let activeFilter = "all";
  let searchQuery = "";
  let selectedId = "";
  let lastListSig = "";
  let openerEl = null;
  const focusStack = []; // [{ view, autoId, triggerEl }]

  const liveEl = h("div", { className: "agent-dialog-live sr-only", role: "status", "aria-live": "polite" });
  const titleEl = h("h1", { id: "agent-automations-title", className: "agent-drawer-title", text: "Automations" });
  const summaryEl = h("p", { className: "agent-auto-summary", text: "" });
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

  const guideBtn = h("button", {
    id: "agent-auto-guide-btn",
    type: "button",
    className: "btn btn-primary btn-sm",
    text: "+ New Automation",
    title: "Guided plain-English setup with trigger derivation & Pre-Save Review",
    on: {
      click: async () => {
        close();
        await onGuideAutomation?.();
      },
    },
  });

  const newManualBtn = h("button", {
    id: "agent-auto-new-btn",
    type: "button",
    className: "btn btn-sm",
    text: "Manual…",
    title: "Advanced: configure trigger JSON manually",
    on: { click: () => openForm(null, newManualBtn) },
  });

  const closeBtn = h("button", {
    id: "agent-auto-close-btn",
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
      { className: "agent-auto-filter-bar" },
      h("search", null, searchInput),
      h("div", { className: "agent-auto-chips", role: "toolbar", "aria-label": "Filter automations" }, chipEls.map((c) => c.btn))
    ),
    summaryEl,
    listContainer
  );

  const inspector = createAutomationsInspector({
    api,
    bridge,
    controller,
    toolDialogs,
    onBack: () => popView(),
    onEdit: (auto, triggerEl) => openForm(auto, triggerEl),
    onDeleted: () => {
      focusStack.length = 0;
      selectedId = "";
      switchView("list", () => {
        const firstCard = listContainer.querySelector("[data-auto-id]");
        if (firstCard instanceof HTMLElement) firstCard.focus();
        else if (newManualBtn.isConnected) newManualBtn.focus();
      });
    },
    onOpenSession: async (sessionId) => {
      close();
      await onSelectSession?.(sessionId);
    },
  });

  const form = createAutomationsForm({
    store,
    api,
    bridge,
    onCancel: () => popView(),
    onGuideAutomation: onGuideAutomation ? () => { close(); void onGuideAutomation(); } : null,
    onSaved: async (saved) => {
      store.upsertAutomation(saved);
      selectedId = saved.id;
      await openInspector(saved.id, null, false);
    },
  });

  const sheetEl = h(
    "div",
    { className: "agent-drawer-sheet" },
    liveEl,
    h(
      "header",
      { className: "agent-drawer-head" },
      titleEl,
      h("div", { className: "agent-row-actions" }, guideBtn, newManualBtn, closeBtn)
    ),
    viewListEl,
    inspector.el,
    form.el
  );

  const dialog = h(
    "dialog",
    {
      id: "agent-automations-dialog",
      className: "agent-dialog agent-drawer-dialog",
      closedby: "any",
      "aria-labelledby": "agent-automations-title",
    },
    sheetEl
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
      popView();
    }
  });

  dialog.addEventListener("close", () => {
    focusStack.length = 0;
    store.setAutomationsDrawerOpen(false);
    controller.syncGlobalStream();
    if (openerEl && openerEl.isConnected) openerEl.focus();
  });

  function switchView(next, restoreFocus = null) {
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
    titleEl.textContent = isForm ? (form.isEditing() ? "Edit Automation" : "New Automation") : (isInsp ? "Automation Inspector" : "Automations");
    guideBtn.hidden = !isList;
    newManualBtn.hidden = !isList;
    if (isList) {
      lastListSig = "";
      renderList(store.getState());
    }
    if (restoreFocus) restoreFocus();
  }

  function popView() {
    const prev = focusStack.pop();
    const targetView = prev?.view || "list";
    switchView(targetView, () => {
      if (prev?.triggerEl && prev.triggerEl.isConnected) {
        prev.triggerEl.focus();
        return;
      }
      if (targetView === "list" && prev?.autoId) {
        const safeId = typeof CSS !== "undefined" && typeof CSS.escape === "function" ? CSS.escape(prev.autoId) : String(prev.autoId).replace(/"/g, "");
        const fallback = listContainer.querySelector(`[data-auto-id="${safeId}"]`);
        if (fallback) fallback.focus();
      }
    });
  }

  function renderList(state) {
    const sum = state.automationSummary;
    if (sum) {
      const parts = [`Workers ${sum.active_runs}/${sum.max_concurrency}`, `Watches ${sum.watched_dirs}/${sum.global_watch_budget}`];
      if (sum.low_power) parts.push("Low power");
      if (sum.interactive_busy) parts.push("Yielding to chat");
      summaryEl.textContent = parts.join("  ");
      summaryEl.title = "Active background worker slots and filesystem watch directories";
    } else {
      summaryEl.textContent = "";
      summaryEl.title = "";
    }
    const allItems = Array.from((state.automationsById || new Map()).values());
    const items = allItems
      .filter((a) => {
        if (activeFilter === "enabled" && !a.enabled) return false;
        if (activeFilter === "disabled" && (a.enabled || a.auto_paused_reason)) return false;
        if (activeFilter === "paused" && !a.auto_paused_reason) return false;
        if (searchQuery && !a.name.toLowerCase().includes(searchQuery) && !a.trigger_type.toLowerCase().includes(searchQuery)) return false;
        return true;
      })
      .sort((a, b) => a.name.localeCompare(b.name));

    const sig = `${activeFilter}|${searchQuery}|${items.map((a) => `${a.id}:${a.enabled}:${a.auto_paused_reason || ""}:${a.revision}:${a.graph_spec_json ? 1 : 0}`).join(";")}`;
    if (sig === lastListSig) return;
    lastListSig = sig;
    const focusedAutoId = document.activeElement instanceof HTMLElement ? document.activeElement.dataset?.autoId || "" : "";

    if (allItems.length === 0) {
      replaceContent(listContainer, [
        h("p", { className: "agent-auto-menu-sub", text: "No automations yet. Create one to run tasks on a schedule or file change." }),
        h("button", { type: "button", className: "btn btn-sm", text: "Create Automation", on: { click: () => { close(); void onGuideAutomation?.(); } } }),
      ]);
      return;
    }
    if (items.length === 0) {
      replaceContent(listContainer, [
        h("p", { className: "agent-auto-menu-sub", text: "No automations match this filter." }),
        h("button", { type: "button", className: "btn btn-sm", text: "Clear Filters", on: { click: () => {
          activeFilter = "all"; searchQuery = ""; searchInput.value = "";
          for (const c of chipEls) c.btn.setAttribute("aria-pressed", c.key === "all" ? "true" : "false");
          renderList(store.getState());
        } } }),
      ]);
      return;
    }
    replaceContent(listContainer, items.map((a) => {
      const pill = autoStatePill(a);
      const graphCount = graphSpecToDagData(a.graph_spec_json).specs.length;
      return h(
        "article",
        { className: "agent-auto-card" },
        h(
          "div",
          { className: "agent-auto-card-head" },
          h("button", {
            type: "button",
            className: "agent-auto-dock-row-btn agent-auto-row-focus",
            dataset: { autoId: a.id, action: "inspect" },
            on: { click: (ev) => openInspector(a.id, ev.currentTarget, true) },
          }, h("strong", { text: a.name || "Untitled" })),
          h("div", { className: "agent-row-actions" },
            graphCount > 0 ? h("span", { className: "agent-auto-badge", dataset: { tone: "running" }, text: `Graph · ${graphCount}` }) : null,
            h("span", { className: "agent-auto-badge", dataset: { tone: pill.tone }, text: pill.label })
          )
        ),
        h(
          "div",
          { className: "agent-auto-card-meta" },
          h("span", { text: TRIGGER_LABELS[a.trigger_type] || a.trigger_type }),
          h("span", { text: POLICY_LABELS[a.policy_mode] || a.policy_mode }),
          a.workspace_path ? h("span", { className: "mono agent-auto-path", title: a.workspace_path, text: shortWorkspace(a.workspace_path) }) : null
        )
      );
    }));
    if (focusedAutoId) {
      const safeId = typeof CSS !== "undefined" && typeof CSS.escape === "function" ? CSS.escape(focusedAutoId) : focusedAutoId.replace(/"/g, "");
      const restored = listContainer.querySelector(`[data-auto-id="${safeId}"]`);
      if (restored instanceof HTMLElement) restored.focus();
    }
  }

  async function openInspector(id, triggerEl = null, push = true) {
    if (push) focusStack.push({ view: activeView, autoId: selectedId || id, triggerEl });
    selectedId = id;
    switchView("inspector", () => inspector.focusInitial?.());
    await inspector.load(id);
  }

  function openForm(existing, triggerEl = null) {
    focusStack.push({ view: activeView, autoId: selectedId, triggerEl });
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
      if (automationId) openInspector(automationId, null, true);
      else switchView("list");
    },
    openNewManual() {
      showDialog();
      focusStack.length = 0;
      form.load(null);
      switchView("form");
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
