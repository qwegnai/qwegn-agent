/**
 * Mounting helper for Blind Secret Entry Cards and proactive paste-to-add-session-secret UX.
 * Secrets created from a chat session are STRICTLY scoped to that session (scope: "session").
 */

import { h, iconSvg, replaceContent } from "../dom.js";
import { renderSecretEntryCard } from "./secret-entry-card.js";
import { detectSecretSuggestion, EXPOSURE_MODES, isHTTPMode, modeDefaults, splitCsv, validateVaultName } from "./vault-presets.js";

export { looksLikeSecretPaste } from "./vault-presets.js";

export function createSecretPasteHint({ composerInput, store, api, bridge, onOpenVault }) {
  let dismissed = false;
  let capturedValue = "";
  let formOpen = false;
  let activeSuggestion = null;

  const msgEl = h("span", { text: "Sensitive credential detected. Save as a session-only secret instead of sending in chat?" });
  const addBtn = h("button", { type: "button", className: "btn btn-primary btn-sm", text: "+ Add Session Secret" });
  const vaultBtn = h("button", { type: "button", className: "btn btn-sm", text: "Open Vault" });
  const dismissBtn = h("button", { type: "button", className: "btn btn-sm", text: "Dismiss" });
  const barEl = h("div", { className: "agent-secret-paste-bar" }, msgEl, h("div", { className: "agent-row-actions" }, addBtn, vaultBtn, dismissBtn));
  const formHost = h("div", { className: "agent-secret-paste-form", hidden: true });

  const el = h(
    "div",
    { id: "agent-secret-paste-hint", className: "agent-secret-paste-hint", role: "status", "aria-live": "polite", hidden: true },
    barEl, formHost
  );

  function resetForm() {
    capturedValue = "";
    formOpen = false;
    formHost.hidden = true;
    formHost.replaceChildren();
  }

  function renderQuickSessionForm(suggestion) {
    const sessionId = store?.getState?.()?.activeSessionId || "";
    const nameInput = h("input", {
      id: "secret-paste-name", type: "text", className: "input mono select-sm", value: suggestion?.name || "API_SECRET",
      autocorrect: "off", autocapitalize: "none", spellcheck: false,
    });
    const modeSel = h("select", { id: "secret-paste-mode", className: "select select-sm" },
      EXPOSURE_MODES.map((m) => h("option", { value: m.id, text: m.short || m.id, selected: m.id === (suggestion?.mode || "http") }))
    );
    const targetInput = h("input", {
      id: "secret-paste-target", type: "text", className: "input mono select-sm",
      value: isHTTPMode(suggestion?.mode || "http") ? (suggestion?.hosts || "") : (suggestion?.bins || ""),
      placeholder: "api.example.com (hosts or binaries)",
      autocorrect: "off", autocapitalize: "none", spellcheck: false,
    });
    const valInput = h("input", {
      id: "secret-paste-value", type: "password", className: "input mono select-sm",
      value: capturedValue, autocomplete: "new-password",
      placeholder: "Blind, never revealed",
    });
    const errEl = h("span", { className: "agent-field-error", role: "alert", hidden: true });
    const saveBtn = h("button", { type: "button", className: "btn btn-primary btn-sm", text: "Seal for This Session" });
    const cancelBtn = h("button", { type: "button", className: "btn btn-sm", text: "Cancel" });

    modeSel.addEventListener("change", () => {
      targetInput.placeholder = isHTTPMode(modeSel.value) ? "api.example.com, *.example.com" : modeSel.value === "totp" ? "No target needed (RFC 6238)" : "gh, docker, psql";
      targetInput.disabled = modeSel.value === "totp";
    });
    cancelBtn.addEventListener("click", () => { valInput.value = ""; resetForm(); el.hidden = true; });

    saveBtn.addEventListener("click", async () => {
      errEl.hidden = true;
      nameInput.value = nameInput.value.trim().toUpperCase();
      const nameErr = validateVaultName(nameInput.value);
      if (nameErr) { errEl.textContent = nameErr; errEl.hidden = false; nameInput.focus(); return; }
      if (!sessionId) { errEl.textContent = "Open or create a session first."; errEl.hidden = false; return; }
      const rawVal = valInput.value || capturedValue;
      if (!rawVal) { errEl.textContent = "Enter the secret value."; errEl.hidden = false; valInput.focus(); return; }

      const mode = modeSel.value;
      const meta = modeDefaults(mode);
      const payload = { name: nameInput.value, value: rawVal, exposure_mode: mode, scope: "session", session_id: sessionId };
      if (isHTTPMode(mode)) {
        payload.allowed_hosts = splitCsv(targetInput.value);
        payload.header_name = meta.hdrName;
        payload.header_format = meta.hdrFmt;
      } else if (meta.kind === "bin") {
        payload.allowed_bins = splitCsv(targetInput.value);
      }

      valInput.value = "";
      capturedValue = "";
      saveBtn.disabled = true;
      try {
        const created = await api.createSecret(payload);
        payload.value = "";
        resetForm();
        el.hidden = true;
        bridge?.showToast?.(`Stored ${created?.name || nameInput.value} for this session only.`, false);
      } catch (err) {
        payload.value = "";
        errEl.textContent = err?.message || "Failed to save session secret.";
        errEl.hidden = false;
      } finally {
        saveBtn.disabled = false;
      }
    });

    formOpen = true;
    formHost.hidden = false;
    replaceContent(formHost, [
      h("div", { className: "agent-vault-row-title" },
        h("span", { className: "agent-vault-badge", dataset: { tone: "warn" } }, h("span", { "aria-hidden": "true", className: "agent-inline-icon" }, iconSvg("lock")), "Session-Only"),
        h("span", { className: "agent-vault-hint", text: "Available strictly inside this chat session (deleted with the session)." })
      ),
      h("div", { className: "agent-secret-paste-grid" },
        h("div", { className: "agent-vault-field" }, h("label", { for: "secret-paste-name", className: "agent-field-label", text: "Name" }), nameInput),
        h("div", { className: "agent-vault-field" }, h("label", { for: "secret-paste-mode", className: "agent-field-label", text: "Mode" }), modeSel),
        h("div", { className: "agent-vault-field" }, h("label", { for: "secret-paste-target", className: "agent-field-label", text: "Targets" }), targetInput)
      ),
      h("div", { className: "agent-vault-field" }, h("label", { for: "secret-paste-value", className: "agent-field-label", text: "Secret value" }), valInput),
      errEl,
      h("div", { className: "agent-row-actions" }, cancelBtn, saveBtn),
    ]);
    nameInput.focus({ preventScroll: true });
  }

  addBtn.addEventListener("click", () => {
    capturedValue = composerInput.value.trim();
    composerInput.value = "";
    renderQuickSessionForm(activeSuggestion);
  });
  vaultBtn.addEventListener("click", () => {
    composerInput.value = "";
    resetForm();
    el.hidden = true;
    onOpenVault?.();
  });
  dismissBtn.addEventListener("click", () => { dismissed = true; resetForm(); el.hidden = true; });

  const check = (text) => {
    if (dismissed || formOpen) return;
    const hit = detectSecretSuggestion(text);
    activeSuggestion = hit;
    if (!hit) { el.hidden = true; return; }
    msgEl.textContent = `Sensitive ${hit.label} detected. Save as a session-only secret instead of sending in chat?`;
    el.hidden = false;
  };
  const onPaste = (ev) => {
    const txt = ev.clipboardData?.getData?.("text/plain") || "";
    const hit = detectSecretSuggestion(txt);
    if (hit) {
      dismissed = false;
      activeSuggestion = hit;
      msgEl.textContent = `Sensitive ${hit.label} detected. Save as a session-only secret instead of sending in chat?`;
      el.hidden = false;
    }
  };
  const onInput = () => {
    if (formOpen) return;
    if (!composerInput.value) { dismissed = false; el.hidden = true; return; }
    check(composerInput.value);
  };

  composerInput.addEventListener("paste", onPaste);
  composerInput.addEventListener("input", onInput);

  return {
    el,
    destroy() {
      capturedValue = "";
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
