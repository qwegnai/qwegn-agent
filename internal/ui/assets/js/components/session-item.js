/**
 * Session list row (Spec 03 §4.2): status glyph + truncated title + compact age,
 * with hover/focus actions (open-in-tab, archive/unarchive, delete).
 * Extracted from sidebar.js so the archived panel can reuse the same row.
 */

import { buildSessionTabUrl, formatCompactAge, formatRelativeTime, h, iconSvg } from "../dom.js";

export const STATUS_BADGE_MAP = {
  idle: { glyph: "●", label: "Idle" },
  running: { glyph: "◐", label: "Running" },
  awaiting_approval: { glyph: "⚠", label: "Approval" },
  paused: { glyph: "⏸", label: "Paused" },
  error: { glyph: "✕", label: "Error" },
  archived: { glyph: "▪", label: "Archived" },
};

/**
 * @param {Record<string, any>} s
 * @param {string} q
 * @returns {boolean}
 */
export function matchesQuery(s, q) {
  if (!q) return true;
  return (
    String(s.title || "").toLowerCase().includes(q) ||
    String(s.workspace_root || "").toLowerCase().includes(q)
  );
}

/**
 * Builds one sidebar session row.
 * @param {Record<string, any>} session
 * @param {Record<string, any>} state
 * @param {{
 *   archivedMode?: boolean,
 *   callbacks?: {
 *     onSelectSession?: (id: string) => void,
 *     onDeleteSession?: (id: string) => void,
 *     onArchiveSession?: (session: Record<string, any>) => void,
 *     onUnarchiveSession?: (session: Record<string, any>) => void,
 *   },
 * }} [opts]
 */
export function buildSessionItemNode(session, state, opts = {}) {
  const archivedMode = Boolean(opts.archivedMode);
  const cbs = opts.callbacks || {};
  const isActive = session.id === state.activeSessionId;
  const badge = STATUS_BADGE_MAP[session.status] || STATUS_BADGE_MAP.idle;
  const titleText = session.title || "Untitled session";
  const metaTitle = archivedMode && session.archived_at
    ? `Archived ${formatRelativeTime(session.archived_at)}`
    : `${badge.label} · ${formatRelativeTime(session.updated_at)}`;

  const selectBtn = h(
    "button",
    {
      type: "button",
      className: "agent-session-select-btn",
      "aria-current": isActive ? "page" : null,
      on: { click: () => cbs.onSelectSession?.(session.id) },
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

  const archiveBtn = h(
    "button",
    {
      type: "button",
      className: archivedMode ? "agent-session-action agent-session-unarchive" : "agent-session-action agent-session-archive",
      "aria-label": archivedMode ? `Unarchive session ${titleText}` : `Archive session ${titleText}`,
      title: archivedMode ? `Unarchive session ${titleText}` : `Archive session ${titleText}`,
      on: {
        click: (ev) => {
          ev.stopPropagation();
          if (archivedMode) cbs.onUnarchiveSession?.(session);
          else cbs.onArchiveSession?.(session);
        },
      },
    },
    iconSvg(archivedMode ? "unarchive" : "archive")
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
        cbs.onDeleteSession?.(session.id);
      },
    },
  });

  const actionsEl = h("span", { className: "agent-session-actions" }, openTabLink, archiveBtn, delBtn);
  return h("li", { className: isActive ? "agent-session-item is-active" : "agent-session-item", dataset: { sessionId: session.id } }, selectBtn, actionsEl);
}