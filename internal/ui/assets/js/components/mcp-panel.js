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

  const summaryPill = h("span", { id: "agent-mcp-summary", className: "agent-mcp-summary-pill", text: "0/0 ready" });
  const headerBtn = h(
    "button",
    {
      id: "agent-mcp-toggle-btn",
      type: "button",
      className: "agent-mcp-header",
      "aria-expanded": "true",
      on: {
        click: () => {
          collapsed = !collapsed;
          headerBtn.setAttribute("aria-expanded", collapsed ? "false" : "true");
          listEl.hidden = collapsed;
        },
      },
    },
    h("span", { text: "MCP Servers" }),
    summaryPill
  );

  const listEl = h("div", { id: "agent-mcp-list", className: "agent-mcp-list", role: "list" });
  const panelEl = h("section", { id: "agent-mcp-panel", className: "agent-mcp-panel", "aria-label": "MCP Servers" }, headerBtn, listEl);
  container.replaceChildren(panelEl);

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

  function render(state) {
    const servers = Array.isArray(state.mcpServers) ? state.mcpServers : [];
    const readyCount = servers.filter((s) => s.status === "connected" || s.status === "degraded").length;
    summaryPill.textContent = `${readyCount}/${servers.length} ready`;

    if (servers.length === 0) {
      replaceContent(listEl, h("div", { className: "agent-mcp-origin", text: "Checking MCP servers…" }));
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

    replaceContent(listEl, cards);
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
