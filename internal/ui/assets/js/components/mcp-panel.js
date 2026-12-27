/**
 * Sidebar Pinned Live MCP Servers Panel.
 * Displays connected / degraded / connecting / offline status dots, tool counts,
 * expandable tool chips (clicking inserts /mcp: server/tool), and manual Reconnect.
 */

import { h, replaceContent } from "../dom.js";
import { announce } from "../platform.js";
import { createMcpManageDialog } from "./mcp-dialog.js";

const STATUS_LABEL = {
  connected: "Connected",
  degraded: "Degraded",
  connecting: "Connecting…",
  offline: "Offline",
  disabled: "Disabled",
};

/**
 * Mounts the live MCP Servers indicator panel into container.
 * @param {HTMLElement} container
 * @param {ReturnType<import("../store.js").createAgentStore>} store
 * @param {ReturnType<import("../api.js").createAgentApi>} api
 * @param {{ rootEl: HTMLElement, onSelectTool?: (srvName: string, toolName: string) => void }} callbacks
 */
export function createMcpPanel(container, store, api, callbacks) {
  let collapsed = false;
  let expandedServerId = null;
  let reconnecting = new Set();
  let mutating = new Set();
  let reloadingAll = false;

  const chevEl = h("span", { className: "agent-pill-chev", text: "▾", "aria-hidden": "true" });
  const summaryPill = h("span", { id: "agent-mcp-summary", className: "agent-mcp-summary-pill", dataset: { tone: "muted" }, title: "No MCP servers ready", text: "0/0" });
  const headerBtn = h(
    "button",
    {
      id: "agent-mcp-toggle-btn",
      type: "button",
      className: "agent-mcp-header",
      "aria-expanded": "true",
      "aria-controls": "agent-mcp-list",
      title: "Collapse MCP Servers",
      on: {
        click: () => {
          collapsed = !collapsed;
          chevEl.textContent = collapsed ? "▸" : "▾";
          headerBtn.setAttribute("aria-expanded", collapsed ? "false" : "true");
          headerBtn.setAttribute("title", collapsed ? "Expand MCP Servers" : "Collapse MCP Servers");
          panelEl.classList.toggle("is-collapsed", collapsed);
          listEl.hidden = collapsed;
        },
      },
    },
    chevEl,
    h("span", { text: "MCP Servers" }),
    summaryPill
  );

  const addBtn = h("button", {
    id: "agent-mcp-add-btn",
    type: "button",
    className: "agent-mcp-add-btn",
    title: "Manage & add MCP servers",
    "aria-label": "Manage & add MCP servers",
    text: "+",
    on: {
      click: () => {
        mcpDialog.openCatalog();
      },
    },
  });
  const refreshBtn = h("button", {
    id: "agent-mcp-refresh-btn",
    type: "button",
    className: "agent-mcp-refresh-btn",
    title: "Reload MCP config and reconnect servers",
    "aria-label": "Reload MCP config and reconnect servers",
    text: "↻",
    on: {
      click: () => {
        void refreshAllServers();
      },
    },
  });
  const headerRow = h("div", { className: "agent-mcp-header-row" }, headerBtn, addBtn, refreshBtn);

  const listEl = h("div", { id: "agent-mcp-list", className: "agent-mcp-list", role: "list" });
  const panelEl = h("section", { id: "agent-mcp-panel", className: "agent-mcp-panel", "aria-label": "MCP Servers" }, headerRow, listEl);
  container.replaceChildren(panelEl);

  const mcpDialog = createMcpManageDialog({
    api,
    store,
    bridge: callbacks?.bridge,
    rootEl: callbacks?.rootEl,
    onReloadAll: refreshAllServers,
  });

  async function refreshAllServers() {
    if (reloadingAll) return;
    reloadingAll = true;
    refreshBtn.disabled = true;
    refreshBtn.classList.add("is-reloading");
    const prev = Array.isArray(store.getState?.()?.mcpServers) ? store.getState().mcpServers : [];
    if (prev.length > 0) {
      store.setMcpServers(prev.map((s) => ({ ...s, status: "connecting", note: "Reloading MCP config..." })));
    }
    try {
      const res = await api.reloadMcpServers();
      const nextServers = Array.isArray(res?.servers) ? res.servers : [];
      if (expandedServerId && !nextServers.some((s) => (s.id || s.name) === expandedServerId)) {
        expandedServerId = null;
      }
      store.setMcpServers(nextServers, res?.presets);
      const readyCount = res?.ready_count ?? nextServers.filter((s) => s.status === "connected" || s.status === "degraded").length;
      const totalCount = res?.total_count ?? nextServers.length;
      const msg = `MCP reloaded: ${readyCount}/${totalCount} ready`;
      announce(callbacks?.rootEl, msg);
      callbacks?.bridge?.showToast?.(msg, false);
    } catch (err) {
      const msg = err?.message || "Failed to reload MCP servers.";
      try {
        const cur = await api.listMcpServers();
        if (Array.isArray(cur?.servers)) store.setMcpServers(cur.servers, cur.presets);
      } catch {
        // ignore fallback status fetch failure
      }
      callbacks?.bridge?.showToast?.(msg, true);
      announce(callbacks?.rootEl, msg, "assertive");
    } finally {
      reloadingAll = false;
      refreshBtn.disabled = false;
      refreshBtn.classList.remove("is-reloading");
    }
  }

  async function reconnectServer(srv) {
    if (!srv?.name || reconnecting.has(srv.name)) return;
    reconnecting.add(srv.name);
    store.upsertMcpServer({ ...srv, status: "connecting", note: "Reconnecting…" });
    try {
      const resp = await api.reconnectMcpServer(srv.name);
      if (resp?.server) {
        store.upsertMcpServer(resp.server);
        announce(callbacks.rootEl, `MCP server ${srv.name} status: ${resp.server.status}`);
      }
    } catch (err) {
      store.upsertMcpServer({ ...srv, status: "offline", note: err?.message || "Reconnect failed" });
    } finally {
      reconnecting.delete(srv.name);
    }
  }

  async function toggleServerEnabled(srv) {
    if (!srv?.name || mutating.has(srv.name)) return;
    const nextEnabled = srv.enabled === false;
    mutating.add(srv.name);
    render(store.getState());
    try {
      const res = await api.setMcpServerEnabled(srv.name, nextEnabled);
      if (Array.isArray(res?.servers)) store.setMcpServers(res.servers, res.presets);
      const msg = `${nextEnabled ? "Enabled" : "Disabled"} MCP server ${srv.name}`;
      announce(callbacks?.rootEl, msg);
      callbacks?.bridge?.showToast?.(msg, false);
    } catch (err) {
      const msg = err?.message || `Failed to update ${srv.name}.`;
      callbacks?.bridge?.showToast?.(msg, true);
      announce(callbacks?.rootEl, msg, "assertive");
    } finally {
      mutating.delete(srv.name);
      render(store.getState());
    }
  }

  async function removeServer(srv) {
    if (!srv?.name || mutating.has(srv.name)) return;
    if (typeof window !== "undefined" && typeof window.confirm === "function") {
      if (!window.confirm(`Remove MCP server "${srv.name}" from ~/.qwg/agent-mcp.json?`)) return;
    }
    mutating.add(srv.name);
    render(store.getState());
    try {
      const res = await api.removeMcpServer(srv.name);
      if (expandedServerId === srv.id) expandedServerId = null;
      if (Array.isArray(res?.servers)) store.setMcpServers(res.servers, res.presets);
      const msg = `Removed MCP server ${srv.name}`;
      announce(callbacks?.rootEl, msg);
      callbacks?.bridge?.showToast?.(msg, false);
    } catch (err) {
      const msg = err?.message || `Failed to remove ${srv.name}.`;
      callbacks?.bridge?.showToast?.(msg, true);
      announce(callbacks?.rootEl, msg, "assertive");
    } finally {
      mutating.delete(srv.name);
      render(store.getState());
    }
  }

  function renderPresetsSection(servers, presets) {
    if (!Array.isArray(presets) || presets.length === 0) return null;
    const configured = new Set(servers.map((s) => String(s?.name || "").toLowerCase()));
    const available = presets.filter((p) => !configured.has(String(p?.config?.name || p?.id || "").toLowerCase()));
    if (available.length === 0) return null;

    const rows = available.map((p) =>
      h(
        "div",
        { className: "agent-mcp-preset-row", dataset: { mcpPreset: p.id } },
        h(
          "div",
          { className: "agent-mcp-preset-meta" },
          h("div", { className: "agent-mcp-name" }, h("span", { text: p.name }), h("span", { className: "agent-mcp-preset-cat", text: p.category || "mcp" })),
          h("div", { className: "agent-mcp-origin", text: p.description || "" })
        ),
        h("button", {
          type: "button",
          className: "btn btn-sm",
          text: "Enable",
          title: `Review and enable ${p.name} in ~/.qwg/agent-mcp.json`,
          on: { click: () => mcpDialog.openPresetConfirm(p) },
        })
      )
    );
    return h(
      "details",
      { className: "agent-mcp-presets" },
      h("summary", { text: `Curated Presets (${available.length})` }),
      h("div", { className: "agent-mcp-presets-list" }, rows)
    );
  }

  function render(state) {
    const servers = Array.isArray(state.mcpServers) ? state.mcpServers : [];
    const presets = Array.isArray(state.mcpPresets) ? state.mcpPresets : [];
    if (expandedServerId && !servers.some((s) => (s.id || s.name) === expandedServerId)) {
      expandedServerId = null;
    }
    const readyCount = servers.filter((s) => s.status === "connected" || s.status === "degraded").length;
    const activeCount = servers.filter((s) => s.status !== "disabled").length;
    summaryPill.textContent = `${readyCount}/${activeCount}`;
    summaryPill.dataset.tone = activeCount === 0 ? "muted" : (readyCount === activeCount ? "ok" : (readyCount === 0 ? "error" : "warn"));
    summaryPill.title = `${readyCount} of ${activeCount} MCP servers ready`;

    const presetNode = renderPresetsSection(servers, presets);
    if (servers.length === 0) {
      replaceContent(listEl, [h("div", { className: "agent-mcp-origin", text: "Checking MCP servers…" }), presetNode]);
      return;
    }

    const cards = servers.map((srv) => {
      const st = srv.status || "offline";
      const tools = Array.isArray(srv.tools) ? srv.tools : [];
      const total = Number(srv.total_tools) || tools.length;
      const isExpanded = expandedServerId === srv.id;
      const isMutating = mutating.has(srv.name);
      const isEnabled = srv.enabled !== false && st !== "disabled";

      const leftBtn = h(
        "button",
        {
          type: "button",
          className: "agent-mcp-left",
          "aria-expanded": isExpanded ? "true" : "false",
          title: `${srv.name} (${STATUS_LABEL[st] || st}) — ${srv.note || srv.origin || "MCP server"}`,
          on: {
            click: () => {
              expandedServerId = expandedServerId === srv.id ? null : srv.id;
              render(store.getState());
            },
          },
        },
        h("span", { className: `agent-mcp-dot is-${st}`, "aria-hidden": "true" }),
        h(
          "div",
          null,
          h("div", { className: "agent-mcp-name", text: srv.name }),
          h("div", { className: "agent-mcp-origin", text: srv.origin || srv.transport || "mcp" })
        )
      );

      const rightNodes = [];
      if (st === "disabled") {
        rightNodes.push(h("span", { className: "agent-mcp-count is-disabled", text: "disabled" }));
      } else if (st === "offline") {
        rightNodes.push(h("span", { className: "agent-mcp-count is-offline", text: "offline" }));
        rightNodes.push(
          h("button", {
            type: "button",
            className: "btn btn-sm",
            text: "Reconnect",
            on: { click: (ev) => { ev.stopPropagation(); reconnectServer(srv); } },
          })
        );
      } else if (st === "connecting") {
        rightNodes.push(h("span", { className: "agent-mcp-count is-connecting", text: "connecting…" }));
      } else if (st === "degraded") {
        rightNodes.push(h("span", { className: "agent-mcp-count is-degraded", text: `${tools.length}/${total} tools` }));
      } else {
        rightNodes.push(h("span", { className: "agent-mcp-count", text: `${total} tools` }));
      }
      if (srv.removable) {
        rightNodes.push(
          h("button", {
            type: "button",
            className: `btn btn-sm agent-mcp-toggle-btn${isEnabled ? "" : " is-off"}`,
            text: isMutating ? "…" : (isEnabled ? "Pause" : "Enable"),
            title: isEnabled ? `Disable ${srv.name}` : `Enable ${srv.name}`,
            disabled: isMutating,
            on: { click: (ev) => { ev.stopPropagation(); void toggleServerEnabled(srv); } },
          })
        );
      }

      const drawerNodes = [];
      if (srv.note) {
        drawerNodes.push(h("div", { className: `agent-mcp-count is-${st}`, text: srv.note }));
      }
      for (const tool of tools) {
        drawerNodes.push(h("button", {
          type: "button",
          className: "agent-mcp-tool-chip",
          title: tool.description || `Attach /mcp:${srv.name}/${tool.name}`,
          text: tool.name,
          on: { click: () => callbacks.onSelectTool?.(srv.name, tool.name) },
        }));
      }
      if (tools.length === 0 && !srv.note) {
        drawerNodes.push(h("span", { className: "agent-mcp-origin", text: isEnabled ? "No tools discovered." : "Server is disabled." }));
      }
      if (srv.removable) {
        drawerNodes.push(
          h(
            "div",
            { className: "agent-mcp-drawer-actions" },
            isEnabled ? h("button", { type: "button", className: "btn btn-sm", text: "Reconnect", disabled: isMutating, on: { click: () => { void reconnectServer(srv); } } }) : null,
            h("button", { type: "button", className: "btn btn-danger btn-sm", text: "Remove", disabled: isMutating, on: { click: () => { void removeServer(srv); } } })
          )
        );
      }

      return h(
        "div",
        { className: `agent-mcp-card${st === "disabled" ? " is-disabled" : ""}`, role: "listitem", dataset: { mcpServer: srv.name, status: st } },
        h("div", { className: "agent-mcp-row" }, leftBtn, h("div", { className: "agent-mcp-right" }, rightNodes)),
        h("div", { className: "agent-mcp-tools", hidden: !isExpanded }, drawerNodes)
      );
    });

    replaceContent(listEl, [...cards, presetNode]);
  }

  render(store.getState());

  return {
    update(state) {
      render(state);
    },
    destroy() {
      mcpDialog.destroy();
      container.replaceChildren();
    },
  };
}
