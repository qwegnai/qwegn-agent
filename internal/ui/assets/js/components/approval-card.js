/**
 * Inline Approval Gate Card (Spec 03 §4.5).
 * Displays qwg_guard verdict/confidence/degraded/red-line badges, 1 s expiry countdown,
 * server-gated Approve Session button (can_approve_session), and focus-safe submission.
 */

import { formatCountdown, h, iconSvg } from "../dom.js";
import { announce } from "../platform.js";

const RESOLVED_META = {
  approved_once: { glyph: "✓", label: "Approved Once", cls: "is-approved" },
  approved_session: { glyph: "✓", label: "Approved Session", cls: "is-approved" },
  denied: { glyph: "✕", label: "Denied", cls: "is-denied" },
  expired: { glyph: "⏱", label: "Expired", cls: "is-expired" },
};

/**
 * Renders one Inline Approval Gate Card and returns both the element and its timer cleanup.
 * @param {Record<string, any>} approval
 * @param {{
 *   rootEl: HTMLElement,
 *   api: ReturnType<import("../api.js").createAgentApi>,
 *   store: ReturnType<import("../store.js").createAgentStore>,
 *   bridge: Record<string, any>,
 * }} ctx
 * @returns {{ el: HTMLElement, destroy: () => void }}
 */
export function renderApprovalCard(approval, ctx) {
  const shortId = String(approval.id || "approval").slice(0, 12);
  const titleId = `approval-title-${shortId}`;
  const submittingHintId = `approval-submitting-${shortId}`;

  let submitting = false;
  let timerId = 0;

  const rawPending = (approval.decision || "pending") === "pending";
  const expiresMs = Date.parse(approval.expires_at || "");
  const alreadyExpired = rawPending && Number.isFinite(expiresMs) && expiresMs <= Date.now();
  const isPending = rawPending && !alreadyExpired;

  const timerEl = h("span", {
    className: "agent-approval-timer mono",
    dataset: { expiresAt: approval.expires_at || "" },
  });

  const headingEl = h(
    "h3",
    { id: titleId, className: "agent-approval-title", tabindex: "-1" },
    h("span", { "aria-hidden": "true", className: "agent-inline-icon" }, isPending ? iconSvg("alert") : "●"),
    isPending ? " Approval Required: " : " Approval: ",
    h("code", { className: "mono", text: approval.tool_name || "tool" })
  );
  const isAutoDryRun = ctx?.store?.getState?.().activeSession?.origin === "automation";
  const dryRunNoteEl = isAutoDryRun && isPending
    ? h("p", {
        className: "agent-auto-menu-sub",
        text: "Dry-run: Approve Session saves an active automation grant; Approve Once records a 1-click candidate grant.",
      })
    : null;

  const verdict = approval.guard_verdict || "skipped";
  const hasConf = typeof approval.guard_confidence === "number" && Number.isFinite(approval.guard_confidence);
  const guardText = hasConf
    ? ` Guard: ${verdict} (${approval.guard_confidence.toFixed(2)})`
    : verdict === "skipped"
      ? " Guard: not evaluated"
      : ` Guard: ${verdict}`;
  const guardGlyph = verdict === "deny" ? "✕" : verdict === "confirm" ? "⚠" : !hasConf && verdict === "skipped" ? "○" : "✓";

  const guardBadges = [
    h(
      "span",
      { className: `agent-guard-badge is-${verdict}` },
      h("span", { "aria-hidden": "true", text: guardGlyph }),
      guardText
    ),
  ];

  if (approval.host_approval === true) {
    guardBadges.push(
      h(
        "span",
        { className: "agent-guard-badge is-host", title: "Approving runs this action outside the Seatbelt sandbox" },
        h("span", { "aria-hidden": "true", className: "agent-inline-icon" }, iconSvg("alert")),
        " Host (Outside Sandbox)"
      )
    );
  }
  if (approval.guard_degraded) {
    guardBadges.push(
      h(
        "span",
        { className: "agent-guard-badge is-degraded" },
        h("span", { "aria-hidden": "true", className: "agent-inline-icon" }, iconSvg("alert")),
        " Decision Model Degraded"
      )
    );
  }
  if (approval.guard_red_line) {
    guardBadges.push(
      h(
        "span",
        { className: "agent-guard-badge is-redline" },
        h("span", { "aria-hidden": "true", text: "✕" }),
        " Red-Line"
      )
    );
  }
  if (approval.guard_reason && approval.guard_reason.trim() !== String(approval.risk_summary || "").trim()) {
    guardBadges.push(h("span", { className: "agent-guard-reason", text: approval.guard_reason }));
  }

  const riskEl = approval.risk_summary
    ? h("p", { className: "agent-approval-risk", text: approval.risk_summary })
    : null;

  const payloadEl = h(
    "pre",
    {
      className: "agent-approval-payload mono",
      role: "region",
      tabindex: "0",
      "aria-label": "Proposed tool arguments",
    },
    h("code", { text: approval.args_preview || "" })
  );

  const submittingHintEl = h("span", {
    id: submittingHintId,
    className: "sr-only",
    text: "Submitting decision…",
  });

  const actionButtons = [];
  const actionsWrap = h("div", { className: "agent-approval-actions" });
  const priorCount = Number.isInteger(approval.prior_approvals) ? approval.prior_approvals : 0;
  const nudgeEl = isPending && approval.can_approve_session === true && priorCount >= 2
    ? h("p", {
        className: "agent-approval-nudge",
        text: `Approved ${priorCount}\u00d7 this session. Save a session rule to stop re-prompting.`,
      })
    : null;
  const persistInput = isPending && approval.can_approve_session === true && !isAutoDryRun
    ? h("input", { type: "checkbox", className: "agent-approval-persist-input" })
    : null;
  const persistRow = persistInput
    ? h(
        "div",
        { className: "agent-approval-persist-row" },
        h("label", { className: "agent-approval-persist" }, persistInput, " Save for this repo")
      )
    : null;

  function renderResolvedState(decision) {
    window.clearInterval(timerId);
    timerId = 0;
    const meta = RESOLVED_META[decision] || RESOLVED_META.denied;
    timerEl.textContent = meta.label;
    actionsWrap.replaceChildren(
      h(
        "span",
        { className: `agent-approval-resolved ${meta.cls}` },
        h("span", { "aria-hidden": "true", text: meta.glyph }),
        ` ${meta.label}`
      )
    );
  }

  async function submitDecision(decision, scope) {
    if (submitting) return;
    submitting = true;
    for (const btn of actionButtons) {
      btn.setAttribute("aria-disabled", "true");
      btn.setAttribute("aria-describedby", submittingHintId);
    }
    if (persistInput) persistInput.disabled = true;

    try {
      const persist = decision === "approve_session" && persistInput?.checked ? "workspace" : "";
      const resp = await ctx.api.resolveApproval(approval.id, decision, approval.session_id || "", scope || "", persist);
      const updated = resp?.approval || { ...approval, decision: mapWireDecision(decision) };
      ctx.store.updateApproval(updated);
      const label = RESOLVED_META[updated.decision]?.label || updated.decision;
      announce(ctx.rootEl, `${approval.tool_name || "Tool"}: ${label}`);
    } catch (err) {
      if (err?.code === "APPROVAL_EXPIRED") {
        ctx.store.updateApproval({ ...approval, decision: "expired" });
        announce(ctx.rootEl, `Approval for ${approval.tool_name || "tool"} expired`, "assertive");
        return;
      }
      if (err?.code === "APPROVAL_ALREADY_RESOLVED") {
        announce(ctx.rootEl, "Approval was already resolved; syncing latest state.");
        ctx.onSyncSession?.(approval.session_id || "");
        return;
      }
      submitting = false;
      for (const btn of actionButtons) {
        btn.removeAttribute("aria-disabled");
        btn.removeAttribute("aria-describedby");
      }
      if (persistInput) persistInput.disabled = false;
      const msg = err?.message || "Failed to submit approval decision.";
      ctx.bridge?.showToast?.(msg, true);
      announce(ctx.rootEl, msg, "assertive");
    }
  }

  function makeActionButton(label, decision, className, scope = "", title = "") {
    const props = {
      type: "button",
      className,
      dataset: { approvalDecision: decision, approvalScope: scope },
      text: label,
      on: {
        click: (ev) => {
          const target = ev.currentTarget;
          if (target instanceof HTMLElement && target.getAttribute("aria-disabled") === "true") {
            return;
          }
          submitDecision(decision, scope);
        },
      },
    };
    if (title) props.title = title;
    const btn = h("button", props);
    actionButtons.push(btn);
    return btn;
  }

  if (isPending) {
    const approveOnceLabel = approval.host_approval === true ? "Approve Once (Outside Sandbox)" : "Approve Once";
    actionsWrap.appendChild(makeActionButton(approveOnceLabel, "approve_once", "btn btn-primary btn-sm"));
    if (approval.can_approve_session === true) {
      const scopes = Array.isArray(approval.approval_scopes) ? approval.approval_scopes : [];
      const exactScope = scopes.find((s) => s && s.level === "exact" && s.pattern) || null;
      const subScope = scopes.find((s) => s && s.level === "subcommand" && s.pattern) || null;
      const promotedCls = priorCount >= 2 ? " is-promoted" : "";
      if (subScope) {
        const exactTitle = exactScope
          ? `Allow "${exactScope.pattern}" for this session`
          : "Allow this exact command for this session";
        actionsWrap.appendChild(makeActionButton("Approve Exact", "approve_session", "btn btn-sm", "", exactTitle));
        actionsWrap.appendChild(makeActionButton(
          `Allow \u201C${subScope.pattern}\u201D (Session)`,
          "approve_session",
          `btn btn-sm${promotedCls}`,
          "subcommand"
        ));
      } else {
        actionsWrap.appendChild(makeActionButton("Approve Session", "approve_session", `btn btn-sm${promotedCls}`));
      }
    }
    actionsWrap.appendChild(makeActionButton("Deny", "deny", "btn btn-danger btn-sm"));

    const tickCountdown = () => {
      if (!Number.isFinite(expiresMs)) {
        timerEl.textContent = "Pending";
        return;
      }
      const remainingSec = Math.max(0, Math.ceil((expiresMs - Date.now()) / 1000));
      if (remainingSec <= 0) {
        renderResolvedState("expired");
        ctx.store.updateApproval({ ...approval, decision: "expired" });
        announce(ctx.rootEl, `Approval for ${approval.tool_name || "tool"} expired`);
        return;
      }
      timerEl.textContent = `Expires in ${formatCountdown(remainingSec)}`;
    };
    tickCountdown();
    timerId = window.setInterval(tickCountdown, 1000);
  } else {
    renderResolvedState(alreadyExpired ? "expired" : approval.decision);
    if (alreadyExpired) {
      queueMicrotask(() => {
        ctx.store.updateApproval({ ...approval, decision: "expired" });
      });
    }
  }

  const cardEl = h(
    "section",
    {
      className: isPending ? "agent-approval-card is-pending" : "agent-approval-card is-resolved",
      "aria-labelledby": titleId,
      dataset: { approvalId: approval.id, toolRunId: approval.tool_run_id || "" },
    },
    h("div", { className: "agent-approval-head" }, headingEl, timerEl),
    dryRunNoteEl,
    riskEl,
    h("div", { className: "agent-guard-row" }, guardBadges),
    payloadEl,
    nudgeEl,
    persistRow,
    actionsWrap,
    submittingHintEl
  );

  return {
    el: cardEl,
    destroy() {
      window.clearInterval(timerId);
      timerId = 0;
    },
  };
}

function mapWireDecision(decision) {
  if (decision === "approve_once") return "approved_once";
  if (decision === "approve_session") return "approved_session";
  return "denied";
}
