/**
 * Shared unified and wide-pane split diff renderer (extracted from tool-card.js).
 * All diff content renders strictly via textContent.
 */

import { h } from "../../dom.js";

function parseDiffRows(diffText) {
  let oldLine = 0;
  let newLine = 0;
  const rows = [];
  for (const rawLine of String(diffText || "").split("\n")) {
    let kind = "ctx";
    let prefix = " ";
    let oldNum = "";
    let newNum = "";
    let content = rawLine;

    if (rawLine.startsWith("@@")) {
      kind = "hunk";
      prefix = "@@";
      const match = /@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@/.exec(rawLine);
      if (match) {
        oldLine = Number(match[1]);
        newLine = Number(match[2]);
      }
      content = rawLine.slice(2).trimStart();
    } else if (rawLine.startsWith("+++") || rawLine.startsWith("---")) {
      kind = "meta";
      prefix = rawLine.slice(0, 3);
      content = rawLine.slice(3);
    } else if (rawLine.startsWith("+")) {
      kind = "add";
      prefix = "+";
      newNum = newLine > 0 ? String(newLine++) : "";
      content = rawLine.slice(1);
    } else if (rawLine.startsWith("-")) {
      kind = "del";
      prefix = "-";
      oldNum = oldLine > 0 ? String(oldLine++) : "";
      content = rawLine.slice(1);
    } else {
      if (oldLine > 0) oldNum = String(oldLine++);
      if (newLine > 0) newNum = String(newLine++);
      content = rawLine.startsWith(" ") ? rawLine.slice(1) : rawLine;
    }
    rows.push({ kind, prefix, oldNum, newNum, content });
  }
  return rows;
}

export function buildUnifiedDiffEl(diffText, editedPath) {
  const scrollEl = h("div", {
    className: "agent-diff-scroll mono",
    role: "region",
    tabindex: "0",
    "aria-label": `Unified diff for ${editedPath || "file"}`,
  });
  for (const r of parseDiffRows(diffText)) {
    scrollEl.appendChild(
      h(
        "div",
        { className: `agent-diff-line is-${r.kind}` },
        h("span", { className: "agent-diff-num", text: r.oldNum }),
        h("span", { className: "agent-diff-num", text: r.newNum }),
        h("span", { className: "agent-diff-prefix", text: r.prefix }),
        h("span", { className: "agent-diff-text", text: r.content })
      )
    );
  }
  return scrollEl;
}

export function buildDiffViewEl(diffText, editedPath, opts = {}) {
  const rows = parseDiffRows(diffText);
  const unified = buildUnifiedDiffEl(diffText, editedPath);
  const splitEl = h("div", { className: "agent-diff-split mono", role: "region", tabindex: "0", "aria-label": `Split diff for ${editedPath || "file"}` });

  let i = 0;
  while (i < rows.length) {
    const cur = rows[i];
    if (cur.kind === "meta" || cur.kind === "hunk") {
      splitEl.appendChild(h("div", { className: `agent-diff-line is-${cur.kind}` }, h("span", { className: "agent-diff-prefix", text: cur.prefix }), h("span", { className: "agent-diff-text", text: cur.content })));
      i += 1;
      continue;
    }
    if (cur.kind === "del" && i + 1 < rows.length && rows[i + 1].kind === "add") {
      const add = rows[i + 1];
      splitEl.appendChild(h("div", { className: "agent-diff-split-row" },
        h("div", { className: "agent-diff-split-cell is-del" }, h("span", { className: "agent-diff-num", text: cur.oldNum }), h("span", { text: cur.content })),
        h("div", { className: "agent-diff-split-cell is-add" }, h("span", { className: "agent-diff-num", text: add.newNum }), h("span", { text: add.content }))
      ));
      i += 2;
      continue;
    }
    const left = cur.kind === "del" || cur.kind === "ctx" ? cur : null;
    const right = cur.kind === "add" || cur.kind === "ctx" ? cur : null;
    splitEl.appendChild(h("div", { className: "agent-diff-split-row" },
      h("div", { className: `agent-diff-split-cell${left?.kind === "del" ? " is-del" : ""}` }, h("span", { className: "agent-diff-num", text: left?.oldNum || "" }), h("span", { text: left?.content || "" })),
      h("div", { className: `agent-diff-split-cell${right?.kind === "add" ? " is-add" : ""}` }, h("span", { className: "agent-diff-num", text: right?.newNum || "" }), h("span", { text: right?.content || "" }))
    ));
    i += 1;
  }

  return h("div", { className: `agent-diff-wrap${opts.split ? " is-split" : ""}` }, unified, splitEl);
}
