/**
 * Transcript Stream & IME-Safe Composer (Spec 03 §4.8).
 * Renders all 6 message_parts kinds, rAF <= 60 Hz live-turn patcher, scroll latch,
 * sticky approval jump pill, attachments (<= 8, <= 16 MiB), Effort PATCH, and Decisions handoff.
 */

import { formatBytes, h, isValidSha256, makeClientId, replaceContent } from "../dom.js";
import { announce, safeSetRenderedHtml } from "../platform.js";
import { renderApprovalCard } from "./approval-card.js";
import { renderToolCard } from "./tool-card.js";

const ALLOWED_MIMES = new Set(["image/png", "image/jpeg", "image/webp", "image/gif", "video/mp4", "video/webm"]);
const DATA_MEDIA_RE = /^data:(image\/(?:png|jpeg|webp|gif)|video\/(?:mp4|webm));base64,/i;
const MAX_ATTACHMENTS = 8;
const MAX_ATTACHMENT_BYTES = 16 * 1024 * 1024;
const SCROLL_LATCH_PX = 48;

const EFFORT_CHOICES = [
  ["inherit", "Default"], ["auto", "Auto"], ["off", "Off"],
  ["xhigh", "Extra High"], ["high", "High"], ["medium", "Medium"], ["low", "Low"],
];

const HISTORY_REASONS = new Set([
  "init", "hydrate", "session", "transcript", "tool", "approval", "warning", "error", "turn-end",
]);

function fileToBase64Attachment(file) {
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

function renderMarkdownInto(el, text, bridge, streaming) {
  if (typeof bridge?.renderMarkdown === "function") {
    safeSetRenderedHtml(el, bridge.renderMarkdown(text || "", { streaming: Boolean(streaming) }));
    return;
  }
  el.textContent = text || "";
}

function findToolRunForPart(msg, part, toolRunsById) {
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

export function createTranscript(container, store, api, bridge, callbacks) {
  let autoFollowScroll = true;
  let pendingAttachments = [];
  let sending = false;
  let stopping = false;
  let rafId = 0;
  let toolOutputRafId = 0;
  let lastAnnouncedApprovalId = "";
  let approvalCardCleanups = [];

  const reasoningOpenById = new Set();
  const toolDetailsOpenById = new Set();

  const historyHostEl = h("div", { className: "agent-history-host" });
  const liveHostEl = h("div", { className: "agent-live-host" });
  const transcriptEl = h("div", { id: "agent-transcript", className: "agent-transcript", "aria-live": "off" }, historyHostEl, liveHostEl);

  const jumpApprovalBtn = h("button", { id: "agent-jump-approval-btn", type: "button", className: "btn btn-primary btn-sm agent-jump-approval-btn", hidden: true }, h("span", { "aria-hidden": "true", text: "⚠" }), " Jump to Pending Approval");
  const scrollBottomBtn = h("button", { id: "agent-scroll-bottom-btn", type: "button", className: "btn btn-sm chat-scroll-bottom-btn", "aria-label": "Jump to latest messages", hidden: true, text: "↓ Latest" });
  const transcriptWrapEl = h("div", { className: "agent-transcript-wrap" }, transcriptEl, jumpApprovalBtn, scrollBottomBtn);

  const attachmentsStripEl = h("div", { id: "agent-attachments-strip", className: "chat-attachments-strip", hidden: true });
  const visionWarnEl = h("p", { id: "agent-vision-warn", className: "agent-vision-warn", role: "status", hidden: true, text: "Loaded model does not report vision support; image/video attachments may be ignored." });
  const composerInput = h("textarea", { id: "agent-composer-input", name: "content", rows: "3", className: "input chat-composer-input", placeholder: "Ask the agent to inspect, edit, or run tests… (Enter to send, Shift+Enter for newline)" });
  const fileInput = h("input", { id: "agent-file-input", type: "file", accept: "image/png,image/jpeg,image/webp,image/gif,video/mp4,video/webm", multiple: true, hidden: true });
  const attachBtn = h("button", { id: "agent-attach-btn", type: "button", className: "btn btn-sm", text: "Attach Media", on: { click: () => fileInput.click() } });
  const composerStatusEl = h("span", { id: "agent-composer-status", className: "panel-sub mono", text: "Ready" });
  const effortSelect = h("select", { id: "agent-effort-select", name: "reasoning_effort", className: "select select-sm" }, EFFORT_CHOICES.map(([v, t]) => h("option", { value: v, text: t })));
  const stopBtn = h("button", { id: "agent-stop-btn", type: "button", className: "btn btn-danger btn-sm", hidden: true, text: "Stop" });
  const sendBtn = h("button", { id: "agent-send-btn", type: "submit", className: "btn btn-primary btn-sm", text: "Send" });

  const composerForm = h(
    "form",
    { id: "agent-composer-form", className: "agent-composer", "aria-label": "Agent message composer" },
    attachmentsStripEl,
    visionWarnEl,
    h("label", { for: "agent-composer-input", className: "sr-only", text: "Message Agent" }),
    composerInput,
    h(
      "div",
      { className: "chat-composer-bar" },
      h("div", { className: "chat-composer-left" }, fileInput, attachBtn, composerStatusEl),
      h("div", { className: "chat-composer-right" }, h("label", { for: "agent-effort-select", className: "chat-effort-label", text: "Effort" }), effortSelect, stopBtn, sendBtn)
    )
  );

  container.replaceChildren(transcriptWrapEl, composerForm);

  let liveArticleEl = null;
  let liveReasoningDetails = null;
  let liveReasoningBody = null;
  let liveContentEl = null;

  const isNearBottom = () => transcriptEl.scrollHeight - transcriptEl.scrollTop - transcriptEl.clientHeight <= SCROLL_LATCH_PX;
  const scrollToBottom = () => {
    transcriptEl.scrollTop = transcriptEl.scrollHeight;
    autoFollowScroll = true;
    scrollBottomBtn.hidden = true;
  };

  function updateStickyIndicators() {
    scrollBottomBtn.hidden = autoFollowScroll || isNearBottom();
    const pendingCard = transcriptEl.querySelector(".agent-approval-card.is-pending");
    if (!pendingCard) { jumpApprovalBtn.hidden = true; return; }
    const viewRect = transcriptEl.getBoundingClientRect();
    const cardRect = pendingCard.getBoundingClientRect();
    jumpApprovalBtn.hidden = cardRect.bottom > viewRect.top + 16 && cardRect.top < viewRect.bottom - 16;
  }

  const onWheel = (ev) => { if (ev.deltaY < 0) { autoFollowScroll = false; updateStickyIndicators(); } };
  const onScroll = () => { if (isNearBottom()) autoFollowScroll = true; updateStickyIndicators(); };
  transcriptEl.addEventListener("wheel", onWheel, { passive: true });
  transcriptEl.addEventListener("scroll", onScroll, { passive: true });
  scrollBottomBtn.addEventListener("click", () => { scrollToBottom(); updateStickyIndicators(); });
  jumpApprovalBtn.addEventListener("click", () => {
    const card = transcriptEl.querySelector(".agent-approval-card.is-pending");
    if (!card) return;
    card.scrollIntoView({ behavior: "auto", block: "center" });
    card.querySelector(".agent-approval-title")?.focus();
    updateStickyIndicators();
  });

  function updateVisionWarning(state) {
    const caps = state.dashboard?.model?.capabilities;
    visionWarnEl.hidden = pendingAttachments.length === 0 || !Array.isArray(caps) || caps.includes("vision");
  }

  function renderAttachmentsStrip() {
    updateVisionWarning(store.getState());
    attachmentsStripEl.hidden = pendingAttachments.length === 0;
    if (pendingAttachments.length === 0) { attachmentsStripEl.replaceChildren(); return; }
    replaceContent(
      attachmentsStripEl,
      pendingAttachments.map((att, idx) =>
        h("span", { className: "agent-attachment-chip mono" }, `${att.name} (${formatBytes(att.size)})`,
          h("button", { type: "button", className: "agent-attachment-remove", "aria-label": `Remove attachment ${att.name}`, text: "×", on: { click: () => { pendingAttachments = pendingAttachments.filter((_, i) => i !== idx); renderAttachmentsStrip(); } } })
        )
      )
    );
  }

  async function addFiles(fileList) {
    for (const file of Array.from(fileList || [])) {
      if (pendingAttachments.length >= MAX_ATTACHMENTS) { bridge?.showToast?.(`Maximum ${MAX_ATTACHMENTS} attachments per turn.`, true); break; }
      if (!ALLOWED_MIMES.has(file.type)) { bridge?.showToast?.(`Unsupported attachment type: ${file.type || file.name}`, true); continue; }
      if (file.size > MAX_ATTACHMENT_BYTES) { bridge?.showToast?.(`Attachment "${file.name}" exceeds 16 MiB limit.`, true); continue; }
      try { pendingAttachments.push(await fileToBase64Attachment(file)); }
      catch (err) { bridge?.showToast?.(err?.message || "Could not read attachment.", true); }
    }
    renderAttachmentsStrip();
  }

  const onFileChange = async () => { await addFiles(fileInput.files); fileInput.value = ""; };
  const onPaste = async (ev) => { if (ev.clipboardData?.files?.length) { ev.preventDefault(); await addFiles(ev.clipboardData.files); } };
  const onDragOver = (ev) => { if (ev.dataTransfer?.types?.includes("Files")) ev.preventDefault(); };
  const onDrop = async (ev) => { if (ev.dataTransfer?.files?.length) { ev.preventDefault(); await addFiles(ev.dataTransfer.files); } };
  fileInput.addEventListener("change", onFileChange);
  composerInput.addEventListener("paste", onPaste);
  composerForm.addEventListener("dragover", onDragOver);
  composerForm.addEventListener("drop", onDrop);

  const onEffortChange = async () => {
    const session = store.getState().activeSession;
    if (!session) return;
    const prev = session.params?.reasoning_effort || "inherit";
    const next = effortSelect.value;
    if (next === prev) return;
    try {
      const resp = await api.patchSession(session.id, { params: { ...(session.params || {}), reasoning_effort: next } });
      if (resp?.session) store.upsertSessionSummary(resp.session);
    } catch (err) {
      effortSelect.value = prev;
      bridge?.showToast?.(err?.message || "Failed to update reasoning effort.", true);
    }
  };
  effortSelect.addEventListener("change", onEffortChange);

  const onStopClick = async () => {
    const session = store.getState().activeSession;
    if (!session || stopping) return;
    stopping = true;
    stopBtn.setAttribute("aria-disabled", "true");
    try {
      await api.stopSession(session.id);
      announce(callbacks.rootEl, "Agent turn stopped");
    } catch (err) {
      bridge?.showToast?.(err?.message || "Failed to stop turn.", true);
    } finally {
      stopping = false;
      stopBtn.removeAttribute("aria-disabled");
    }
  };
  stopBtn.addEventListener("click", onStopClick);

  async function submitComposer() {
    const session = store.getState().activeSession;
    if (sending || !session || session.status === "running" || session.status === "awaiting_approval") return;
    const text = composerInput.value.trim();
    if (!text && pendingAttachments.length === 0) return;

    const attachmentsToSend = pendingAttachments.slice();
    const tempId = makeClientId("opt");
    sending = true;
    composerInput.value = "";
    pendingAttachments = [];
    renderAttachmentsStrip();
    store.addOptimisticUserMessage(tempId, text, attachmentsToSend);
    autoFollowScroll = true;

    try {
      const resp = await api.submitTurn(session.id, {
        content: text,
        attachments: attachmentsToSend.map((a) => ({ mime: a.mime, name: a.name, data_base64: a.data_base64 })),
        idempotency_key: makeClientId("turn"),
      });
      store.reconcileOptimisticMessage(tempId, resp?.user_message || null);
    } catch (err) {
      store.rollbackOptimisticMessage(tempId);
      composerInput.value = text;
      pendingAttachments = attachmentsToSend;
      renderAttachmentsStrip();
      const msg = err?.message || "Failed to send message.";
      bridge?.showToast?.(msg, true);
      announce(callbacks.rootEl, msg, "assertive");
    } finally {
      sending = false;
      updateComposerState(store.getState());
    }
  }

  const onFormSubmit = (ev) => { ev.preventDefault(); submitComposer(); };
  const onComposerKeydown = (ev) => {
    if (ev.key === "Enter" && !ev.isComposing && ev.keyCode !== 229 && !ev.shiftKey) {
      ev.preventDefault();
      submitComposer();
    }
  };
  composerForm.addEventListener("submit", onFormSubmit);
  composerInput.addEventListener("keydown", onComposerKeydown);

  function buildToolCardNode(run, state) {
    return renderToolCard(run, {
      sessionStatus: state.activeSession?.status || "idle",
      liveOutput: state.liveToolOutputs.get(run.id) || null,
      isOpen: toolDetailsOpenById.has(run.id),
      onToggleOpen: (id, open) => (open ? toolDetailsOpenById.add(id) : toolDetailsOpenById.delete(id)),
      onViewBlob: (r) => callbacks.toolDialogs.openBlobViewer(r),
      onUndo: (r) => callbacks.toolDialogs.executeUndo(r, false),
    });
  }

  function renderPart(msg, part, state, mountedRunIds, mountedApprovalIds) {
    const kind = part.kind || "text";
    if (kind === "text") {
      if (msg.role === "user") return h("div", { className: "agent-msg-text is-user-text", text: part.text_body || "" });
      const mdEl = h("div", { className: "agent-msg-text probe-markdown" });
      renderMarkdownInto(mdEl, part.text_body || "", bridge, false);
      return mdEl;
    }
    if (kind === "reasoning") {
      const partKey = part.id || `${msg.id}-r-${part.seq}`;
      return h(
        "details",
        {
          className: "md-thinking agent-reasoning-details",
          open: reasoningOpenById.has(partKey) ? true : null,
          on: { toggle: (ev) => (ev.currentTarget?.open ? reasoningOpenById.add(partKey) : reasoningOpenById.delete(partKey)) },
        },
        h("summary", { text: "Reasoning trace" }),
        h("pre", { className: "agent-reasoning-body mono", text: part.text_body || "" })
      );
    }
    if (kind === "tool_call") {
      const run = findToolRunForPart(msg, part, state.toolRunsById);
      const tcName = part.payload?.function?.name || part.payload?.tool_name || part.payload?.name || "pending";
      if (!run) return h("div", { className: "agent-tool-placeholder mono", text: `Tool call: ${tcName}` });
      mountedRunIds.add(run.id);
      const slot = h("div", { className: "agent-tool-slot" }, buildToolCardNode(run, state));
      for (const appr of state.approvalsById.values()) {
        if (appr.tool_run_id === run.id && !mountedApprovalIds.has(appr.id)) {
          mountedApprovalIds.add(appr.id);
          slot.appendChild(mountApprovalNode(appr));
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
        ? api.blobInlineUrl(part.blob_id)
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

  function mountApprovalNode(appr) {
    const built = renderApprovalCard(appr, { rootEl: callbacks.rootEl, api, store, bridge, onSyncSession: callbacks.onSyncSession });
    approvalCardCleanups.push(built.destroy);
    return built.el;
  }

  function renderHistory(state) {
    for (const fn of approvalCardCleanups) fn();
    approvalCardCleanups = [];
    if (!state.activeSession) {
      replaceContent(historyHostEl, h("div", { className: "agent-empty-transcript", text: "Select a session or click + New to start working with Qwegn Agent." }));
      return;
    }

    const mountedRunIds = new Set();
    const mountedApprovalIds = new Set();
    const nodes = [];

    for (const msg of state.messages) {
      if (msg.role === "tool") {
        const allLinked =
          (msg.parts || []).length > 0 &&
          (msg.parts || []).every((p) => Boolean(p.payload?.tool_run_id && mountedRunIds.has(p.payload.tool_run_id)));
        if (allLinked) continue;
      }
      const isUser = msg.role === "user";
      const roleLabel = isUser ? "You" : msg.role === "tool" ? "Tool" : "Agent";
      const head = [h("span", { className: "agent-msg-role", text: roleLabel })];
      if (msg.compaction_state === "summarized") head.push(h("span", { className: "agent-compacted-badge", text: "Compacted · in summary" }));
      else if (msg.compaction_state === "dropped") head.push(h("span", { className: "agent-compacted-badge", text: "Compacted · archived" }));
      if (msg._optimistic) head.push(h("span", { className: "agent-pending-badge", text: "Sending…" }));

      const assistantText = msg.role === "assistant" ? (msg.parts || []).filter((p) => p.kind === "text" && p.text_body).map((p) => p.text_body).join("\n\n") : "";
      if (msg.role === "assistant" && assistantText && typeof bridge?.openDecisionsWithPrefill === "function") {
        head.push(h("button", { type: "button", className: "btn btn-sm agent-decisions-btn", text: "Decisions →", on: { click: () => bridge.openDecisionsWithPrefill(assistantText, []) } }));
      }

      const parts = (msg.parts || []).map((p) => renderPart(msg, p, state, mountedRunIds, mountedApprovalIds)).filter(Boolean);
      nodes.push(h("article", { className: isUser ? "agent-msg is-user" : "agent-msg is-assistant", dataset: { messageId: msg.id, compaction: msg.compaction_state || "active" } }, h("div", { className: "agent-msg-head" }, head), h("div", { className: "agent-msg-body" }, parts)));
    }

    for (const run of state.toolRunsById.values()) if (!mountedRunIds.has(run.id)) nodes.push(buildToolCardNode(run, state));
    for (const appr of state.approvalsById.values()) {
      if (!mountedApprovalIds.has(appr.id)) nodes.push(mountApprovalNode(appr));
      if (appr.decision === "pending" && lastAnnouncedApprovalId !== appr.id) {
        lastAnnouncedApprovalId = appr.id;
        announce(callbacks.rootEl, `Approval required for ${appr.tool_name || "tool"}: ${appr.risk_summary || "review action"}`, "assertive");
      }
    }
    for (const w of state.warnings) nodes.push(h("div", { className: "agent-inline-warning", role: "status" }, h("span", { "aria-hidden": "true", text: "⚠" }), ` ${w.code}: ${w.message}`));
    if (state.turnError) nodes.push(h("div", { className: "agent-inline-error", role: "alert" }, h("span", { "aria-hidden": "true", text: "✕" }), ` ${state.turnError.code}: ${state.turnError.message}`));
    replaceContent(historyHostEl, nodes);
  }

  function patchLiveTurnInPlace(state) {
    const live = state.liveTurn;
    if (!live || (!live.reasoning && !live.content && state.activeSession?.status !== "running")) {
      liveHostEl.replaceChildren();
      liveArticleEl = null;
      return;
    }
    if (!liveArticleEl) {
      liveReasoningBody = h("pre", { className: "agent-reasoning-body mono" });
      liveReasoningDetails = h("details", { className: "md-thinking agent-reasoning-details", open: reasoningOpenById.has("live-turn") ? true : null, on: { toggle: (ev) => (ev.currentTarget?.open ? reasoningOpenById.add("live-turn") : reasoningOpenById.delete("live-turn")) } }, h("summary", { text: "Reasoning (live)" }), liveReasoningBody);
      liveContentEl = h("div", { className: "agent-msg-text probe-markdown" });
      liveArticleEl = h("article", { className: "agent-msg is-assistant is-streaming" }, h("div", { className: "agent-msg-head" }, h("span", { className: "agent-msg-role", text: "Agent" }), h("span", { className: "agent-streaming-pill", text: "Streaming…" })), h("div", { className: "agent-msg-body" }, liveReasoningDetails, liveContentEl));
      liveHostEl.replaceChildren(liveArticleEl);
    }
    liveReasoningDetails.hidden = !live.reasoning;
    if (live.reasoning) liveReasoningBody.textContent = live.reasoning;
    if (live.content) renderMarkdownInto(liveContentEl, live.content, bridge, true);
    else liveContentEl.textContent = "";
    if (autoFollowScroll) scrollToBottom();
    updateStickyIndicators();
  }

  function patchLiveToolOutputsInPlace(state) {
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
    if (autoFollowScroll) scrollToBottom();
  }

  function patchUndoBusyGuards(state) {
    const busy = state.activeSession?.status === "running" || state.activeSession?.status === "awaiting_approval";
    for (const btn of historyHostEl.querySelectorAll('[data-tool-action="undo-edit"]')) {
      if (busy) { btn.setAttribute("aria-disabled", "true"); btn.setAttribute("aria-describedby", "agent-undo-busy-hint"); }
      else { btn.removeAttribute("aria-disabled"); btn.removeAttribute("aria-describedby"); }
    }
  }

  function updateComposerState(state) {
    const session = state.activeSession;
    const isActiveTurn = session?.status === "running" || session?.status === "awaiting_approval";
    stopBtn.hidden = !isActiveTurn;
    sendBtn.hidden = isActiveTurn;
    sendBtn.disabled = !session || sending;
    effortSelect.disabled = !session;
    effortSelect.value = session?.params?.reasoning_effort || "inherit";
    composerStatusEl.textContent = !session ? "No session" : isActiveTurn ? (session.status === "awaiting_approval" ? "Awaiting approval…" : `Running (step ${session.step_count || 1}/${session.max_steps || 25})…`) : "Ready";
  }

  return {
    update(state, reason) {
      if (reason === "dashboard") { updateVisionWarning(state); return; }
      if (reason === "delta") { if (!rafId) rafId = window.requestAnimationFrame(() => { rafId = 0; patchLiveTurnInPlace(store.getState()); }); return; }
      if (reason === "tool-output") { if (!toolOutputRafId) toolOutputRafId = window.requestAnimationFrame(() => { toolOutputRafId = 0; patchLiveToolOutputsInPlace(store.getState()); }); return; }
      updateComposerState(state);
      if (HISTORY_REASONS.has(reason)) { renderHistory(state); patchLiveTurnInPlace(state); if (autoFollowScroll) scrollToBottom(); updateStickyIndicators(); }
      else { patchUndoBusyGuards(state); patchLiveTurnInPlace(state); }
    },
    prefillFromSmokeProbe(promptText, probeRaw) {
      const summary = probeRaw ? `\n\n---\nSmoke Probe Output:\n${String(probeRaw).slice(0, 1200)}` : "";
      composerInput.value = `${String(promptText || "").trim()}${summary}`.trim();
      composerInput.focus();
    },
    focusComposer: () => composerInput.focus(),
    destroy() {
      window.cancelAnimationFrame(rafId);
      window.cancelAnimationFrame(toolOutputRafId);
      for (const fn of approvalCardCleanups) fn();
      approvalCardCleanups = [];
      transcriptEl.removeEventListener("wheel", onWheel);
      transcriptEl.removeEventListener("scroll", onScroll);
      fileInput.removeEventListener("change", onFileChange);
      composerInput.removeEventListener("paste", onPaste);
      composerInput.removeEventListener("keydown", onComposerKeydown);
      composerForm.removeEventListener("dragover", onDragOver);
      composerForm.removeEventListener("drop", onDrop);
      composerForm.removeEventListener("submit", onFormSubmit);
      effortSelect.removeEventListener("change", onEffortChange);
      stopBtn.removeEventListener("click", onStopClick);
      container.replaceChildren();
    },
  };
}
