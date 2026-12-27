/**
 * Composer submission, busy Queue/Steer dispatch, /plan & /goal prefix handling,
 * and Plan Panel Approve & Execute / Approve & Goal handoffs.
 */

import { makeClientId } from "../dom.js";
import { announce } from "../platform.js";
import { activateGoalMode, activateSessionPreset, toggleSessionPlanMode } from "./composer-toolbar.js";
import { addSessionFolder } from "./host-mode.js";

/**
 * Parses leading "/plan <task>", "/challenge <task>", "/goal <task>", or "/add-dir <path>" slash commands.
 * @param {string} raw
 * @returns {{ mode: "plan" | "challenge" | "goal" | "adddir" | "automation" | "", prompt: string }}
 */
function parseComposerSlashPrefix(raw) {
  const trimmed = String(raw || "").trim();
  const planMatch = trimmed.match(/^\/plan(?:\s+([\s\S]*))?$/i);
  if (planMatch) return { mode: "plan", prompt: (planMatch[1] || "").trim() };
  const challengeMatch = trimmed.match(/^\/challenge(?:\s+([\s\S]*))?$/i);
  if (challengeMatch) return { mode: "challenge", prompt: (challengeMatch[1] || "").trim() };
  const goalMatch = trimmed.match(/^\/goal(?:\s+([\s\S]*))?$/i);
  if (goalMatch) return { mode: "goal", prompt: (goalMatch[1] || "").trim() };
  const addDirMatch = trimmed.match(/^\/add-dir(?:\s+([\s\S]*))?$/i);
  if (addDirMatch) return { mode: "adddir", prompt: (addDirMatch[1] || "").trim() };
  const autoMatch = trimmed.match(/^\/automation(?:\s+([\s\S]*))?$/i);
  if (autoMatch) return { mode: "automation", prompt: (autoMatch[1] || "").trim() };
  return { mode: "", prompt: trimmed };
}

/**
 * Submits a composer message: when busy (and no attachments), enqueues as "queue" or "steer";
 * when idle, applies /plan or /goal prefix transitions and starts an immediate turn.
 */
export async function submitComposerOrQueue(opts) {
  const {
    store, api, bridge, callbacks, composerInput, getDraft, clearDraft,
    restoreDraft, setSending, setAutoFollow, updateComposer, queueMode = "queue",
  } = opts;
  const session = store.getState().activeSession;
  if (!session) return;
  if (session.status === "archived") {
    announce(callbacks?.rootEl, "This conversation is archived — unarchive it to continue.", "assertive");
    return;
  }

  const isBusy = session.status === "running" || session.status === "awaiting_approval";
  const draft = getDraft();
  const parsed = parseComposerSlashPrefix(draft.text);
  let text = parsed.prompt;
  if (!text && draft.attachments.length === 0 && draft.refs.length === 0 && !parsed.mode) return;
  if (parsed.mode === "automation") {
    text = `Load the built-in automation skill (load_skill("automation")) and guide me step-by-step using ask_user to create an automation: ${text}`.trim();
  }

  if (parsed.mode === "adddir") {
    if (!text) {
      bridge?.showToast?.("Usage: /add-dir <absolute folder path>", true);
      return;
    }
    if (isBusy) {
      bridge?.showToast?.("Stop the active turn before attaching folders.", true);
      return;
    }
    clearDraft();
    try {
      await addSessionFolder({ store, api, bridge, rootEl: callbacks.rootEl, path: text });
    } finally {
      updateComposer(store.getState());
    }
    return;
  }

  if (isBusy) {
    if (draft.attachments.length > 0) {
      bridge?.showToast?.("Wait for active turn or stop before sending media attachments.", true);
      return;
    }
    if (parsed.mode === "challenge" && !text) {
      bridge?.showToast?.("Wait for the active turn to finish before switching preset, or include a prompt to queue.", true);
      return;
    }
    const qText = parsed.mode === "challenge"
      ? `Falsify assumptions, check simpler codebase reuse, and compare tradeoffs: ${text}`
      : (parsed.mode ? draft.text : text);
    if (!qText && draft.refs.length === 0) return;
    setSending(true);
    clearDraft();
    try {
      const resp = await api.enqueueMessage(session.id, { content: qText, mode: queueMode, context_refs: draft.refs });
      if (resp?.queue) store.applySseEvent("queue.updated", { session_id: session.id, queue: resp.queue });
      announce(callbacks.rootEl, queueMode === "steer" ? "Queued to steer after current tool" : "Message queued");
    } catch (err) {
      restoreDraft(draft.text, draft.attachments, draft.refs);
      bridge?.showToast?.(err?.message || "Failed to queue message.", true);
    } finally {
      setSending(false);
      updateComposer(store.getState());
    }
    return;
  }

  setSending(true);
  try {
    if (parsed.mode === "plan") {
      await toggleSessionPlanMode({ store, api, bridge, rootEl: callbacks.rootEl, forceEnable: true, quiet: Boolean(text) });
      if (!text) { clearDraft(); return; }
    } else if (parsed.mode === "challenge") {
      await activateSessionPreset({ store, api, bridge, rootEl: callbacks.rootEl, presetId: "design-challenger", quiet: Boolean(text) });
      if (!text) { clearDraft(); return; }
    } else if (parsed.mode === "goal") {
      await activateGoalMode({ store, api, bridge, rootEl: callbacks.rootEl, quiet: Boolean(text) });
      if (!text) { clearDraft(); return; }
    }
    const tempId = makeClientId("opt");
    clearDraft();
    if (store.getState().activeSessionId === session.id) {
      store.addOptimisticUserMessage(tempId, text, draft.attachments, draft.refs);
      setAutoFollow(true);
    }
    const resp = await api.submitTurn(session.id, {
      content: text,
      attachments: draft.attachments.map((a) => ({ mime: a.mime, name: a.name, data_base64: a.data_base64 })),
      context_refs: draft.refs,
      idempotency_key: makeClientId("turn"),
    });
    if (resp?.session_title) store.upsertSessionSummary({ id: session.id, title: resp.session_title });
    if (store.getState().activeSessionId === session.id) {
      store.reconcileOptimisticMessage(tempId, resp?.user_message || null);
    }
  } catch (err) {
    restoreDraft(draft.text, draft.attachments, draft.refs);
    const msg = err?.message || "Failed to send message.";
    bridge?.showToast?.(msg, true);
    announce(callbacks.rootEl, msg, "assertive");
  } finally {
    setSending(false);
    updateComposer(store.getState());
  }
}

/**
 * Handles Plan Panel action buttons: Approve & Execute, Approve & Run /goal, or Exit Plan.
 */
export async function executePlanPanelAction({ action, store, api, bridge, rootEl }) {
  const sess = store.getState().activeSession;
  if (!sess || sess.status === "running" || sess.status === "awaiting_approval") return;
  try {
    if (action === "exit") {
      await toggleSessionPlanMode({ store, api, bridge, rootEl, forceEnable: false });
      return;
    }
    if (action === "goal") {
      await activateGoalMode({ store, api, bridge, rootEl, quiet: true });
      const resp = await api.submitTurn(sess.id, {
        content: "Execute the approved plan autonomously, keep checklist statuses updated with update_plan, and verify every change before finishing.",
        idempotency_key: makeClientId("plan_goal"),
      });
      if (resp?.user_message?.id) store.applySseEvent("message.created", { session_id: sess.id, message: resp.user_message });
      announce(rootEl, "Plan approved; sent as a goal for autonomous execution", "assertive");
      return;
    }
    await toggleSessionPlanMode({ store, api, bridge, rootEl, forceEnable: false, quiet: true });
    const resp = await api.submitTurn(sess.id, {
      content: "Execute the approved plan step by step, updating statuses with update_plan and verifying the result.",
      idempotency_key: makeClientId("plan_exec"),
    });
    if (resp?.user_message?.id) store.applySseEvent("message.created", { session_id: sess.id, message: resp.user_message });
    announce(rootEl, "Plan approved; executing step by step", "assertive");
  } catch (err) {
    const msg = err?.code === "SESSION_BUSY"
      ? "Session is busy — wait for the current turn to finish (or use Stop) before approving the plan."
      : err?.message || "Plan action failed.";
    bridge?.showToast?.(msg, true);
    announce(rootEl, msg, "assertive");
  }
}
