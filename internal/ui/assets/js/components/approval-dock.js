/**
 * Sticky Pending Approvals Dock & Single Consolidated Turn Status Strip.
 * Pinned directly above the composer so blocking decisions never hide mid-scroll
 * and overlapping status strings consolidate into one predictable control.
 */

import { h, replaceContent } from "../dom.js";
import { renderApprovalCard } from "./approval-card.js";

/**
 * Returns true if an approval record is still pending and not expired.
 * @param {Record<string, any> | null | undefined} appr
 * @returns {boolean}
 */
export function isApprovalPending(appr) {
  if (!appr || (appr.decision || "pending") !== "pending") return false;
  const expiresMs = Date.parse(appr.expires_at || "");
  return !(Number.isFinite(expiresMs) && expiresMs <= Date.now());
}

/**
 * Builds a single dock container mounting sticky pending approvals and the consolidated
 * active turn status strip directly above the composer form.
 * @param {{
 *   rootEl: HTMLElement,
 *   api: ReturnType<import("../api.js").createAgentApi>,
 *   store: ReturnType<import("../store.js").createAgentStore>,
 *   bridge: Record<string, any>,
 *   onSyncSession?: (id: string) => void,
 * }} ctx
 */
export function createComposerDock(ctx) {
  let cleanups = [];
  let renderedKey = "";

  const statusDotEl = h("span", { className: "dot dot-decode", "aria-hidden": "true" });
  const statusTextEl = h("span", { id: "agent-composer-status", className: "agent-composer-status-text", text: "" });
  const statusElapsedEl = h("span", { id: "agent-composer-status-elapsed", className: "agent-composer-status-elapsed mono", text: "", hidden: true });

  const statusStripEl = h(
    "div",
    { id: "agent-composer-status-strip", className: "agent-composer-status-strip", role: "status", "aria-live": "polite", hidden: true },
    h("span", { className: "agent-composer-status-pill" }, statusDotEl, statusTextEl, statusElapsedEl)
  );

  const approvalDockEl = h("div", {
    id: "agent-approval-dock",
    className: "agent-approval-dock",
    role: "region",
    "aria-label": "Pending approvals",
    hidden: true,
  });

  const contextPillEl = h("div", { id: "agent-session-context", className: "agent-session-context", hidden: true });
  const el = h("div", { className: "agent-composer-dock" }, contextPillEl, approvalDockEl, statusStripEl);

  function clearApprovals() {
    for (const fn of cleanups) fn();
    cleanups = [];
    approvalDockEl.replaceChildren();
    approvalDockEl.hidden = true;
    renderedKey = "";
  }

  function updateApprovals(state) {
    updateContext(state.activeSession);
    if (!state.activeSession || !(state.approvalsById instanceof Map)) {
      if (renderedKey !== "") clearApprovals();
      return;
    }
    const pending = [];
    for (const appr of state.approvalsById.values()) {
      if (isApprovalPending(appr)) pending.push(appr);
    }
    if (pending.length === 0) {
      if (renderedKey !== "") clearApprovals();
      return;
    }
    const nextKey = `${state.activeSessionId || ""}:` + pending.map((a) => `${a.id}:${a.decision}:${a.expires_at}`).join("|");
    if (nextKey === renderedKey) return;
    renderedKey = nextKey;

    for (const fn of cleanups) fn();
    cleanups = [];
    const cards = pending.map((appr) => {
      const built = renderApprovalCard(appr, ctx);
      cleanups.push(built.destroy);
      return built.el;
    });
    replaceContent(approvalDockEl, cards);
    approvalDockEl.hidden = false;
  }

  function updateStatus(info, sessionStatus = "idle") {
    if (!info || typeof info === "string") {
      statusStripEl.hidden = true;
      statusTextEl.textContent = "";
      statusElapsedEl.textContent = "";
      statusElapsedEl.hidden = true;
      return;
    }
    statusStripEl.hidden = false;
    statusDotEl.className = sessionStatus === "awaiting_approval" ? "dot dot-prefill" : "dot dot-decode";
    statusTextEl.textContent = info.base || "";
    if (info.elapsed) {
      statusElapsedEl.textContent = info.elapsed;
      statusElapsedEl.hidden = false;
    } else {
      statusElapsedEl.textContent = "";
      statusElapsedEl.hidden = true;
    }
  }

  // updateContext renders the persistent session repository indicator (branch or
  // linked worktree) above the composer; hidden for non-git workspaces.
  function updateContext(session) {
    const branch = String(session?.git_branch || "").trim();
    const worktree = String(session?.git_worktree || "").trim();
    const workspace = String(session?.workspace_root || "").trim();
    if (!branch || !workspace) {
      contextPillEl.hidden = true;
      contextPillEl.replaceChildren();
      contextPillEl.removeAttribute("title");
      return;
    }
    const label = worktree ? `${branch} · wt:${worktree}` : branch;
    const tip = workspace + (worktree ? ` · worktree: ${worktree}` : "");
    contextPillEl.hidden = false;
    contextPillEl.title = tip;
    contextPillEl.setAttribute("aria-label", `Session repository: ${tip}`);
    contextPillEl.replaceChildren(
      h("span", { className: "agent-session-context-glyph", "aria-hidden": "true", text: "⎇" }),
      h("span", { className: "agent-session-context-text mono", text: label })
    );
  }

  return {
    el,
    updateApprovals,
    updateStatus,
    destroy() {
      clearApprovals();
      contextPillEl.hidden = true;
      contextPillEl.replaceChildren();
    },
  };
}
