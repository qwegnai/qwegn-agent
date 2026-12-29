/**
 * Lightweight Light-DOM helpers and deterministic formatters for Qwegn Agent UI.
 * All dynamic text renders via textContent or value; zero raw HTML string interpolation.
 */

const SHA256_RE = /^[0-9a-f]{64}$/;

/**
 * Creates a DOM element with safe attributes, properties, event listeners, and children.
 * @param {string} tag
 * @param {Record<string, unknown> | null} [attrs]
 * @param {...(Node | string | number | boolean | null | undefined)} children
 * @returns {HTMLElement}
 */
export function h(tag, attrs = null, ...children) {
  const el = document.createElement(tag);
  if (attrs) {
    for (const [key, val] of Object.entries(attrs)) {
      if (val === undefined || val === null || val === false) continue;
      if (key === "className") {
        el.className = String(val);
      } else if (key === "text") {
        el.textContent = String(val);
      } else if (key === "value") {
        el.value = String(val);
      } else if (key === "dataset" && typeof val === "object") {
        for (const [dKey, dVal] of Object.entries(val)) {
          if (dVal !== undefined && dVal !== null) {
            el.dataset[dKey] = String(dVal);
          }
        }
      } else if (key === "on" && typeof val === "object") {
        for (const [evt, handler] of Object.entries(val)) {
          if (typeof handler === "function") {
            el.addEventListener(evt, handler);
          }
        }
      } else if (val === true) {
        el.setAttribute(key, "");
      } else {
        el.setAttribute(key, String(val));
      }
    }
  }
  appendChildren(el, children);
  return el;
}

/**
 * Appends nested children safely, converting strings/numbers into Text nodes.
 * @param {Node} parent
 * @param {Array<unknown>} items
 */
function appendChildren(parent, items) {
  for (const item of items) {
    if (item === null || item === undefined || item === false) continue;
    if (Array.isArray(item)) {
      appendChildren(parent, item);
    } else if (item instanceof Node) {
      parent.appendChild(item);
    } else {
      parent.appendChild(document.createTextNode(String(item)));
    }
  }
}

/**
 * Replaces all children of a container safely.
 * @param {Element} parent
 * @param {...(Node | string | number | boolean | null | undefined)} children
 */
export function replaceContent(parent, ...children) {
  const frag = document.createDocumentFragment();
  appendChildren(frag, children);
  parent.replaceChildren(frag);
}

/**
 * Validates a 64-character lowercase SHA-256 hex digest.
 * @param {unknown} value
 * @returns {boolean}
 */
export function isValidSha256(value) {
  return typeof value === "string" && SHA256_RE.test(value);
}

/**
 * Truncates a SHA-256 hash to 12 hex characters for compact display.
 * @param {string | null | undefined} sha
 * @returns {string}
 */
export function shortSha(sha) {
  if (!sha || typeof sha !== "string") return "<deleted>";
  return sha.length > 12 ? `${sha.slice(0, 12)}…` : sha;
}

/**
 * Formats byte counts cleanly for tool outputs, attachments, and diffs.
 * @param {number} bytes
 * @returns {string}
 */
export function formatBytes(bytes) {
  const n = Number(bytes);
  if (!Number.isFinite(n) || n < 0) return "0 B";
  if (n < 1024) return `${Math.round(n)} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(n >= 10 * 1024 ? 0 : 1)} KiB`;
  return `${(n / (1024 * 1024)).toFixed(1)} MiB`;
}

/**
 * Formats token counts, delegating to host bridge formatter when provided.
 * @param {number} count
 * @param {{ formatTokenCount?: (n: number) => string } | null} [bridge]
 * @returns {string}
 */
export function formatTokens(count, bridge = null) {
  const n = Number(count);
  if (!Number.isFinite(n) || n < 0) return "0";
  if (bridge && typeof bridge.formatTokenCount === "function") {
    return bridge.formatTokenCount(n);
  }
  return Math.round(n).toLocaleString();
}

/**
 * Formats a non-negative duration in milliseconds cleanly.
 * @param {number} ms
 * @returns {string}
 */
export function formatDurationMs(ms) {
  if (!Number.isFinite(ms) || ms < 0) return "";
  if (ms < 1000) return `${Math.round(ms)} ms`;
  if (ms < 60_000) return `${(ms / 1000).toFixed(1)} s`;
  const totalSec = Math.round(ms / 1000);
  const mins = Math.floor(totalSec / 60);
  const secs = totalSec % 60;
  if (mins >= 60) return `${Math.floor(mins / 60)}h ${mins % 60}m ${secs}s`;
  return `${mins}m ${secs}s`;
}

/**
 * Formats elapsed duration between two ISO timestamps.
 * @param {string | null | undefined} startIso
 * @param {string | null | undefined} endIso
 * @returns {string}
 */
export function formatDuration(startIso, endIso) {
  if (!startIso || !endIso) return "";
  return formatDurationMs(Date.parse(endIso) - Date.parse(startIso));
}

/**
 * Formats a compact relative or clock time string from RFC 3339 timestamps.
 * @param {string | null | undefined} iso
 * @returns {string}
 */
export function formatRelativeTime(iso) {
  if (!iso) return "";
  const ts = Date.parse(iso);
  if (!Number.isFinite(ts)) return "";
  const diffSec = Math.max(0, Math.round((Date.now() - ts) / 1000));
  if (diffSec < 60) return "just now";
  if (diffSec < 3600) return `${Math.floor(diffSec / 60)}m ago`;
  if (diffSec < 86400) return `${Math.floor(diffSec / 3600)}h ago`;
  const d = new Date(ts);
  return `${d.getMonth() + 1}/${d.getDate()}`;
}

/**
 * Formats a compact age label ("now", "5m", "3h", "2d", "12/4") for dense sidebar rows.
 * @param {string | null | undefined} iso
 * @returns {string}
 */
export function formatCompactAge(iso) {
  if (!iso) return "";
  const ts = Date.parse(iso);
  if (!Number.isFinite(ts)) return "";
  const diffSec = Math.max(0, Math.round((Date.now() - ts) / 1000));
  if (diffSec < 60) return "now";
  if (diffSec < 3600) return `${Math.floor(diffSec / 60)}m`;
  if (diffSec < 86400) return `${Math.floor(diffSec / 3600)}h`;
  if (diffSec < 86400 * 30) return `${Math.floor(diffSec / 86400)}d`;
  const d = new Date(ts);
  return `${d.getMonth() + 1}/${d.getDate()}`;
}

/**
 * Builds a same-origin URL targeting a specific session via ?session=<id>.
 * Preserves pathname and hash (e.g. /ui/?session=<id>#agent inside Qwegn.app).
 * @param {string} sessionId
 * @returns {string}
 */
export function buildSessionTabUrl(sessionId) {
  const sid = String(sessionId || "").trim();
  try {
    const url = new URL(window.location.href);
    if (sid) url.searchParams.set("session", sid);
    else url.searchParams.delete("session");
    return url.toString();
  } catch (_) {
    return sid ? `?session=${encodeURIComponent(sid)}` : "?";
  }
}

/** Reads the requested ?session=<id> deep-link parameter from window.location. */
export function readRequestedSessionId() {
  try {
    return new URLSearchParams(window.location.search).get("session")?.trim() || "";
  } catch (_) {
    return "";
  }
}

/** Mirrors the active session ID into ?session=<id> without adding history entries. */
export function syncSessionUrlParam(sessionId) {
  try {
    const next = buildSessionTabUrl(sessionId);
    if (next && next !== window.location.href) {
      window.history.replaceState(null, "", next);
    }
  } catch (_) { /* Ignore history restrictions in sandboxed origins. */ }
}

/**
 * Formats remaining countdown seconds as MM:SS.
 * @param {number} totalSeconds
 * @returns {string}
 */
export function formatCountdown(totalSeconds) {
  const sec = Math.max(0, Math.ceil(totalSeconds));
  const mm = String(Math.floor(sec / 60)).padStart(2, "0");
  const ss = String(sec % 60).padStart(2, "0");
  return `${mm}:${ss}`;
}

/**
 * Caps inline tool preview text to <= 8,192 UTF-8 bytes (4 KiB head + marker + 3.5 KiB tail).
 * @param {string} text
 * @returns {{ text: string, truncated: boolean }}
 */
export function capPreviewText(text) {
  if (typeof text !== "string" || text.length === 0) {
    return { text: "", truncated: false };
  }
  const encoder = new TextEncoder();
  const bytes = encoder.encode(text);
  if (bytes.byteLength <= 8192) {
    return { text, truncated: false };
  }
  const decoder = new TextDecoder("utf-8", { fatal: false });
  const head = decoder.decode(bytes.subarray(0, 4096));
  const tail = decoder.decode(bytes.subarray(bytes.byteLength - 3584));
  const omitted = bytes.byteLength - 7680;
  return {
    text: `${head}\n… [${formatBytes(omitted)} omitted: open View Full Output] …\n${tail}`,
    truncated: true,
  };
}

/**
 * Generates an ASCII request or idempotency identifier matching ^[A-Za-z0-9._:-]{1,48}$.
 * @param {string} prefix
 * @returns {string}
 */
export function makeClientId(prefix) {
  if (typeof crypto !== "undefined" && typeof crypto.randomUUID === "function") {
    return `${prefix}_${crypto.randomUUID()}`.slice(0, 48);
  }
  const rand = Math.random().toString(36).slice(2, 12);
  return `${prefix}_${Date.now().toString(36)}_${rand}`.slice(0, 48);
}

const SVG_NS = "http://www.w3.org/2000/svg";

/**
 * Builds a small CSP-safe monochrome 14x14 SVG icon.
 * @param {"copy" | "check" | "undo" | "globe" | "paperclip" | "slash" | "at" | "autopilot" | "plan" | "folder" | "folder-open" | "chat" | "arrow-up" | "trash" | "external-link" | "archive" | "unarchive" | "panel-left-close" | "panel-left-open" | "panel-right-close" | "panel-right-open" | "refresh" | "close" | "plus" | "folder-plus" | "chevron-left" | "chevron-right" | "lock" | "shield" | "alert" | "edit"} name
 * @returns {SVGSVGElement}
 */
export function iconSvg(name) {
  const svg = document.createElementNS(SVG_NS, "svg");
  for (const [k, v] of Object.entries({
    viewBox: "0 0 24 24", width: "14", height: "14", fill: "none",
    stroke: "currentColor", "stroke-width": "1.8",
    "stroke-linecap": "round", "stroke-linejoin": "round", "aria-hidden": "true",
  })) svg.setAttribute(k, v);
  const add = (tag, attrs) => {
    const node = document.createElementNS(SVG_NS, tag);
    for (const [k, v] of Object.entries(attrs)) node.setAttribute(k, v);
    svg.appendChild(node);
  };
  if (name === "check") {
    add("path", { d: "M20 6 9 17l-5-5" });
  } else if (name === "undo") {
    add("path", { d: "M3 7v6h6" });
    add("path", { d: "M21 17a9 9 0 0 0-9-9 9 9 0 0 0-6 2.3L3 13" });
  } else if (name === "globe") {
    add("circle", { cx: "12", cy: "12", r: "9" });
    add("ellipse", { cx: "12", cy: "12", rx: "4", ry: "9" });
    add("path", { d: "M3 12h18" });
  } else if (name === "paperclip") {
    add("path", { d: "m21.44 11.05-9.19 9.19a6 6 0 0 1-8.49-8.49l8.57-8.57A4 4 0 1 1 18 8.84l-8.59 8.57a2 2 0 0 1-2.83-2.83l8.49-8.48" });
  } else if (name === "slash") {
    add("path", { d: "M15 4 9 20" });
  } else if (name === "at") {
    add("circle", { cx: "12", cy: "12", r: "4" });
    add("path", { d: "M16 8v5a3 3 0 0 0 6 0v-1a10 10 0 1 0-4 8" });
  } else if (name === "autopilot") {
    add("path", { d: "M17 2l4 4-4 4" });
    add("path", { d: "M3 11v-1a4 4 0 0 1 4-4h14" });
    add("path", { d: "M7 22l-4-4 4-4" });
    add("path", { d: "M21 13v1a4 4 0 0 1-4 4H3" });
  } else if (name === "lock") {
    add("rect", { x: "4", y: "11", width: "16", height: "10", rx: "2" });
    add("path", { d: "M8 11V7a4 4 0 0 1 8 0v4" });
  } else if (name === "shield") {
    add("path", { d: "M12 22s8-4 8-10V5l-8-3-8 3v7c0 6 8 10 8 10z" });
  } else if (name === "alert") {
    add("path", { d: "m21.73 18-8-14a2 2 0 0 0-3.48 0l-8 14A2 2 0 0 0 4 21h16a2 2 0 0 0 1.73-3Z" });
    add("path", { d: "M12 9v4M12 17h.01" });
  } else if (name === "edit") {
    add("path", { d: "M12 20h9" });
    add("path", { d: "M16.5 3.5a2.1 2.1 0 0 1 3 3L7 19l-4 1 1-4Z" });
  } else if (name === "plan") {
    add("path", { d: "M9 6h11M9 12h11M9 18h11M4 6h.01M4 12h.01M4 18h.01" });
  } else if (name === "folder") {
    add("path", { d: "M20 20a2 2 0 0 0 2-2V8a2 2 0 0 0-2-2h-7.9a2 2 0 0 1-1.69-.9L9.6 3.9A2 2 0 0 0 7.93 3H4a2 2 0 0 0-2 2v13a2 2 0 0 0 2 2Z" });
  } else if (name === "folder-open") {
    add("path", { d: "m6 14 1.5-2.9A2 2 0 0 1 9.24 10H20a2 2 0 0 1 1.94 2.5l-1.54 6a2 2 0 0 1-1.95 1.5H4a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h3.9a2 2 0 0 1 1.69.9l.81 1.2a2 2 0 0 0 1.67.9H18a2 2 0 0 1 2 2v2" });
  } else if (name === "chat") {
    add("path", { d: "M21 15a2 2 0 0 1-2 2H7l-4 4V5a2 2 0 0 1 2-2h14a2 2 0 0 1 2 2z" });
  } else if (name === "arrow-up") {
    add("path", { d: "M12 19V5" });
    add("path", { d: "m5 12 7-7 7 7" });
  } else if (name === "trash") {
    add("path", { d: "M3 6h18" });
    add("path", { d: "M8 6V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2" });
    add("path", { d: "M19 6l-1 14a2 2 0 0 1-2 2H8a2 2 0 0 1-2-2L5 6" });
    add("path", { d: "M10 11v6" });
    add("path", { d: "M14 11v6" });
  } else if (name === "external-link") {
    add("path", { d: "M15 3h6v6" });
    add("path", { d: "M10 14 21 3" });
    add("path", { d: "M18 13v6a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V8a2 2 0 0 1 2-2h6" });
  } else if (name === "archive") {
    add("path", { d: "M3 3h18v5H3z" });
    add("path", { d: "M5 8v11a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2V8" });
    add("path", { d: "M12 11v6" });
    add("path", { d: "m9 14 3 3 3-3" });
  } else if (name === "unarchive") {
    add("path", { d: "M3 3h18v5H3z" });
    add("path", { d: "M5 8v11a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2V8" });
    add("path", { d: "M12 17v-6" });
    add("path", { d: "m9 14 3-3 3 3" });
  } else if (name === "panel-left-close") {
    add("rect", { x: "3", y: "3", width: "18", height: "18", rx: "2", ry: "2" });
    add("path", { d: "M9 3v18" });
    add("path", { d: "m14 9-3 3 3 3" });
  } else if (name === "panel-left-open") {
    add("rect", { x: "3", y: "3", width: "18", height: "18", rx: "2", ry: "2" });
    add("path", { d: "M9 3v18" });
    add("path", { d: "m14 9 3 3-3 3" });
  } else if (name === "panel-right-open") {
    add("rect", { x: "3", y: "3", width: "18", height: "18", rx: "2", ry: "2" });
    add("path", { d: "M15 3v18" });
    add("path", { d: "m10 9-3 3 3 3" });
  } else if (name === "panel-right-close") {
    add("rect", { x: "3", y: "3", width: "18", height: "18", rx: "2", ry: "2" });
    add("path", { d: "M15 3v18" });
    add("path", { d: "m10 9 3 3-3 3" });
  } else if (name === "refresh") {
    add("path", { d: "M21 12a9 9 0 1 1-2.64-6.36" });
    add("path", { d: "M21 3v6h-6" });
  } else if (name === "close") {
    add("path", { d: "M18 6 6 18" });
    add("path", { d: "m6 6 12 12" });
  } else if (name === "plus") {
    add("path", { d: "M12 5v14" });
    add("path", { d: "M5 12h14" });
  } else if (name === "folder-plus") {
    add("path", { d: "M20 20a2 2 0 0 0 2-2V8a2 2 0 0 0-2-2h-7.9a2 2 0 0 1-1.69-.9L9.6 3.9A2 2 0 0 0 7.93 3H4a2 2 0 0 0-2 2v13a2 2 0 0 0 2 2Z" });
    add("path", { d: "M12 10v6" });
    add("path", { d: "M9 13h6" });
  } else if (name === "chevron-left") {
    add("path", { d: "m15 18-6-6 6-6" });
  } else if (name === "chevron-right") {
    add("path", { d: "m9 18 6-6-6-6" });
  } else {
    add("rect", { x: "9", y: "9", width: "13", height: "13", rx: "2", ry: "2" });
    add("path", { d: "M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1" });
  }
  return svg;
}

/**
 * Writes plain text to the system clipboard with hidden-textarea fallback.
 * @param {string} text
 * @returns {Promise<boolean>}
 */
export async function copyTextToClipboard(text) {
  const val = String(text ?? "");
  if (navigator.clipboard && typeof navigator.clipboard.writeText === "function") {
    try {
      await navigator.clipboard.writeText(val);
      return true;
    } catch (_) { /* Fall back to execCommand below */ }
  }
  if (typeof document === "undefined" || !document.body) return false;
  const ta = document.createElement("textarea");
  ta.value = val;
  ta.setAttribute("readonly", "");
  ta.className = "sr-only";
  document.body.appendChild(ta);
  ta.select();
  let ok = false;
  try { ok = Boolean(document.execCommand("copy")); } catch (_) { ok = false; }
  ta.remove();
  return ok;
}

/**
 * Creates a small icon-only copy button with brief checkmark confirmation.
 * @param {{ getText: () => string, label?: string, onCopied?: (ok: boolean) => void }} opts
 * @returns {HTMLButtonElement}
 */
export function createCopyIconButton(opts) {
  const label = opts.label || "Copy to clipboard";
  const btn = h("button", { type: "button", className: "agent-icon-btn", "aria-label": label, title: label }, iconSvg("copy"));
  let timer = 0;
  btn.addEventListener("click", async (ev) => {
    ev.stopPropagation();
    const ok = await copyTextToClipboard(opts.getText());
    window.clearTimeout(timer);
    if (ok) {
      btn.classList.add("is-copied");
      btn.replaceChildren(iconSvg("check"));
      timer = window.setTimeout(() => {
        btn.classList.remove("is-copied");
        btn.replaceChildren(iconSvg("copy"));
      }, 1400);
    }
    opts.onCopied?.(ok);
  });
  return btn;
}
