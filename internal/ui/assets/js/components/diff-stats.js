/**
 * Diff line-stat badge (+added / -removed) parsed from unified diff text (Spec 03 §4.4).
 * Reuses the shared diff add/del ink tokens; the +/- glyphs keep the stat meaningful
 * under Forced Colors (no color-only signaling). Renders strictly via textContent.
 */

import { h } from "../dom.js";

/**
 * Counts added/removed content lines in a unified diff (skips --- / +++ headers).
 * @param {string} diffText
 * @returns {{added: number, removed: number}}
 */
export function countDiffLines(diffText) {
  let added = 0;
  let removed = 0;
  for (const rawLine of String(diffText || "").split("\n")) {
    if (rawLine.startsWith("+")) {
      if (!rawLine.startsWith("+++")) added += 1;
    } else if (rawLine.startsWith("-")) {
      if (!rawLine.startsWith("---")) removed += 1;
    }
  }
  return { added, removed };
}

/**
 * Builds the compact `+N -M` badge shown on edit_file tool card summaries.
 * @param {string} diffText unified diff for the run
 * @returns {HTMLElement}
 */
export function createDiffStatEl(diffText) {
  const { added, removed } = countDiffLines(diffText);
  return h(
    "span",
    {
      className: "agent-diff-stats mono",
      title: `${added} lines added, ${removed} lines removed`,
    },
    h("span", { className: "agent-diff-stat is-add", text: `+${added}` }),
    h("span", { className: "agent-diff-stat is-del", text: `-${removed}` })
  );
}