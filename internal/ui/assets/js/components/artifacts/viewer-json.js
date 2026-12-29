/**
 * Interactive offline JSON / JSONL collapsible Light-DOM tree viewer with
 * JSONPath copy and graceful parse-error fallback.
 */

import { h } from "../../dom.js";

function parseJsonOrJsonl(text, relPath) {
  const lower = String(relPath || "").toLowerCase();
  if (lower.endsWith(".jsonl") || lower.endsWith(".ndjson")) {
    const lines = String(text || "").split("\n").map((l) => l.trim()).filter(Boolean);
    return lines.map((line, i) => {
      try {
        return JSON.parse(line);
      } catch (err) {
        throw new Error(`Line ${i + 1}: ${err.message}`);
      }
    });
  }
  return JSON.parse(text);
}

function buildJsonNode(value, label, jsonPath, depth, onCopyPath, filterLower) {
  if (value === null) {
    return renderLeaf(label, h("span", { className: "agent-tree-null", text: "null" }), jsonPath, onCopyPath, filterLower, "null");
  }
  const t = typeof value;
  if (t === "string") {
    return renderLeaf(label, h("span", { className: "agent-tree-str", text: JSON.stringify(value) }), jsonPath, onCopyPath, filterLower, value);
  }
  if (t === "number") {
    return renderLeaf(label, h("span", { className: "agent-tree-num", text: String(value) }), jsonPath, onCopyPath, filterLower, String(value));
  }
  if (t === "boolean") {
    return renderLeaf(label, h("span", { className: "agent-tree-bool", text: String(value) }), jsonPath, onCopyPath, filterLower, String(value));
  }

  const isArr = Array.isArray(value);
  const entries = isArr ? value.map((v, i) => [String(i), v]) : Object.entries(value);
  const preview = isArr ? `[${entries.length}]` : `{${entries.length}}`;
  const details = h(
    "details",
    { className: "agent-tree-node", open: depth < 2 || Boolean(filterLower) ? true : null },
    h(
      "summary",
      null,
      label !== null ? h("span", { className: "agent-tree-key", text: `${label}: ` }) : null,
      h("span", { className: "agent-tree-null", text: preview }),
      " ",
      h("button", { type: "button", className: "agent-tree-path-btn", title: `Copy path ${jsonPath}`, text: jsonPath, on: { click: (ev) => { ev.preventDefault(); ev.stopPropagation(); onCopyPath(jsonPath); } } })
    )
  );
  const cap = Math.min(entries.length, 300);
  let matched = false;
  for (let i = 0; i < cap; i++) {
    const [k, v] = entries[i];
    const childPath = isArr ? `${jsonPath}[${k}]` : (/^[A-Za-z_$][A-Za-z0-9_$]*$/.test(k) ? `${jsonPath}.${k}` : `${jsonPath}[${JSON.stringify(k)}]`);
    const childEl = buildJsonNode(v, k, childPath, depth + 1, onCopyPath, filterLower);
    if (childEl) {
      details.appendChild(childEl);
      matched = true;
    }
  }
  if (entries.length > cap) {
    details.appendChild(h("div", { className: "agent-art-active-meta agent-tree-node", text: `... ${entries.length - cap} more entries omitted` }));
  }
  if (filterLower && !matched && !(label !== null && label.toLowerCase().includes(filterLower))) {
    return null;
  }
  return details;
}

function renderLeaf(label, valEl, jsonPath, onCopyPath, filterLower, rawVal) {
  if (filterLower) {
    const hay = `${label ?? ""} ${rawVal}`.toLowerCase();
    if (!hay.includes(filterLower)) return null;
  }
  return h(
    "div",
    { className: "agent-tree-node" },
    label !== null ? h("span", { className: "agent-tree-key", text: `${label}: ` }) : null,
    valEl,
    h("button", { type: "button", className: "agent-tree-path-btn", title: `Copy path ${jsonPath}`, "aria-label": `Copy path ${jsonPath}`, text: "path", on: { click: () => onCopyPath(jsonPath) } })
  );
}

export function renderJsonTreeViewer({ text, relPath, bridge }) {
  let parsed;
  try {
    parsed = parseJsonOrJsonl(text, relPath);
  } catch (err) {
    return h(
      "div",
      null,
      h("div", { className: "agent-art-warn-banner", role: "alert", text: `Invalid JSON: ${err.message}. Showing raw text.` }),
      h("pre", { className: "agent-code-view mono", text })
    );
  }

  const treeHost = h("div", { className: "agent-tree-list mono" });
  const searchInput = h("input", { type: "search", className: "input select-sm agent-code-find", placeholder: "Filter keys or values", "aria-label": "Filter JSON keys or values" });
  const copyPath = async (p) => {
    try {
      await navigator.clipboard.writeText(p);
      bridge?.showToast?.(`Copied ${p}`, false);
    } catch (_) {
      bridge?.showToast?.(p, false);
    }
  };

  const paint = () => {
    const q = searchInput.value.trim().toLowerCase();
    const rootNode = buildJsonNode(parsed, null, "$", 0, copyPath, q);
    treeHost.replaceChildren(rootNode || h("div", { className: "agent-art-state", text: `No JSON entries match "${searchInput.value.trim()}".` }));
  };
  searchInput.addEventListener("input", paint);
  paint();

  const bar = h(
    "div",
    { className: "agent-tree-bar" },
    searchInput,
    h("button", { type: "button", className: "btn btn-sm", text: "Expand all", on: { click: () => { for (const d of treeHost.querySelectorAll("details")) d.open = true; } } }),
    h("button", { type: "button", className: "btn btn-sm", text: "Collapse all", on: { click: () => { for (const d of treeHost.querySelectorAll("details")) d.open = false; } } })
  );
  return h("div", null, bar, treeHost);
}

export function formatPrettyJson(text, relPath) {
  try {
    return JSON.stringify(parseJsonOrJsonl(text, relPath), null, 2);
  } catch (_) {
    return text;
  }
}
