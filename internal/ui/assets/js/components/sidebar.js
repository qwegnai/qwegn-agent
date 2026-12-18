/**
 * Session Sidebar & 1-Click Browser Chat Importer (Spec 03 §4.2).
 * Projects legacy qwg.webui.chats.v1 sessions strictly onto canonical 02 §1.4 DTO,
 * batches POST /v1/agent/sessions/import <= 24 MiB, and preserves localStorage intact.
 */

import { formatRelativeTime, h, iconSvg, replaceContent } from "../dom.js";
import { announce } from "../platform.js";
import { createChatImporter } from "./chat-importer.js";
import { createMcpPanel } from "./mcp-panel.js";

const STATUS_BADGE_MAP = {
  idle: { glyph: "●", label: "Idle" },
  running: { glyph: "◐", label: "Running" },
  awaiting_approval: { glyph: "⚠", label: "Approval" },
  paused: { glyph: "⏸", label: "Paused" },
  error: { glyph: "✕", label: "Error" },
  archived: { glyph: "▪", label: "Archived" },
};

/**
 * Mounts the Session Sidebar and 1-Click Browser Chat Importer.
 * @param {HTMLElement} container
 * @param {ReturnType<import("../store.js").createAgentStore>} store
 * @param {ReturnType<import("../api.js").createAgentApi>} api
 * @param {Record<string, any>} bridge
 * @param {{
 *   rootEl: HTMLElement,
 *   onSelectSession: (id: string) => void,
 *   onCreateSession: () => void,
 *   onDeleteSession: (id: string) => void,
 *   onDeleteProject?: (project: Record<string, any>) => void,
 *   onRemoteFilter: (q: string) => void,
 *   onLoadMore: () => void,
 *   onImported: () => void,
 * }} callbacks
 */
export function createSidebar(container, store, api, bridge, callbacks) {
  let searchDebounce = 0;
  let serverHasMore = false;
  let remoteFilterActive = false;
  let newProjFormOpen = false;
  let creatingProject = false;
  const userToggledProjects = new Map();

  const newBtn = h("button", {
    id: "agent-new-session-btn",
    type: "button",
    className: "btn btn-primary btn-sm",
    text: "+ New",
    on: { click: () => callbacks.onCreateSession(store.getState().activeProjectId || "") },
  });

  const newProjBtn = h("button", {
    id: "agent-new-project-btn",
    type: "button",
    className: "btn btn-sm",
    text: "+ Project",
    title: "Create project with shared working directory",
    on: {
      click: () => {
        newProjFormOpen = !newProjFormOpen;
        newProjFormEl.hidden = !newProjFormOpen;
        if (newProjFormOpen) projNameInput.focus();
      },
    },
  });

  const projNameInput = h("input", { id: "agent-new-project-name", type: "text", className: "input select-sm", placeholder: "Project name (e.g. qwegine)" });
  const projPathInput = h("input", { id: "agent-new-project-path", type: "text", list: "agent-workspace-datalist", className: "input select-sm mono", placeholder: "Working directory (e.g. ~/Developer/ai/tmp)", autocorrect: "off", autocapitalize: "none", spellcheck: "false" });
  const projErrorEl = h("p", { id: "agent-new-project-error", className: "agent-field-error", role: "alert", hidden: true });
  const setProjError = (msg) => {
    const clean = String(msg || "").trim();
    projErrorEl.textContent = clean;
    projErrorEl.hidden = !clean;
  };
  const fillBasenameIfEmpty = (dirPath) => {
    if (projNameInput.value.trim()) return;
    const base = String(dirPath || "").replace(/\/+$/, "").split("/").filter(Boolean).pop();
    if (base) projNameInput.value = base;
  };
  projPathInput.addEventListener("input", () => setProjError(""));
  projNameInput.addEventListener("input", () => setProjError(""));

  let pickingProjFolder = false;
  const projBrowseBtn = h("button", {
    id: "agent-new-project-browse-btn", type: "button", className: "btn btn-sm", text: "Browse…",
    title: "Choose folder with standard OS dialog (includes New Folder)",
    on: {
      click: async () => {
        if (pickingProjFolder || creatingProject) return;
        setProjError(""); pickingProjFolder = true;
        projBrowseBtn.disabled = true; projBrowseBtn.textContent = "Opening…";
        try {
          const res = await api.pickWorkspace(projPathInput.value.trim(), "Select or create project working directory");
          if (res?.cancelled) return;
          const chosen = res?.canonical_path || res?.path || "";
          if (chosen) { projPathInput.value = chosen; fillBasenameIfEmpty(chosen); }
          if (res && res.agent_allowed === false) setProjError(res.deny_reason || "Selected folder is not allowed by workspace policy.");
        } catch (err) {
          setProjError(err?.message || "Failed to open OS folder picker.");
        } finally {
          pickingProjFolder = false; projBrowseBtn.disabled = false; projBrowseBtn.textContent = "Browse…";
        }
      },
    },
  });

  const projMkdirBtn = h("button", {
    id: "agent-new-project-mkdir-btn", type: "button", className: "btn btn-sm", text: "+ New Folder",
    title: "Create typed folder on disk if missing",
    on: {
      click: async () => {
        if (pickingProjFolder || creatingProject) return;
        setProjError("");
        const raw = projPathInput.value.trim();
        if (!raw) {
          const base = String(store.getState().settings?.locked?.allowed_workspace_roots?.[0] || "~/Developer").replace(/\/+$/, "");
          const scaffold = `${base}/new-project`;
          projPathInput.value = scaffold; projPathInput.focus();
          projPathInput.setSelectionRange(scaffold.lastIndexOf("/") + 1, scaffold.length);
          return;
        }
        creatingProject = true; projMkdirBtn.disabled = true;
        try {
          const res = await api.createWorkspace(raw);
          const canon = res?.canonical_path || raw;
          projPathInput.value = canon; fillBasenameIfEmpty(canon);
          bridge?.showToast?.(res?.created ? `Created folder ${canon}` : `Folder ready: ${canon}`, false);
        } catch (err) {
          setProjError(err?.message || "Failed to create folder.");
        } finally {
          creatingProject = false; projMkdirBtn.disabled = false;
        }
      },
    },
  });

  const projCreateSubmitBtn = h("button", {
    id: "agent-create-project-submit", type: "button", className: "btn btn-primary btn-sm", text: "Create",
    on: {
      click: async () => {
        if (creatingProject) return;
        setProjError("");
        const name = projNameInput.value.trim(), ws = projPathInput.value.trim();
        if (!name && !ws) return;
        creatingProject = true;
        try {
          const resp = await api.createProject({ name, workspace_root: ws, create_if_missing: true });
          if (resp?.project) {
            store.upsertProject(resp.project); store.setActiveProjectId(resp.project.id);
            projNameInput.value = ""; projPathInput.value = ""; setProjError("");
            newProjFormOpen = false; newProjFormEl.hidden = true;
            callbacks.onCreateSession(resp.project.id);
          }
        } catch (err) {
          const msg = err?.message || "Failed to create project.";
          setProjError(msg); bridge?.showToast?.(msg, true);
        } finally {
          creatingProject = false;
        }
      },
    },
  });
  const onProjKeydown = (ev) => { if (ev.key === "Enter") { ev.preventDefault(); projCreateSubmitBtn.click(); } };
  projNameInput.addEventListener("keydown", onProjKeydown);
  projPathInput.addEventListener("keydown", onProjKeydown);
  const newProjFormEl = h(
    "div", { id: "agent-new-project-form", className: "agent-new-project-form", hidden: true },
    projNameInput, projPathInput,
    h("div", { className: "agent-new-project-picker-row" }, projBrowseBtn, projMkdirBtn),
    projErrorEl,
    h("div", { className: "agent-new-project-actions" },
      h("button", { type: "button", className: "btn btn-sm", text: "Cancel", on: { click: () => { setProjError(""); newProjFormOpen = false; newProjFormEl.hidden = true; } } }),
      projCreateSubmitBtn)
  );

  const collapseBtn = h("button", {
    id: "agent-collapse-sidebar-btn",
    type: "button",
    className: "btn btn-sm",
    "aria-label": "Collapse sessions sidebar",
    "aria-expanded": "true",
    "aria-controls": "agent-sidebar",
    text: "‹",
    on: {
      click: () => {
        store.setSidebarCollapsed(true);
        const expandBtn = callbacks.rootEl.querySelector("#agent-expand-sidebar-btn");
        if (expandBtn instanceof HTMLElement) {
          expandBtn.hidden = false;
          expandBtn.focus();
        }
      },
    },
  });

  const filterInput = h("input", {
    id: "agent-session-filter",
    name: "q",
    type: "search",
    className: "input select-sm",
    placeholder: "Filter sessions…",
    autocorrect: "off",
    autocapitalize: "none",
    spellcheck: "false",
  });

  const searchEl = h(
    "search",
    { "aria-label": "Filter agent sessions", className: "agent-search" },
    h("label", { for: "agent-session-filter", className: "sr-only", text: "Filter sessions" }),
    filterInput
  );

  const listEl = h("ul", { id: "agent-session-list", className: "agent-session-list", role: "list" });

  const loadMoreBtn = h("button", {
    id: "agent-load-more-btn",
    type: "button",
    className: "btn btn-sm agent-load-more-btn",
    hidden: true,
    text: "Load More",
    on: { click: () => callbacks.onLoadMore() },
  });

  const importer = createChatImporter(api, bridge, callbacks);
  const mcpSlot = h("div", { className: "agent-mcp-slot" });
  const mcpPanel = createMcpPanel(mcpSlot, store, api, {
    bridge,
    rootEl: callbacks.rootEl,
    onSelectTool: (srvName, toolName) => callbacks.onSelectMcpTool?.(srvName, toolName),
  });

  const asideEl = h(
    "aside",
    { id: "agent-sidebar", className: "card-panel agent-sidebar", "aria-label": "Projects, Agent sessions, and MCP servers" },
    h(
      "div",
      { className: "agent-sidebar-head" },
      h("h2", { className: "panel-title", text: "Projects" }),
      h("div", { className: "agent-sidebar-actions" }, newBtn, newProjBtn, collapseBtn)
    ),
    newProjFormEl,
    searchEl,
    listEl,
    loadMoreBtn,
    importer.el,
    mcpSlot
  );

  container.replaceChildren(asideEl);

  const onFilterInput = () => {
    const q = filterInput.value;
    store.setFilterQuery(q);
    window.clearTimeout(searchDebounce);
    const trimmed = q.trim();
    if (serverHasMore || store.getState().nextCursor || remoteFilterActive) {
      searchDebounce = window.setTimeout(() => {
        remoteFilterActive = trimmed.length > 0;
        callbacks.onRemoteFilter(trimmed);
      }, 250);
    }
  };
  filterInput.addEventListener("input", onFilterInput);

  function buildSessionItemNode(session, state) {
    const isActive = session.id === state.activeSessionId;
    const badge = STATUS_BADGE_MAP[session.status] || STATUS_BADGE_MAP.idle;
    const titleText = session.title || "Untitled session";

    const selectBtn = h(
      "button",
      {
        type: "button",
        className: "agent-session-select-btn",
        "aria-current": isActive ? "page" : null,
        on: { click: () => callbacks.onSelectSession(session.id) },
      },
      h("span", {
        className: `agent-session-glyph is-${session.status || "idle"}`,
        title: badge.label,
        "aria-hidden": "true",
        text: badge.glyph,
      }),
      h(
        "span",
        { className: "agent-session-copy" },
        h("span", { className: "agent-session-title", title: titleText, text: titleText }),
        h("span", { className: "agent-session-meta mono", text: `${badge.label} · ${formatRelativeTime(session.updated_at)}` })
      )
    );

    const delBtn = h("button", {
      type: "button",
      className: "agent-session-del",
      "aria-label": `Delete session ${titleText}`,
      title: `Delete session ${titleText}`,
      text: "×",
      on: {
        click: (ev) => {
          ev.stopPropagation();
          callbacks.onDeleteSession(session.id);
        },
      },
    });

    return h("li", { className: isActive ? "agent-session-item is-active" : "agent-session-item", dataset: { sessionId: session.id } }, selectBtn, delBtn);
  }

  function renderSessionList(state) {
    const q = state.filterQuery.trim().toLowerCase();
    const filtered = state.sessions.filter((s) => {
      if (!q) return true;
      return (
        String(s.title || "").toLowerCase().includes(q) ||
        String(s.workspace_root || "").toLowerCase().includes(q)
      );
    });

    const projects = Array.isArray(state.projects) ? state.projects : [];
    const byProject = new Map();
    for (const p of projects) byProject.set(p.id, []);
    const quickChats = [];
    for (const s of filtered) {
      if (s.project_id && byProject.has(s.project_id)) byProject.get(s.project_id).push(s);
      else quickChats.push(s);
    }

    if (projects.length === 0 && filtered.length === 0) {
      replaceContent(
        listEl,
        h("li", {
          className: "agent-empty-state",
          text: q ? "No matching sessions." : "No sessions yet. Click + New or + Project.",
        })
      );
      return;
    }

    const groupNodes = [];
    const totalGroups = projects.length + (quickChats.length > 0 || projects.length === 0 ? 1 : 0);
    const activeProjectId = state.activeSession?.project_id || state.activeProjectId || "";
    const resolveCollapsed = (gid, hasActive) => {
      if (q) return false;
      if (userToggledProjects.has(gid)) return userToggledProjects.get(gid);
      return !hasActive && totalGroups > 1;
    };

    for (const proj of projects) {
      const chats = byProject.get(proj.id) || [];
      if (q && chats.length === 0 && !proj.name.toLowerCase().includes(q)) continue;
      const hasActive = proj.id === activeProjectId || chats.some((s) => s.id === state.activeSessionId);
      const isCollapsed = resolveCollapsed(proj.id, hasActive);
      const branchPill = proj.git_branch
        ? h("span", { className: "agent-project-branch-pill", title: `Git branch: ${proj.git_branch}`, text: `⎇ ${proj.git_branch}` })
        : null;
      const wsLabel = proj.workspace_root || "No workspace";

      groupNodes.push(
        h(
          "li",
          { className: "agent-project-group", dataset: { projectId: proj.id } },
          h(
            "div",
            { className: "agent-project-row" },
            h(
              "button",
              {
                type: "button",
                className: "agent-project-toggle",
                "aria-expanded": isCollapsed ? "false" : "true",
                on: {
                  click: () => {
                    userToggledProjects.set(proj.id, !isCollapsed);
                    renderSessionList(store.getState());
                  },
                },
              },
              h("span", { className: "agent-pill-chev", "aria-hidden": "true", text: isCollapsed ? "▸" : "▾" }),
              h(
                "div",
                { className: "agent-project-text" },
                h(
                  "div",
                  { className: "agent-project-name-line" },
                  h("span", { className: `agent-project-folder${isCollapsed ? "" : " is-open"}`, "aria-hidden": "true" }, iconSvg(isCollapsed ? "folder" : "folder-open")),
                  h("span", { className: "agent-project-name", text: proj.name }),
                  branchPill
                ),
                h("div", { className: "agent-project-cwd mono", text: wsLabel })
              )
            ),
            h(
              "div",
              { className: "agent-project-actions" },
              h("button", {
                type: "button",
                className: "agent-project-add-chat",
                title: `New chat in ${proj.name}`,
                text: "+",
                on: { click: () => callbacks.onCreateSession(proj.id) },
              }),
              h("button", {
                type: "button",
                className: "agent-project-del",
                "aria-label": `Delete project ${proj.name}`,
                title: `Delete project ${proj.name}`,
                text: "×",
                on: {
                  click: (ev) => {
                    ev.stopPropagation();
                    callbacks.onDeleteProject?.(proj);
                  },
                },
              })
            )
          ),
          h("ul", { className: "agent-project-chats", hidden: isCollapsed }, chats.map((s) => buildSessionItemNode(s, state)))
        )
      );
    }

    if (quickChats.length > 0 || projects.length === 0) {
      const quickActive = (!activeProjectId && Boolean(state.activeSessionId)) || quickChats.some((s) => s.id === state.activeSessionId);
      const quickCollapsed = resolveCollapsed("__quick__", quickActive);
      groupNodes.push(
        h(
          "li",
          { className: "agent-project-group" },
          h(
            "div",
            { className: "agent-project-row" },
            h(
              "button",
              {
                type: "button",
                className: "agent-project-toggle",
                "aria-expanded": quickCollapsed ? "false" : "true",
                on: {
                  click: () => {
                    userToggledProjects.set("__quick__", !quickCollapsed);
                    renderSessionList(store.getState());
                  },
                },
              },
              h("span", { className: "agent-pill-chev", "aria-hidden": "true", text: quickCollapsed ? "▸" : "▾" }),
              h(
                "div",
                { className: "agent-project-text" },
                h(
                  "div",
                  { className: "agent-project-name-line" },
                  h("span", { className: `agent-project-folder${quickCollapsed ? "" : " is-open"}`, "aria-hidden": "true" }, iconSvg(quickCollapsed ? "folder" : "folder-open")),
                  h("span", { className: "agent-project-name", text: "Quick Chats" })
                )
              )
            ),
            h("button", { type: "button", className: "agent-project-add-chat", title: "New Quick Chat", text: "+", on: { click: () => callbacks.onCreateSession("") } })
          ),
          h("ul", { className: "agent-project-chats", hidden: quickCollapsed }, quickChats.map((s) => buildSessionItemNode(s, state)))
        )
      );
    }
    replaceContent(listEl, groupNodes);
  }

  const LIST_REASONS = new Set(["init", "sessions", "projects", "filter", "hydrate", "status", "turn", "turn-end", "approval"]);

  return {
    update(state, reason = "init") {
      if (state.nextCursor) serverHasMore = true;
      asideEl.hidden = Boolean(state.sidebarCollapsed);
      collapseBtn.setAttribute("aria-expanded", state.sidebarCollapsed ? "false" : "true");
      loadMoreBtn.hidden = !state.nextCursor;
      if (LIST_REASONS.has(reason)) renderSessionList(state);
      if (reason === "mcp" || reason === "init") mcpPanel.update(state);
      importer.update();
    },
    destroy() {
      window.clearTimeout(searchDebounce);
      filterInput.removeEventListener("input", onFilterInput);
      importer.destroy();
      mcpPanel.destroy();
      container.replaceChildren();
    },
  };
}
