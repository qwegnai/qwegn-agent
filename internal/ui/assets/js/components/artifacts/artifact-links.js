/**
 * AST-safe DOM rewriter converting @artifacts/ and @scratch/ Markdown links into
 * interactive buttons without touching <code> or <pre> elements.
 */

const VIRTUAL_REF_RE = /^@(artifacts|scratch)\/(.+)$/;

export function normalizeArtifactRef(rawHref) {
  if (typeof rawHref !== "string") return "";
  let decoded = rawHref.trim();
  try {
    decoded = decodeURIComponent(decoded);
  } catch (_) {
    return "";
  }
  const match = VIRTUAL_REF_RE.exec(decoded);
  if (!match) return "";
  const rel = match[2];
  if (!rel || rel.includes("\0") || rel.includes("\\") || rel.split("/").includes("..")) {
    return "";
  }
  return `@${match[1]}/${rel}`;
}

export function rewriteArtifactLinksInDom(rootEl) {
  if (!rootEl) return;
  for (const anchor of Array.from(rootEl.querySelectorAll("a[href]"))) {
    if (anchor.closest("pre, code")) continue;
    const ref = normalizeArtifactRef(anchor.getAttribute("href") || "");
    if (!ref) continue;
    const btn = document.createElement("button");
    btn.setAttribute("type", "button");
    btn.className = "agent-artifact-link";
    btn.setAttribute("data-artifact-ref", ref);
    while (anchor.firstChild) {
      btn.appendChild(anchor.firstChild);
    }
    if (!btn.textContent?.trim()) {
      btn.textContent = ref;
    }
    anchor.replaceWith(btn);
  }
}
