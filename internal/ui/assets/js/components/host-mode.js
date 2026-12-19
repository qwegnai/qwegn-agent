/**
 * Host Mode: per-session execution boundary (params.execution_scope) plus the
 * Tier A multi-root folder attachments (params.additional_roots).
 *
 * Host Mode never bypasses hard red-lines: every outside-workspace file action and
 * every unsandboxed shell command is still screened by the Decision Sidecar, and
 * Seatbelt is re-enforced automatically when the Decision Model unloads.
 */

import { announce } from "../platform.js";

/**
 * Resolves whether Host Mode (outside-workspace / outside-Seatbelt execution) is
 * enabled for a session. Mirrors loop.ResolveSessionExecutionScope: the per-session
 * execution_scope param wins, and a disk-wide sandbox_enabled=false still means host.
 * @param {Record<string, any> | null} session
 * @param {Record<string, any> | null} settings
 * @returns {boolean}
 */
export function resolveSessionHostMode(session, settings) {
  const scope = session?.params?.execution_scope;
  if (typeof scope === "string" && scope.length > 0) return scope === "host";
  return settings?.ergonomic?.sandbox_enabled === false;
}

/**
 * Resolves the session's user-attached extra folders (Tier A multi-root).
 * @param {Record<string, any> | null} session
 * @returns {string[]}
 */
export function resolveSessionAdditionalRoots(session) {
  const roots = session?.params?.additional_roots;
  if (!Array.isArray(roots)) return [];
  return roots.filter((r) => typeof r === "string" && r.trim().length > 0);
}

/**
 * Reports whether Host Mode may be toggled: disk opt-in plus a loaded Decision Model.
 * @param {Record<string, any> | null} settings
 * @param {Record<string, any> | null} state
 * @returns {{ allowed: boolean, reason: string }}
 */
export function resolveHostModeCapability(settings, state) {
  if (settings?.locked?.allow_unsandboxed_exec === false) {
    return { allowed: false, reason: "Host Mode is locked off on disk (locked.allow_unsandboxed_exec=false)." };
  }
  if (state?.sidecarWarning != null) {
    return { allowed: false, reason: "Host Mode requires a loaded Decision Model; load one before enabling Host Mode." };
  }
  return { allowed: true, reason: "" };
}

/**
 * Toggles per-session Host Mode via PATCH /v1/sessions/:id with optimistic rollback.
 */
export async function toggleSessionHostMode({ store, api, bridge, rootEl, forceEnable = null, quiet = false }) {
  const state = store.getState();
  const sess = state.activeSession;
  if (!sess) return;
  const cap = resolveHostModeCapability(state.settings, state);
  const currentlyOn = resolveSessionHostMode(sess, state.settings);
  const nextOn = forceEnable === null ? !currentlyOn : Boolean(forceEnable);
  if (nextOn && !cap.allowed) {
    bridge?.showToast?.(cap.reason, true);
    announce(rootEl, cap.reason, "assertive");
    return;
  }
  if (nextOn === currentlyOn) return;

  const prevParams = sess.params ? { ...sess.params } : {};
  const nextParams = { ...prevParams, execution_scope: nextOn ? "host" : "sandbox" };
  store.upsertSessionSummary({ id: sess.id, params: nextParams });
  try {
    const resp = await api.patchSession(sess.id, { params: nextParams });
    if (resp?.session) store.upsertSessionSummary(resp.session);
    if (!quiet) {
      const msg = nextOn
        ? "Host Mode enabled: file edits and shell commands may run on the live host. Every outside-workspace action is screened by the Decision Model; hard red-lines stay enforced."
        : "Host Mode disabled: back inside the Seatbelt sandbox.";
      announce(rootEl, msg);
      bridge?.showToast?.(msg, nextOn);
    }
  } catch (err) {
    store.upsertSessionSummary({ id: sess.id, params: prevParams });
    bridge?.showToast?.(err?.message || "Failed to toggle Host Mode.", true);
  }
}

/**
 * Attaches an extra folder to this session (stays inside Seatbelt), with optimistic rollback.
 * @param {string} path absolute folder path
 */
export async function addSessionFolder({ store, api, bridge, rootEl, path }) {
  const state = store.getState();
  const sess = state.activeSession;
  const trimmed = String(path || "").trim();
  if (!sess || !trimmed) return;
  const roots = resolveSessionAdditionalRoots(sess);
  if (roots.includes(trimmed)) {
    bridge?.showToast?.(`${trimmed} is already attached to this session.`, false);
    return;
  }
  const prevParams = sess.params ? { ...sess.params } : {};
  const nextParams = { ...prevParams, additional_roots: [...roots, trimmed] };
  store.upsertSessionSummary({ id: sess.id, params: nextParams });
  try {
    const resp = await api.patchSession(sess.id, { params: nextParams });
    if (resp?.session) store.upsertSessionSummary(resp.session);
    const msg = `Attached ${trimmed} to this session (read/write inside the sandbox).`;
    announce(rootEl, msg);
    bridge?.showToast?.(msg, false);
  } catch (err) {
    store.upsertSessionSummary({ id: sess.id, params: prevParams });
    bridge?.showToast?.(err?.message || "Failed to attach folder.", true);
  }
}

/**
 * Removes a previously attached extra folder from this session.
 */
export async function removeSessionFolder({ store, api, bridge, rootEl, path }) {
  const state = store.getState();
  const sess = state.activeSession;
  if (!sess) return;
  const trimmed = String(path || "").trim();
  const roots = resolveSessionAdditionalRoots(sess).filter((r) => r !== trimmed);
  const prevParams = sess.params ? { ...sess.params } : {};
  const nextParams = { ...prevParams, additional_roots: roots };
  store.upsertSessionSummary({ id: sess.id, params: nextParams });
  try {
    const resp = await api.patchSession(sess.id, { params: nextParams });
    if (resp?.session) store.upsertSessionSummary(resp.session);
  } catch (err) {
    store.upsertSessionSummary({ id: sess.id, params: prevParams });
    bridge?.showToast?.(err?.message || "Failed to detach folder.", true);
  }
}