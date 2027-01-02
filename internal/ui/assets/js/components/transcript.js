/**
 * Transcript Stream & IME-Safe Composer (Spec 03 §4.8).
 * Renders all 6 message_parts kinds, rAF <= 60 Hz live-turn patcher, scroll latch,
 * sticky approval jump pill, attachments (<= 8, <= 16 MiB), Effort PATCH, and Decisions handoff.
 */

import { formatBytes, h, replaceContent } from "../dom.js";
import { announce } from "../platform.js";
import { renderApprovalCard } from "./approval-card.js";
import { buildKnownArtifactRefMap, rewriteArtifactLinksInDom } from "./artifacts/artifact-links.js";
import { createComposerDock, isApprovalPending } from "./approval-dock.js";
import { submitComposerOrQueue } from "./composer-actions.js";
import { createComposerDraftStore, DEFAULT_COMPOSER_PLACEHOLDER } from "./composer-drafts.js";
import { createComposerPalettes } from "./composer-palette.js";
import { activateGoalMode, activateSessionPreset, createComposerToolbar, toggleSessionAutopilot, toggleSessionPlanMode, toggleSessionWebAccess } from "./composer-toolbar.js";
import { addSessionFolder, toggleSessionHostMode } from "./host-mode.js";
import { renderQuestionCard } from "./question-card.js";
import { createQueueTray } from "./queue-tray.js";
import { buildToolOrAutomationCardNode } from "./automation-card.js";
import { createSessionPanels } from "./session-panels.js";
import { renderInlineWarning } from "./warning-review.js";
import {
  buildMessageActionsFooter, collectMediaAttachments, computeTurnDurationsByMsgId, createLiveTurnArticle,
  executeUndoLastTurn, findFinalAssistantMsgIds, formatTurnStatusText, mountQuestionCards,
  patchLiveToolOutputs, patchUndoBusyGuardsDOM, renderEmptyConversationStage, renderMarkdownInto, renderMessagePartsGrouped,
  splitQuestionsByAnchor,
} from "./transcript-render.js";
import { handleSlashCommand } from "./slash-commands.js";
import { createSecretPasteHint, mountSecretCards } from "./secret-entry-mount.js";

const SCROLL_LATCH_PX = 48;

const EFFORT_CHOICES = [
  ["inherit", "Default"], ["auto", "Auto"], ["off", "Off"],
  ["low", "Low"], ["medium", "Medium"], ["high", "High"], ["xhigh", "Extra High"],
];

const HISTORY_REASONS = new Set(["init", "hydrate", "session", "transcript", "tool", "approval", "question", "warning", "error", "turn-end"]);

export function createTranscript(container, store, api, bridge, callbacks) {
  let autoFollowScroll = true;
  let pendingAttachments = [];
  let pendingContextRefs = [];
  const sendingSessionIds = new Set();
  const draftStore = createComposerDraftStore();
  let stopping = false;
  let undoingTurn = false;
  let rafId = 0;
  let toolOutputRafId = 0;
  let lastAnnouncedApprovalId = "";
  let approvalCardCleanups = [];
  const listenerCleanups = [];
  const listen = (el, type, fn, opts) => { el.addEventListener(type, fn, opts); listenerCleanups.push(() => el.removeEventListener(type, fn, opts)); };

  const reasoningOpenById = new Set();
  const toolDetailsOpenById = new Set();
  const burstOpenKeys = new Set();
  const warningOpenKeys = new Set();
  const lastToolStatusById = new Map();
  const isAutoCollapseTools = () => { try { return window.localStorage?.getItem("qwg.agent.autoCollapseSucceededTools") !== "false"; } catch (_) { return true; } };
  const announcedQuestions = new Set();
  const sessionPanels = createSessionPanels({ store, api, bridge, rootEl: callbacks.rootEl, toolDialogs: callbacks.toolDialogs, onOpenAutomations: callbacks.onOpenAutomations });
  const emptyStageEl = h("div", { id: "agent-empty-stage", className: "agent-empty-stage", hidden: true });
  const historyHostEl = h("div", { className: "agent-history-host" });
  const liveHostEl = h("div", { className: "agent-live-host" });
  const transcriptEl = h("div", { id: "agent-transcript", className: "agent-transcript", "aria-live": "off" }, emptyStageEl, historyHostEl, liveHostEl);
  const scrollBottomBtn = h("button", { id: "agent-scroll-bottom-btn", type: "button", className: "btn btn-sm chat-scroll-bottom-btn", "aria-label": "Jump to latest messages", hidden: true, text: "↓ Latest" });
  const transcriptWrapEl = h("div", { className: "agent-transcript-wrap" }, ...sessionPanels.elements, transcriptEl, scrollBottomBtn);

  const attachmentsStripEl = h("div", { id: "agent-attachments-strip", className: "chat-attachments-strip", hidden: true });
  const contextChipsEl = h("div", { id: "agent-context-chips", className: "chat-attachments-strip", hidden: true });
  const visionWarnEl = h("p", { id: "agent-vision-warn", className: "agent-vision-warn", role: "status", hidden: true, text: "Loaded model does not report vision support; image/video attachments may be ignored." });
  const composerInput = h("textarea", { id: "agent-composer-input", name: "content", rows: "3", className: "input chat-composer-input", placeholder: DEFAULT_COMPOSER_PLACEHOLDER });
  const fileInput = h("input", { id: "agent-file-input", type: "file", accept: "image/png,image/jpeg,image/webp,image/gif,video/mp4,video/webm", multiple: true, hidden: true });
  const effortSelect = h("select", { id: "agent-effort-select", name: "reasoning_effort", className: "select select-sm" }, EFFORT_CHOICES.map(([v, t]) => h("option", { value: v, text: t })));
  const stopBtn = h("button", { id: "agent-stop-btn", type: "button", className: "btn btn-danger btn-sm", hidden: true, text: "Stop" });
  const sendBtn = h("button", { id: "agent-send-btn", type: "submit", className: "btn btn-primary btn-sm", text: "Send" });
  const composerDock = createComposerDock({ rootEl: callbacks.rootEl, api, store, bridge, onSyncSession: callbacks.onSyncSession });

  let palettes = null;
  let togglingKey = "";
  async function runToolbarToggle(key, fn) {
    if (togglingKey === key) return;
    togglingKey = key;
    try { await fn({ store, api, bridge, rootEl: callbacks.rootEl }); }
    finally { togglingKey = ""; }
  }

  const toolbar = createComposerToolbar({
    inputId: "agent-composer-input",
    onOpenSlash: () => palettes?.openSlash(),
    onOpenMention: () => palettes?.openMention(),
    onAttachClick: () => fileInput.click(),
    onToggleWeb: () => runToolbarToggle("web", toggleSessionWebAccess),
    onTogglePlan: () => runToolbarToggle("plan", toggleSessionPlanMode),
    onToggleAutopilot: () => runToolbarToggle("autopilot", toggleSessionAutopilot),
    onToggleHost: () => runToolbarToggle("host", toggleSessionHostMode),
    onOpenPresets: () => palettes?.openPresets(),
  });
  const queueTray = createQueueTray({
    api, store, bridge, rootEl: callbacks.rootEl,
    onEditItem: (item) => {
      composerInput.value = item.content || "";
      pendingContextRefs = Array.isArray(item.context_refs) ? item.context_refs.slice() : [];
      renderContextChips();
      persistActiveDraft();
      composerInput.focus();
    },
  });

  const secretPasteHint = createSecretPasteHint({ composerInput, store, api, bridge, onOpenVault: callbacks.onOpenVault });
  const composerForm = h(
    "form", { id: "agent-composer-form", className: "agent-composer", "aria-label": "Agent message composer" },
    queueTray.el, contextChipsEl, attachmentsStripEl, visionWarnEl, secretPasteHint.el,
    h("label", { for: "agent-composer-input", className: "sr-only", text: "Message Agent" }), composerInput,
    h("div", { className: "chat-composer-bar" },
      h("div", { className: "chat-composer-left" }, toolbar.el, fileInput),
      h("div", { className: "chat-composer-right" }, h("label", { for: "agent-effort-select", className: "chat-effort-label", text: "Effort" }), effortSelect, stopBtn, sendBtn)
    )
  );
  const composerWrap = h("div", { className: "agent-composer-wrap" }, composerDock.el, composerForm);

  container.replaceChildren(transcriptWrapEl, composerWrap);

  let liveArticleEl = null, liveContinuation = false, liveReasoningDetails = null, liveReasoningBody = null, liveContentEl = null, elapsedTimerId = 0;

  const isNearBottom = () => transcriptEl.scrollHeight - transcriptEl.scrollTop - transcriptEl.clientHeight <= SCROLL_LATCH_PX;
  const scrollToBottom = () => { transcriptEl.scrollTop = transcriptEl.scrollHeight; autoFollowScroll = true; scrollBottomBtn.hidden = true; };
  const updateStickyIndicators = () => { scrollBottomBtn.hidden = autoFollowScroll || isNearBottom(); };

  listen(transcriptEl, "wheel", (ev) => { if (ev.deltaY < 0) { autoFollowScroll = false; updateStickyIndicators(); } }, { passive: true });
  listen(transcriptEl, "scroll", () => { if (isNearBottom()) autoFollowScroll = true; updateStickyIndicators(); }, { passive: true });
  listen(scrollBottomBtn, "click", () => { scrollToBottom(); updateStickyIndicators(); });
  listen(transcriptWrapEl, "click", (ev) => { const ref = ev.target?.closest?.("[data-artifact-ref]")?.getAttribute("data-artifact-ref"); if (ref) { ev.preventDefault(); store.openArtifactRef(ref); } });

  function renderContextChips() {
    contextChipsEl.hidden = pendingContextRefs.length === 0;
    if (pendingContextRefs.length === 0) { contextChipsEl.replaceChildren(); return; }
    replaceContent(
      contextChipsEl,
      pendingContextRefs.map((ref, idx) => h("span", { className: `agent-inline-chip is-${ref.kind}` }, ref.label, h("button", {
        type: "button", className: "agent-context-chip-x", "aria-label": `Remove ${ref.label}`, text: "×",
        on: { click: () => { pendingContextRefs = pendingContextRefs.filter((_, i) => i !== idx); renderContextChips(); persistActiveDraft(); updateComposerState(store.getState()); } },
      })))
    );
  }

  function attachContextRef(ref) {
    if (!ref?.label) return;
    if (!pendingContextRefs.some((r) => r.kind === ref.kind && r.label === ref.label)) {
      pendingContextRefs.push(ref);
      renderContextChips();
      persistActiveDraft();
      updateComposerState(store.getState());
    }
  }

  const applyDraft = (d) => {
    composerInput.value = d?.text || "";
    pendingAttachments = Array.isArray(d?.attachments) ? d.attachments.slice() : [];
    pendingContextRefs = Array.isArray(d?.refs) ? d.refs.slice() : [];
    renderAttachmentsStrip(); renderContextChips();
  };
  const persistActiveDraft = () => {
    const id = draftStore.getCurrentSessionId() || store.getState().activeSessionId;
    if (id) draftStore.save(id, composerInput.value, pendingAttachments, pendingContextRefs);
  };
  function syncDraftSession(state) {
    const next = draftStore.switchSession(state.activeSessionId, { text: composerInput.value, attachments: pendingAttachments, refs: pendingContextRefs });
    if (!next) return;
    palettes.close(); composerInput.placeholder = DEFAULT_COMPOSER_PLACEHOLDER; applyDraft(next);
  }

  palettes = createComposerPalettes(composerWrap, composerInput, store, api, {
    onAttachRef: attachContextRef,
    onSelectPreset: (preset) => activateSessionPreset({ store, api, bridge, rootEl: callbacks.rootEl, presetId: preset?.id }),
    onCommand: (cmd) => {
      composerInput.value = "";
      persistActiveDraft();
      handleSlashCommand(cmd, {
        store, api, bridge, callbacks, palettes, composerInput,
        onToggleWeb: () => runToolbarToggle("web", toggleSessionWebAccess),
        onTogglePlan: () => runToolbarToggle("plan", toggleSessionPlanMode),
        onEnableGoal: () => runToolbarToggle("goal", activateGoalMode),
        onToggleAutopilot: () => runToolbarToggle("autopilot", toggleSessionAutopilot),
        onToggleHost: () => runToolbarToggle("host", toggleSessionHostMode),
        onAddFolder: (path) => addSessionFolder({ store, api, bridge, rootEl: callbacks.rootEl, path }),
        clearRefs: () => { pendingContextRefs = []; renderContextChips(); persistActiveDraft(); updateComposerState(store.getState()); },
      });
    },
  });

  listen(composerInput, "input", () => { palettes.handleInput(); persistActiveDraft(); updateComposerState(store.getState()); });
  listen(window, "qwg:ui-pref", () => { renderHistory(store.getState()); });

  function updateVisionWarning(state) {
    const caps = state.dashboard?.model?.capabilities;
    visionWarnEl.hidden = pendingAttachments.length === 0 || !Array.isArray(caps) || caps.includes("vision");
  }

  function renderAttachmentsStrip() {
    updateVisionWarning(store.getState());
    attachmentsStripEl.hidden = pendingAttachments.length === 0;
    if (pendingAttachments.length === 0) { attachmentsStripEl.replaceChildren(); updateComposerState(store.getState()); return; }
    replaceContent(attachmentsStripEl, pendingAttachments.map((att, idx) => h("span", { className: "agent-attachment-chip mono" }, `${att.name} (${formatBytes(att.size)})`, h("button", { type: "button", className: "agent-attachment-remove", "aria-label": `Remove attachment ${att.name}`, text: "×", on: { click: () => { pendingAttachments = pendingAttachments.filter((_, i) => i !== idx); persistActiveDraft(); renderAttachmentsStrip(); } } }))));
    updateComposerState(store.getState());
  }

  async function addFiles(fileList) {
    const targetId = store.getState().activeSessionId;
    const base = targetId && targetId !== draftStore.getCurrentSessionId() ? draftStore.get(targetId).attachments : pendingAttachments;
    const next = await collectMediaAttachments(fileList, base, bridge);
    if (targetId && store.getState().activeSessionId !== targetId) {
      const stored = draftStore.get(targetId);
      draftStore.save(targetId, stored.text, next, stored.refs);
      return;
    }
    pendingAttachments = next;
    persistActiveDraft();
    renderAttachmentsStrip();
  }

  listen(fileInput, "change", async () => { await addFiles(fileInput.files); fileInput.value = ""; });
  listen(composerInput, "paste", async (ev) => { if (ev.clipboardData?.files?.length) { ev.preventDefault(); await addFiles(ev.clipboardData.files); } });
  listen(composerForm, "dragover", (ev) => { if (ev.dataTransfer?.types?.includes("Files")) ev.preventDefault(); });
  listen(composerForm, "drop", async (ev) => { if (ev.dataTransfer?.files?.length) { ev.preventDefault(); await addFiles(ev.dataTransfer.files); } });

  listen(effortSelect, "change", async () => {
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
  });

  listen(stopBtn, "click", async () => {
    const session = store.getState().activeSession;
    if (!session || stopping) return;
    stopping = true;
    stopBtn.setAttribute("aria-disabled", "true");
    try {
      await api.stopSession(session.id);
      announce(callbacks.rootEl, "Agent turn stopped");
    } catch (err) {
      bridge?.showToast?.(err?.message || "Failed to stop turn.", true);
    } finally { stopping = false; stopBtn.removeAttribute("aria-disabled"); }
  });

  function submitComposer(queueMode = "queue") {
    const sid = store.getState().activeSessionId;
    if (!sid || sendingSessionIds.has(sid)) return;
    return submitComposerOrQueue({
      store, api, bridge, callbacks, composerInput, queueMode,
      getDraft: () => ({ text: composerInput.value.trim(), attachments: pendingAttachments.slice(), refs: pendingContextRefs.slice() }),
      clearDraft: () => { draftStore.clear(sid); if (sid === draftStore.getCurrentSessionId()) applyDraft({ text: "", attachments: [], refs: [] }); },
      restoreDraft: (t, a, r) => { draftStore.save(sid, t, a, r); if (sid === draftStore.getCurrentSessionId()) applyDraft({ text: t, attachments: a, refs: r }); },
      setSending: (v) => (v ? sendingSessionIds.add(sid) : sendingSessionIds.delete(sid)),
      setAutoFollow: (v) => { if (store.getState().activeSessionId === sid) autoFollowScroll = v; },
      updateComposer: updateComposerState,
    });
  }

  listen(composerForm, "submit", (ev) => { ev.preventDefault(); submitComposer(store.getState().settings?.ergonomic?.default_queue_mode || "queue"); });
  listen(composerInput, "keydown", (ev) => {
    if (palettes.handleKeydown(ev) || ev.key !== "Enter" || ev.isComposing || ev.keyCode === 229 || ev.shiftKey) return;
    const erg = store.getState().settings?.ergonomic, def = erg?.default_queue_mode || "queue", mod = ev.metaKey || ev.ctrlKey, cmdMode = (erg?.composer_send_key || "enter") === "cmd_enter";
    if (cmdMode && !mod) return;
    ev.preventDefault(); submitComposer(!cmdMode && mod && def === "queue" ? "steer" : def);
  });

  function buildToolCardOpts(state) {
    return { sessionStatus: state.activeSession?.status || "idle", liveOutput: null, isOpen: false, isOpenKey: burstOpenKeys, onToggleGroup: (k, o) => (o ? burstOpenKeys.add(k) : burstOpenKeys.delete(k)), onToggleOpen: (id, o) => (o ? toolDetailsOpenById.add(id) : toolDetailsOpenById.delete(id)), onViewBlob: (r) => callbacks.toolDialogs.openBlobViewer(r), onUndo: (r) => callbacks.toolDialogs.executeUndo(r, false), onStop: () => stopBtn.click(), onInspectAutomation: callbacks.onOpenAutomations, onDryRunAutomation: callbacks.onDryRunAutomation, onEnableAutomation: callbacks.onEnableAutomation, onDisableAutomation: callbacks.onDisableAutomation };
  }
  function buildToolCardNode(run, state) {
    const opts = buildToolCardOpts(state);
    opts.liveOutput = state.liveToolOutputs.get(run.id) || null;
    opts.isOpen = toolDetailsOpenById.has(run.id);
    return buildToolOrAutomationCardNode(run, state, opts);
  }

  function mountApprovalNode(appr) {
    const built = renderApprovalCard(appr, { rootEl: callbacks.rootEl, api, store, bridge, onSyncSession: callbacks.onSyncSession });
    approvalCardCleanups.push(built.destroy);
    return built.el;
  }

  const renderDeps = { api, bridge, rootEl: callbacks.rootEl, reasoningOpenById, buildToolCardOpts, buildToolCardNode, mountApprovalNode };

  async function triggerUndoLastTurn() {
    if (undoingTurn) return;
    await executeUndoLastTurn({
      api, store, bridge, rootEl: callbacks.rootEl, composerInput, callbacks,
      setRefs: (refs) => { pendingContextRefs = refs; renderContextChips(); persistActiveDraft(); },
      setBusy: (b) => { undoingTurn = b; if (!b) updateComposerState(store.getState()); },
    });
  }

  function renderHistory(state) {
    for (const fn of approvalCardCleanups) fn();
    approvalCardCleanups = [];
    renderEmptyConversationStage(callbacks.rootEl, emptyStageEl, composerInput, state);
    if (!state.activeSession || state.messages.length === 0) {
      historyHostEl.replaceChildren();
      return;
    }

    const isBusy = state.activeSession.status === "running" || state.activeSession.status === "awaiting_approval";
    const turnElapsedByMsgId = computeTurnDurationsByMsgId(state.messages, isBusy, state.toolRunsById, state.lastTurnCompletedAt);
    const finalAssistantIds = findFinalAssistantMsgIds(state.messages, isBusy);
    let lastUserMsgId = "";
    for (let i = state.messages.length - 1; i >= 0; i--) {
      if (state.messages[i].role === "user" && !state.messages[i]._optimistic) { lastUserMsgId = state.messages[i].id; break; }
    }
    const mountedRunIds = new Set();
    const mountedApprovalIds = new Set();
    const nodes = [];
    const autoCollapse = isAutoCollapseTools();
    const { byMsgId: questionsByMsgId, trailing: trailingQuestions } = splitQuestionsByAnchor(state);
    for (const run of state.toolRunsById.values()) {
      const prevSt = lastToolStatusById.get(run.id);
      if (autoCollapse && run.status === "succeeded" && prevSt !== "succeeded") toolDetailsOpenById.delete(run.id);
      lastToolStatusById.set(run.id, run.status);
    }

    let prevVisibleRole = "";
    for (const msg of state.messages) {
      if (msg.role === "tool") {
        const allLinked =
          (msg.parts || []).length > 0 &&
          (msg.parts || []).every((p) => Boolean(p.payload?.tool_run_id && mountedRunIds.has(p.payload.tool_run_id)));
        if (allLinked) continue;
      }
      const isUser = msg.role === "user";
      const isContinuation = msg.role === "assistant" && prevVisibleRole === "assistant";
      prevVisibleRole = msg.role;
      const roleLabel = isUser ? "You" : msg.role === "tool" ? "Tool" : "Agent";
      const head = isContinuation ? [] : [h("span", { className: "agent-msg-role", text: roleLabel })];
      if (msg.compaction_state === "summarized") head.push(h("span", { className: "agent-compacted-badge", text: "Compacted (in summary)" }));
      else if (msg.compaction_state === "dropped") head.push(h("span", { className: "agent-compacted-badge", text: "Compacted (archived)" }));
      if (msg._optimistic) head.push(h("span", { className: "agent-pending-badge", text: "Sending…" }));

      const isFinalAssistant = msg.role === "assistant" && finalAssistantIds.has(msg.id);
      const msgText = (msg.parts || []).filter((p) => p.kind === "text" && p.text_body).map((p) => p.text_body).join("\n\n");
      if (isFinalAssistant && msgText && typeof bridge?.openDecisionsWithPrefill === "function") {
        head.push(h("button", { type: "button", className: "btn btn-sm agent-decisions-btn", text: "Decisions", on: { click: () => bridge.openDecisionsWithPrefill(msgText, []) } }));
      }

      const parts = renderMessagePartsGrouped(msg, state, renderDeps, mountedRunIds, mountedApprovalIds);
      const footer = msg._optimistic ? null : buildMessageActionsFooter(msg, {
        isUser, isLastUser: isUser && msg.id === lastUserMsgId, isBusy, canCopy: isUser || isFinalAssistant, msgText,
        turnElapsed: turnElapsedByMsgId.get(msg.id) || "",
        onUndoLastTurn: () => triggerUndoLastTurn(false), rootEl: callbacks.rootEl, bridge,
      });
      const artCls = isUser ? "agent-msg is-user" : isContinuation ? "agent-msg is-assistant is-continuation" : "agent-msg is-assistant";
      const article = h("article", { className: artCls, dataset: { messageId: msg.id, compaction: msg.compaction_state || "active" } }, head.length > 0 ? h("div", { className: "agent-msg-head" }, head) : null, h("div", { className: "agent-msg-body" }, parts), isUser ? null : footer);
      nodes.push(isUser ? h("div", { className: "agent-user-turn-wrap" }, article, footer) : article);
      if (questionsByMsgId.has(msg.id)) mountQuestionCards(nodes, questionsByMsgId.get(msg.id), renderQuestionCard, { rootEl: callbacks.rootEl, api, store, bridge, onSyncSession: callbacks.onSyncSession }, approvalCardCleanups, announcedQuestions);
    }

    for (const run of state.toolRunsById.values()) if (!mountedRunIds.has(run.id)) nodes.push(buildToolCardNode(run, state));
    for (const appr of state.approvalsById.values()) {
      if (!isApprovalPending(appr) && !mountedApprovalIds.has(appr.id)) nodes.push(mountApprovalNode(appr));
      if (appr.decision === "pending" && lastAnnouncedApprovalId !== appr.id) {
        lastAnnouncedApprovalId = appr.id;
        announce(callbacks.rootEl, `Approval required for ${appr.tool_name || "tool"}: ${appr.risk_summary || "review action"}`, "assertive");
      }
    }
    mountQuestionCards(nodes, trailingQuestions, renderQuestionCard, { rootEl: callbacks.rootEl, api, store, bridge, onSyncSession: callbacks.onSyncSession }, approvalCardCleanups, announcedQuestions);
    for (const w of state.warnings) nodes.push(renderInlineWarning(w, warningOpenKeys, () => store.dismissWarning(w)));
    if (state.turnError) nodes.push(h("div", { className: "agent-inline-error", role: "alert" }, h("span", { "aria-hidden": "true", text: "✕" }), ` ${state.turnError.code}: ${state.turnError.message}`));
    replaceContent(historyHostEl, nodes);
    approvalCardCleanups.push(...mountSecretCards(historyHostEl, state, api, bridge));
  }

  function patchLiveTurnInPlace(state) {
    const live = state.liveTurn;
    if (!live || (!live.reasoning && !live.content && state.activeSession?.status !== "running")) {
      liveHostEl.replaceChildren(); liveArticleEl = null; return;
    }
    const lastNonTool = [...state.messages].reverse().find((m) => m.role !== "tool");
    const wantContinuation = lastNonTool?.role === "assistant";
    if (!liveArticleEl || liveContinuation !== wantContinuation) {
      liveContinuation = wantContinuation;
      const built = createLiveTurnArticle(reasoningOpenById, wantContinuation);
      liveArticleEl = built.articleEl; liveReasoningDetails = built.reasoningDetails; liveReasoningBody = built.reasoningBody; liveContentEl = built.contentEl;
      liveHostEl.replaceChildren(liveArticleEl);
    }
    liveReasoningDetails.hidden = !live.reasoning;
    if (live.reasoning) liveReasoningBody.textContent = live.reasoning;
    if (live.content) renderMarkdownInto(liveContentEl, live.content, bridge, true); else liveContentEl.textContent = "";
    if (autoFollowScroll) scrollToBottom();
    updateStickyIndicators();
  }

  const patchLiveToolOutputsInPlace = (state) => { patchLiveToolOutputs(historyHostEl, state); if (autoFollowScroll) scrollToBottom(); };
  const patchUndoBusyGuards = (state) => patchUndoBusyGuardsDOM(historyHostEl, state);

  function syncLiveElapsed(state) {
    const info = formatTurnStatusText(state.activeSession, state.liveTurn, state.messages, state.questionsById);
    if (typeof info === "string") {
      composerDock.updateStatus(info, state.activeSession?.status);
      if (elapsedTimerId) { window.clearInterval(elapsedTimerId); elapsedTimerId = 0; }
      return;
    }
    composerDock.updateStatus(info, state.activeSession?.status);
    if (!elapsedTimerId) elapsedTimerId = window.setInterval(() => syncLiveElapsed(store.getState()), 250);
  }

  function updateComposerState(state) {
    const session = state.activeSession;
    const isActiveTurn = session?.status === "running" || session?.status === "awaiting_approval";
    const isArchived = session?.status === "archived";
    const hasInput = Boolean(composerInput.value.trim() || pendingAttachments.length > 0 || pendingContextRefs.length > 0);
    composerDock.updateApprovals(state);
    stopBtn.hidden = !isActiveTurn;
    sendBtn.hidden = false;
    sendBtn.textContent = isActiveTurn ? "Queue" : "Send";
    sendBtn.title = isArchived ? "Archived. Unarchive to continue" : isActiveTurn ? "Enter to queue, Cmd+Enter to steer after current tool" : "Send message";
    sendBtn.disabled = !session || isArchived || sendingSessionIds.has(session.id) || !hasInput;
    effortSelect.disabled = !session;
    effortSelect.value = session?.params?.reasoning_effort || "inherit";
    toolbar.update({ session, settings: state.settings, presets: state.presets, storeState: state });
    syncLiveElapsed(state);
  }

  return {
    update(state, reason) {
      if (reason === "artifacts") { rewriteArtifactLinksInDom(historyHostEl, buildKnownArtifactRefMap(state)); return; }
      if (reason === "dashboard") { updateVisionWarning(state); return; }
      if (reason === "delta") { if (!rafId) rafId = window.requestAnimationFrame(() => { rafId = 0; patchLiveTurnInPlace(store.getState()); }); return; }
      if (reason === "tool-output") { if (!toolOutputRafId) toolOutputRafId = window.requestAnimationFrame(() => { toolOutputRafId = 0; patchLiveToolOutputsInPlace(store.getState()); }); return; }
      syncDraftSession(state);
      updateComposerState(state);
      sessionPanels.update(state, reason);
      if (reason === "init" || reason === "hydrate" || reason === "session" || reason === "queue" || reason === "turn" || reason === "turn-end") queueTray.update(state);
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
      persistActiveDraft();
      composerInput.focus();
    },
    prefillAutomationGuide() {
      composerInput.value = 'Load the built-in automation skill (load_skill("automation")) and guide me step-by-step using ask_user to create an automation: ';
      persistActiveDraft();
      updateComposerState(store.getState());
      composerInput.focus();
    },
    clearSessionDraft(ids) {
      if (draftStore.drop(ids)) applyDraft({ text: "", attachments: [], refs: [] });
    },
    focusComposer: () => composerInput.focus(),
    destroy() {
      window.cancelAnimationFrame(rafId);
      window.cancelAnimationFrame(toolOutputRafId);
      window.clearInterval(elapsedTimerId);
      draftStore.reset();
      for (const fn of approvalCardCleanups) fn();
      approvalCardCleanups = [];
      palettes.destroy();
      toolbar.destroy();
      queueTray.destroy();
      composerDock.destroy();
      for (const fn of listenerCleanups) fn();
      listenerCleanups.length = 0;
      container.replaceChildren();
    },
  };
}
