/**
 * Session Sidebar & 1-Click Browser Chat Importer (Spec 03 §4.2).
 * Projects legacy qwg.webui.chats.v1 sessions strictly onto canonical 02 §1.4 DTO,
 * batches POST /v1/agent/sessions/import <= 24 MiB, and preserves localStorage intact.
 */

import { buildSessionTabUrl, formatCompactAge, formatRelativeTime, h, iconSvg, replaceContent } from "../dom.js";
import { announce } from "../platform.js";
import { createAutomationsDock } from "./automations-dock.js";
import { createChatImporter } from "./chat-importer.js";
import { createMcpPanel } from "./mcp-panel.js";
import { createProjectCreateForm } from "./project-create-form.js";
import { createProjectPages } from "./project-pages.js";

const STATUS_BADGE_MAP = {
  idle: { glyph: "●", label: "Idle" },
  running: { glyph: "◐", label: "Running" },
  awaiting_approval: { glyph: "⚠", label: "Approval" },
  paused: { glyph: "⏸", label: "Paused" },
  error: { glyph: "✕", label: "Error" },
  archived: { glyph: "▪", label: "Archived" },
};

function matchesQuery(s, q) {
  if (!q) return true;
  return (
    String(s.title || "").toLowerCase().includes(q) ||
    String(s.workspace_root || "").toLowerCase().includes(q)
  );
}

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
  const projectPages = createProjectPages(store, api, {
    onUpdate: () => {
      const st = store.getState();
      projectPages.sync(st);
      renderSessionList(st);
    },
  });

  const newBtn = h("button", {
    id: "agent-new-session-btn",
    type: "button",
    className: "btn btn-primary btn-sm",
    text: "+ New",
    on: { click: () => { const st = store.getState(); callbacks.onCreateSession(st.activeSession ? (st.activeSession.project_id || "") : (st.activeProjectId || "")); } },
  });

  const projForm = createProjectCreateForm({
    store,
    api,
    bridge,
    onCreateSession: (pid) => callbacks.onCreateSession(pid),
  });
  const newProjBtn = projForm.triggerBtn;
  const newProjFormEl = projForm.formEl;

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

  const runsChipBtn = h("button", {
    id: "agent-sidebar-runs-chip",
    type: "button",
    className: "agent-auto-filter-chip",
    "aria-pressed": "false",
    title: "Show automation run sessions",
    text: "Runs",
    on: {
      click: () => {
        const next = !store.getState().includeAutomationRuns;
        store.setIncludeAutomationRuns(next);
        runsChipBtn.setAttribute("aria-pressed", next ? "true" : "false");
        callbacks.onToggleAutomationRuns?.(next);
      },
    },
  });
  const automationsDock = callbacks.automationsController
    ? createAutomationsDock({
        store,
        controller: callbacks.automationsController,
        onOpenDrawer: (id) => callbacks.onOpenAutomations?.(id),
        onNewManual: () => callbacks.onNewManualAutomation?.(),
        onGuideWithAgent: () => callbacks.onGuideAutomation?.(),
      })
    : null;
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
      h("h2", { className: "panel-title", text: "Sessions" }),
      h("div", { className: "agent-sidebar-actions" }, newBtn, newProjBtn, collapseBtn)
    ),
    newProjFormEl,
    h("div", { className: "agent-search-row" }, searchEl, runsChipBtn),
    listEl,
    loadMoreBtn,
    importer.el,
    automationsDock ? automationsDock.el : null,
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
    const metaTitle = `${badge.label} · ${formatRelativeTime(session.updated_at)}`;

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
      h("span", { className: "agent-session-title", title: titleText, text: titleText }),
      h("span", { className: "agent-session-age mono", title: metaTitle, text: formatCompactAge(session.updated_at) })
    );

    const openTabLink = h(
      "a",
      {
        className: "agent-session-action agent-session-popout",
        href: buildSessionTabUrl(session.id),
        target: "_blank",
        rel: "noopener noreferrer",
        "aria-label": `Open ${titleText} in new tab`,
        title: "Open in new tab",
        on: { click: (ev) => ev.stopPropagation() },
      },
      iconSvg("external-link")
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

    const actionsEl = h("span", { className: "agent-session-actions" }, openTabLink, delBtn);
    return h("li", { className: isActive ? "agent-session-item is-active" : "agent-session-item", dataset: { sessionId: session.id } }, selectBtn, actionsEl);
  }

  function buildProjectChatNodes(proj, page, chats, state) {
    if (projectPages.isFailed(proj.id)) {
      return [
        h("li", { className: "agent-project-chats-note" },
          h("span", { text: "Could not load sessions. " }),
          h("button", {
            type: "button",
            className: "btn btn-sm",
            text: "Retry",
            on: { click: () => projectPages.retry(proj.id) },
          })),
      ];
    }
    if (!page.loaded && page.loading) {
      return [h("li", { className: "agent-project-chats-note", text: "Loading…" })];
    }
    const nodes = chats.map((s) => buildSessionItemNode(s, state));
    if (page.loaded && page.nextCursor) {
      nodes.push(
        h("li", { className: "agent-project-chats-more" },
          h("button", {
            type: "button",
            className: "btn btn-sm agent-project-load-more",
            text: page.loading ? "Loading…" : "Load more",
            disabled: page.loading,
            on: { click: () => projectPages.loadMore(proj.id) },
          }))
      );
    }
    return nodes;
  }

  function renderSessionList(state) {
    const q = state.filterQuery.trim().toLowerCase();
    const showRuns = Boolean(state.includeAutomationRuns);
    const filtered = state.sessions.filter((s) => {
      if (!showRuns && s.origin === "automation" && s.id !== state.activeSessionId) return false;
      return matchesQuery(s, q);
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
    const totalGroups = projects.length + 1; // The Chats group always renders.
    const activeProjectId = state.activeSession?.project_id || state.activeProjectId || "";
    const resolveCollapsed = (gid, hasActive) => {
      if (q) return false;
      if (userToggledProjects.has(gid)) return userToggledProjects.get(gid);
      return !hasActive && totalGroups > 1;
    };

    // Default "Chats" group: sessions without a project, rendered first and
    // always visible so project-less chats keep a permanent entry point.
    const quickActive = (!activeProjectId && Boolean(state.activeSessionId)) || quickChats.some((s) => s.id === state.activeSessionId);
    const quickCollapsed = resolveCollapsed("chats", quickActive);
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
              title: "Sessions without a project",
              "aria-expanded": quickCollapsed ? "false" : "true",
              on: {
                click: () => {
                  userToggledProjects.set("chats", !quickCollapsed);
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
                h("span", { className: "agent-project-folder", "aria-hidden": "true" }, iconSvg("chat")),
                h("span", { className: "agent-project-name", text: "Chats" })
              )
            )
          ),
          h("button", { type: "button", className: "agent-project-add-chat", title: "New Chat", text: "+", on: { click: () => callbacks.onCreateSession("") } })
        ),
        h("ul", { className: "agent-project-chats", hidden: quickCollapsed }, quickChats.map((s) => buildSessionItemNode(s, state)))
      )
    );

    projectPages.prune(projects.map((p) => p.id));
    for (const proj of projects) {
      const page = projectPages.getPage(proj.id);
      const rawChats = page.loaded ? page.sessions : (byProject.get(proj.id) || []);
      const chats = rawChats.filter((s) => matchesQuery(s, q));
      if (q && chats.length === 0 && !proj.name.toLowerCase().includes(q)) continue;
      const hasActive = proj.id === activeProjectId || chats.some((s) => s.id === state.activeSessionId);
      const isCollapsed = resolveCollapsed(proj.id, hasActive);
      if (!isCollapsed) projectPages.ensureLoaded(proj.id);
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
                title: wsLabel,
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
                  h("span", { className: "agent-project-name", text: proj.name }),
                  branchPill
                )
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
          h("ul", { className: "agent-project-chats", hidden: isCollapsed }, buildProjectChatNodes(proj, page, chats, state))
        )
      );
    }

    replaceContent(listEl, groupNodes);
  }

  const LIST_REASONS = new Set(["init", "sessions", "projects", "filter", "hydrate", "status", "turn", "turn-end", "approval"]);

  return {
    update(state, reason = "init") {
      projectPages.sync(state);
      if (state.nextCursor) serverHasMore = true;
      asideEl.hidden = Boolean(state.sidebarCollapsed);
      collapseBtn.setAttribute("aria-expanded", state.sidebarCollapsed ? "false" : "true");
      loadMoreBtn.hidden = !state.nextCursor;
      if (LIST_REASONS.has(reason)) renderSessionList(state);
      if (reason === "mcp" || reason === "init") mcpPanel.update(state);
      if (automationsDock && (reason === "automations" || reason === "init")) automationsDock.update(state);
      importer.update();
    },
    destroy() {
      window.clearTimeout(searchDebounce);
      filterInput.removeEventListener("input", onFilterInput);
      projectPages.destroy();
      importer.destroy();
      if (automationsDock) automationsDock.destroy();
      mcpPanel.destroy();
      container.replaceChildren();
    },
  };
}
