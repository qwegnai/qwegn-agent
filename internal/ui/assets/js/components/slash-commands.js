/**
 * Composer slash-command dispatcher (/plan, /challenge, /goal, /host, /add-dir, /mode, ...).
 * Split out of transcript-render.js to keep that module under the 500-line asset cap.
 */

import { activateSessionPreset } from "./composer-toolbar.js";

async function switchPresetAndPrefill(sess, presetId, prefix, { api, store, bridge, rootEl, composerInput }) {
  if (sess) {
    await activateSessionPreset({ store, api, bridge, rootEl, presetId, quiet: true });
  }
  if (composerInput) {
    const existing = composerInput.value.trim();
    composerInput.value = existing ? `${prefix}${existing}` : prefix;
    composerInput.dispatchEvent(new Event("input"));
    composerInput.focus();
  }
}

export async function handleSlashCommand(cmd, { store, api, bridge, callbacks, palettes, composerInput, onToggleWeb, onToggleAutopilot, onTogglePlan, onToggleHost, onAddFolder, onEnableGoal, clearRefs }) {
  const sess = store.getState().activeSession;
  if (cmd === "/plan") {
    await onTogglePlan?.();
    composerInput?.focus();
    return;
  }
  if (cmd === "/challenge") {
    await switchPresetAndPrefill(sess, "design-challenger", "Falsify assumptions, check simpler codebase reuse, and compare tradeoffs: ", { api, store, bridge, rootEl: callbacks?.rootEl, composerInput });
    return;
  }
  if (cmd === "/goal") {
    await onEnableGoal?.();
    if (composerInput) {
      composerInput.placeholder = "Describe your goal… Agent will decompose with update_plan and iterate until verified";
      composerInput.focus();
    }
    return;
  }
  if (cmd === "/automation" && composerInput) {
    const prefix = 'Load the built-in automation skill (load_skill("automation")) and guide me step-by-step using ask_user to create an automation: ';
    const existing = composerInput.value.trim();
    composerInput.value = existing ? `${prefix}${existing}` : prefix;
    composerInput.dispatchEvent(new Event("input"));
    composerInput.focus();
    return;
  }
  if (cmd === "/orchestrate") {
    await switchPresetAndPrefill(sess, "orchestrator", "Decompose with update_plan and delegate_task (parallel research fan-out, depends_on coder chain, and verifier): ", { api, store, bridge, rootEl: callbacks?.rootEl, composerInput });
    return;
  }
  if (cmd === "/delegate" && composerInput) {
    const existing = composerInput.value.trim();
    composerInput.value = existing ? `Delegate this using delegate_task (parallel research / depends_on DAG): ${existing}` : "Delegate this using delegate_task (parallel research / depends_on DAG): ";
    composerInput.focus();
    return;
  }
  if (cmd === "/stop-agents") {
    const active = (store.getState().subagents || []).filter((r) => r.status === "queued" || r.status === "running");
    if (active.length === 0) {
      bridge?.showToast?.("No active subagents running.", false);
      return;
    }
    try {
      await Promise.all(active.map((r) => api.stopSubagent(r.id)));
      bridge?.showToast?.(`Stopped ${active.length} subagent${active.length > 1 ? "s" : ""}.`, false);
    } catch (err) {
      bridge?.showToast?.(err?.message || "Failed to stop subagents.", true);
    }
    return;
  }
  if (cmd === "/web") { onToggleWeb?.(); return; }
  if (cmd === "/autopilot") { onToggleAutopilot?.(); return; }
  if (cmd === "/host") { onToggleHost?.(); return; }
  if (cmd === "/add-dir") {
    if (composerInput) {
      const existing = composerInput.value.trim();
      composerInput.value = existing && !existing.startsWith("/add-dir") ? `/add-dir ${existing}` : "/add-dir ";
      composerInput.focus();
      const idx = composerInput.value.length;
      composerInput.setSelectionRange(idx, idx);
    } else {
      onAddFolder?.("");
    }
    return;
  }
  if (cmd === "/new") { callbacks.onCreateSession?.(store.getState().activeProjectId || ""); return; }
  if (cmd === "/clear") { clearRefs(); return; }
  if (cmd === "/preset") { palettes.openPresets(); return; }
  if (cmd === "/compact" && sess) {
    try {
      const res = await api.compactSession(sess.id);
      store.applyCompactionResult(res);
      if (res?.noop) bridge?.showToast?.("Nothing to compact — no additional token savings available.", false);
    }
    catch (err) { bridge?.showToast?.(err?.message || "Compaction failed.", true); }
    return;
  }
  if (cmd === "/reload-skills") {
    try {
      const res = await api.reloadSkills(sess?.workspace_root || "", sess?.id || "");
      if (Array.isArray(res?.skills)) store.setSkills(res.skills);
      const diff = [res?.added?.length ? `+${res.added.length} added` : "", res?.updated?.length ? `${res.updated.length} updated` : "", res?.removed?.length ? `-${res.removed.length} removed` : ""].filter(Boolean).join(", ");
      bridge?.showToast?.(`Reloaded ${res?.total ?? res?.skills?.length ?? 0} skills${diff ? ` (${diff})` : ""}.`, false);
    } catch (err) { bridge?.showToast?.(err?.message || "Failed to reload skills.", true); }
    return;
  }
  if (cmd === "/mode" && sess) {
    const order = ["ask", "sandbox-auto", "read-only"];
    const nextMode = order[(order.indexOf(sess.approval_mode) + 1) % order.length];
    try {
      const resp = await api.patchSession(sess.id, { approval_mode: nextMode });
      if (resp?.session) store.upsertSessionSummary(resp.session);
    } catch (err) {
      bridge?.showToast?.(err?.message || "Failed to switch mode.", true);
    }
    return;
  }
  if (cmd === "/help") {
    bridge?.showToast?.("Commands: /plan, /challenge, /orchestrate, /delegate, /stop-agents, /web, /autopilot, /host, /add-dir, /preset, /mode, /compact, /reload-skills, /new, /clear. Use / for skills & MCP tools, @ for files & chats.", false);
  }
}