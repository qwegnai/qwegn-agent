/**
 * Curated MCP Preset Confirmation & Server Catalog Dialog.
 * Enables allowlisted curated MCP presets deterministically via the daemon (never via LLM shell)
 * with pre-flight runtime checks and security summaries. Light DOM textContent only.
 */

import { copyTextToClipboard, h, replaceContent } from "../dom.js";
import { announce, requestCloseDialog } from "../platform.js";

function formatCommandPreview(preset) {
  const cfg = preset?.config || {};
  if (cfg.transport === "http" || cfg.url) return String(cfg.url || "");
  const args = Array.isArray(cfg.args) ? cfg.args.join(" ") : "";
  return `${cfg.command || "npx"}${args ? ` ${args}` : ""}`;
}

function formatSnippetJson(preset) {
  const cfg = preset?.config || {};
  const entry = cfg.transport === "http" || cfg.url
    ? { url: cfg.url }
    : { command: cfg.command || "npx", args: Array.isArray(cfg.args) ? cfg.args : [] };
  return JSON.stringify({ mcpServers: { [cfg.name || preset.id]: entry } }, null, 2);
}

/**
 * Mounts a modal dialog for managing curated MCP servers and confirming preset installs.
 * @param {{ api: any, store: any, bridge: any, rootEl: HTMLElement, onReloadAll?: () => Promise<void> }} opts
 */
export function createMcpManageDialog({ api, store, bridge, rootEl, onReloadAll }) {
  let busyId = "";
  let mode = "catalog";
  let confirmPresetId = "";

  const titleEl = h("h1", { id: "agent-mcp-dialog-title", className: "agent-modal-title", text: "MCP Servers" });
  const subEl = h("p", { className: "agent-modal-body" });
  const bodyEl = h("div", { className: "agent-mcp-dialog-body" });
  const footEl = h("div", { className: "agent-modal-foot" });

  const dialog = h(
    "dialog",
    {
      id: "agent-mcp-dialog",
      className: "agent-dialog agent-mcp-dialog",
      closedby: "closerequest",
      "aria-labelledby": "agent-mcp-dialog-title",
    },
    titleEl,
    subEl,
    bodyEl,
    footEl
  );
  (rootEl || document.body).appendChild(dialog);

  const notify = (msg, isError = false) => {
    announce(rootEl, msg, isError ? "assertive" : "polite");
    bridge?.showToast?.(msg, isError);
  };

  function showModal() {
    if (typeof dialog.showModal === "function") {
      if (!dialog.open) dialog.showModal();
    } else {
      dialog.setAttribute("open", "");
    }
  }

  function closeModal() {
    if (dialog.open) requestCloseDialog(dialog);
    else dialog.removeAttribute("open");
  }

  async function runPresetEnable(preset) {
    if (!preset?.id || busyId) return;
    busyId = preset.id;
    renderCurrent();
    try {
      const res = await api.enableMcpPreset(preset.id);
      if (Array.isArray(res?.servers)) store.setMcpServers(res.servers, res.presets);
      notify(`Enabled ${preset.name} in ~/.qwg/agent-mcp.json`);
      if (mode === "confirm") closeModal();
    } catch (err) {
      notify(err?.message || `Failed to enable ${preset.name}.`, true);
    } finally {
      busyId = "";
      if (dialog.open) renderCurrent();
    }
  }

  async function runServerToggle(srvName, nextEnabled) {
    if (!srvName || busyId) return;
    busyId = srvName;
    renderCurrent();
    try {
      const res = await api.setMcpServerEnabled(srvName, nextEnabled);
      if (Array.isArray(res?.servers)) store.setMcpServers(res.servers, res.presets);
      notify(`${nextEnabled ? "Enabled" : "Disabled"} MCP server ${srvName}`);
    } catch (err) {
      notify(err?.message || `Failed to update ${srvName}.`, true);
    } finally {
      busyId = "";
      if (dialog.open) renderCurrent();
    }
  }

  async function runServerRemove(srvName) {
    if (!srvName || busyId) return;
    if (typeof window !== "undefined" && typeof window.confirm === "function") {
      if (!window.confirm(`Remove MCP server "${srvName}" from ~/.qwg/agent-mcp.json?`)) return;
    }
    busyId = srvName;
    renderCurrent();
    try {
      const res = await api.removeMcpServer(srvName);
      if (Array.isArray(res?.servers)) store.setMcpServers(res.servers, res.presets);
      notify(`Removed MCP server ${srvName}`);
    } catch (err) {
      notify(err?.message || `Failed to remove ${srvName}.`, true);
    } finally {
      busyId = "";
      if (dialog.open) renderCurrent();
    }
  }

  async function copyPresetSnippet(preset) {
    const ok = await copyTextToClipboard(formatSnippetJson(preset));
    notify(ok ? `Copied ${preset.name} JSON snippet for ~/.qwg/agent-mcp.json` : "Clipboard unavailable.", !ok);
  }

  function renderPrereqBadge(preset) {
    const ok = preset?.prereq_ok !== false;
    const hint = preset?.prereq_hint || preset?.requires || (ok ? "Ready" : "Missing prerequisite");
    const extra = !ok && preset?.install_hint ? ` — ${preset.install_hint}` : "";
    return h(
      "div",
      { className: `agent-mcp-prereq ${ok ? "is-ok" : "is-warn"}` },
      h("span", { "aria-hidden": "true", text: ok ? "✓" : "⚠" }),
      ` ${hint}${extra}`
    );
  }

  function renderConfirm(preset) {
    titleEl.textContent = `Enable ${preset.name}?`;
    subEl.textContent = preset.description || "";
    const busy = busyId === preset.id;

    replaceContent(bodyEl, [
      h(
        "div",
        { className: "agent-mcp-dialog-head" },
        h("span", { className: "agent-mcp-preset-cat", text: preset.category || "mcp" }),
        h("span", { className: "agent-mcp-origin mono", text: "~/.qwg/agent-mcp.json" })
      ),
      h("pre", { className: "agent-mcp-dialog-cmd mono", text: formatCommandPreview(preset) }),
      renderPrereqBadge(preset),
      preset.security_note ? h("p", { className: "agent-mcp-dialog-note", text: preset.security_note }) : null,
    ]);

    replaceContent(footEl, [
      h("button", { type: "button", className: "btn btn-sm", text: "Copy JSON", disabled: Boolean(busyId), on: { click: () => { void copyPresetSnippet(preset); } } }),
      h("button", { type: "button", className: "btn btn-sm", text: "Cancel", on: { click: closeModal } }),
      h("button", {
        type: "button",
        className: "btn btn-primary btn-sm",
        text: busy ? "Enabling…" : "Enable & Connect",
        disabled: Boolean(busyId),
        on: { click: () => { void runPresetEnable(preset); } },
      }),
    ]);
  }

  function renderCatalog(state) {
    titleEl.textContent = "Manage MCP Servers";
    subEl.textContent = "Enable allowlisted presets or pause/remove configured servers in ~/.qwg/agent-mcp.json. Agent sandbox remains unchanged.";

    const servers = Array.isArray(state?.mcpServers) ? state.mcpServers : [];
    const presets = Array.isArray(state?.mcpPresets) ? state.mcpPresets : [];
    const byName = new Map(servers.map((s) => [String(s?.name || "").toLowerCase(), s]));

    const rows = presets.map((p) => {
      const srvName = String(p?.config?.name || p?.id || "").toLowerCase();
      const live = byName.get(srvName);
      const isBusy = busyId === p.id || busyId === srvName;
      const statusText = live ? (live.status || "offline") : "available";
      const controls = [];
      if (!live) {
        controls.push(h("button", { type: "button", className: "btn btn-primary btn-sm", text: isBusy ? "Enabling…" : "Enable", disabled: Boolean(busyId), on: { click: () => { void runPresetEnable(p); } } }));
      } else {
        const nextEn = live.enabled === false;
        controls.push(h("button", { type: "button", className: "btn btn-sm", text: isBusy ? "…" : (nextEn ? "Enable" : "Disable"), disabled: Boolean(busyId), on: { click: () => { void runServerToggle(live.name, nextEn); } } }));
        controls.push(h("button", { type: "button", className: "btn btn-danger btn-sm", text: "Remove", disabled: Boolean(busyId), on: { click: () => { void runServerRemove(live.name); } } }));
      }
      return h(
        "div",
        { className: "agent-mcp-catalog-row", dataset: { mcpCatalogPreset: p.id } },
        h(
          "div",
          { className: "agent-mcp-preset-meta" },
          h("div", { className: "agent-mcp-name" }, h("span", { text: p.name }), h("span", { className: "agent-mcp-preset-cat", text: statusText })),
          h("div", { className: "agent-mcp-origin", text: p.description || "" }),
          renderPrereqBadge(p),
          p.security_note ? h("div", { className: "agent-mcp-origin", text: p.security_note }) : null
        ),
        h("div", { className: "agent-mcp-dialog-actions" }, controls)
      );
    });

    replaceContent(bodyEl, rows.length > 0 ? rows : [h("div", { className: "agent-mcp-origin", text: "No curated presets available." })]);
    replaceContent(footEl, [
      h("button", { type: "button", className: "btn btn-sm", text: "Reload Config", disabled: Boolean(busyId), on: { click: () => { void onReloadAll?.(); } } }),
      h("button", { type: "button", className: "btn btn-primary btn-sm", text: "Close", on: { click: closeModal } }),
    ]);
  }

  function renderCurrent() {
    const state = store.getState();
    if (mode === "confirm") {
      const p = (state.mcpPresets || []).find((it) => it.id === confirmPresetId);
      if (p) { renderConfirm(p); return; }
      mode = "catalog";
    }
    renderCatalog(state);
  }

  return {
    openCatalog() {
      mode = "catalog";
      renderCurrent();
      showModal();
    },
    openPresetConfirm(preset) {
      if (!preset?.id) return;
      mode = "confirm";
      confirmPresetId = preset.id;
      renderConfirm(preset);
      showModal();
    },
    destroy() {
      closeModal();
      dialog.remove();
    },
  };
}
