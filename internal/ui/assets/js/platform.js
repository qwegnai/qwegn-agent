/**
 * Offline Modern Web Platform helpers (Safari 26 / Qwegn ADR-014 parity):
 * - Explicit HTML + SVG SanitizerConfig (zero raw style, QWGMermaid preserved)
 * - Dialog-aware screen reader announcer (avoids inert live-region drop)
 * - Feature-detected closedby="any", interestfor + anchor fallbacks, command/commandfor + --copy
 */

import { rewriteArtifactLinksInDom } from "./components/artifacts/artifact-links.js";

const HTML_NS = "http://www.w3.org/1999/xhtml";
const SVG_NS = "http://www.w3.org/2000/svg";

const SAFE_HREF_RE = /^(https?:\/\/|mailto:|\/(?![/\\])|#)/i;
const CONTROL_CHAR_RE = /[\u0000-\u001F\u007F]/;
const MARKER_URL_RE = /^url\(#[-A-Za-z0-9_:]+\)$/;
const TABLE_ALIGN_RE = /<(th|td)\s+style="text-align:(left|center|right);?"\s*>/gi;

const HTML_COMMON_ATTRS = ["class", "hidden", "aria-label", "role"];

const HTML_TAG_ATTRS = {
  a: [...HTML_COMMON_ATTRS, "href", "target", "rel"],
  blockquote: HTML_COMMON_ATTRS,
  br: HTML_COMMON_ATTRS,
  button: [...HTML_COMMON_ATTRS, "type", "data-mermaid-action", "data-artifact-ref"],
  code: HTML_COMMON_ATTRS,
  del: HTML_COMMON_ATTRS,
  details: HTML_COMMON_ATTRS,
  div: [...HTML_COMMON_ATTRS, "data-mermaid-idx", "data-mermaid-kind", "data-zoom", "data-base-width"],
  em: HTML_COMMON_ATTRS,
  h1: HTML_COMMON_ATTRS,
  h2: HTML_COMMON_ATTRS,
  h3: HTML_COMMON_ATTRS,
  h4: HTML_COMMON_ATTRS,
  h5: HTML_COMMON_ATTRS,
  h6: HTML_COMMON_ATTRS,
  hr: HTML_COMMON_ATTRS,
  input: [...HTML_COMMON_ATTRS, "type", "disabled", "checked"],
  li: HTML_COMMON_ATTRS,
  ol: [...HTML_COMMON_ATTRS, "start"],
  p: HTML_COMMON_ATTRS,
  pre: HTML_COMMON_ATTRS,
  span: HTML_COMMON_ATTRS,
  strong: HTML_COMMON_ATTRS,
  summary: HTML_COMMON_ATTRS,
  table: HTML_COMMON_ATTRS,
  tbody: HTML_COMMON_ATTRS,
  td: [...HTML_COMMON_ATTRS, "data-align"],
  th: [...HTML_COMMON_ATTRS, "data-align"],
  thead: HTML_COMMON_ATTRS,
  tr: HTML_COMMON_ATTRS,
  ul: HTML_COMMON_ATTRS,
};

const SVG_TAGS = [
  "svg", "g", "defs", "marker", "title", "path", "rect", "circle",
  "ellipse", "line", "polyline", "polygon", "text", "tspan",
];

const SVG_ATTRS = [
  "viewBox", "width", "height", "class", "role", "aria-label", "id",
  "x", "y", "x1", "y1", "x2", "y2", "cx", "cy", "r", "rx", "ry", "dx", "dy",
  "d", "points", "transform", "fill", "fill-opacity", "stroke", "stroke-width",
  "stroke-dasharray", "stroke-linecap", "stroke-linejoin", "stroke-opacity",
  "font-family", "font-size", "font-weight", "text-anchor",
  "markerWidth", "markerHeight", "refX", "refY", "orient", "marker-start", "marker-end",
];

const SVG_TAG_SET = new Set(SVG_TAGS);
const SVG_ATTR_SET = new Set(SVG_ATTRS);
const SVG_ATTR_LOWER_MAP = new Map(SVG_ATTRS.map((attr) => [attr.toLowerCase(), attr]));

const AGENT_MD_SANITIZER = {
  elements: [
    ...Object.entries(HTML_TAG_ATTRS).map(([name, attributes]) => ({
      name,
      namespace: HTML_NS,
      attributes,
    })),
    ...SVG_TAGS.map((name) => ({
      name,
      namespace: SVG_NS,
      attributes: SVG_ATTRS,
    })),
  ],
};

const HTML_ATTR_SETS = new Map(
  Object.entries(HTML_TAG_ATTRS).map(([tag, attrs]) => [tag, new Set(attrs)])
);

let lastAnnouncement = "";

/**
 * Sanitizes and mounts Markdown + QWGMermaid HTML with zero raw style attributes.
 * Runs native setHTML when available, otherwise uses an inert DOMParser allowlist clone,
 * followed by mandatory URL, input, button, and SVG marker post-walk validation.
 * @param {Element} el
 * @param {string} rawHtml
 */
export function safeSetRenderedHtml(el, rawHtml) {
  const rewritten = String(rawHtml || "").replace(
    TABLE_ALIGN_RE,
    (_, tag, align) => `<${tag.toLowerCase()} data-align="${align.toLowerCase()}">`
  );

  if ("setHTML" in Element.prototype && typeof el.setHTML === "function") {
    try {
      el.setHTML(rewritten, { sanitizer: AGENT_MD_SANITIZER });
      postWalkSanitizedTree(el);
      return;
    } catch (_) {
      // Fall through to deterministic DOMParser allowlist clone.
    }
  }

  const parsed = new DOMParser().parseFromString(rewritten, "text/html");
  const frag = document.createDocumentFragment();
  for (const child of Array.from(parsed.body.childNodes)) {
    const clean = cloneAllowedNode(child);
    if (clean) frag.appendChild(clean);
  }
  el.replaceChildren(frag);
  postWalkSanitizedTree(el);
}

function cloneAllowedNode(node) {
  if (node.nodeType === Node.TEXT_NODE) {
    return document.createTextNode(node.nodeValue || "");
  }
  if (node.nodeType !== Node.ELEMENT_NODE) {
    return null;
  }

  const ns = node.namespaceURI === SVG_NS ? SVG_NS : HTML_NS;
  const tag = ns === SVG_NS ? node.localName : node.localName.toLowerCase();

  let out = null;
  if (ns === SVG_NS) {
    if (!SVG_TAG_SET.has(tag)) return null;
    out = document.createElementNS(SVG_NS, tag);
    for (const attr of Array.from(node.attributes)) {
      const canonical = SVG_ATTR_SET.has(attr.name)
        ? attr.name
        : SVG_ATTR_LOWER_MAP.get(attr.name.toLowerCase());
      if (canonical) {
        out.setAttribute(canonical, attr.value);
      }
    }
  } else {
    const allowed = HTML_ATTR_SETS.get(tag);
    if (!allowed) return null;
    out = document.createElement(tag);
    for (const attr of Array.from(node.attributes)) {
      const name = attr.name.toLowerCase();
      if (allowed.has(name)) {
        out.setAttribute(name, attr.value);
      }
    }
  }

  for (const child of Array.from(node.childNodes)) {
    const cleanChild = cloneAllowedNode(child);
    if (cleanChild) out.appendChild(cleanChild);
  }
  return out;
}

function postWalkSanitizedTree(root) {
  rewriteArtifactLinksInDom(root);
  for (const anchor of Array.from(root.querySelectorAll("a"))) {
    const href = anchor.getAttribute("href");
    if (href !== null) {
      const trimmed = href.trim();
      if (CONTROL_CHAR_RE.test(trimmed) || !SAFE_HREF_RE.test(trimmed)) {
        anchor.removeAttribute("href");
      }
    }
    const target = anchor.getAttribute("target");
    if (target === "_blank") {
      anchor.setAttribute("rel", "noopener noreferrer");
    } else if (target !== null) {
      anchor.removeAttribute("target");
    }
  }

  for (const input of Array.from(root.querySelectorAll("input"))) {
    const isReadonlyCheckbox =
      (input.getAttribute("type") || "").toLowerCase() === "checkbox" &&
      input.hasAttribute("disabled");
    if (!isReadonlyCheckbox) {
      input.remove();
    }
  }

  for (const btn of Array.from(root.querySelectorAll("button"))) {
    btn.setAttribute("type", "button");
  }

  for (const svgNode of Array.from(root.querySelectorAll("[marker-start], [marker-end]"))) {
    for (const attr of ["marker-start", "marker-end"]) {
      const val = svgNode.getAttribute(attr);
      if (val !== null && !MARKER_URL_RE.test(val.trim())) {
        svgNode.removeAttribute(attr);
      }
    }
  }
}

/**
 * Announces status text to screen readers, routing inside an open modal <dialog>
 * so VoiceOver never drops live announcements while outside DOM is inert.
 * @param {Element | null} rootEl
 * @param {string} message
 * @param {"polite" | "assertive"} [urgency]
 */
export function announce(rootEl, message, urgency = "polite") {
  if (!message) return;
  const modals = document.querySelectorAll("dialog:modal");
  const openModal = modals.length ? modals[modals.length - 1] : null;
  let target = null;
  if (openModal) {
    target = openModal.querySelector(".agent-dialog-live");
  } else if (rootEl) {
    target = rootEl.querySelector(
      urgency === "assertive" ? "#agent-live-assertive" : "#agent-live-polite"
    );
  }
  if (!target) return;

  const text = message === lastAnnouncement ? `${message}\u00A0` : message;
  lastAnnouncement = text;
  target.textContent = text;
}

function positionTooltipFallback(trigger, tip) {
  if (!tip || CSS.supports("position-area", "block-start")) return;
  tip.style.position = "fixed";
  tip.style.inset = "auto";
  tip.style.margin = "0";
  const tRect = trigger.getBoundingClientRect();
  const tipRect = tip.getBoundingClientRect();
  const pad = 8;
  const left = Math.min(
    Math.max(pad, tRect.left + tRect.width / 2 - tipRect.width / 2),
    Math.max(pad, window.innerWidth - tipRect.width - pad)
  );
  const fitsAbove = tRect.top - tipRect.height - 8 >= pad;
  const top = fitsAbove
    ? tRect.top - tipRect.height - 8
    : Math.min(window.innerHeight - tipRect.height - pad, tRect.bottom + 8);
  tip.style.left = `${Math.round(left)}px`;
  tip.style.top = `${Math.round(top)}px`;
}

function showAnchoredTooltip(trigger, tip) {
  if (!tip || typeof tip.showPopover !== "function") return;
  try {
    tip.showPopover({ source: trigger });
  } catch (_) {
    try {
      tip.showPopover();
    } catch (__) {
      return;
    }
  }
  positionTooltipFallback(trigger, tip);
}

let supportsHintPopoverCache = null;
function supportsHintPopover() {
  if (supportsHintPopoverCache !== null) return supportsHintPopoverCache;
  const probe = document.createElement("div");
  probe.popover = "hint";
  supportsHintPopoverCache = probe.popover === "hint";
  return supportsHintPopoverCache;
}

/**
 * Binds Safari/Firefox hover+focus 120ms bridges for [interestfor] tooltips inside container.
 * Deduplicates against Qwegn actions.js document-level popover handlers.
 * @param {Element} container
 */
export function bindInterestTriggers(container) {
  if (!container) return;
  const hasNativeInterest = "interestForElement" in HTMLButtonElement.prototype;
  const hasHostToggleSync = typeof globalThis.initInterestTooltips === "function";

  for (const trig of Array.from(container.querySelectorAll("[interestfor]"))) {
    if (trig.dataset.agentInterestBound === "1") continue;
    trig.dataset.agentInterestBound = "1";

    const tipId = trig.getAttribute("interestfor");
    const tip = tipId ? document.getElementById(tipId) : null;
    if (!tip) continue;

    if (!hasHostToggleSync && !supportsHintPopover() && tip.getAttribute("popover") === "hint") {
      tip.popover = "auto";
    }

    tip.addEventListener("toggle", (ev) => {
      if (!hasHostToggleSync && trig.hasAttribute("aria-expanded")) {
        trig.setAttribute("aria-expanded", ev.newState === "open" ? "true" : "false");
      }
      if (ev.newState === "open") {
        positionTooltipFallback(trig, tip);
      }
    });

    if (hasNativeInterest) continue;

    let showTimer = 0;
    let hideTimer = 0;
    const scheduleShow = () => {
      window.clearTimeout(hideTimer);
      showTimer = window.setTimeout(() => showAnchoredTooltip(trig, tip), 120);
    };
    const scheduleHide = () => {
      window.clearTimeout(showTimer);
      hideTimer = window.setTimeout(() => {
        if (tip.matches(":popover-open") && typeof tip.hidePopover === "function") {
          try {
            tip.hidePopover();
          } catch (_) {
            // Ignore already-closed popover.
          }
        }
      }, 160);
    };

    trig.addEventListener("pointerenter", scheduleShow);
    trig.addEventListener("pointerleave", scheduleHide);
    trig.addEventListener("focus", scheduleShow);
    trig.addEventListener("blur", scheduleHide);
    tip.addEventListener("pointerenter", () => window.clearTimeout(hideTimer));
    tip.addEventListener("pointerleave", scheduleHide);
  }
}

/**
 * Installs delegated offline platform shims scoped to #agent-root and returns a cleanup callback.
 * @param {HTMLElement} rootEl
 * @returns {() => void}
 */
export function initPlatformEnhancements(rootEl) {
  const cleanups = [];
  bindInterestTriggers(rootEl);

  // 1) Custom --copy command handler (runs for both native and fallback command events).
  const onCommand = (ev) => {
    if (ev.command !== "--copy") return;
    const target = ev.target instanceof Element ? ev.target : null;
    const source = ev.source instanceof HTMLElement ? ev.source : null;
    if (!target) return;
    const text = target.textContent || "";
    copyTextWithFeedback(text, source, rootEl);
  };
  rootEl.addEventListener("command", onCommand, { capture: true });
  cleanups.push(() => rootEl.removeEventListener("command", onCommand, { capture: true }));

  // 2) Invoker command/commandfor offline shim with host actions.js deduplication.
  if (!("commandForElement" in HTMLButtonElement.prototype)) {
    const onFallbackClick = (ev) => {
      const btn = ev.target instanceof Element ? ev.target.closest("button[command][commandfor]") : null;
      if (!btn || !rootEl.contains(btn)) return;
      if (btn.getAttribute("aria-disabled") === "true" || btn.disabled) return;
      const targetId = btn.getAttribute("commandfor");
      const cmd = btn.getAttribute("command");
      const target = targetId ? document.getElementById(targetId) : null;
      if (!target || !cmd) return;

      // Prevent Qwegn document-level actions.js listener from double-firing showModal().
      ev.stopPropagation();

      if (cmd === "show-modal" && target instanceof HTMLDialogElement) {
        if (!target.open) target.showModal();
        return;
      }
      if (cmd === "close" && target instanceof HTMLDialogElement) {
        if (target.open) target.close();
        return;
      }
      if (cmd === "request-close" && target instanceof HTMLDialogElement) {
        requestCloseDialog(target);
        return;
      }
      if (cmd.startsWith("--")) {
        const customEv = new Event("command", { bubbles: false, cancelable: true });
        Object.defineProperties(customEv, {
          command: { value: cmd },
          source: { value: btn },
        });
        target.dispatchEvent(customEv);
      }
    };
    rootEl.addEventListener("click", onFallbackClick);
    cleanups.push(() => rootEl.removeEventListener("click", onFallbackClick));
  }

  // 3) Dialog closedby="any" backdrop light-dismiss fallback (Safari 26 drag-safe check).
  if (!("closedBy" in HTMLDialogElement.prototype)) {
    let downOutsideDialog = null;
    const isOutsideRect = (dialog, ev) => {
      const rect = dialog.getBoundingClientRect();
      return (
        ev.clientX < rect.left ||
        ev.clientX > rect.right ||
        ev.clientY < rect.top ||
        ev.clientY > rect.bottom
      );
    };
    const onPointerDown = (ev) => {
      const dialog = ev.target instanceof HTMLDialogElement ? ev.target : null;
      if (dialog && dialog.open && dialog.getAttribute("closedby") === "any" && isOutsideRect(dialog, ev)) {
        downOutsideDialog = dialog;
      } else {
        downOutsideDialog = null;
      }
    };
    const onPointerUp = (ev) => {
      const dialog = downOutsideDialog;
      downOutsideDialog = null;
      if (dialog && dialog.open && ev.target === dialog && isOutsideRect(dialog, ev)) {
        requestCloseDialog(dialog);
      }
    };
    rootEl.addEventListener("pointerdown", onPointerDown);
    rootEl.addEventListener("pointerup", onPointerUp);
    cleanups.push(() => {
      rootEl.removeEventListener("pointerdown", onPointerDown);
      rootEl.removeEventListener("pointerup", onPointerUp);
    });
  }

  return () => {
    for (const fn of cleanups) fn();
  };
}

/**
 * Triggers cancelable close on a modal dialog across native requestClose and Safari fallback.
 * @param {HTMLDialogElement} dialog
 */
export function requestCloseDialog(dialog) {
  if (!dialog || !dialog.open) return;
  if (typeof dialog.requestClose === "function") {
    dialog.requestClose();
    return;
  }
  const cancelEv = new Event("cancel", { cancelable: true });
  if (dialog.dispatchEvent(cancelEv)) {
    dialog.close();
  }
}

async function copyTextWithFeedback(text, sourceBtn, rootEl) {
  let ok = false;
  if (navigator.clipboard && typeof navigator.clipboard.writeText === "function") {
    try {
      await navigator.clipboard.writeText(text);
      ok = true;
    } catch (_) {
      ok = false;
    }
  }
  const tip = sourceBtn?.parentElement?.querySelector(".agent-copy-tip");
  if (tip) {
    tip.textContent = ok ? "Copied" : "Copy failed";
    window.setTimeout(() => {
      if (tip.textContent === "Copied" || tip.textContent === "Copy failed") {
        tip.textContent = "";
      }
    }, 1800);
  }
  announce(rootEl, ok ? "Copied to clipboard" : "Clipboard copy failed");
}
