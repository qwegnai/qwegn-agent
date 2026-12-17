/**
 * Transcript Stream & IME-Safe Composer (Spec 03 §4.8).
 * Renders all 6 message_parts kinds, rAF <= 60 Hz live-turn patcher, scroll latch,
 * sticky approval jump pill, attachments (<= 8, <= 16 MiB), Effort PATCH, and Decisions handoff.
 */

import { formatBytes, h, makeClientId, replaceContent } from "../dom.js";
import { announce } from "../platform.js";
import { renderApprovalCard } from "./approval-card.js";
import { createComposerPalettes } from "./composer-palette.js";
import { renderToolCard } from "./tool-card.js";
import {
  collectMediaAttachments,
  handleSlashCommand,
  patchLiveToolOutputs,
  patchUndoBusyGuardsDOM,
  renderEmptyConversationStage,
  renderMarkdownInto,
  renderMessagePartsGrouped,
} from "./transcript-render.js";

const SCROLL_LATCH_PX = 48;

const EFFORT_CHOICES = [
  ["inherit", "Default"], ["auto", "Auto"], ["off", "Off"],
  ["xhigh", "Extra High"], ["high", "High"], ["medium", "Medium"], ["low", "Low"],
];

const HISTORY_REASONS = new Set([
  "init", "hydrate", "session", "transcript", "tool", "approval", "warning", "error", "turn-end",
]);

export function createTranscript(container, store, api, bridge, callbacks) {
  let autoFollowScroll = true;
  let pendingAttachments = [];
  let pendingContextRefs = [];
  let sending = false;
  let stopping = false;
  let rafId = 0;
  let toolOutputRafId = 0;
  let lastAnnouncedApprovalId = "";
  let approvalCardCleanups = [];

  const reasoningOpenById = new Set();
  const toolDetailsOpenById = new Set();
  const burstOpenKeys = new Set();

  const emptyStageEl = h("div", { id: "agent-empty-stage", className: "agent-empty-stage", hidden: true });
  const historyHostEl = h("div", { className: "agent-history-host" });
  const liveHostEl = h("div", { className: "agent-live-host" });
  const transcriptEl = h("div", { id: "agent-transcript", className: "agent-transcript", "aria-live": "off" }, emptyStageEl, historyHostEl, liveHostEl);

  const jumpApprovalBtn = h("button", { id: "agent-jump-approval-btn", type: "button", className: "btn btn-primary btn-sm agent-jump-approval-btn", hidden: true }, h("span", { "aria-hidden": "true", text: "⚠" }), " Jump to Pending Approval");
  const scrollBottomBtn = h("button", { id: "agent-scroll-bottom-btn", type: "button", className: "btn btn-sm chat-scroll-bottom-btn", "aria-label": "Jump to latest messages", hidden: true, text: "↓ Latest" });
  const transcriptWrapEl = h("div", { className: "agent-transcript-wrap" }, transcriptEl, jumpApprovalBtn, scrollBottomBtn);

  const attachmentsStripEl = h("div", { id: "agent-attachments-strip", className: "chat-attachments-strip", hidden: true });
  const contextChipsEl = h("div", { id: "agent-context-chips", className: "chat-attachments-strip", hidden: true });
  const visionWarnEl = h("p", { id: "agent-vision-warn", className: "agent-vision-warn", role: "status", hidden: true, text: "Loaded model does not report vision support; image/video attachments may be ignored." });
  const composerInput = h("textarea", { id: "agent-composer-input", name: "content", rows: "3", className: "input chat-composer-input", placeholder: "Ask anything… type / for skills & MCP tools, @ for files & chats" });
  const fileInput = h("input", { id: "agent-file-input", type: "file", accept: "image/png,image/jpeg,image/webp,image/gif,video/mp4,video/webm", multiple: true, hidden: true });
  const attachBtn = h("button", { id: "agent-attach-btn", type: "button", className: "btn btn-sm", text: "Attach", on: { click: () => fileInput.click() } });
  const slashBtn = h("button", { id: "agent-slash-btn", type: "button", className: "btn btn-sm", text: "/ Skills & MCP" });
  const mentionBtn = h("button", { id: "agent-mention-btn", type: "button", className: "btn btn-sm", text: "@ Files & Chats" });
  const presetBtn = h("button", { id: "agent-preset-btn", type: "button", className: "btn btn-sm", text: "Preset: Coding Agent ▾" });
  const composerStatusEl = h("span", { id: "agent-composer-status", className: "panel-sub mono", text: "Ready" });
  const effortSelect = h("select", { id: "agent-effort-select", name: "reasoning_effort", className: "select select-sm" }, EFFORT_CHOICES.map(([v, t]) => h("option", { value: v, text: t })));
  const stopBtn = h("button", { id: "agent-stop-btn", type: "button", className: "btn btn-danger btn-sm", hidden: true, text: "Stop" });
  const sendBtn = h("button", { id: "agent-send-btn", type: "submit", className: "btn btn-primary btn-sm", text: "Send" });

  const composerForm = h(
    "form",
    { id: "agent-composer-form", className: "agent-composer", "aria-label": "Agent message composer" },
    contextChipsEl,
    attachmentsStripEl,
    visionWarnEl,
    h("label", { for: "agent-composer-input", className: "sr-only", text: "Message Agent" }),
    composerInput,
    h(
      "div",
      { className: "chat-composer-bar" },
      h("div", { className: "chat-composer-left" }, slashBtn, mentionBtn, presetBtn, fileInput, attachBtn, composerStatusEl),
      h("div", { className: "chat-composer-right" }, h("label", { for: "agent-effort-select", className: "chat-effort-label", text: "Effort" }), effortSelect, stopBtn, sendBtn)
    )
  );
  const composerWrap = h("div", { className: "agent-composer-wrap" }, composerForm);

  container.replaceChildren(transcriptWrapEl, composerWrap);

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

  function renderContextChips() {
    contextChipsEl.hidden = pendingContextRefs.length === 0;
    if (pendingContextRefs.length === 0) { contextChipsEl.replaceChildren(); return; }
    replaceContent(
      contextChipsEl,
      pendingContextRefs.map((ref, idx) =>
        h(
          "span",
          { className: `agent-inline-chip is-${ref.kind}` },
          ref.label,
          h("button", {
            type: "button",
            className: "agent-context-chip-x",
            "aria-label": `Remove ${ref.label}`,
            text: "×",
            on: {
              click: () => {
                pendingContextRefs = pendingContextRefs.filter((_, i) => i !== idx);
                renderContextChips();
                updateComposerState(store.getState());
              },
            },
          })
        )
      )
    );
  }

  function attachContextRef(ref) {
    if (!ref?.label) return;
    if (!pendingContextRefs.some((r) => r.kind === ref.kind && r.label === ref.label)) {
      pendingContextRefs.push(ref);
      renderContextChips();
      updateComposerState(store.getState());
    }
  }

  const palettes = createComposerPalettes(composerWrap, composerInput, store, api, {
    onAttachRef: attachContextRef,
    onSelectPreset: async (preset) => {
      const sess = store.getState().activeSession;
      if (!sess) return;
      try {
        const resp = await api.patchSession(sess.id, { preset_id: preset.id });
        if (resp?.session) store.upsertSessionSummary(resp.session);
      } catch (err) {
        bridge?.showToast?.(err?.message || "Failed to update preset.", true);
      }
    },
    onCommand: (cmd) => {
      composerInput.value = "";
      handleSlashCommand(cmd, { store, api, bridge, callbacks, palettes, clearRefs: () => { pendingContextRefs = []; renderContextChips(); updateComposerState(store.getState()); } });
    },
  });

  slashBtn.addEventListener("click", () => palettes.openSlash());
  mentionBtn.addEventListener("click", () => palettes.openMention());
  presetBtn.addEventListener("click", () => palettes.openPresets());
  composerInput.addEventListener("input", () => palettes.handleInput());

  function updateVisionWarning(state) {
    const caps = state.dashboard?.model?.capabilities;
    visionWarnEl.hidden = pendingAttachments.length === 0 || !Array.isArray(caps) || caps.includes("vision");
  }

  function renderAttachmentsStrip() {
    updateVisionWarning(store.getState());
    attachmentsStripEl.hidden = pendingAttachments.length === 0;
    if (pendingAttachments.length === 0) { attachmentsStripEl.replaceChildren(); return; }
    replaceContent(attachmentsStripEl, pendingAttachments.map((att, idx) => h("span", { className: "agent-attachment-chip mono" }, `${att.name} (${formatBytes(att.size)})`, h("button", { type: "button", className: "agent-attachment-remove", "aria-label": `Remove attachment ${att.name}`, text: "×", on: { click: () => { pendingAttachments = pendingAttachments.filter((_, i) => i !== idx); renderAttachmentsStrip(); } } }))));
  }

  async function addFiles(fileList) {
    pendingAttachments = await collectMediaAttachments(fileList, pendingAttachments, bridge);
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
    if (!text && pendingAttachments.length === 0 && pendingContextRefs.length === 0) return;

    const attachmentsToSend = pendingAttachments.slice();
    const refsToSend = pendingContextRefs.slice();
    const tempId = makeClientId("opt");
    sending = true;
    composerInput.value = "";
    pendingAttachments = [];
    pendingContextRefs = [];
    renderAttachmentsStrip();
    renderContextChips();
    store.addOptimisticUserMessage(tempId, text, attachmentsToSend, refsToSend);
    autoFollowScroll = true;

    try {
      const resp = await api.submitTurn(session.id, {
        content: text,
        attachments: attachmentsToSend.map((a) => ({ mime: a.mime, name: a.name, data_base64: a.data_base64 })),
        context_refs: refsToSend,
        idempotency_key: makeClientId("turn"),
      });
      store.reconcileOptimisticMessage(tempId, resp?.user_message || null);
    } catch (err) {
      store.rollbackOptimisticMessage(tempId);
      composerInput.value = text;
      pendingAttachments = attachmentsToSend;
      pendingContextRefs = refsToSend;
      renderAttachmentsStrip();
      renderContextChips();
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
    if (palettes.handleKeydown(ev)) return;
    if (ev.key === "Enter" && !ev.isComposing && ev.keyCode !== 229 && !ev.shiftKey) {
      ev.preventDefault();
      submitComposer();
    }
  };
  composerForm.addEventListener("submit", onFormSubmit);
  composerInput.addEventListener("keydown", onComposerKeydown);

  function buildToolCardOpts(state) {
    return {
      sessionStatus: state.activeSession?.status || "idle",
      liveOutput: null,
      isOpen: false,
      isOpenKey: burstOpenKeys,
      onToggleGroup: (key, open) => (open ? burstOpenKeys.add(key) : burstOpenKeys.delete(key)),
      onToggleOpen: (id, open) => (open ? toolDetailsOpenById.add(id) : toolDetailsOpenById.delete(id)),
      onViewBlob: (r) => callbacks.toolDialogs.openBlobViewer(r),
      onUndo: (r) => callbacks.toolDialogs.executeUndo(r, false),
    };
  }

  function buildToolCardNode(run, state) {
    const opts = buildToolCardOpts(state);
    opts.liveOutput = state.liveToolOutputs.get(run.id) || null;
    opts.isOpen = toolDetailsOpenById.has(run.id);
    return renderToolCard(run, opts);
  }

  function mountApprovalNode(appr) {
    const built = renderApprovalCard(appr, { rootEl: callbacks.rootEl, api, store, bridge, onSyncSession: callbacks.onSyncSession });
    approvalCardCleanups.push(built.destroy);
    return built.el;
  }

  const renderDeps = { api, bridge, reasoningOpenById, buildToolCardOpts, buildToolCardNode, mountApprovalNode };

  function renderHistory(state) {
    for (const fn of approvalCardCleanups) fn();
    approvalCardCleanups = [];
    renderEmptyConversationStage(callbacks.rootEl, emptyStageEl, composerInput, state);
    if (!state.activeSession || state.messages.length === 0) {
      historyHostEl.replaceChildren();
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

      const parts = renderMessagePartsGrouped(msg, state, renderDeps, mountedRunIds, mountedApprovalIds);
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
      liveReasoningDetails = h(
        "details",
        {
          className: "agent-compact-pill md-thinking agent-reasoning-details",
          open: reasoningOpenById.has("live-turn") ? true : null,
          on: { toggle: (ev) => (ev.currentTarget?.open ? reasoningOpenById.add("live-turn") : reasoningOpenById.delete("live-turn")) },
        },
        h(
          "summary",
          { className: "agent-compact-pill-summary" },
          h(
            "span",
            { className: "agent-compact-pill-left" },
            h("span", { className: "agent-pill-glyph is-reasoning", "aria-hidden": "true", text: "✦" }),
            h("span", { className: "agent-pill-name", text: "Thinking…" })
          ),
          h("span", { className: "agent-compact-pill-right" }, h("span", { className: "agent-pill-chev", "aria-hidden": "true", text: "▸" }))
        ),
        liveReasoningBody
      );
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
    patchLiveToolOutputs(historyHostEl, state);
    if (autoFollowScroll) scrollToBottom();
  }

  function patchUndoBusyGuards(state) {
    patchUndoBusyGuardsDOM(historyHostEl, state);
  }

  function updateComposerState(state) {
    const session = state.activeSession;
    const isActiveTurn = session?.status === "running" || session?.status === "awaiting_approval";
    stopBtn.hidden = !isActiveTurn;
    sendBtn.hidden = isActiveTurn;
    sendBtn.disabled = !session || sending;
    effortSelect.disabled = !session;
    effortSelect.value = session?.params?.reasoning_effort || "inherit";
    const activePreset = (state.presets || []).find((p) => p.id === (session?.preset_id || "coding-agent"));
    presetBtn.textContent = `Preset: ${activePreset?.name || "Coding Agent"} ▾`;
    presetBtn.disabled = !session;
    composerStatusEl.textContent = !session ? "No session" : isActiveTurn ? (session.status === "awaiting_approval" ? "Awaiting approval…" : `Running (step ${session.step_count || 1}/${session.max_steps || 25})…`) : "Ready";
  }

  return {
    update(state, reason) {
      if (reason === "dashboard") { updateVisionWarning(state); return; }
      if (reason === "delta") { if (!rafId) rafId = window.requestAnimationFrame(() => { rafId = 0; patchLiveTurnInPlace(store.getState()); }); return; }
      if (reason === "tool-output") { if (!toolOutputRafId) toolOutputRafId = window.requestAnimationFrame(() => { toolOutputRafId = 0; patchLiveToolOutputsInPlace(store.getState()); }); return; }
      updateComposerState(state);
      if (HISTORY_REASONS.has(reason) || reason === "projects" || reason === "catalog") {
        renderHistory(state);
        patchLiveTurnInPlace(state);
        if (autoFollowScroll) scrollToBottom();
        updateStickyIndicators();
      } else {
        patchUndoBusyGuards(state);
        patchLiveTurnInPlace(state);
      }
    },
    attachMcpTool(serverName, toolName) {
      attachContextRef({ kind: "mcp", label: `/mcp: ${serverName}/${toolName}`, server_name: serverName, tool_name: toolName });
      composerInput.focus();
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
      palettes.destroy();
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
