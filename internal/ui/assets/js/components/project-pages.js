/**
 * Per-project session pagination for the sidebar (Spec 03 §4.2).
 *
 * Each project group lazily loads its own keyset-paged session list via
 * GET /v1/agent/sessions?project_id=<id>, independent of the global flat
 * session list. Pages are cached per (project, Runs-filter signature) and kept
 * in sync with the flat list so creates, deletes, moves, and status updates
 * never leave a group stale. Title/workspace_root filtering stays client-side
 * (Spec 03 §4.2 search semantics), so pages are fetched without `q`.
 */

const PAGE_LIMIT = 50;

/**
 * @param {ReturnType<import("../store.js").createAgentStore>} store
 * @param {ReturnType<import("../api.js").createAgentApi>} api
 * @param {{ onUpdate?: () => void }} [hooks]
 */
export function createProjectPages(store, api, hooks = {}) {
  const pages = new Map();
  let destroyed = false;
  let seenIds = new Set();
  let seenProjectOf = new Map();

  function getPage(projectId) {
    let page = pages.get(projectId);
    if (!page) {
      page = { sessions: [], nextCursor: null, loaded: false, loading: false, sig: "", failedSig: "", token: 0 };
      pages.set(projectId, page);
    }
    return page;
  }

  function sigFor(state) {
    return String(Boolean(state.includeAutomationRuns));
  }

  async function load(projectId, append) {
    const page = getPage(projectId);
    if (page.loading) return;
    const state = store.getState();
    const sig = sigFor(state);
    const token = ++page.token;
    page.loading = true;
    let ok = false;
    try {
      const res = await api.listSessions({
        projectId,
        includeArchived: false,
        includeAutomations: Boolean(state.includeAutomationRuns),
        limit: PAGE_LIMIT,
        cursor: append ? (page.nextCursor || "") : "",
      });
      if (destroyed || token !== page.token) return;
      const incoming = Array.isArray(res?.sessions) ? res.sessions : [];
      if (append) {
        const seen = new Set(page.sessions.map((s) => s.id));
        for (const s of incoming) if (!seen.has(s.id)) page.sessions.push(s);
      } else {
        page.sessions = incoming;
      }
      page.nextCursor = res?.next_cursor || null;
      page.loaded = true;
      page.sig = sig;
      page.failedSig = "";
      ok = true;
    } catch (_) {
      // Keep previous contents; record the failed signature so auto-retry does
      // not loop. The user can retry explicitly via retry().
    }
    if (!destroyed && token === page.token) {
      page.loading = false;
      if (!ok) page.failedSig = sig;
      if (hooks.onUpdate) hooks.onUpdate();
    }
  }

  function ensureLoaded(projectId) {
    const page = getPage(projectId);
    const sig = sigFor(store.getState());
    if (page.loading || page.failedSig === sig) return;
    if (page.loaded && page.sig === sig) return;
    load(projectId, false);
  }

  function retry(projectId) {
    getPage(projectId).failedSig = "";
    load(projectId, false);
  }

  function loadMore(projectId) {
    const page = getPage(projectId);
    if (!page.loaded || !page.nextCursor || page.loading) return;
    load(projectId, true);
  }

  function isFailed(projectId) {
    const page = pages.get(projectId);
    if (!page) return false;
    return page.failedSig === sigFor(store.getState());
  }

  function sortSessionsDesc(list) {
    list.sort((a, b) => Date.parse(b.updated_at || 0) - Date.parse(a.updated_at || 0));
  }

  function upsertIntoLoadedPage(pid, session) {
    if (!pid) return;
    const page = pages.get(pid);
    if (!page || !page.loaded) return;
    const idx = page.sessions.findIndex((x) => x.id === session.id);
    if (idx >= 0) page.sessions[idx] = session;
    else page.sessions.push(session);
    sortSessionsDesc(page.sessions);
  }

  function removeFromLoadedPage(pid, sessionId) {
    if (!pid) return;
    const page = pages.get(pid);
    if (page && page.loaded) page.sessions = page.sessions.filter((x) => x.id !== sessionId);
  }

  // Keep loaded pages consistent with the global flat list: drop sessions
  // deleted or archived from it, insert newly created/unarchived ones, move
  // sessions whose project changed, and refresh in-place copies on updates.
  function sync(state) {
    const sessions = Array.isArray(state.sessions) ? state.sessions : [];
    if (state.archivedView || state.sessionsSyncedForArchived) {
      for (const s of sessions) {
        const pid = s.project_id || seenProjectOf.get(s.id) || "";
        if (s.status === "archived") {
          seenIds.delete(s.id);
          seenProjectOf.delete(s.id);
          removeFromLoadedPage(pid, s.id);
        } else if (s.project_id) {
          upsertIntoLoadedPage(s.project_id, s);
        }
      }
      return;
    }

    const currentIds = new Set();
    for (const s of sessions) {
      if (s.status !== "archived") currentIds.add(s.id);
    }

    for (const id of Array.from(seenIds)) {
      if (currentIds.has(id)) continue;
      const pid = seenProjectOf.get(id) || "";
      seenIds.delete(id);
      seenProjectOf.delete(id);
      removeFromLoadedPage(pid, id);
    }

    for (const s of sessions) {
      const pid = s.project_id || "";
      if (s.status === "archived") {
        removeFromLoadedPage(pid, s.id);
        continue;
      }
      const prevPid = seenProjectOf.get(s.id);
      seenIds.add(s.id);
      seenProjectOf.set(s.id, pid);
      if (prevPid !== undefined && prevPid !== pid) {
        removeFromLoadedPage(prevPid, s.id);
      }
      upsertIntoLoadedPage(pid, s);
    }
  }

  function prune(validProjectIds) {
    const valid = new Set(validProjectIds);
    for (const pid of Array.from(pages.keys())) {
      if (!valid.has(pid)) pages.delete(pid);
    }
  }

  function destroy() {
    destroyed = true;
    pages.clear();
    seenIds.clear();
    seenProjectOf.clear();
  }

  return { getPage, ensureLoaded, retry, loadMore, isFailed, sync, prune, destroy };
}