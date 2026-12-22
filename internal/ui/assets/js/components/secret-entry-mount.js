/**
 * Mounting helper for Blind Secret Entry Cards and non-blocking composer paste hint.
 * Extracted so agent.js and transcript-render.js remain strictly <= 499 lines.
 */

import { h } from "../dom.js";
import { renderSecretEntryCard } from "./secret-entry-card.js";

const SECRET_PREFIX_RE = /(?:sk-proj-[A-Za-z0-9_-]{12,}|sk-[A-Za-z0-9_-]{16,}|gh[pousr]_[A-Za-z0-9]{16,}|github_pat_[A-Za-z0-9_]{20,}|xox[bp]-[A-Za-z0-9-]{16,}|glpat-[A-Za-z0-9_-]{16,}|AKIA[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{20,}|npm_[A-Za-z0-9]{20,}|hf_[A-Za-z0-9]{20,}|eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}|-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----)/;

export function looksLikeSecretPaste(text) {
  return SECRET_PREFIX_RE.test(String(text || ""));
}

export function createSecretPasteHint({ composerInput, onOpenVault }) {
  let dismissed = false;
  const el = h(
    "div",
    { id: "agent-secret-paste-hint", className: "agent-secret-paste-hint", role: "status", "aria-live": "polite", hidden: true },
    h("span", { text: "⚠ This looks like a credential or API key. Avoid sending secrets in chat." }),
    h("div", { className: "agent-row-actions" },
      h("button", {
        type: "button",
        className: "btn btn-primary btn-sm",
        text: "Store in Secrets Vault",
        on: {
          click: () => {
            composerInput.value = "";
            el.hidden = true;
            onOpenVault?.();
          },
        },
      }),
      h("button", {
        type: "button",
        className: "btn btn-sm",
        text: "Dismiss",
        on: { click: () => { dismissed = true; el.hidden = true; } },
      })
    )
  );

  const check = (text) => {
    if (dismissed) return;
    el.hidden = !looksLikeSecretPaste(text);
  };
  const onPaste = (ev) => {
    const txt = ev.clipboardData?.getData?.("text/plain") || "";
    if (looksLikeSecretPaste(txt)) {
      dismissed = false;
      el.hidden = false;
    }
  };
  const onInput = () => {
    if (!composerInput.value) {
      dismissed = false;
      el.hidden = true;
      return;
    }
    check(composerInput.value);
  };

  composerInput.addEventListener("paste", onPaste);
  composerInput.addEventListener("input", onInput);

  return {
    el,
    destroy() {
      composerInput.removeEventListener("paste", onPaste);
      composerInput.removeEventListener("input", onInput);
    },
  };
}

export function mountSecretCards(historyHostEl, state, api, bridge) {
  const cleanups = [];
  const items = state?.secretRequestsById instanceof Map ? Array.from(state.secretRequestsById.values()) : [];
  if (!historyHostEl || items.length === 0) return cleanups;
  const sessionId = state.activeSessionId || "";
  const container = h("div", { className: "agent-secret-cards-host" });
  for (const req of items) {
    const rendered = renderSecretEntryCard(req, { sessionId, api, bridge });
    container.append(rendered.el);
    cleanups.push(rendered.cleanup);
  }
  historyHostEl.append(container);
  return cleanups;
}
