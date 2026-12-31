/**
 * AST-safe Markdown preprocessor and DOM rewriter converting @artifacts/ and @scratch/
 * links, inline code tokens, and known artifact filenames into interactive buttons.
 */

const VIRTUAL_REF_RE = /^@(artifacts|scratch)\/(.+)$/;
const HASH_PREFIX = "#qwg-artifact=";
const MD_ARTIFACT_LINK_RE = /\[([^\]]+)\]\((@(?:artifacts|scratch)\/[^()\s]+)\)/g;
const INLINE_REF_RE = /@(artifacts|scratch)\/[A-Za-z0-9._/@-]+/g;
const FENCE_RE = /^\s*(`{3,}|~{3,})/;
const TRAILING_PUNCT_RE = /[.,;:!?)\]}"']+$/;
const FILENAME_CHAR_RE = /[A-Za-z0-9_./@-]/;

function isSafeRel(rel) {
  return Boolean(rel && !rel.includes("\0") && !rel.includes("\\") && !rel.split("/").includes(".."));
}

export function normalizeArtifactRef(rawHref) {
  if (typeof rawHref !== "string") return "";
  let candidate = rawHref.trim();
  if (candidate.startsWith(HASH_PREFIX)) {
    candidate = candidate.slice(HASH_PREFIX.length);
  }
  let decoded = candidate;
  try {
    decoded = decodeURIComponent(candidate);
  } catch (_) {
    return "";
  }
  const match = VIRTUAL_REF_RE.exec(decoded);
  if (!match || !isSafeRel(match[2])) return "";
  return `@${match[1]}/${match[2]}`;
}

function rewriteInlineSegmentLinks(segment) {
  return segment.replace(MD_ARTIFACT_LINK_RE, (full, label, rawRef) => {
    const ref = normalizeArtifactRef(rawRef);
    if (!ref) return full;
    return `[${label}](${HASH_PREFIX}${encodeURIComponent(ref)})`;
  });
}

function preprocessLineOutsideInlineCode(line) {
  if (!line.includes("@artifacts/") && !line.includes("@scratch/")) return line;
  let out = "";
  let i = 0;
  while (i < line.length) {
    if (line[i] === "`") {
      let run = 1;
      while (i + run < line.length && line[i + run] === "`") run += 1;
      const ticks = line.slice(i, i + run);
      const closeIdx = line.indexOf(ticks, i + run);
      if (closeIdx === -1) {
        out += line.slice(i);
        break;
      }
      out += line.slice(i, closeIdx + run);
      i = closeIdx + run;
      continue;
    }
    const nextTick = line.indexOf("`", i);
    if (nextTick === -1) {
      out += rewriteInlineSegmentLinks(line.slice(i));
      break;
    }
    out += rewriteInlineSegmentLinks(line.slice(i, nextTick));
    i = nextTick;
  }
  return out;
}

export function preprocessArtifactMarkdownLinks(markdownText) {
  const src = String(markdownText ?? "");
  if (!src.includes("@artifacts/") && !src.includes("@scratch/")) return src;
  const lines = src.split("\n");
  let activeFence = "";
  for (let i = 0; i < lines.length; i += 1) {
    const line = lines[i];
    const fenceMatch = FENCE_RE.exec(line);
    if (fenceMatch) {
      const marker = fenceMatch[1];
      if (!activeFence) activeFence = marker[0];
      else if (marker[0] === activeFence && line.trim().length === marker.length) activeFence = "";
      continue;
    }
    if (activeFence) continue;
    lines[i] = preprocessLineOutsideInlineCode(line);
  }
  return lines.join("\n");
}

export function buildKnownArtifactRefMap(state) {
  const map = new Map();
  const baseCounts = new Map();
  const entries = [];
  for (const a of state?.artifactsById?.values?.() || []) {
    if (a?.rel_path) entries.push([a.rel_path, `@artifacts/${a.rel_path}`]);
  }
  for (const s of state?.scratchFiles || []) {
    if (s?.rel_path) entries.push([s.rel_path, `@scratch/${s.rel_path}`]);
  }
  for (const [rel, ref] of entries) {
    map.set(rel, ref);
    const base = rel.split("/").pop() || rel;
    baseCounts.set(base, (baseCounts.get(base) || 0) + 1);
  }
  for (const [rel, ref] of entries) {
    const base = rel.split("/").pop() || rel;
    if (baseCounts.get(base) === 1 && !map.has(base)) {
      map.set(base, ref);
    }
  }
  return map;
}

function makeArtifactButton(ref, text, isCode = false) {
  const btn = document.createElement("button");
  btn.setAttribute("type", "button");
  btn.className = isCode ? "agent-artifact-link is-code mono" : "agent-artifact-link";
  btn.setAttribute("data-artifact-ref", ref);
  btn.setAttribute("title", `Open ${ref} in Artifacts panel`);
  if (text !== undefined) btn.textContent = text;
  return btn;
}

function escapeRegExp(s) {
  return s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
}

function buildTextMatchRegex(knownRefMap) {
  const parts = [];
  if (knownRefMap && knownRefMap.size > 0) {
    const keys = Array.from(knownRefMap.keys()).sort((a, b) => b.length - a.length);
    for (const k of keys) parts.push(escapeRegExp(k));
  }
  parts.push(INLINE_REF_RE.source);
  return new RegExp(parts.join("|"), "g");
}

function resolveTextMatch(raw, knownRefMap) {
  if (raw.startsWith("@artifacts/") || raw.startsWith("@scratch/")) {
    const trimmed = raw.replace(TRAILING_PUNCT_RE, "");
    const ref = normalizeArtifactRef(trimmed);
    return ref ? { ref, label: trimmed, trailing: raw.slice(trimmed.length) } : null;
  }
  const ref = knownRefMap?.get(raw);
  return ref ? { ref, label: raw, trailing: "" } : null;
}

function isBoundaryChar(ch) {
  return !ch || !FILENAME_CHAR_RE.test(ch);
}

function linkifyTextNode(node, matchRe, knownRefMap) {
  const text = node.nodeValue || "";
  if (!text) return;
  matchRe.lastIndex = 0;
  let lastIdx = 0;
  let frag = null;
  let m;
  while ((m = matchRe.exec(text)) !== null) {
    const raw = m[0];
    const start = m.index;
    const end = start + raw.length;
    const resolved = resolveTextMatch(raw, knownRefMap);
    if (!resolved) continue;
    const prevCh = start > 0 ? text[start - 1] : "";
    const afterLabelCh = text[start + resolved.label.length] || "";
    if (!isBoundaryChar(prevCh) || (resolved.trailing === "" && !isBoundaryChar(afterLabelCh))) continue;
    if (!frag) frag = document.createDocumentFragment();
    if (start > lastIdx) frag.appendChild(document.createTextNode(text.slice(lastIdx, start)));
    frag.appendChild(makeArtifactButton(resolved.ref, resolved.label, false));
    if (resolved.trailing) frag.appendChild(document.createTextNode(resolved.trailing));
    lastIdx = end;
  }
  if (!frag) return;
  if (lastIdx < text.length) frag.appendChild(document.createTextNode(text.slice(lastIdx)));
  node.replaceWith(frag);
}

export function rewriteArtifactLinksInDom(rootEl, knownRefMap = null) {
  if (!rootEl) return;
  for (const anchor of Array.from(rootEl.querySelectorAll("a[href]"))) {
    if (anchor.closest("pre")) continue;
    const ref = normalizeArtifactRef(anchor.getAttribute("href") || "");
    if (!ref) continue;
    const btn = makeArtifactButton(ref, undefined, false);
    while (anchor.firstChild) btn.appendChild(anchor.firstChild);
    if (!btn.textContent?.trim()) btn.textContent = ref;
    anchor.replaceWith(btn);
  }
  for (const codeEl of Array.from(rootEl.querySelectorAll("code"))) {
    if (codeEl.closest("pre, button, a")) continue;
    const raw = (codeEl.textContent || "").trim();
    if (!raw) continue;
    const ref = normalizeArtifactRef(raw) || knownRefMap?.get(raw) || "";
    if (!ref) continue;
    codeEl.replaceWith(makeArtifactButton(ref, raw, true));
  }
  const matchRe = buildTextMatchRegex(knownRefMap);
  const walker = document.createTreeWalker(rootEl, NodeFilter.SHOW_TEXT);
  const textNodes = [];
  let cur;
  while ((cur = walker.nextNode()) !== null) {
    const parent = cur.parentElement;
    if (!parent || parent.closest("pre, code, button, a, svg, script, style")) continue;
    const val = cur.nodeValue || "";
    if (val.includes("@artifacts/") || val.includes("@scratch/") || (knownRefMap && knownRefMap.size > 0)) {
      textNodes.push(cur);
    }
  }
  for (const node of textNodes) {
    linkifyTextNode(node, matchRe, knownRefMap);
  }
}
