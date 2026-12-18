/**
 * Inline Human-in-the-Loop Question Card (#10 ask_user).
 */

import { formatCountdown, h } from "../dom.js";
import { announce } from "../platform.js";

const RESOLVED_META = {
  answered: { glyph: "✓", label: "Answered", cls: "is-answered" },
  cancelled: { glyph: "■", label: "Cancelled", cls: "is-cancelled" },
  expired: { glyph: "⏱", label: "Expired", cls: "is-expired" },
};

const RECOMMENDED_PREFIX_RE = /^\s*(?:\(\s*recommended\b[^)]*\)|\[\s*recommended\b[^\]]*\]|recommended(?:\s*:\s*|\s+[-–—]\s+))\s*/i;
const RECOMMENDED_SUFFIX_RE = /\s*(?:\(\s*recommended\b[^)]*\)|\[\s*recommended\b[^\]]*\])\s*$/i;

function optionLetter(index) {
  return index >= 0 && index < 26 ? String.fromCharCode(65 + index) : String(index + 1);
}

function parseQuestionOption(raw) {
  const text = String(raw ?? "");
  const recommended = RECOMMENDED_PREFIX_RE.test(text) || RECOMMENDED_SUFFIX_RE.test(text);
  if (!recommended) return { raw: text, label: text, recommended: false };
  const cleaned = text.replace(RECOMMENDED_PREFIX_RE, "").replace(RECOMMENDED_SUFFIX_RE, "").trim();
  return { raw: text, label: cleaned || text, recommended: true };
}

/**
 * Stably places recommended options first (A) and assigns consecutive letter labels (A, B, C...).
 * Preserves `raw` verbatim so API `selected_option` validation stays exact.
 * @param {unknown} rawOptions
 * @returns {Array<{ raw: string, label: string, recommended: boolean, letter: string, idx: number }>}
 */
export function orderedQuestionOptions(rawOptions) {
  if (!Array.isArray(rawOptions)) return [];
  const parsed = rawOptions.map((raw, idx) => ({ ...parseQuestionOption(raw), idx }));
  parsed.sort((a, b) => Number(b.recommended) - Number(a.recommended) || a.idx - b.idx);
  return parsed.map((item, displayIdx) => ({ ...item, letter: optionLetter(displayIdx) }));
}

/**
 * Renders one Ask-User prompt card with optional quick-pick buttons and freeform input.
 * @param {Record<string, any>} question
 * @param {{
 *   rootEl: HTMLElement,
 *   api: Record<string, any>,
 *   store: Record<string, any>,
 *   bridge: Record<string, any>,
 *   onSyncSession?: (id: string) => void,
 * }} ctx
 * @returns {{ el: HTMLElement, destroy: () => void }}
 */
export function renderQuestionCard(question, ctx) {
  const shortId = String(question.id || "question").slice(0, 12);
  const titleId = `question-title-${shortId}`;

  let submitting = false;
  let timerId = 0;

  const rawPending = (question.status || "pending") === "pending";
  const expiresMs = Date.parse(question.expires_at || "");
  const alreadyExpired = rawPending && Number.isFinite(expiresMs) && expiresMs <= Date.now();
  const isPending = rawPending && !alreadyExpired;

  const timerEl = h("span", { className: "agent-question-timer mono" });
  const headingEl = h(
    "h3",
    { id: titleId, className: "agent-question-title", tabindex: "-1" },
    h("span", { "aria-hidden": "true", text: isPending ? "?" : "●" }),
    isPending ? " Input Requested" : " Question"
  );
  const promptEl = h("p", { className: "agent-question-prompt", text: question.question || "" });
  const bodyWrap = h("div", { className: "agent-question-body" });
  const controls = [];

  function setBusy(busy) {
    submitting = busy;
    for (const el of controls) {
      if (busy) el.setAttribute("aria-disabled", "true");
      else el.removeAttribute("aria-disabled");
      if ("disabled" in el) el.disabled = busy;
    }
  }

  const orderedOptions = orderedQuestionOptions(question.options);
  const showFreeform = question.allow_freeform !== false || orderedOptions.length === 0;
  const freeformLetter = optionLetter(orderedOptions.length);

  function formatResolvedAnswer(answerText) {
    if (!answerText) return "";
    const sel = String(question.selected_option || "").trim();
    const match = orderedOptions.find((opt) => (sel ? opt.raw === sel : opt.raw === answerText));
    if (match) return `${match.letter}. ${match.label}`;
    if (showFreeform) return `${freeformLetter}. ${answerText}`;
    return answerText;
  }

  function renderResolvedState(status, answerText = "") {
    window.clearInterval(timerId);
    timerId = 0;
    const meta = RESOLVED_META[status] || RESOLVED_META.cancelled;
    timerEl.textContent = meta.label;
    const formatted = status === "answered" ? formatResolvedAnswer(answerText) : answerText;
    const detail = formatted ? `: ${formatted}` : "";
    bodyWrap.replaceChildren(
      h(
        "span",
        { className: `agent-question-resolved ${meta.cls}` },
        h("span", { "aria-hidden": "true", text: meta.glyph }),
        ` ${meta.label}${detail}`
      )
    );
  }

  async function submitReply(answer, selectedOption) {
    if (submitting) return;
    const trimmedAns = String(answer || "").trim();
    const trimmedSel = String(selectedOption || "").trim();
    if (!trimmedAns && !trimmedSel) return;

    setBusy(true);
    try {
      const resp = await ctx.api.answerQuestion(question.id, {
        answer: trimmedAns,
        selected_option: trimmedSel,
      });
      const updated = resp?.question || {
        ...question,
        status: "answered",
        answer: trimmedAns || trimmedSel,
        selected_option: trimmedSel || null,
      };
      ctx.store.updateQuestion(updated);
      announce(ctx.rootEl, "Question answered; resuming agent turn");
    } catch (err) {
      if (err?.code === "QUESTION_EXPIRED") {
        ctx.store.updateQuestion({ ...question, status: "expired" });
        announce(ctx.rootEl, "Question expired before reply", "assertive");
        return;
      }
      if (err?.code === "QUESTION_ALREADY_RESOLVED") {
        ctx.onSyncSession?.(question.session_id || "");
        return;
      }
      setBusy(false);
      const msg = err?.message || "Failed to submit reply.";
      ctx.bridge?.showToast?.(msg, true);
      announce(ctx.rootEl, msg, "assertive");
    }
  }

  if (isPending) {
    if (orderedOptions.length > 0) {
      const optsCol = h("div", { className: "agent-question-options" });
      for (const opt of orderedOptions) {
        const btn = h(
          "button",
          {
            type: "button",
            className: opt.recommended ? "agent-question-opt is-recommended" : "agent-question-opt",
            dataset: { optionLetter: opt.letter, recommended: opt.recommended ? "true" : "false" },
            "aria-label": opt.recommended ? `${opt.letter}: ${opt.label} (Recommended)` : `${opt.letter}: ${opt.label}`,
            on: { click: () => submitReply(opt.raw, opt.raw) },
          },
          h("span", { className: "agent-question-key mono", "aria-hidden": "true", text: opt.letter }),
          h("span", { className: "agent-question-opt-text", text: opt.label }),
          opt.recommended ? h("span", { className: "agent-question-badge", text: "Recommended" }) : null
        );
        controls.push(btn);
        optsCol.appendChild(btn);
      }
      bodyWrap.appendChild(optsCol);
    }

    if (showFreeform) {
      const inputEl = h("input", {
        type: "text",
        className: "agent-question-input",
        placeholder: "Type a custom answer…",
        "aria-label": `${freeformLetter}: Custom answer`,
      });
      const sendBtn = h("button", { type: "submit", className: "btn btn-primary btn-sm", text: "Reply" });
      controls.push(inputEl, sendBtn);
      const formEl = h(
        "form",
        {
          className: "agent-question-form",
          dataset: { optionLetter: freeformLetter },
          on: {
            submit: (ev) => {
              ev.preventDefault();
              submitReply(inputEl.value, "");
            },
          },
        },
        h("span", { className: "agent-question-key mono", "aria-hidden": "true", text: freeformLetter }),
        inputEl,
        sendBtn
      );
      bodyWrap.appendChild(formEl);
    }

    const tickCountdown = () => {
      if (!Number.isFinite(expiresMs)) {
        timerEl.textContent = "Waiting";
        return;
      }
      const remainingSec = Math.max(0, Math.ceil((expiresMs - Date.now()) / 1000));
      if (remainingSec <= 0) {
        renderResolvedState("expired");
        ctx.store.updateQuestion({ ...question, status: "expired" });
        return;
      }
      timerEl.textContent = `Expires in ${formatCountdown(remainingSec)}`;
    };
    tickCountdown();
    timerId = window.setInterval(tickCountdown, 1000);
  } else {
    renderResolvedState(alreadyExpired ? "expired" : question.status, question.answer || question.selected_option || "");
    if (alreadyExpired) {
      queueMicrotask(() => {
        ctx.store.updateQuestion({ ...question, status: "expired" });
      });
    }
  }

  const cardEl = h(
    "section",
    {
      className: isPending ? "agent-question-card is-pending" : "agent-question-card is-resolved",
      "aria-labelledby": titleId,
      dataset: { questionId: question.id || "", toolRunId: question.tool_run_id || "" },
    },
    h("div", { className: "agent-question-head" }, headingEl, timerEl),
    promptEl,
    bodyWrap
  );

  return {
    el: cardEl,
    destroy() {
      window.clearInterval(timerId);
      timerId = 0;
    },
  };
}
