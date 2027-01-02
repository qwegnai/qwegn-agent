/**
 * Offline Light-DOM SVG DAG renderer for subagent execution graphs.
 * Uses only createElementNS with the W3C SVG namespace; zero raw HTML strings.
 */

import { h } from "../dom.js";

const SVG_NS = "http://www.w3.org/2000/svg";
const NODE_W = 164;
const NODE_H = 54;
const COL_GAP = 56;
const ROW_GAP = 22;
const PAD_X = 24;
const PAD_Y = 28;

const STATUS_GLYPHS = {
  queued: "○",
  running: "◐",
  succeeded: "✓",
  failed: "✕",
  cancelled: "■",
  blocked: "⊘",
};

function svgEl(tag, attrs = null) {
  const el = document.createElementNS(SVG_NS, tag);
  if (attrs) {
    for (const [key, val] of Object.entries(attrs)) {
      if (val !== undefined && val !== null && val !== false) {
        el.setAttribute(key, String(val));
      }
    }
  }
  return el;
}

function truncateLabel(text, maxLen) {
  const s = String(text || "");
  return s.length > maxLen ? `${s.slice(0, maxLen - 1)}…` : s;
}

function computeLayout(runs, edges) {
  const indexById = new Map();
  const colById = new Map();
  runs.forEach((r, idx) => {
    indexById.set(r.id, idx);
    colById.set(r.id, 0);
  });

  const forwardEdges = edges.filter(
    (e) => e.edge_kind !== "on_fail" && indexById.has(e.from_run_id) && indexById.has(e.to_run_id)
  );
  const maxIter = Math.max(runs.length, 1);
  for (let i = 0; i < maxIter; i++) {
    let changed = false;
    for (const e of forwardEdges) {
      const nextCol = Math.min((colById.get(e.from_run_id) || 0) + 1, maxIter - 1);
      if (nextCol > (colById.get(e.to_run_id) || 0)) {
        colById.set(e.to_run_id, nextCol);
        changed = true;
      }
    }
    if (!changed) break;
  }

  const columns = new Map();
  let maxCol = 0;
  for (const r of runs) {
    const c = colById.get(r.id) || 0;
    if (c > maxCol) maxCol = c;
    if (!columns.has(c)) columns.set(c, []);
    columns.get(c).push(r);
  }

  const posById = new Map();
  let maxRows = 1;
  for (let c = 0; c <= maxCol; c++) {
    const items = (columns.get(c) || []).sort((a, b) => (indexById.get(a.id) || 0) - (indexById.get(b.id) || 0));
    if (items.length > maxRows) maxRows = items.length;
    items.forEach((r, row) => {
      posById.set(r.id, {
        col: c,
        row,
        x: PAD_X + c * (NODE_W + COL_GAP),
        y: PAD_Y + row * (NODE_H + ROW_GAP),
        run: r,
      });
    });
  }

  const hasOnFail = edges.some((e) => e.edge_kind === "on_fail");
  const bottomPad = hasOnFail ? PAD_Y + 28 : PAD_Y;
  const width = PAD_X * 2 + (maxCol + 1) * NODE_W + maxCol * COL_GAP;
  const height = PAD_Y + bottomPad + maxRows * NODE_H + Math.max(0, maxRows - 1) * ROW_GAP;
  return { posById, width, height };
}

function buildMarker(id, color) {
  const marker = svgEl("marker", {
    id,
    viewBox: "0 0 10 10",
    refX: 8.5,
    refY: 5,
    markerWidth: 6,
    markerHeight: 6,
    orient: "auto-start-reverse",
  });
  marker.appendChild(svgEl("path", { d: "M 0 1 L 10 5 L 0 9 z", fill: color }));
  return marker;
}

function buildEdgePath(edge, posById, height, onFailIndex) {
  const from = posById.get(edge.from_run_id);
  const to = posById.get(edge.to_run_id);
  if (!from || !to) return null;

  if (edge.edge_kind === "on_fail") {
    const sx = from.x + NODE_W / 2;
    const sy = from.y + NODE_H;
    const tx = to.x + NODE_W / 2;
    const ty = to.y + NODE_H;
    const arcY = Math.max(sy, ty) + 22 + (onFailIndex % 2) * 14;
    const clampedArcY = Math.min(arcY, height - 8);
    return svgEl("path", {
      class: "agent-subagent-dag-edge is-on-fail",
      d: `M ${sx} ${sy} C ${sx} ${clampedArcY}, ${tx} ${clampedArcY}, ${tx} ${ty + 2}`,
      "marker-end": "url(#qwg-dag-arrow-onfail)",
    });
  }

  const sx = from.x + NODE_W;
  const sy = from.y + NODE_H / 2;
  const tx = to.x;
  const ty = to.y + NODE_H / 2;
  const midX = (sx + tx) / 2;
  return svgEl("path", {
    class: "agent-subagent-dag-edge",
    d: `M ${sx} ${sy} C ${midX} ${sy}, ${midX} ${ty}, ${tx - 2} ${ty}`,
    "marker-end": "url(#qwg-dag-arrow-dep)",
  });
}

function buildNodeGroup(pos, onSelectRun) {
  const r = pos.run;
  const st = r.status || "queued";
  const role = r.role || "research";
  const keyLabel = truncateLabel(r.node_key || String(r.id || "").slice(0, 8), 16);
  const showAttempts = (r.max_attempts || 1) > 1;
  const badgeText = showAttempts ? `${role} · ${r.attempt || 1}/${r.max_attempts}` : role;

  const g = svgEl("g", {
    class: `agent-subagent-dag-node is-${st}`,
    transform: `translate(${pos.x}, ${pos.y})`,
    tabindex: "0",
    role: "button",
    "aria-label": `${keyLabel} (${role}, ${st})`,
  });

  g.appendChild(svgEl("rect", { width: NODE_W, height: NODE_H, rx: 6, ry: 6 }));

  const glyphEl = svgEl("text", { x: 11, y: 23, class: `agent-subagent-dag-glyph is-${st}` });
  glyphEl.textContent = STATUS_GLYPHS[st] || "○";
  g.appendChild(glyphEl);

  const keyEl = svgEl("text", { x: 26, y: 23, class: "agent-subagent-dag-key" });
  keyEl.textContent = keyLabel;
  g.appendChild(keyEl);

  const metaEl = svgEl("text", { x: 11, y: 41, class: "agent-subagent-dag-meta" });
  metaEl.textContent = truncateLabel(badgeText, 24);
  g.appendChild(metaEl);

  if (typeof onSelectRun === "function") {
    g.addEventListener("click", () => onSelectRun(r));
    g.addEventListener("keydown", (ev) => {
      if (ev.key === "Enter" || ev.key === " ") {
        ev.preventDefault();
        onSelectRun(r);
      }
    });
  }
  return g;
}

/**
 * Renders an offline Light-DOM SVG DAG view of subagent runs and edges.
 * @param {Array<Record<string, any>>} runs
 * @param {Array<Record<string, any>>} edges
 * @param {{ onSelectRun?: (run: Record<string, any>) => void }} [opts]
 * @returns {HTMLElement}
 */
export function renderSubagentDag(runs, edges, opts = {}) {
  const { posById, width, height } = computeLayout(runs, edges);
  const svg = svgEl("svg", {
    class: "agent-subagent-dag-svg",
    viewBox: `0 0 ${width} ${height}`,
    width,
    height,
    role: "img",
    "aria-label": "Subagent execution dependency graph",
  });

  const defs = svgEl("defs");
  defs.appendChild(buildMarker("qwg-dag-arrow-dep", "var(--agent-ink-muted, #8b94a5)"));
  defs.appendChild(buildMarker("qwg-dag-arrow-onfail", "var(--agent-warn-ink, #fbbf24)"));
  svg.appendChild(defs);

  const edgeLayer = svgEl("g", { class: "agent-subagent-dag-edges" });
  let onFailIndex = 0;
  for (const e of edges) {
    const path = buildEdgePath(e, posById, height, e.edge_kind === "on_fail" ? onFailIndex++ : 0);
    if (path) edgeLayer.appendChild(path);
  }
  svg.appendChild(edgeLayer);

  const nodeLayer = svgEl("g", { class: "agent-subagent-dag-nodes" });
  for (const pos of posById.values()) {
    nodeLayer.appendChild(buildNodeGroup(pos, opts.onSelectRun));
  }
  svg.appendChild(nodeLayer);

  return h("div", { className: "agent-subagent-dag-wrap" }, svg);
}
