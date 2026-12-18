/**
 * Sidebar Pinned Live MCP Servers Panel.
 * Displays connected / degraded / connecting / offline status dots, tool counts,
 * expandable tool chips (clicking inserts /mcp: server/tool), and manual Reconnect.
 */

import { h, replaceContent } from "../dom.js";
import { announce } from "../platform.js";

const STATUS_LABEL = {
  connected: "Connected",
  degraded: "Degraded",
  connecting: "Connecting…",
  offline: "Offline",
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
  let reloadingAll = false;

  const chevEl = h("span", { className: "agent-pill-chev", text: "▾", "aria-hidden": "true" });
  const summaryPill = h("span", { id: "agent-mcp-summary", className: "agent-mcp-summary-pill", text: "0/0 ready" });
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
  const headerRow = h("div", { className: "agent-mcp-header-row" }, headerBtn, refreshBtn);

  const listEl = h("div", { id: "agent-mcp-list", className: "agent-mcp-list", role: "list" });
  const panelEl = h("section", { id: "agent-mcp-panel", className: "agent-mcp-panel", "aria-label": "MCP Servers" }, headerRow, listEl);
  container.replaceChildren(panelEl);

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

  async function copyPresetJson(preset, btn) {
    const cfg = preset?.config || {};
    const entry = cfg.transport === "http" || cfg.url
      ? { url: cfg.url }
      : { command: cfg.command || "npx", args: Array.isArray(cfg.args) ? cfg.args : [] };
    const snippet = JSON.stringify({ mcpServers: { [cfg.name || preset.id]: entry } }, null, 2);
    try {
      if (!navigator?.clipboard?.writeText) throw new Error("Clipboard unavailable");
      await navigator.clipboard.writeText(snippet);
      const prevText = btn.textContent;
      btn.textContent = "Copied";
      btn.disabled = true;
      window.setTimeout(() => { btn.textContent = prevText; btn.disabled = false; }, 1200);
      const msg = `Copied ${preset.name} snippet for ~/.qwg/agent-mcp.json`;
      announce(callbacks?.rootEl, msg);
      callbacks?.bridge?.showToast?.(msg, false);
    } catch (_) {
      callbacks?.bridge?.showToast?.("Clipboard unavailable; see docs/browser-mcp.md.", true);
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
          text: "Copy JSON",
          title: `Copy ${p.name} config snippet for ~/.qwg/agent-mcp.json`,
          on: { click: (ev) => { void copyPresetJson(p, ev.currentTarget); } },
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
    summaryPill.textContent = `${readyCount}/${servers.length} ready`;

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
      if (st === "offline") {
        rightNodes.push(h("span", { className: "agent-mcp-count is-offline", text: "offline" }));
        rightNodes.push(
          h("button", {
            type: "button",
            className: "btn btn-sm",
            text: "Reconnect",
            on: {
              click: (ev) => {
                ev.stopPropagation();
                reconnectServer(srv);
              },
            },
          })
        );
      } else if (st === "connecting") {
        rightNodes.push(h("span", { className: "agent-mcp-count is-connecting", text: "connecting…" }));
      } else if (st === "degraded") {
        rightNodes.push(h("span", { className: "agent-mcp-count is-degraded", text: `${tools.length}/${total} tools` }));
      } else {
        rightNodes.push(h("span", { className: "agent-mcp-count", text: `${total} tools` }));
      }

      const drawerNodes = [];
      if (srv.note) {
        drawerNodes.push(h("div", { className: `agent-mcp-count is-${st}`, text: srv.note }));
      }
      for (const tool of tools) {
        const chip = h("button", {
          type: "button",
          className: "agent-mcp-tool-chip",
          title: tool.description || `Attach /mcp:${srv.name}/${tool.name}`,
          text: tool.name,
          on: {
            click: () => callbacks.onSelectTool?.(srv.name, tool.name),
          },
        });
        drawerNodes.push(chip);
      }
      if (drawerNodes.length === 0) {
        drawerNodes.push(h("span", { className: "agent-mcp-origin", text: "No tools discovered." }));
      }

      return h(
        "div",
        { className: "agent-mcp-card", role: "listitem", dataset: { mcpServer: srv.name, status: st } },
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
      container.replaceChildren();
    },
  };
}
