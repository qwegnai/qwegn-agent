/**
 * Session Sidebar & 1-Click Browser Chat Importer (Spec 03 §4.2).
 * Projects legacy qwg.webui.chats.v1 sessions strictly onto canonical 02 §1.4 DTO,
 * batches POST /v1/agent/sessions/import <= 24 MiB, and preserves localStorage intact.
 */

import { formatRelativeTime, h, replaceContent } from "../dom.js";
import { announce } from "../platform.js";

const IMPORTED_IDS_KEY = "qwg.agent.imported_chat_ids.v1";
const MAX_BATCH_BYTES = 24 * 1024 * 1024;
const ALLOWED_DATA_URL_RE = /^data:(image\/(?:png|jpeg|webp|gif)|video\/(?:mp4|webm));base64,/i;

const STATUS_BADGE_MAP = {
  idle: { glyph: "●", label: "Idle" },
  running: { glyph: "◐", label: "Running" },
  awaiting_approval: { glyph: "⚠", label: "Approval" },
  paused: { glyph: "⏸", label: "Paused" },
  error: { glyph: "✕", label: "Error" },
  archived: { glyph: "▪", label: "Archived" },
};

function readImportedIds() {
  try {
    const raw = localStorage.getItem(IMPORTED_IDS_KEY);
    if (!raw) return new Set();
    const parsed = JSON.parse(raw);
    return new Set(Array.isArray(parsed) ? parsed.filter((v) => typeof v === "string") : []);
  } catch (_) {
    return new Set();
  }
}

function writeImportedIds(idSet) {
  try {
    localStorage.setItem(IMPORTED_IDS_KEY, JSON.stringify(Array.from(idSet)));
  } catch (_) {
    // Ignore storage quota errors cleanly.
  }
}

function projectMediaList(list) {
  if (!Array.isArray(list)) return [];
  const out = [];
  for (const item of list) {
    if (!item || typeof item.dataUrl !== "string") continue;
    if (!ALLOWED_DATA_URL_RE.test(item.dataUrl)) continue;
    out.push({
      name: typeof item.name === "string" ? item.name.slice(0, 200) : "attachment",
      dataUrl: item.dataUrl,
    });
  }
  return out;
}

function projectLegacySession(raw) {
  if (!raw || typeof raw !== "object" || typeof raw.id !== "string" || !raw.id) return null;
  const rawMessages = Array.isArray(raw.messages) ? raw.messages : [];
  if (rawMessages.length === 0) return null;

  const messages = [];
  for (const m of rawMessages) {
    if (!m || typeof m !== "object") continue;
    messages.push({
      id: typeof m.id === "string" ? m.id : "",
      role: typeof m.role === "string" ? m.role : "user",
      content: typeof m.content === "string" ? m.content : "",
      reasoning: typeof m.reasoning === "string" ? m.reasoning : "",
      toolCalls: Array.isArray(m.toolCalls) ? m.toolCalls : [],
      toolCallId: typeof m.toolCallId === "string" ? m.toolCallId : "",
      toolName: typeof m.toolName === "string" ? m.toolName : "",
      images: projectMediaList(m.images),
      videos: projectMediaList(m.videos),
      createdAt: Number.isFinite(Number(m.createdAt)) ? Number(m.createdAt) : 0,
    });
  }
  if (messages.length === 0) return null;

  const tempVal = raw.params?.temperature;
  const temperature =
    tempVal === null || tempVal === undefined || tempVal === ""
      ? null
      : Number.isFinite(Number(tempVal))
        ? Number(tempVal)
        : null;

  return {
    id: raw.id,
    title: typeof raw.title === "string" ? raw.title : "Imported chat",
    systemPrompt: typeof raw.systemPrompt === "string" ? raw.systemPrompt : "",
    workspacePath: typeof raw.workspacePath === "string" ? raw.workspacePath : "",
    params: {
      temperature,
      reasoningEffort:
        typeof raw.params?.reasoningEffort === "string" ? raw.params.reasoningEffort : "inherit",
    },
    messages,
    createdAt: Number.isFinite(Number(raw.createdAt)) ? Number(raw.createdAt) : Date.now(),
    updatedAt: Number.isFinite(Number(raw.updatedAt)) ? Number(raw.updatedAt) : Date.now(),
  };
}

function packImportBatches(projectedSessions) {
  const encoder = new TextEncoder();
  const batches = [];
  const clientWarnings = [];
  let currentBatch = [];
  let currentBytes = 128;

  for (const session of projectedSessions) {
    let candidate = session;
    let candidateBytes = encoder.encode(JSON.stringify(candidate)).byteLength;
    if (candidateBytes > MAX_BATCH_BYTES) {
      candidate = {
        ...candidate,
        messages: candidate.messages.map((m) => ({ ...m, images: [], videos: [] })),
      };
      candidateBytes = encoder.encode(JSON.stringify(candidate)).byteLength;
      clientWarnings.push(
        `Stripped oversized media from "${candidate.title}" to stay under 24 MiB import limit.`
      );
    }
    if (candidateBytes > MAX_BATCH_BYTES) {
      clientWarnings.push(`Skipped "${candidate.title}": text exceeds 24 MiB batch ceiling.`);
      continue;
    }

    if (currentBatch.length > 0 && currentBytes + candidateBytes + 2 > MAX_BATCH_BYTES) {
      batches.push(currentBatch);
      currentBatch = [];
      currentBytes = 128;
    }
    currentBatch.push(candidate);
    currentBytes += candidateBytes + 2;
  }

  if (currentBatch.length > 0) batches.push(currentBatch);
  return { batches, clientWarnings };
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
 *   onRemoteFilter: (q: string) => void,
 *   onLoadMore: () => void,
 *   onImported: () => void,
 * }} callbacks
 */
export function createSidebar(container, store, api, bridge, callbacks) {
  let armedDeleteId = null;
  let armResetTimer = 0;
  let searchDebounce = 0;
  let importDismissed = false;
  let importBusy = false;
  let serverHasMore = false;
  let remoteFilterActive = false;
  let localCandidates = [];

  const newBtn = h("button", {
    id: "agent-new-session-btn",
    type: "button",
    className: "btn btn-primary btn-sm",
    text: "+ New",
    on: { click: () => callbacks.onCreateSession() },
  });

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

  const importSummaryEl = h("p", { id: "agent-import-summary", className: "agent-import-summary" });
  const importBtn = h("button", {
    id: "agent-import-btn",
    type: "button",
    className: "btn btn-primary btn-sm",
    text: "Import Browser Chats",
  });
  const importDismissBtn = h("button", {
    id: "agent-import-dismiss-btn",
    type: "button",
    className: "btn btn-sm",
    text: "Dismiss",
    on: {
      click: () => {
        importDismissed = true;
        importCardEl.hidden = true;
      },
    },
  });
  const importCardEl = h(
    "div",
    { id: "agent-import-card", className: "agent-import-card", hidden: true },
    importSummaryEl,
    h("div", { className: "agent-import-actions" }, importBtn, importDismissBtn)
  );

  const asideEl = h(
    "aside",
    { id: "agent-sidebar", className: "card-panel agent-sidebar", "aria-label": "Agent sessions" },
    h(
      "div",
      { className: "agent-sidebar-head" },
      h("h2", { className: "panel-title", text: "Sessions" }),
      h("div", { className: "agent-sidebar-actions" }, newBtn, collapseBtn)
    ),
    searchEl,
    listEl,
    loadMoreBtn,
    importCardEl
  );

  container.replaceChildren(asideEl);

  function scanLocalImportCandidates() {
    if (typeof bridge?.readLocalChatSessions !== "function") {
      localCandidates = [];
      return;
    }
    try {
      const rawVal = bridge.readLocalChatSessions();
      const parsed = typeof rawVal === "string" ? JSON.parse(rawVal) : rawVal;
      const list = Array.isArray(parsed)
        ? parsed
        : Array.isArray(parsed?.sessions)
          ? parsed.sessions
          : [];
      const alreadyImported = readImportedIds();
      localCandidates = list
        .map(projectLegacySession)
        .filter((s) => s !== null && !alreadyImported.has(s.id));
    } catch (_) {
      localCandidates = [];
    }
  }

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

  const onImportClick = async () => {
    if (importBusy || localCandidates.length === 0) return;
    importBusy = true;
    importBtn.setAttribute("aria-disabled", "true");
    importBtn.textContent = "Importing…";

    const { batches, clientWarnings } = packImportBatches(localCandidates);
    const importedIds = readImportedIds();
    let importedCount = 0;
    let skippedCount = 0;
    let warningCount = clientWarnings.length;

    try {
      for (const batch of batches) {
        const res = await api.importSessions({
          source: "qwg.webui.chats.v1",
          skip_existing: true,
          sessions: batch,
        });
        for (const item of Array.isArray(res?.imported) ? res.imported : []) {
          if (item?.source_id) importedIds.add(item.source_id);
          importedCount += 1;
        }
        for (const item of Array.isArray(res?.skipped) ? res.skipped : []) {
          if (item?.source_id) importedIds.add(item.source_id);
          skippedCount += 1;
        }
        warningCount += Array.isArray(res?.warnings) ? res.warnings.length : 0;
      }
      writeImportedIds(importedIds);
      scanLocalImportCandidates();
      const msg =
        warningCount > 0
          ? `Imported ${importedCount} browser chats (${skippedCount} skipped, ${warningCount} warnings).`
          : `Imported ${importedCount} browser chats (${skippedCount} skipped).`;
      bridge?.showToast?.(msg, false);
      announce(callbacks.rootEl, msg);
      callbacks.onImported();
    } catch (err) {
      writeImportedIds(importedIds);
      const msg = err?.message || "Browser chat import failed.";
      bridge?.showToast?.(msg, true);
      announce(callbacks.rootEl, msg, "assertive");
    } finally {
      importBusy = false;
      importBtn.removeAttribute("aria-disabled");
      importBtn.textContent = "Import Browser Chats";
      updateImportCard();
    }
  };
  importBtn.addEventListener("click", onImportClick);

  function updateImportCard() {
    if (importDismissed || localCandidates.length === 0) {
      importCardEl.hidden = true;
      return;
    }
    importCardEl.hidden = false;
    const count = localCandidates.length;
    importSummaryEl.textContent = `${count} local browser ${count === 1 ? "chat" : "chats"} ready to import into durable Agent history (localStorage stays untouched).`;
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

    if (filtered.length === 0) {
      replaceContent(
        listEl,
        h("li", {
          className: "agent-empty-state",
          text: q ? "No matching sessions." : "No sessions yet. Click + New to start.",
        })
      );
      return;
    }

    const items = filtered.map((session) => {
      const isActive = session.id === state.activeSessionId;
      const badge = STATUS_BADGE_MAP[session.status] || STATUS_BADGE_MAP.idle;
      const isArmed = armedDeleteId === session.id;
      const titleText = session.title || "Untitled session";
      const wsLabel = session.workspace_root
        ? session.workspace_root.split("/").filter(Boolean).slice(-2).join("/")
        : "No workspace";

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
          ` · ${wsLabel} · ${formatRelativeTime(session.updated_at)}`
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
                const prevTitle = prevBtn.closest(".agent-session-item")?.querySelector(".agent-session-title")?.textContent || "session";
                prevBtn.setAttribute("aria-label", `Delete session ${prevTitle}`);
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
    });

    replaceContent(listEl, items);
  }

  scanLocalImportCandidates();
  updateImportCard();
  const LIST_REASONS = new Set(["init", "sessions", "filter", "hydrate", "status", "turn", "turn-end", "approval"]);

  return {
    update(state, reason = "init") {
      if (state.nextCursor) serverHasMore = true;
      asideEl.hidden = Boolean(state.sidebarCollapsed);
      collapseBtn.setAttribute("aria-expanded", state.sidebarCollapsed ? "false" : "true");
      loadMoreBtn.hidden = !state.nextCursor;
      if (LIST_REASONS.has(reason)) renderSessionList(state);
      updateImportCard();
    },
    destroy() {
      window.clearTimeout(armResetTimer);
      window.clearTimeout(searchDebounce);
      filterInput.removeEventListener("input", onFilterInput);
      importBtn.removeEventListener("click", onImportClick);
      container.replaceChildren();
    },
  };
}
