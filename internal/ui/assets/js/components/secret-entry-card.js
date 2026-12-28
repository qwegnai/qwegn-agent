/**
 * Chronological inline Blind Secret Entry Card (Spec 08 §7.2).
 * New secrets created in a session are STRICTLY scoped to that session (scope: "session").
 * Supports all 6 exposure modes (http, http_basic, http_hmac, totp, pipe_fd, env).
 */

import { h, iconSvg, replaceContent } from "../dom.js";
import { exposureLabel, isHTTPMode, modeDefaults } from "./vault-presets.js";

function formatCountdown(expiresAt) {
  const expMs = Date.parse(expiresAt || "");
  if (!Number.isFinite(expMs)) return "";
  const secs = Math.max(0, Math.ceil((expMs - Date.now()) / 1000));
  return `${secs}s`;
}

export function renderSecretEntryCard(req, { sessionId, api, bridge }) {
  const status = String(req?.status || "pending");
  if (status !== "pending") {
    const labelMap = {
      granted_once: "Granted once",
      granted_session: "Granted for session",
      denied: "Denied",
      expired: "Expired",
    };
    return {
      el: h("div", { className: "agent-secret-card is-resolved", dataset: { status } },
        h("span", { className: "agent-vault-badge", dataset: { tone: status.startsWith("granted") ? "ok" : "muted" }, text: labelMap[status] || status }),
        h("code", { className: "mono", text: req.secret_name }),
        h("span", { className: "agent-vault-hint", text: `(${req.exposure_mode})` })
      ),
      cleanup: () => {},
    };
  }

  let mode = "new"; // "new" | "existing"
  const reqMode = req.exposure_mode || "http";
  const isBasic = reqMode === "http_basic";
  const timerEl = h("span", { className: "agent-vault-ver mono", role: "status", "aria-live": "off", text: formatCountdown(req.expires_at) });
  const iv = window.setInterval(() => {
    const txt = formatCountdown(req.expires_at);
    timerEl.textContent = txt;
    if (txt === "0s") window.clearInterval(iv);
  }, 1000);

  const idPrefix = String(req?.id || "sec").replace(/[^A-Za-z0-9_-]/g, "");
  const valId = `secret-val-${idPrefix}`;
  const userId = `secret-user-${idPrefix}`;
  const passId = `secret-pass-${idPrefix}`;
  const pickId = `secret-pick-${idPrefix}`;
  const errEl = h("p", { className: "agent-field-error", role: "alert", hidden: true });
  const valInput = h("input", {
    id: valId, type: "password", className: "input mono select-sm",
    placeholder: reqMode === "totp" ? "otpauth://totp/... or Base32 seed (never revealed)" : `Enter value for ${req.secret_name} (never revealed)`,
    autocomplete: "new-password", autocorrect: "off", autocapitalize: "none", spellcheck: false,
  });
  const userInput = h("input", { id: userId, type: "text", className: "input mono select-sm", placeholder: "Username", autocomplete: "off" });
  const passInput = h("input", { id: passId, type: "password", className: "input mono select-sm", placeholder: "Password / token (never revealed)", autocomplete: "new-password" });
  const pickSel = h("select", { id: pickId, className: "select select-sm" },
    h("option", { value: "", text: "Loading Vault secrets…" })
  );
  const newPane = h("div", { className: "agent-vault-field" },
    h("label", { for: isBasic ? userId : valId, className: "agent-field-label", text: "New Secret Value (session-only, blind, zero reveal)" }),
    isBasic ? h("div", { className: "agent-vault-grid" }, userInput, passInput) : valInput
  );
  const existingPane = h("div", { className: "agent-vault-field", hidden: true },
    h("label", { for: pickId, className: "agent-field-label", text: "Select Existing Secret (shared or this session)" }),
    pickSel
  );

  const newTabBtn = h("button", { type: "button", className: "btn btn-sm is-active", "aria-pressed": "true", text: "Enter New (Session-Only)" });
  const existingTabBtn = h("button", { type: "button", className: "btn btn-sm", "aria-pressed": "false", text: "Use Existing" });

  let loadedExisting = false;
  const switchMode = async (next) => {
    mode = next;
    newPane.hidden = next !== "new";
    existingPane.hidden = next !== "existing";
    newTabBtn.setAttribute("aria-pressed", next === "new" ? "true" : "false");
    existingTabBtn.setAttribute("aria-pressed", next === "existing" ? "true" : "false");
    newTabBtn.classList.toggle("is-active", next === "new");
    existingTabBtn.classList.toggle("is-active", next === "existing");
    if (next === "existing" && !loadedExisting) {
      loadedExisting = true;
      try {
        const res = await api.listSecrets(sessionId);
        const items = (res?.secrets || []).filter((s) => s.exposure_mode === reqMode);
        if (items.length === 0) {
          replaceContent(pickSel, [h("option", { value: "", text: `No ${reqMode} secrets available` })]);
        } else {
          replaceContent(pickSel, items.map((s) => {
            const scopeTag = s.scope === "session" ? " · this session" : "";
            return h("option", { value: s.name, text: `${s.name} (v${s.key_version || 1}${scopeTag})`, selected: s.name === req.secret_name });
          }));
        }
      } catch (_) {
        replaceContent(pickSel, [h("option", { value: "", text: "Failed to load secrets" })]);
      }
    }
  };
  newTabBtn.addEventListener("click", () => switchMode("new"));
  existingTabBtn.addEventListener("click", () => switchMode("existing"));

  const setErr = (msg) => { errEl.textContent = msg || ""; errEl.hidden = !msg; };
  const wipeInputs = () => { valInput.value = ""; userInput.value = ""; passInput.value = ""; };

  async function submit(action) {
    setErr("");
    if (action === "deny") {
      wipeInputs();
      try { await api.resolveSecretRequest(sessionId, req.id, { action: "deny" }); }
      catch (err) { setErr(err?.message || "Failed to deny request."); }
      return;
    }

    let secretName = req.secret_name;
    let secretID = "";
    if (mode === "new") {
      const secretVal = isBasic ? (userInput.value.trim() && passInput.value ? `${userInput.value.trim()}:${passInput.value}` : "") : valInput.value;
      if (!secretVal) { setErr(isBasic ? "Enter both username and password." : "Enter the secret value or switch to Use Existing."); return; }
      wipeInputs();
      const payload = {
        name: req.secret_name,
        value: secretVal,
        exposure_mode: reqMode,
        scope: "session",
        session_id: sessionId,
      };
      const hints = String(req.target_hint || "").split(",").map((s) => s.trim()).filter(Boolean);
      if (isHTTPMode(reqMode)) {
        payload.allowed_hosts = hints;
        payload.header_name = modeDefaults(reqMode).hdrName;
        payload.header_format = modeDefaults(reqMode).hdrFmt;
      } else if (modeDefaults(reqMode).kind === "bin") {
        payload.allowed_bins = hints;
      }
      try {
        const created = await api.createSecret(payload);
        payload.value = "";
        secretID = created?.id || "";
        secretName = created?.name || secretName;
      } catch (err) {
        payload.value = "";
        setErr(err?.message || "Failed to store session secret.");
        return;
      }
    } else {
      secretName = pickSel.value;
      if (!secretName) { setErr("Choose an existing secret first."); return; }
    }

    try {
      await api.resolveSecretRequest(sessionId, req.id, { action, secret_name: secretName, secret_id: secretID });
      bridge?.showToast?.(`Secret ${secretName} ${action === "grant_session" ? "granted for this session" : "granted once"}.`, false);
    } catch (err) {
      setErr(err?.message || "Failed to resolve secret request.");
    }
  }

  const el = h("div", { className: "agent-secret-card", role: "region", "aria-label": `Secret request for ${req.secret_name}` },
    h("div", { className: "agent-vault-card-head" },
      h("div", { className: "agent-vault-row-title" },
        h("span", { className: "agent-vault-badge", dataset: { tone: "warn" } }, h("span", { "aria-hidden": "true", className: "agent-inline-icon" }, iconSvg("lock")), "Secret Required"),
        h("code", { className: "mono agent-vault-name", text: req.secret_name }),
        h("span", { className: "agent-vault-badge", dataset: { tone: "muted" }, text: exposureLabel(reqMode) }),
        h("span", { className: "agent-vault-badge", dataset: { tone: "muted" }, text: "Session-Only" })
      ),
      timerEl
    ),
    req.target_hint ? h("p", { className: "agent-vault-hint mono", text: `Target: ${req.target_hint}` }) : null,
    req.reason ? h("p", { className: "agent-vault-desc", text: req.reason }) : null,
    h("div", { className: "agent-row-actions" }, newTabBtn, existingTabBtn),
    newPane, existingPane, errEl,
    h("div", { className: "agent-row-actions" },
      h("button", { type: "button", className: "btn btn-sm", text: "Deny", on: { click: () => submit("deny") } }),
      h("button", { type: "button", className: "btn btn-sm", text: "Grant Once", on: { click: () => submit("grant_once") } }),
      h("button", { type: "button", className: "btn btn-primary btn-sm", text: "Grant for Session", on: { click: () => submit("grant_session") } })
    )
  );
  return { el, cleanup: () => window.clearInterval(iv) };
}
