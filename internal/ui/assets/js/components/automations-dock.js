/**
 * Collapsible Sidebar Automations Dock (mounted above mcpSlot in sidebar.js).
 */

import { h, iconSvg, replaceContent } from "../dom.js";
import { createSwitchInput } from "./settings-groups.js";

function triggerLabel(t) {
  switch (t) {
    case "cron": return "Cron";
    case "interval": return "Interval";
    case "oneshot": return "One-shot";
    case "fs_watch": return "Watch";
    case "webhook": return "Webhook";
    default: return t || "Auto";
  }
}

export function createAutomationsDock({ store, controller, onOpenDrawer, onNewManual, onGuideWithAgent }) {
  let collapsed = false;

  const menuEl = h(
    "div",
    {
      id: "agent-auto-create-menu",
      className: "agent-auto-create-menu",
      popover: "auto",
      role: "menu",
    },
    h(
      "button",
      {
        type: "button",
        className: "agent-auto-menu-item",
        role: "menuitem",
        on: {
          click: () => {
            if (typeof menuEl.hidePopover === "function") menuEl.hidePopover();
            onGuideWithAgent?.();
          },
        },
      },
      h("span", { text: "Guide with Agent (/automation)" }),
      h("span", { className: "agent-auto-menu-sub", text: "Interactive Q&A setup in chat" })
    ),
    h(
      "button",
      {
        type: "button",
        className: "agent-auto-menu-item",
        role: "menuitem",
        on: {
          click: () => {
            if (typeof menuEl.hidePopover === "function") menuEl.hidePopover();
            onNewManual?.();
          },
        },
      },
      h("span", { text: "New Manual Automation…" }),
      h("span", { className: "agent-auto-menu-sub", text: "Open form editor directly" })
    )
  );

  const chevEl = h("span", { "aria-hidden": "true", text: "▾" });
  const countBadge = h("span", {
    className: "agent-auto-badge",
    dataset: { tone: "muted" },
    title: "No automations yet",
    text: "0/0",
  });

  const toggleBtn = h(
    "button",
    {
      type: "button",
      className: "agent-auto-dock-row-btn",
      "aria-expanded": "true",
      on: {
        click: () => {
          collapsed = !collapsed;
          chevEl.textContent = collapsed ? "▸" : "▾";
          toggleBtn.setAttribute("aria-expanded", collapsed ? "false" : "true");
          listEl.hidden = collapsed;
        },
      },
    },
    chevEl,
    h("span", { className: "agent-auto-dock-title" }, "Automations", countBadge)
  );

  const addBtn = h("button", {
    id: "agent-auto-dock-add-btn",
    type: "button",
    className: "btn btn-sm",
    popovertarget: "agent-auto-create-menu",
    "aria-label": "Create automation",
    title: "Create automation",
    text: "+",
  });

  // Fallback popover positioning when CSS Anchor Positioning (position-area) is unavailable.
  menuEl.addEventListener("toggle", (ev) => {
    if (ev.newState !== "open" || CSS.supports("position-area", "block-end")) return;
    const rect = addBtn.getBoundingClientRect();
    menuEl.style.position = "fixed";
    menuEl.style.inset = "auto";
    menuEl.style.margin = "0";
    menuEl.style.top = `${Math.min(window.innerHeight - 120, rect.bottom + 4)}px`;
    menuEl.style.left = `${Math.max(8, Math.min(window.innerWidth - 232, rect.left - 180))}px`;
  });

  const manageBtn = h("button", {
    id: "agent-auto-dock-open-btn",
    type: "button",
    className: "btn btn-sm",
    "aria-label": "Open Automations drawer",
    title: "Open Automations drawer",
    on: { click: () => onOpenDrawer?.("") },
  }, h("span", { className: "agent-btn-icon", "aria-hidden": "true" }, iconSvg("plan")), h("span", { className: "agent-btn-label", text: "All" }));

  const listEl = h("ul", { className: "agent-auto-dock-list" });
  const emptyEl = h("li", {
    className: "agent-auto-menu-sub",
    text: "No automations yet. Click + to set one up.",
  });

  const el = h(
    "section",
    { id: "agent-automations-dock", className: "agent-auto-dock", "aria-label": "Automations" },
    h("div", { className: "agent-auto-dock-head" }, toggleBtn, h("div", { className: "agent-auto-dock-actions" }, manageBtn, addBtn)),
    menuEl,
    listEl
  );

  function render(state) {
    const map = state.automationsById instanceof Map ? state.automationsById : new Map();
    const items = Array.from(map.values()).sort((a, b) => a.name.localeCompare(b.name));
    const enabledCount = items.filter((a) => a.enabled).length;
    const activeRuns = state.automationSummary?.active_runs || 0;
    const pausedCount = items.filter((a) => a.auto_paused_reason).length;
    countBadge.textContent = `${enabledCount}/${items.length}`;
    countBadge.dataset.tone = activeRuns > 0 ? "running" : (pausedCount > 0 ? "warn" : (enabledCount > 0 ? "ok" : "muted"));
    countBadge.title = `${enabledCount} of ${items.length} automations enabled${activeRuns > 0 ? `, ${activeRuns} running` : ""}`;

    if (items.length === 0) {
      replaceContent(listEl, [emptyEl]);
      return;
    }
    const rows = items.slice(0, 6).map((auto) => {
      const sw = createSwitchInput(`agent-auto-dock-sw-${auto.id}`);
      sw.checked = Boolean(auto.enabled);
      sw.setAttribute("aria-label", `Toggle ${auto.name}`);
      sw.addEventListener("change", async () => {
        sw.disabled = true;
        try {
          if (sw.checked) {
            const res = await controller.enableWithTOCTOU(auto);
            if (!res) sw.checked = false;
          } else {
            await controller.disableAutomation(auto);
          }
        } finally {
          sw.disabled = false;
        }
      });

      const tone = auto.auto_paused_reason ? "error" : (auto.enabled ? "ok" : "warn");
      const glyph = auto.auto_paused_reason ? "!" : (auto.enabled ? "●" : "○");
      const rowBtn = h(
        "button",
        {
          type: "button",
          className: "agent-auto-dock-row-btn",
          title: `${auto.name} (${triggerLabel(auto.trigger_type)})`,
          on: { click: () => onOpenDrawer?.(auto.id) },
        },
        h("span", { "aria-hidden": "true", className: "agent-auto-dock-glyph", dataset: { tone }, text: glyph }),
        h("span", { className: "agent-auto-dock-name", text: auto.name || "Untitled" })
      );
      return h("li", { className: "agent-auto-dock-row" }, rowBtn, sw);
    });
    if (items.length > 6) {
      rows.push(
        h("li", { className: "agent-auto-dock-more" },
          h("button", {
            type: "button",
            className: "agent-auto-dock-row-btn agent-auto-menu-sub",
            text: `+${items.length - 6} more`,
            on: { click: () => onOpenDrawer?.("") },
          })
        )
      );
    }
    replaceContent(listEl, rows);
  }

  return {
    el,
    update(state) { render(state); },
    destroy() { el.remove(); },
  };
}
