/**
 * Session Sidebar & 1-Click Browser Chat Importer (Spec 03 §4.2).
 * Projects legacy qwg.webui.chats.v1 sessions strictly onto canonical 02 §1.4 DTO,
 * batches POST /v1/agent/sessions/import <= 24 MiB, and preserves localStorage intact.
 */

import { formatRelativeTime, h, replaceContent } from "../dom.js";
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
 *   onRemoteFilter: (q: string) => void,
 *   onLoadMore: () => void,
 *   onImported: () => void,
 * }} callbacks
 */
export function createSidebar(container, store, api, bridge, callbacks) {
  let armedDeleteId = null;
  let armResetTimer = 0;
  let searchDebounce = 0;
  let serverHasMore = false;
  let remoteFilterActive = false;
  let newProjFormOpen = false;
  let creatingProject = false;
  const collapsedProjects = new Set();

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

  const projNameInput = h("input", {
    id: "agent-new-project-name",
    type: "text",
    className: "input select-sm",
    placeholder: "Project name (e.g. qwegine)",
  });
  const projPathInput = h("input", {
    id: "agent-new-project-path",
    type: "text",
    className: "input select-sm mono",
    placeholder: "Workspace path (e.g. ~/Developer/ai/qwegine)",
  });
  const projCreateSubmitBtn = h("button", {
    id: "agent-create-project-submit",
    type: "button",
    className: "btn btn-primary btn-sm",
    text: "Create",
    on: {
      click: async () => {
        if (creatingProject) return;
        const name = projNameInput.value.trim();
        const ws = projPathInput.value.trim();
        if (!name && !ws) return;
        creatingProject = true;
        try {
          const resp = await api.createProject({ name, workspace_root: ws });
          if (resp?.project) {
            store.upsertProject(resp.project);
            store.setActiveProjectId(resp.project.id);
            projNameInput.value = "";
            projPathInput.value = "";
            newProjFormOpen = false;
            newProjFormEl.hidden = true;
            callbacks.onCreateSession(resp.project.id);
          }
        } catch (err) {
          bridge?.showToast?.(err?.message || "Failed to create project.", true);
        } finally {
          creatingProject = false;
        }
      },
    },
  });
  const newProjFormEl = h(
    "div",
    { id: "agent-new-project-form", className: "agent-new-project-form", hidden: true },
    projNameInput,
    projPathInput,
    h(
      "div",
      { className: "agent-new-project-actions" },
      h("button", {
        type: "button",
        className: "btn btn-sm",
        text: "Cancel",
        on: { click: () => { newProjFormOpen = false; newProjFormEl.hidden = true; } },
      }),
      projCreateSubmitBtn
    )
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
    const isArmed = armedDeleteId === session.id;
    const titleText = session.title || "Untitled session";

    const selectBtn = h(
      "button",
      {
        type: "button",
        className: "agent-session-select-btn",
        "aria-current": isActive ? "page" : null,
        on: { click: () => callbacks.onSelectSession(session.id) },
      },
      h("span", { className: "agent-session-title", text: titleText }),
      h(
        "span",
        { className: "agent-session-meta mono" },
        h("span", {
          className: `agent-session-status is-${session.status || "idle"}`,
          text: `${badge.glyph} ${badge.label}`,
        }),
        ` · ${formatRelativeTime(session.updated_at)}`
      )
    );

    const setDelBtnState = (btn, armed) => {
      btn.className = armed ? "agent-session-del is-armed" : "agent-session-del";
      btn.setAttribute("aria-label", armed ? `Confirm delete session ${titleText}` : `Delete session ${titleText}`);
      btn.textContent = armed ? "Confirm" : "×";
    };

    const delBtn = h("button", {
      type: "button",
      className: isArmed ? "agent-session-del is-armed" : "agent-session-del",
      "aria-label": isArmed ? `Confirm delete session ${titleText}` : `Delete session ${titleText}`,
      text: isArmed ? "Confirm" : "×",
      on: {
        click: (ev) => {
          ev.stopPropagation();
          const btn = ev.currentTarget;
          if (armedDeleteId !== session.id) {
            const prevBtn = listEl.querySelector(".agent-session-del.is-armed");
            if (prevBtn instanceof HTMLElement && prevBtn !== btn) {
              prevBtn.className = "agent-session-del";
              prevBtn.textContent = "×";
            }
            armedDeleteId = session.id;
            if (btn instanceof HTMLElement) setDelBtnState(btn, true);
            announce(callbacks.rootEl, `Press again to confirm deleting ${titleText}`);
            window.clearTimeout(armResetTimer);
            armResetTimer = window.setTimeout(() => {
              if (armedDeleteId === session.id) {
                armedDeleteId = null;
                if (btn instanceof HTMLElement && btn.isConnected) setDelBtnState(btn, false);
              }
            }, 4000);
            return;
          }
          armedDeleteId = null;
          window.clearTimeout(armResetTimer);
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
    for (const proj of projects) {
      const chats = byProject.get(proj.id) || [];
      if (q && chats.length === 0 && !proj.name.toLowerCase().includes(q)) continue;
      const isCollapsed = q ? false : collapsedProjects.has(proj.id) || (proj.collapsed && !collapsedProjects.has(`open:${proj.id}`));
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
                    if (isCollapsed) {
                      collapsedProjects.delete(proj.id);
                      collapsedProjects.add(`open:${proj.id}`);
                    } else {
                      collapsedProjects.add(proj.id);
                      collapsedProjects.delete(`open:${proj.id}`);
                    }
                    renderSessionList(store.getState());
                  },
                },
              },
              h("span", { className: "agent-pill-chev", "aria-hidden": "true", text: isCollapsed ? "▸" : "▾" }),
              h(
                "div",
                { className: "agent-project-text" },
                h("div", { className: "agent-project-name-line" }, h("span", { className: "agent-project-name", text: proj.name }), branchPill),
                h("div", { className: "agent-project-cwd mono", text: wsLabel })
              )
            ),
            h("button", {
              type: "button",
              className: "agent-project-add-chat",
              title: `New chat in ${proj.name}`,
              text: "+",
              on: { click: () => callbacks.onCreateSession(proj.id) },
            })
          ),
          h("ul", { className: "agent-project-chats", hidden: isCollapsed }, chats.map((s) => buildSessionItemNode(s, state)))
        )
      );
    }

    if (quickChats.length > 0 || projects.length === 0) {
      groupNodes.push(
        h(
          "li",
          { className: "agent-project-group" },
          h(
            "div",
            { className: "agent-project-row" },
            h("div", { className: "agent-project-text" }, h("div", { className: "agent-project-name", text: "Quick Chats" })),
            h("button", { type: "button", className: "agent-project-add-chat", title: "New Quick Chat", text: "+", on: { click: () => callbacks.onCreateSession("") } })
          ),
          h("ul", { className: "agent-project-chats" }, quickChats.map((s) => buildSessionItemNode(s, state)))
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
      window.clearTimeout(armResetTimer);
      window.clearTimeout(searchDebounce);
      filterInput.removeEventListener("input", onFilterInput);
      importer.destroy();
      mcpPanel.destroy();
      container.replaceChildren();
    },
  };
}
