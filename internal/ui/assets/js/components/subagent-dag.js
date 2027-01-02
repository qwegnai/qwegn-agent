/**
 * Offline Light-DOM SVG DAG renderer for subagent and automation execution graphs.
 * Uses only createElementNS with the W3C SVG namespace; zero raw HTML strings.
 */

import { h } from "../dom.js";

const SVG_NS = "http://www.w3.org/2000/svg";
const NODE_W = 172;
const NODE_H = 56;
const COL_GAP = 54;
const ROW_GAP = 24;
const PAD_X = 24;
const PAD_Y = 26;

const STATUS_GLYPHS = {
  queued: "○",
  running: "◐",
  succeeded: "✓",
  failed: "✕",
  cancelled: "■",
  blocked: "⊘",
};

const ROLE_TEXT = {
  code: "Shell Step",
  coder: "Coder",
  verifier: "Verifier",
  challenger: "Challenger",
  research: "Research",
};

const FAILURE_SHORT = {
  blocked_env: "Env error",
  blocked_policy: "Policy blocked",
  failed_verification: "Checks failed",
  budget_exhausted: "Budget limit",
};

let dagInstanceSeq = 0;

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

/**
 * Converts persisted automations.graph_spec_json into synthetic { runs, edges }
 * suitable for read-only renderSubagentDag previews.
 * @param {string} rawSpecJson
 * @returns {{ runs: Array<Record<string, any>>, edges: Array<Record<string, any>>, specs: Array<Record<string, any>> }}
 */
export function graphSpecToDagData(rawSpecJson) {
  const trimmed = String(rawSpecJson || "").trim();
  if (!trimmed || trimmed === "null") return { runs: [], edges: [], specs: [] };
  let parsed;
  try {
    parsed = JSON.parse(trimmed);
  } catch (_) {
    return { runs: [], edges: [], specs: [] };
  }
  if (!Array.isArray(parsed) || parsed.length === 0) return { runs: [], edges: [], specs: [] };
  const runs = parsed.map((s, idx) => {
    const key = String(s?.node_key || `node-${idx + 1}`);
    return {
      id: `spec:${key}`,
      node_key: key,
      role: s?.role || "research",
      goal: s?.goal || "",
      command: s?.command || "",
      read_only: s?.read_only,
      status: "queued",
      attempt: 1,
      max_attempts: Number(s?.max_attempts || 1),
      has_worktree: s?.workspace_mode === "worktree",
      workspace_mode: s?.workspace_mode || "inherit",
    };
  });
  const idByKey = new Map(runs.map((r) => [r.node_key, r.id]));
  const edges = [];
  for (const s of parsed) {
    const toId = idByKey.get(String(s?.node_key || ""));
    if (!toId) continue;
    for (const dep of Array.isArray(s?.depends_on) ? s.depends_on : []) {
      const fromId = idByKey.get(String(dep));
      if (fromId) edges.push({ id: `dep:${dep}->${toId}`, from_run_id: fromId, to_run_id: toId, edge_kind: "depends_on" });
    }
    const rt = s?.on_fail?.retry_target;
    if (rt && idByKey.has(String(rt))) {
      edges.push({ id: `fail:${toId}->${rt}`, from_run_id: toId, to_run_id: idByKey.get(String(rt)), edge_kind: "on_fail" });
    }
  }
  return { runs, edges, specs: parsed };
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

  const onFailCount = edges.filter((e) => e.edge_kind === "on_fail").length;
  const baseBottomY = PAD_Y + maxRows * NODE_H + Math.max(0, maxRows - 1) * ROW_GAP;
  const bottomPad = onFailCount > 0 ? PAD_Y + 18 + onFailCount * 14 : PAD_Y;
  const width = PAD_X * 2 + (maxCol + 1) * NODE_W + maxCol * COL_GAP;
  const height = baseBottomY + bottomPad;
  return { posById, width, height, baseBottomY };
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

function buildEdgePath(edge, posById, baseBottomY, onFailIndex, markerPrefix) {
  const from = posById.get(edge.from_run_id);
  const to = posById.get(edge.to_run_id);
  if (!from || !to) return null;

  if (edge.edge_kind === "on_fail") {
    const sx = from.x + NODE_W / 2 + (sxOffset(from, to));
    const sy = from.y + NODE_H;
    const tx = to.x + NODE_W / 2;
    const ty = to.y + NODE_H;
    const laneY = baseBottomY + 16 + onFailIndex * 14;
    return svgEl("path", {
      class: "agent-subagent-dag-edge is-on-fail",
      d: `M ${sx} ${sy} C ${sx} ${laneY}, ${tx} ${laneY}, ${tx} ${ty + 2}`,
      "marker-end": `url(#${markerPrefix}-onfail)`,
    });
  }

  const sx = from.x + NODE_W;
  const sy = from.y + NODE_H / 2;
  const tx = to.x;
  const ty = to.y + NODE_H / 2;
  if (to.col - from.col > 1 && from.row === to.row) {
    const gutterY = Math.min(sy, ty) - (NODE_H / 2 + ROW_GAP / 2);
    return svgEl("path", {
      class: "agent-subagent-dag-edge",
      d: `M ${sx} ${sy} C ${sx + 28} ${gutterY}, ${tx - 28} ${gutterY}, ${tx - 2} ${ty}`,
      "marker-end": `url(#${markerPrefix}-dep)`,
    });
  }
  const midX = (sx + tx) / 2;
  return svgEl("path", {
    class: "agent-subagent-dag-edge",
    d: `M ${sx} ${sy} C ${midX} ${sy}, ${midX} ${ty}, ${tx - 2} ${ty}`,
    "marker-end": `url(#${markerPrefix}-dep)`,
  });
}

function sxOffset(from, to) {
  return from.x === to.x ? 18 : 0;
}

function buildNodeGroup(pos, opts, clipId) {
  const r = pos.run;
  const st = r.status || "queued";
  const role = r.role || "research";
  const roleText = ROLE_TEXT[role] || role;
  const fullKey = String(r.node_key || r.id || "");
  const keyLabel = truncateLabel(fullKey, 16);
  const parts = [roleText];
  if ((r.max_attempts || 1) > 1) parts.push(`${r.attempt || 1}/${r.max_attempts}`);
  if (r.has_worktree) parts.push("wt");
  if (r.failure_class && FAILURE_SHORT[r.failure_class]) parts.push(FAILURE_SHORT[r.failure_class]);
  const metaText = truncateLabel(parts.join(" · "), 26);

  const selected = Boolean(opts.selectedRunId && opts.selectedRunId === r.id);
  const interactive = typeof opts.onSelectRun === "function";
  const ariaParts = [`${fullKey}`, roleText, st];
  if ((r.max_attempts || 1) > 1) ariaParts.push(`attempt ${r.attempt || 1} of ${r.max_attempts}`);
  if (r.has_worktree) ariaParts.push("isolated worktree");
  if (r.failure_class && FAILURE_SHORT[r.failure_class]) ariaParts.push(FAILURE_SHORT[r.failure_class]);

  const gAttrs = {
    class: `agent-subagent-dag-node is-${st}${selected ? " is-selected" : ""}`,
    transform: `translate(${pos.x}, ${pos.y})`,
    "aria-label": ariaParts.join(", "),
  };
  if (interactive) {
    gAttrs.tabindex = "0";
    gAttrs.role = "button";
    if (selected) gAttrs["aria-current"] = "true";
  }

  const g = svgEl("g", gAttrs);
  const titleNode = svgEl("title");
  titleNode.textContent = r.goal ? `${ariaParts.join(" · ")} — ${r.goal}` : ariaParts.join(" · ");
  g.appendChild(titleNode);
  g.appendChild(svgEl("rect", { width: NODE_W, height: NODE_H, rx: 6, ry: 6 }));

  const textGroup = svgEl("g", { "clip-path": `url(#${clipId})`, "aria-hidden": "true" });
  const glyphEl = svgEl("text", { x: 11, y: 23, class: `agent-subagent-dag-glyph is-${st}` });
  glyphEl.textContent = STATUS_GLYPHS[st] || "○";
  textGroup.appendChild(glyphEl);

  const keyEl = svgEl("text", { x: 26, y: 23, class: "agent-subagent-dag-key" });
  keyEl.textContent = keyLabel;
  textGroup.appendChild(keyEl);

  const metaEl = svgEl("text", { x: 11, y: 42, class: "agent-subagent-dag-meta" });
  metaEl.textContent = metaText;
  textGroup.appendChild(metaEl);
  g.appendChild(textGroup);

  if (interactive) {
    g.addEventListener("click", () => opts.onSelectRun(r));
    g.addEventListener("keydown", (ev) => {
      if (ev.key === "Enter" || ev.key === " ") {
        ev.preventDefault();
        opts.onSelectRun(r);
      }
    });
  }
  return g;
}

/**
 * Renders an offline Light-DOM SVG DAG view of subagent runs and edges.
 * @param {Array<Record<string, any>>} runs
 * @param {Array<Record<string, any>>} edges
 * @param {{ onSelectRun?: (run: Record<string, any>) => void, selectedRunId?: string, markerPrefix?: string, readOnly?: boolean }} [opts]
 * @returns {HTMLElement}
 */
export function renderSubagentDag(runs, edges, opts = {}) {
  const prefix = opts.markerPrefix || `qwg-dag-${++dagInstanceSeq}`;
  const clipId = `${prefix}-clip`;
  const { posById, width, height, baseBottomY } = computeLayout(runs, edges);
  const svg = svgEl("svg", {
    class: "agent-subagent-dag-svg",
    viewBox: `0 0 ${width} ${height}`,
    width,
    height,
    role: "group",
    "aria-label": "Execution dependency graph",
  });

  const defs = svgEl("defs");
  defs.appendChild(buildMarker(`${prefix}-dep`, "var(--agent-ink-muted, #8b94a5)"));
  defs.appendChild(buildMarker(`${prefix}-onfail`, "var(--agent-warn-ink, #fbbf24)"));
  const clipPath = svgEl("clipPath", { id: clipId });
  clipPath.appendChild(svgEl("rect", { x: 0, y: 0, width: NODE_W - 8, height: NODE_H }));
  defs.appendChild(clipPath);
  svg.appendChild(defs);

  const edgeLayer = svgEl("g", { class: "agent-subagent-dag-edges", "aria-hidden": "true" });
  let onFailIndex = 0;
  for (const e of edges) {
    const path = buildEdgePath(e, posById, baseBottomY, e.edge_kind === "on_fail" ? onFailIndex++ : 0, prefix);
    if (path) edgeLayer.appendChild(path);
  }
  svg.appendChild(edgeLayer);

  const nodeLayer = svgEl("g", { class: "agent-subagent-dag-nodes" });
  for (const pos of posById.values()) {
    nodeLayer.appendChild(buildNodeGroup(pos, opts, clipId));
  }
  svg.appendChild(nodeLayer);

  const legend = h(
    "div",
    { className: "agent-subagent-dag-legend" },
    h("span", { className: "agent-subagent-dag-legend-item" }, h("span", { className: "agent-subagent-legend-line", "aria-hidden": "true" }), "Runs after"),
    edges.some((e) => e.edge_kind === "on_fail")
      ? h("span", { className: "agent-subagent-dag-legend-item" }, h("span", { className: "agent-subagent-legend-line is-on-fail", "aria-hidden": "true" }), "Retry on failure")
      : null,
    opts.onSelectRun ? h("span", { className: "agent-subagent-dag-legend-hint", text: "Click node to inspect" }) : null
  );

  return h("div", { className: "agent-subagent-dag-container" }, h("div", { className: "agent-subagent-dag-wrap" }, svg), legend);
}
