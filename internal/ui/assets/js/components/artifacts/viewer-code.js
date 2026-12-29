/**
 * Offline line-numbered code & text viewer with lightweight tokenizer, wrap toggle,
 * scoped in-file find, and 1 MiB streaming slice pagination.
 */

import { formatBytes, h } from "../../dom.js";

const KEYWORDS = new Set([
  "break", "case", "catch", "class", "const", "continue", "def", "default", "defer",
  "delete", "do", "elif", "else", "enum", "except", "export", "extends", "false",
  "finally", "for", "from", "func", "function", "go", "guard", "if", "impl", "import",
  "in", "interface", "let", "map", "match", "new", "nil", "none", "null", "package",
  "private", "pub", "public", "range", "return", "select", "self", "struct", "switch",
  "throw", "true", "try", "type", "typeof", "var", "void", "while", "with", "yield",
  "SELECT", "FROM", "WHERE", "INSERT", "UPDATE", "DELETE", "CREATE", "TABLE", "INDEX", "AND", "OR", "NOT", "NULL",
]);

const TOKEN_RE = /(\/\/[^\n]*|#[^\n]*|"(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|`[^`]*`|\b\d+(?:\.\d+)?\b|\b[A-Za-z_][A-Za-z0-9_]*\b)/g;

function appendTokenizedLine(container, lineText, enableHighlight) {
  if (!enableHighlight || lineText.length > 1024) {
    container.textContent = lineText;
    return;
  }
  let lastIdx = 0;
  TOKEN_RE.lastIndex = 0;
  let m;
  while ((m = TOKEN_RE.exec(lineText)) !== null) {
    if (m.index > lastIdx) {
      container.appendChild(document.createTextNode(lineText.slice(lastIdx, m.index)));
    }
    const tok = m[0];
    let cls = "";
    if (tok.startsWith("//") || (tok.startsWith("#") && !/^#[0-9a-f]{3,8}\b/i.test(tok))) cls = "agent-tok-com";
    else if (tok.startsWith('"') || tok.startsWith("'") || tok.startsWith("`")) cls = "agent-tok-str";
    else if (/^\d/.test(tok)) cls = "agent-tok-num";
    else if (KEYWORDS.has(tok)) cls = "agent-tok-kw";

    if (cls) container.appendChild(h("span", { className: cls, text: tok }));
    else container.appendChild(document.createTextNode(tok));
    lastIdx = m.index + tok.length;
  }
  if (lastIdx < lineText.length) {
    container.appendChild(document.createTextNode(lineText.slice(lastIdx)));
  }
}

export function renderCodeViewer({ text, kind, wrapped, hasMore, totalBytes, loadedBytes, onLoadMore, redacted }) {
  const enableHighlight = kind === "code" || kind === "json" || kind === "xml" || kind === "html";
  const viewEl = h("div", { className: `agent-code-view mono${wrapped ? " is-wrapped" : ""}`, role: "region", tabindex: "0", "aria-label": "File source view" });
  const findCountEl = h("span", { className: "agent-art-active-meta", text: "" });
  const findInput = h("input", { type: "search", className: "input select-sm agent-code-find", placeholder: "Find in file", "aria-label": "Find in file" });

  let currentText = String(text || "");
  const rowEls = [];

  const renderLines = (fullText) => {
    currentText = fullText;
    rowEls.length = 0;
    const frag = document.createDocumentFragment();
    const lines = fullText.split("\n");
    const cap = Math.min(lines.length, 4000);
    for (let i = 0; i < cap; i++) {
      const textSpan = h("span", { className: "agent-code-text" });
      appendTokenizedLine(textSpan, lines[i], enableHighlight);
      const row = h("div", { className: "agent-code-row" }, h("span", { className: "agent-code-ln", text: String(i + 1) }), textSpan);
      rowEls.push({ row, lower: lines[i].toLowerCase() });
      frag.appendChild(row);
    }
    if (lines.length > cap) {
      frag.appendChild(h("div", { className: "agent-art-state", text: `Showing first ${cap} of ${lines.length} loaded lines. Use Download for the full file.` }));
    }
    viewEl.replaceChildren(frag);
  };

  const applyFind = () => {
    const q = findInput.value.trim().toLowerCase();
    let hits = 0;
    let firstHit = null;
    for (const item of rowEls) {
      const match = Boolean(q && item.lower.includes(q));
      item.row.classList.toggle("is-hit", match);
      if (match) {
        hits += 1;
        if (!firstHit) firstHit = item.row;
      }
    }
    findCountEl.textContent = q ? `${hits} line${hits === 1 ? "" : "s"}` : "";
    if (firstHit) firstHit.scrollIntoView({ block: "nearest" });
  };
  findInput.addEventListener("input", applyFind);

  renderLines(currentText);

  const tools = h("div", { className: "agent-code-tools" }, findInput, findCountEl);
  const parts = [tools];
  if (redacted) {
    parts.push(h("div", { className: "agent-art-warn-banner", text: "One or more active Vault secrets were redacted from this preview." }));
  }
  parts.push(viewEl);
  if (hasMore && typeof onLoadMore === "function") {
    parts.push(
      h(
        "div",
        { className: "agent-art-slice-foot" },
        h("button", {
          type: "button",
          className: "btn btn-sm",
          text: `Load next 1 MiB (${formatBytes(loadedBytes)} / ${formatBytes(totalBytes)})`,
          on: { click: onLoadMore },
        })
      )
    );
  }
  return {
    el: h("div", null, parts),
    setWrapped(next) {
      viewEl.classList.toggle("is-wrapped", Boolean(next));
    },
  };
}
