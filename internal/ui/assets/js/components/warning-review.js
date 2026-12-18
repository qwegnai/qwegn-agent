/**
 * Clickable / Expandable Inline Warnings (e.g. Qwegn Prompt-Injection Filter Review).
 * Renders quarantined external passages as strictly inert plain text via textContent.
 */

import { createCopyIconButton, h } from "../dom.js";

/**
 * Renders one inline warning banner or an expandable review panel for INJECTION_SCREENED.
 * @param {{ code: string, message: string, details?: any, ts?: string }} w
 * @param {Set<string>} openKeys
 * @param {((w: any) => void)=} onDismiss
 * @returns {HTMLElement}
 */
export function renderInlineWarning(w, openKeys, onDismiss) {
  const details = w?.details && typeof w.details === "object" ? w.details : null;
  const chunks = Array.isArray(details?.filtered_chunks) ? details.filtered_chunks : [];
  if (w?.code !== "INJECTION_SCREENED" && chunks.length === 0) {
    return h(
      "button",
      {
        type: "button",
        className: "agent-inline-warning is-dismissible",
        title: "Click to dismiss",
        "aria-label": `Dismiss warning: ${w.code}: ${w.message}`,
        on: { click: () => onDismiss?.(w) },
      },
      h("span", { className: "agent-warning-body" }, h("span", { "aria-hidden": "true", text: "⚠" }), ` ${w.code}: ${w.message}`),
      h("span", { className: "agent-warning-dismiss", "aria-hidden": "true", text: "×" })
    );
  }

  const key = `${w.code}:${details?.tool_run_id || w.ts || ""}`;
  const toolName = details?.tool_name || "external tool";
  const count = chunks.length || Number(details?.filtered_count) || 1;
  const summaryLabel = `Prompt-injection content filtered from ${toolName} (${count} chunk${count === 1 ? "" : "s"})`;

  const bodyNodes = [
    h("p", {
      className: "agent-filtered-note",
      text: "Quarantined untrusted content blocked from reaching the model. Shown below as inert plain text for operator inspection:",
    }),
  ];

  if (chunks.length > 0) {
    for (const chunk of chunks) {
      const idxLabel = Number.isFinite(Number(chunk.chunk_index)) ? `Chunk #${Number(chunk.chunk_index) + 1}` : "Chunk";
      const scoreLabel = typeof chunk.score === "number" && Number.isFinite(chunk.score) && chunk.score > 0
        ? `score: ${chunk.score.toFixed(2)}`
        : "";
      const excerpt = String(chunk.excerpt || "");
      bodyNodes.push(
        h(
          "div",
          { className: "agent-filtered-chunk" },
          h(
            "div",
            { className: "agent-filtered-chunk-head" },
            h("span", { className: "agent-filtered-chunk-id mono", text: idxLabel }),
            scoreLabel ? h("span", { className: "agent-filtered-score mono", text: scoreLabel }) : null,
            chunk.reason ? h("span", { className: "agent-filtered-reason mono", text: chunk.reason }) : null,
            excerpt ? createCopyIconButton({ getText: () => excerpt, label: "Copy filtered text" }) : null
          ),
          h("pre", { className: "agent-filtered-pre mono", role: "region", tabindex: "0", "aria-label": `Filtered ${idxLabel}` }, h("code", { text: excerpt || "[empty excerpt]" }))
        )
      );
    }
  } else {
    bodyNodes.push(h("p", { className: "agent-filtered-note mono", text: "Open the tool card output above to inspect [QUARANTINED] positions." }));
  }

  return h(
    "details",
    {
      className: "agent-inline-warning is-reviewable",
      role: "status",
      dataset: { toolRunId: details?.tool_run_id || "" },
      open: openKeys?.has(key) ? true : null,
      on: { toggle: (ev) => (ev.currentTarget?.open ? openKeys?.add(key) : openKeys?.delete(key)) },
    },
    h(
      "summary",
      { className: "agent-warning-summary" },
      h("span", { className: "agent-warning-summary-left" }, h("span", { "aria-hidden": "true", text: "⚠" }), h("span", { text: summaryLabel })),
      h(
        "span",
        { className: "agent-warning-summary-right" },
        h("span", { className: "agent-warning-review-cue", text: "Review filtered ▸" }),
        typeof onDismiss === "function"
          ? h("button", {
              type: "button",
              className: "agent-warning-dismiss-btn",
              title: "Dismiss warning",
              "aria-label": `Dismiss warning: ${summaryLabel}`,
              text: "×",
              on: { click: (ev) => { ev.preventDefault(); ev.stopPropagation(); onDismiss(w); } },
            })
          : null
      )
    ),
    h("div", { className: "agent-filtered-panel" }, bodyNodes)
  );
}

/**
 * Expands and scrolls to the reviewable filtered-injection warning matching toolRunId.
 * @param {Element | null} originEl
 * @param {string} toolRunId
 */
export function jumpToFilteredWarning(originEl, toolRunId) {
  const host = originEl?.closest(".agent-transcript");
  const sel = toolRunId ? `.agent-inline-warning.is-reviewable[data-tool-run-id="${CSS.escape(toolRunId)}"]` : "";
  const target = (sel && host?.querySelector(sel)) || host?.querySelector(".agent-inline-warning.is-reviewable");
  if (target instanceof HTMLDetailsElement) {
    target.open = true;
    target.scrollIntoView({ behavior: "smooth", block: "nearest" });
  }
}
