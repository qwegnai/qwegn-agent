/**
 * Transcript message part renderers, compact reasoning pills, grouped tool bursts,
 * and minimal New Conversation empty state stage.
 */

import { createCopyIconButton, formatDuration, h, iconSvg, isValidSha256, replaceContent } from "../dom.js";
import { announce, safeSetRenderedHtml } from "../platform.js";
import { computeTurnDurationsByMsgId, findFinalAssistantMsgIds } from "../store-live.js";
import { isApprovalPending } from "./approval-dock.js";
import { isCompactReadTool, renderToolBurstGroup, renderToolCard } from "./tool-card.js";

export { computeTurnDurationsByMsgId, findFinalAssistantMsgIds };

const DATA_MEDIA_RE = /^data:(image\/(?:png|jpeg|webp|gif)|video\/(?:mp4|webm));base64,/i;
const ALLOWED_MIMES = new Set(["image/png", "image/jpeg", "image/webp", "image/gif", "video/mp4", "video/webm"]);
const MAX_ATTACHMENTS = 8;
const MAX_ATTACHMENT_BYTES = 16 * 1024 * 1024;

function encodeOneAttachment(file) {
  return new Promise((resolve, reject) => {
    const reader = new FileReader();
    reader.onload = () => {
      const dataUrl = String(reader.result || "");
      const comma = dataUrl.indexOf(",");
      if (comma < 0) return reject(new Error(`Failed to encode ${file.name}`));
      resolve({ mime: file.type, name: file.name || "attachment", size: file.size, dataUrl, data_base64: dataUrl.slice(comma + 1) });
    };
    reader.onerror = () => reject(new Error(`Could not read ${file.name}`));
    reader.readAsDataURL(file);
  });
}

export async function collectMediaAttachments(fileList, existing, bridge) {
  const out = existing.slice();
  for (const file of Array.from(fileList || [])) {
    if (out.length >= MAX_ATTACHMENTS) { bridge?.showToast?.(`Maximum ${MAX_ATTACHMENTS} attachments per turn.`, true); break; }
    if (!ALLOWED_MIMES.has(file.type)) { bridge?.showToast?.(`Unsupported attachment type: ${file.type || file.name}`, true); continue; }
    if (file.size > MAX_ATTACHMENT_BYTES) { bridge?.showToast?.(`Attachment "${file.name}" exceeds 16 MiB limit.`, true); continue; }
    try { out.push(await encodeOneAttachment(file)); }
    catch (err) { bridge?.showToast?.(err?.message || "Could not read attachment.", true); }
  }
  return out;
}

async function switchPresetAndPrefill(sess, presetId, prefix, { api, store, bridge, composerInput }) {
  if (sess && sess.preset_id !== presetId) {
    try {
      const resp = await api.patchSession(sess.id, { preset_id: presetId });
      if (resp?.session) store.upsertSessionSummary(resp.session);
    } catch (err) {
      bridge?.showToast?.(err?.message || `Failed to switch to ${presetId} preset.`, true);
    }
  }
  if (composerInput) {
    const existing = composerInput.value.trim();
    composerInput.value = existing ? `${prefix}${existing}` : prefix;
    composerInput.focus();
  }
}

export async function handleSlashCommand(cmd, { store, api, bridge, callbacks, palettes, composerInput, onToggleWeb, onToggleAutopilot, onTogglePlan, onEnableGoal, clearRefs }) {
  const sess = store.getState().activeSession;
  if (cmd === "/plan") {
    await onTogglePlan?.();
    composerInput?.focus();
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
  if (cmd === "/orchestrate") {
    await switchPresetAndPrefill(sess, "orchestrator", "Decompose with update_plan and delegate_task (parallel research fan-out, depends_on coder chain, and verifier): ", { api, store, bridge, composerInput });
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
  if (cmd === "/new") { callbacks.onCreateSession?.(store.getState().activeProjectId || ""); return; }
  if (cmd === "/clear") { clearRefs(); return; }
  if (cmd === "/preset") { palettes.openPresets(); return; }
  if (cmd === "/compact" && sess) {
    try { store.applyCompactionResult(await api.compactSession(sess.id)); }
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
    bridge?.showToast?.("Commands: /plan, /orchestrate, /delegate, /stop-agents, /web, /autopilot, /preset, /mode, /compact, /reload-skills, /new, /clear. Use / for skills & MCP tools, @ for files & chats.", false);
  }
}

export function patchLiveToolOutputs(historyHostEl, state) {
  for (const [runId, entry] of state.liveToolOutputs.entries()) {
    const card = historyHostEl.querySelector(`[data-tool-run-id="${CSS.escape(runId)}"]`);
    if (!card) continue;
    let codeEl = card.querySelector(".agent-tool-output code");
    if (!codeEl) {
      const body = card.querySelector(".agent-tool-body");
      if (!body) continue;
      codeEl = h("code");
      body.appendChild(h("pre", { className: "agent-tool-output mono", role: "region", tabindex: "0", "aria-label": "Tool output preview" }, codeEl));
    }
    codeEl.textContent = entry.text || "";
  }
}

export function patchUndoBusyGuardsDOM(historyHostEl, state) {
  const busy = state.activeSession?.status === "running" || state.activeSession?.status === "awaiting_approval";
  for (const btn of historyHostEl.querySelectorAll('[data-tool-action="undo-edit"], [data-tool-action="undo-last-turn"]')) {
    if (busy) {
      btn.setAttribute("aria-disabled", "true");
      btn.setAttribute("aria-describedby", "agent-undo-busy-hint");
    } else {
      btn.removeAttribute("aria-disabled");
      btn.removeAttribute("aria-describedby");
    }
  }
}

export function renderMarkdownInto(el, text, bridge, streaming) {
  if (typeof bridge?.renderMarkdown === "function") {
    safeSetRenderedHtml(el, bridge.renderMarkdown(text || "", { streaming: Boolean(streaming) }));
    return;
  }
  el.textContent = text || "";
}

export function findToolRunForPart(msg, part, toolRunsById) {
  const runId = part.payload?.tool_run_id;
  if (runId && toolRunsById.has(runId)) return toolRunsById.get(runId);
  const callId = part.payload?.tool_call_id || part.payload?.call_id || part.payload?.id;
  if (!callId) return null;
  for (const run of toolRunsById.values()) {
    if (run.message_id === msg.id && run.tool_call_id === callId) return run;
  }
  for (const run of toolRunsById.values()) {
    if (run.tool_call_id === callId) return run;
  }
  return null;
}

export function renderEmptyConversationStage(rootEl, emptyStageEl, composerInput, state) {
  const sess = state.activeSession;
  const isEmpty = !sess || (state.messages.length === 0 && !state.liveTurn);
  rootEl.classList.toggle("is-empty-chat", isEmpty);
  emptyStageEl.hidden = !isEmpty;
  if (!isEmpty) return;

  const proj = (state.projects || []).find((p) => p.id === (sess?.project_id || state.activeProjectId));
  const projName = proj?.name || "Quick Chats";
  const branch = proj?.git_branch || sess?.git_branch || "";
  const cwd = sess?.workspace_root || proj?.workspace_root || "No workspace";

  const starters = [
    "Inspect recent git changes in this workspace",
    "Explain architecture and key entry points",
    "Run checks or tests and summarize results",
  ];

  replaceContent(emptyStageEl, [
    h(
      "div",
      { className: "agent-empty-project-pill" },
      h("strong", { text: projName }),
      branch ? h("span", { className: "agent-project-branch-pill", text: `⎇ ${branch}` }) : null,
      h("span", { className: "mono", text: cwd })
    ),
    h("h1", { className: "agent-empty-heading", text: sess ? `Start a session in ${projName}` : "Start a new Qwegn Agent session" }),
    h(
      "div",
      { className: "agent-starter-row" },
      starters.map((promptText) =>
        h("button", {
          type: "button",
          className: "agent-starter-chip",
          text: promptText,
          on: {
            click: () => {
              composerInput.value = promptText;
              composerInput.focus();
            },
          },
        })
      )
    ),
  ]);
}

export function renderMessagePart(msg, part, state, deps, mountedRunIds, mountedApprovalIds) {
  const kind = part.kind || "text";
  if (kind === "text") {
    if (msg.role === "user") {
      const refs = Array.isArray(part.payload?.context_refs) ? part.payload.context_refs : [];
      const textNode = h("div", { className: "agent-msg-text is-user-text", text: part.text_body || "" });
      if (refs.length === 0) return textNode;
      const chipsNode = h(
        "div",
        { className: "agent-turn-chips" },
        refs.map((r) => h("span", { className: `agent-inline-chip is-${r.kind || "file"}`, text: r.label }))
      );
      return h("div", null, chipsNode, textNode);
    }
    const mdEl = h("div", { className: "agent-msg-text probe-markdown" });
    renderMarkdownInto(mdEl, part.text_body || "", deps.bridge, false);
    return mdEl;
  }
  if (kind === "reasoning") {
    const partKey = part.id || `${msg.id}-r-${part.seq}`;
    const snippet = String(part.text_body || "").replace(/\s+/g, " ").trim().slice(0, 72);
    return h(
      "details",
      {
        className: "agent-compact-pill md-thinking agent-reasoning-details",
        open: deps.reasoningOpenById.has(partKey) ? true : null,
        on: { toggle: (ev) => (ev.currentTarget?.open ? deps.reasoningOpenById.add(partKey) : deps.reasoningOpenById.delete(partKey)) },
      },
      h(
        "summary",
        { className: "agent-compact-pill-summary" },
        h(
          "span",
          { className: "agent-compact-pill-left" },
          h("span", { className: "agent-pill-glyph is-reasoning", "aria-hidden": "true", text: "✦" }),
          h("span", { className: "agent-pill-name", text: "Thought" }),
          snippet ? h("span", { className: "agent-pill-preview mono", text: snippet }) : null
        ),
        h("span", { className: "agent-compact-pill-right" }, h("span", { className: "agent-pill-chev", "aria-hidden": "true", text: "▸" }))
      ),
      part.text_body
        ? h("div", { className: "agent-reasoning-tools" }, createCopyIconButton({ getText: () => part.text_body || "", label: "Copy thought" }))
        : null,
      h("pre", { className: "agent-reasoning-body mono", text: part.text_body || "" })
    );
  }
  if (kind === "tool_call") {
    const run = findToolRunForPart(msg, part, state.toolRunsById);
    const tcName = part.payload?.function?.name || part.payload?.tool_name || part.payload?.name || "pending";
    if (!run) return h("div", { className: "agent-tool-placeholder mono", text: `Tool call: ${tcName}` });
    mountedRunIds.add(run.id);
    const slot = h("div", { className: "agent-tool-slot" }, deps.buildToolCardNode(run, state));
    for (const appr of state.approvalsById.values()) {
      if (appr.tool_run_id === run.id && !mountedApprovalIds.has(appr.id)) {
        mountedApprovalIds.add(appr.id);
        slot.appendChild(
          isApprovalPending(appr)
            ? h("div", { className: "agent-approval-pinned-note" }, h("span", { "aria-hidden": "true", text: "⚠" }), " Approval required — review above composer")
            : deps.mountApprovalNode(appr)
        );
      }
    }
    return slot;
  }
  if (kind === "tool_result") {
    const ok = !part.payload?.is_error && part.payload?.ok !== false && !part.payload?.error_code;
    const toolLabel = part.payload?.tool_name || part.payload?.name || "tool";
    const linkedRunId = part.payload?.tool_run_id;
    const badge = h("div", { className: "agent-tool-result-badge mono" }, h("span", { "aria-hidden": "true", text: ok ? "✓" : "✕" }), ` Result: ${toolLabel}`);
    if (linkedRunId && mountedRunIds.has(linkedRunId)) return badge;
    if (part.text_body) {
      return h("div", { className: "agent-tool-slot" }, badge, h("pre", { className: "agent-tool-output mono", role: "region", tabindex: "0", "aria-label": `Result for ${toolLabel}` }, h("code", { text: part.text_body.slice(0, 8192) })));
    }
    return badge;
  }
  if (kind === "blob") {
    const mime = String(part.payload?.mime || "");
    const name = String(part.payload?.name || "Attachment");
    const src = part.blob_id && isValidSha256(part.blob_id)
      ? deps.api.blobInlineUrl(part.blob_id)
      : typeof part.payload?.preview_url === "string" && DATA_MEDIA_RE.test(part.payload.preview_url)
        ? part.payload.preview_url : "";
    if (!src) return null;
    return mime.startsWith("video/")
      ? h("video", { className: "agent-media-preview", src, controls: true, muted: true, playsinline: true, preload: "metadata", "aria-label": name })
      : h("img", { className: "agent-media-preview", src, alt: name, loading: "lazy" });
  }
  if (kind === "error") {
    return h("div", { className: "agent-inline-error", role: "alert" }, h("span", { "aria-hidden": "true", text: "✕" }), ` ${part.text_body || part.payload?.message || "Tool or model error."}`);
  }
  return null;
}

export function renderMessagePartsGrouped(msg, state, deps, mountedRunIds, mountedApprovalIds) {
  const rawParts = msg.parts || [];
  const out = [];
  const opts = deps.buildToolCardOpts(state);
  let burst = [];

  const flushBurst = () => {
    if (burst.length === 0) return;
    if (burst.length >= 2) out.push(renderToolBurstGroup(burst, opts));
    else out.push(h("div", { className: "agent-tool-slot" }, deps.buildToolCardNode(burst[0], state)));
    burst = [];
  };

  for (const p of rawParts) {
    if (p.kind === "tool_call") {
      const run = findToolRunForPart(msg, p, state.toolRunsById);
      if (run && isCompactReadTool(run) && !Array.from(state.approvalsById.values()).some((a) => a.tool_run_id === run.id)) {
        mountedRunIds.add(run.id);
        burst.push(run);
        continue;
      }
    }
    flushBurst();
    const rendered = renderMessagePart(msg, p, state, deps, mountedRunIds, mountedApprovalIds);
    if (rendered) out.push(rendered);
  }
  flushBurst();
  return out;
}

export function formatTurnStatusText(session, liveTurn, messages, questionsById) {
  if (!session) return "No session";
  const active = session.status === "running" || session.status === "awaiting_approval";
  if (!active) return "Ready";
  let startIso = "";
  if (Array.isArray(messages)) {
    for (let i = messages.length - 1; i >= 0; i--) {
      if (messages[i].role === "user" && !messages[i]._optimistic && messages[i].created_at) { startIso = messages[i].created_at; break; }
    }
  }
  if (!startIso) startIso = liveTurn?.started_at || "";
  const elapsed = startIso ? formatDuration(startIso, new Date().toISOString()) : "";
  const hasPendingQ = questionsById instanceof Map && Array.from(questionsById.values()).some((q) => (q.status || "pending") === "pending");
  const modePrefix = session.params?.plan_mode
    ? "Planning"
    : session.params?.goal_mode
      ? "Goal"
      : session.params?.autopilot
        ? "Autopilot"
        : "Running";
  const defaultMax = session.params?.autopilot || session.params?.goal_mode ? 100 : 25;
  const base = session.status === "awaiting_approval"
    ? (hasPendingQ ? "Awaiting input…" : "Awaiting approval…")
    : `${modePrefix} (step ${session.step_count || 1}/${session.max_steps || defaultMax})…`;
  return { base, elapsed, text: elapsed ? `${base} · ${elapsed}` : base };
}

export function mountQuestionCards(nodes, state, renderCard, ctx, cleanups, announcedIds) {
  if (!(state.questionsById instanceof Map)) return;
  for (const q of state.questionsById.values()) {
    const built = renderCard(q, ctx);
    cleanups.push(built.destroy);
    nodes.push(built.el);
    if ((q.status || "pending") === "pending" && !announcedIds.has(q.id)) {
      announcedIds.add(q.id);
      announce(ctx.rootEl, `Question from agent: ${q.question || "input requested"}`, "assertive");
    }
  }
}

export function buildMessageActionsFooter(msg, opts) {
  const { isUser, isLastUser, isBusy, canCopy = true, msgText, turnElapsed, onUndoLastTurn, rootEl, bridge } = opts;
  const onCopied = (ok) => {
    announce(rootEl, ok ? "Copied to clipboard" : "Clipboard copy failed");
    if (!ok) bridge?.showToast?.("Clipboard unavailable.", true);
  };
  const buttons = [];
  if (isUser) {
    if (isLastUser) {
      buttons.push(
        h(
          "button",
          {
            id: "agent-undo-last-turn-btn",
            type: "button",
            className: "agent-icon-btn",
            dataset: { toolAction: "undo-last-turn", msgId: msg.id },
            "aria-label": "Undo last request",
            title: "Undo last request",
            "aria-disabled": isBusy ? "true" : null,
            "aria-describedby": isBusy ? "agent-undo-busy-hint" : null,
            on: {
              click: (ev) => {
                if (ev.currentTarget?.getAttribute("aria-disabled") === "true") return;
                onUndoLastTurn?.();
              },
            },
          },
          iconSvg("undo")
        )
      );
    }
    if (msgText) {
      buttons.push(createCopyIconButton({ getText: () => msgText, label: "Copy request", onCopied }));
    }
    if (buttons.length === 0) return null;
    return h("div", { className: `agent-msg-actions is-user-actions${isLastUser ? " is-always-visible" : ""}` }, buttons);
  }
  const showCopy = Boolean(canCopy && msgText);
  if (msg.role === "assistant" && (showCopy || turnElapsed)) {
    if (showCopy) buttons.push(createCopyIconButton({ getText: () => msgText, label: "Copy response", onCopied }));
    if (turnElapsed) buttons.push(h("span", { className: "agent-turn-elapsed mono", title: "Time spent executing request", text: turnElapsed }));
    return h("div", { className: "agent-msg-actions is-assistant-actions is-always-visible" }, buttons);
  }
  return null;
}

export async function executeUndoLastTurn({ api, store, bridge, rootEl, composerInput, callbacks, setRefs, setBusy, force = false }) {
  const sess = store.getState().activeSession;
  if (!sess || sess.status === "running" || sess.status === "awaiting_approval") return;
  setBusy(true);
  try {
    const resp = await api.undoLastTurn(sess.id, force);
    composerInput.value = resp?.restored_prompt || "";
    setRefs(Array.isArray(resp?.restored_context_refs) ? resp.restored_context_refs : []);
    await callbacks.onSyncSession?.(sess.id);
    composerInput.focus();
    const n = Array.isArray(resp?.reverted_files) ? resp.reverted_files.length : 0;
    const note = n > 0 ? `Undid last request (${n} file edit${n > 1 ? "s" : ""} reverted)` : "Undid last request";
    bridge?.showToast?.(note, false);
    announce(rootEl, note);
  } catch (err) {
    if (!force && err?.code === "UNDO_DRIFT_CONFLICT") {
      const rel = err?.details?.rel_path || "Workspace file";
      if (window.confirm(`${rel} changed outside this edit. Undo anyway and overwrite?`)) {
        return executeUndoLastTurn({ api, store, bridge, rootEl, composerInput, callbacks, setRefs, setBusy, force: true });
      }
      return;
    }
    const msg = err?.message || "Failed to undo last request.";
    bridge?.showToast?.(msg, true);
    announce(rootEl, msg, "assertive");
  } finally {
    setBusy(false);
  }
}

export function createLiveTurnArticle(reasoningOpenById, isContinuation = false) {
  const reasoningBody = h("pre", { className: "agent-reasoning-body mono" });
  const reasoningDetails = h(
    "details",
    {
      className: "agent-compact-pill md-thinking agent-reasoning-details",
      open: reasoningOpenById.has("live-turn") ? true : null,
      on: { toggle: (ev) => (ev.currentTarget?.open ? reasoningOpenById.add("live-turn") : reasoningOpenById.delete("live-turn")) },
    },
    h(
      "summary",
      { className: "agent-compact-pill-summary" },
      h("span", { className: "agent-compact-pill-left" }, h("span", { className: "agent-pill-glyph is-reasoning", "aria-hidden": "true", text: "✦" }), h("span", { className: "agent-pill-name", text: "Thinking…" })),
      h("span", { className: "agent-compact-pill-right" }, h("span", { className: "agent-pill-chev", "aria-hidden": "true", text: "▸" }))
    ),
    reasoningBody
  );
  const streamingPillEl = h("span", { className: "agent-streaming-pill", text: "Streaming" });
  const contentEl = h("div", { className: "agent-msg-text probe-markdown" });
  const headNodes = isContinuation ? [streamingPillEl] : [h("span", { className: "agent-msg-role", text: "Agent" }), streamingPillEl];
  const articleEl = h("article", { className: isContinuation ? "agent-msg is-assistant is-streaming is-continuation" : "agent-msg is-assistant is-streaming" }, h("div", { className: "agent-msg-head" }, headNodes), h("div", { className: "agent-msg-body" }, reasoningDetails, contentEl));
  return { articleEl, streamingPillEl, reasoningDetails, reasoningBody, contentEl };
}
