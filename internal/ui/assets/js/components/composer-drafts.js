/**
 * Per-Session Composer Draft Store.
 * Keeps unsent prompt text, media attachments, and context refs isolated per conversation.
 */

export const DEFAULT_COMPOSER_PLACEHOLDER =
  "Ask anything… type / for skills & MCP tools, @ for files & chats";

function isEmptyDraft(text, attachments, refs) {
  return !text && (!attachments || attachments.length === 0) && (!refs || refs.length === 0);
}

/**
 * Creates a bounded LRU store mapping sessionId -> { text, attachments, refs }.
 * @param {number} [maxEntries=64]
 */
export function createComposerDraftStore(maxEntries = 64) {
  const drafts = new Map();
  let currentSessionId = null;

  function touchSet(sessionId, draft) {
    if (!sessionId) return;
    const text = String(draft?.text ?? "");
    const attachments = Array.isArray(draft?.attachments) ? draft.attachments.slice() : [];
    const refs = Array.isArray(draft?.refs) ? draft.refs.slice() : [];
    drafts.delete(sessionId);
    if (isEmptyDraft(text, attachments, refs)) return;
    drafts.set(sessionId, { text, attachments, refs });
    while (drafts.size > maxEntries) {
      const oldestKey = drafts.keys().next().value;
      drafts.delete(oldestKey);
    }
  }

  function get(sessionId) {
    if (!sessionId) return { text: "", attachments: [], refs: [] };
    const found = drafts.get(sessionId);
    if (!found) return { text: "", attachments: [], refs: [] };
    return {
      text: found.text,
      attachments: found.attachments.slice(),
      refs: found.refs.slice(),
    };
  }

  return {
    getCurrentSessionId: () => currentSessionId,
    save(sessionId, text, attachments, refs) {
      touchSet(sessionId, { text, attachments, refs });
    },
    get,
    clear(sessionId) {
      if (sessionId) drafts.delete(sessionId);
    },
    drop(sessionIds) {
      const ids = Array.isArray(sessionIds) ? sessionIds : [sessionIds];
      let droppedCurrent = false;
      for (const id of ids) {
        if (!id) continue;
        drafts.delete(id);
        if (currentSessionId === id) {
          currentSessionId = null;
          droppedCurrent = true;
        }
      }
      return droppedCurrent;
    },
    switchSession(nextSessionId, currentSnapshot) {
      const next = nextSessionId || null;
      if (next === currentSessionId) return null;
      if (currentSessionId && currentSnapshot) {
        touchSet(currentSessionId, currentSnapshot);
      }
      currentSessionId = next;
      return get(next);
    },
    reset() {
      drafts.clear();
      currentSessionId = null;
    },
  };
}
