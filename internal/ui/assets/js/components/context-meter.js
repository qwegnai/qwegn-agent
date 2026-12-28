/**
 * Context Meter, Compactions Disclosure, Interrupted-on-Restart & Paused Rail Banner (Spec 03 §4.6).
 */

import { formatRelativeTime, formatTokens, h, replaceContent } from "../dom.js";
import { announce } from "../platform.js";

/**
 * Mounts the Context Meter strip and status banners.
 * @param {HTMLElement} container
 * @param {ReturnType<import("../store.js").createAgentStore>} store
 * @param {ReturnType<import("../api.js").createAgentApi>} api
 * @param {Record<string, any>} bridge
 * @param {{ rootEl: HTMLElement, onFocusComposer: () => void }} callbacks
 */
export function createContextMeter(container, store, api, bridge, callbacks) {
  let continuing = false;
  let compactingLocally = false;
  let lastCompactionsKey = "";

  const meterEl = h("meter", {
    id: "agent-ctx-meter",
    className: "agent-ctx-meter",
    min: "0",
    max: "100",
    low: "0",
    high: "75",
    optimum: "40",
    value: "0",
    "aria-valuetext": "Context budget unavailable",
  });

  const meterWrapEl = h(
    "div",
    { className: "agent-meter-wrap" },
    meterEl,
    h("span", { className: "agent-meter-tick", "aria-hidden": "true" })
  );
  meterWrapEl.style.setProperty("--compact-threshold", "75%");

  const readoutEl = h("span", {
    id: "agent-ctx-readout",
    className: "mono agent-ctx-readout",
    text: "— / —",
  });

  const warnBadgeEl = h(
    "span",
    { id: "agent-ctx-warn", className: "agent-warn-badge", hidden: true },
    h("span", { "aria-hidden": "true", text: "⚠" }),
    " Auto-Compact"
  );

  const compactBtn = h("button", {
    id: "agent-compact-btn",
    type: "button",
    className: "btn btn-sm",
    text: "Compact Now",
  });

  const compactionsCountEl = h("span", { id: "agent-compactions-count", text: "0" });
  const compactionsListEl = h("ol", {
    id: "agent-compactions-list",
    className: "agent-compactions-list",
  });
  const compactionsDetailsEl = h(
    "details",
    { id: "agent-compactions-disclosure", className: "agent-compactions-disclosure", hidden: true },
    h(
      "summary",
      { className: "agent-compactions-summary" },
      "Compactions (",
      compactionsCountEl,
      ")"
    ),
    compactionsListEl
  );

  const restartDismissBtn = h("button", {
    id: "agent-restart-dismiss-btn",
    type: "button",
    className: "btn btn-sm",
    text: "Dismiss",
    on: { click: () => store.dismissRestartBanner() },
  });

  const restartBannerEl = h(
    "div",
    { id: "agent-restart-banner", className: "agent-restart-banner", role: "status", hidden: true },
    h("span", {
      text: "Previous run interrupted on daemon restart; cancelled tools remain in transcript.",
    }),
    restartDismissBtn
  );

  const pausedTextEl = h("span", { id: "agent-paused-text" });
  const continueBtn = h("button", {
    id: "agent-continue-btn",
    type: "button",
    className: "btn btn-primary btn-sm",
    text: "Continue",
  });
  const focusComposerBtn = h("button", {
    id: "agent-focus-composer-btn",
    type: "button",
    className: "btn btn-sm",
    text: "Edit Prompt",
    on: { click: () => callbacks.onFocusComposer() },
  });
  const pausedBannerEl = h(
    "div",
    { id: "agent-paused-banner", className: "agent-paused-banner", role: "status", hidden: true },
    pausedTextEl,
    h("div", { className: "agent-paused-actions" }, continueBtn, focusComposerBtn)
  );

  const stripEl = h(
    "div",
    { className: "agent-context-strip" },
    h(
      "div",
      { className: "agent-context-row" },
      h("label", { for: "agent-ctx-meter", className: "agent-field-label", text: "Context" }),
      meterWrapEl,
      readoutEl,
      warnBadgeEl,
      compactBtn
    ),
    compactionsDetailsEl,
    restartBannerEl,
    pausedBannerEl
  );

  container.replaceChildren(stripEl);

  const onCompactClick = async () => {
    if (compactingLocally || store.getState().compacting) {
      bridge?.showToast?.("Compaction already in progress.", false);
      return;
    }
    const session = store.getState().activeSession;
    if (!session) return;
    if (compactBtn.getAttribute("aria-disabled") === "true") {
      const msg = "Compact Now is unavailable while a turn is running or awaiting approval.";
      bridge?.showToast?.(msg, false);
      announce(callbacks.rootEl, msg);
      return;
    }

    compactingLocally = true;
    compactBtn.setAttribute("aria-disabled", "true");
    compactBtn.textContent = "Compacting…";
    try {
      const res = await api.compactSession(session.id);
      store.applyCompactionResult(res);
      if (res?.noop) {
        const msg = "Nothing to compact: no additional token savings available.";
        bridge?.showToast?.(msg, false);
        announce(callbacks.rootEl, msg);
      } else {
        const before = formatTokens(res?.prompt_tokens_before || 0, bridge);
        const after = formatTokens(res?.prompt_tokens_after || 0, bridge);
        announce(callbacks.rootEl, `Context compacted from ${before} to ${after} tokens`);
      }
    } catch (err) {
      // Server-side failures (proxy 5xx, lost connection) do not mean the compaction
      // stopped: detached work continues server-side and reaches the UI via SSE.
      const serverSide = err?.status === undefined || err.status >= 500;
      const msg = serverSide
        ? "Connection to the agent was interrupted. Compaction continues server-side and the meter updates automatically."
        : (err?.message || "Compaction failed.");
      bridge?.showToast?.(msg, !serverSide);
      announce(callbacks.rootEl, msg, serverSide ? "polite" : "assertive");
    } finally {
      compactingLocally = false;
      compactBtn.textContent = "Compact Now";
      update(store.getState());
    }
  };
  compactBtn.addEventListener("click", onCompactClick);

  const onContinueClick = async () => {
    if (continueBtn.getAttribute("aria-disabled") === "true" || continuing) return;
    const session = store.getState().activeSession;
    if (!session) return;

    continuing = true;
    continueBtn.setAttribute("aria-disabled", "true");
    continueBtn.textContent = "Resuming…";
    try {
      await api.continueSession(session.id);
      announce(callbacks.rootEl, "Agent turn resumed");
    } catch (err) {
      if (err?.code === "SESSION_NOT_PAUSED") {
        try {
          const detail = await api.getSession(session.id);
          store.hydrateSessionDetail(detail);
        } catch (_) {
          // Ignore follow-up hydrate error.
        }
      }
      bridge?.showToast?.(err?.message || "Failed to resume paused session.", true);
    } finally {
      continuing = false;
      continueBtn.textContent = "Continue";
      update(store.getState());
    }
  };
  continueBtn.addEventListener("click", onContinueClick);

  function update(state) {
    const session = state.activeSession;
    const used = Number(session?.last_prompt_tokens) || 0;
    const budget = Number(session?.context_budget) || 0;
    const ratio = Number(session?.compaction_threshold_ratio) || 0.75;
    const highPct = Math.min(90, Math.max(50, Math.round(ratio * 100)));

    meterEl.high = highPct;
    meterWrapEl.style.setProperty("--compact-threshold", `${highPct}%`);

    if (!(budget > 0)) {
      meterEl.value = 0;
      meterEl.setAttribute("aria-valuetext", "Context budget unavailable");
      readoutEl.textContent = "— / —";
      warnBadgeEl.hidden = true;
    } else {
      const pct = Math.min(100, Math.round((used / budget) * 100));
      const usedText = formatTokens(used, bridge);
      const budgetText = formatTokens(budget, bridge);
      meterEl.value = pct;
      meterEl.setAttribute("aria-valuetext", `${usedText} of ${budgetText} tokens (${pct}%)`);
      readoutEl.textContent = `${usedText} / ${budgetText} (${pct}%)`;
      warnBadgeEl.hidden = pct < highPct;
    }

    const isCompacting = Boolean(state.compacting || compactingLocally);
    const busy =
      !session ||
      isCompacting ||
      session.status === "running" ||
      session.status === "awaiting_approval";
    compactBtn.setAttribute("aria-disabled", busy ? "true" : "false");
    compactBtn.textContent = isCompacting ? "Compacting…" : "Compact Now";

    const compactions = Array.isArray(state.compactions) ? state.compactions : [];
    compactionsDetailsEl.hidden = compactions.length === 0;
    compactionsCountEl.textContent = String(compactions.length);
    const compactionsKey = compactions.map((c) => `${c.id}:${c.covers_through_seq}`).join("|");
    if (compactionsKey !== lastCompactionsKey) {
      lastCompactionsKey = compactionsKey;
      replaceContent(
        compactionsListEl,
        compactions.map((c) => {
          const beforeStr = formatTokens(c.tokens_before || 0, bridge);
          const afterStr = formatTokens(c.tokens_after || 0, bridge);
          return h(
            "li",
            { className: "agent-compaction-item" },
            h(
              "div",
              { className: "agent-compaction-meta mono" },
              `Through seq #${c.covers_through_seq}  ${beforeStr} -> ${afterStr} tok  ${c.archived_count || 0} archived`,
              h("span", {
                className: c.fallback_used
                  ? "agent-compaction-pill is-fallback"
                  : "agent-compaction-pill is-sidecar",
                text: c.fallback_used ? "Deterministic Fallback" : "Decision Model",
              }),
              h("span", {
                className: "agent-compaction-time",
                text: formatRelativeTime(c.created_at),
              })
            ),
            h("p", { className: "agent-compaction-summary", text: c.summary_text || "" })
          );
        })
      );
    }

    restartBannerEl.hidden = !(session?.interrupted_on_restart && !state.restartBannerDismissed);

    const isPaused = session?.status === "paused";
    pausedBannerEl.hidden = !isPaused;
    if (isPaused) {
      if (session.pause_detail) {
        pausedTextEl.textContent = session.pause_detail;
      } else if (session.pause_reason === "repeated_tool_errors") {
        pausedTextEl.textContent = "Paused after consecutive identical tool errors.";
      } else {
        const steps = session.step_count ?? 0;
        pausedTextEl.textContent = `Paused after reaching ${steps} tool steps.`;
      }
      continueBtn.setAttribute("aria-disabled", continuing ? "true" : "false");
    }

    container.hidden = !session || (used === 0 && compactions.length === 0 && restartBannerEl.hidden && pausedBannerEl.hidden);
  }

  function destroy() {
    compactBtn.removeEventListener("click", onCompactClick);
    continueBtn.removeEventListener("click", onContinueClick);
    container.replaceChildren();
  }

  return { update, destroy };
}
