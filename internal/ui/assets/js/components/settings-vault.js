/**
 * Settings -> Secrets Vault drill-down subview (Spec 08 §7.2).
 * Blind write-only shared secret management across all 6 modes:
 * http, http_basic, http_hmac, totp, pipe_fd, env.
 * Secrets created from a chat are strictly scoped to that session.
 */

import { h, iconSvg, replaceContent } from "../dom.js";
import { exposureLabel, EXPOSURE_MODES, isHTTPMode, modeDefaults, splitCsv, validateVaultName } from "./vault-presets.js";

function formatTimeShort(raw) {
  if (!raw) return "Never used";
  const ms = Date.parse(raw);
  if (!Number.isFinite(ms)) return "—";
  return new Date(ms).toLocaleString(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
}

function backendBadgeInfo(state) {
  if (state.locked) return { tone: "error", icon: "lock", label: "Locked", note: state.status_reason || "Keychain unavailable without interactive unlock." };
  if (state.backend === "keychain") return { tone: "ok", icon: "shield", label: "macOS Keychain", note: "Master KEK protected by macOS Keychain. Secrets here are shared across sessions & automations." };
  return { tone: "warn", icon: "alert", label: "File Fallback", note: "Protected by local 0600 key file. Exclude ~/.qwg from Time Machine backups if syncing externally." };
}

function makeLabeledField(id, labelText, inputEl, hintText = "", errEl = null) {
  const nodes = [h("label", { for: id, className: "agent-field-label", text: labelText }), inputEl];
  if (hintText) nodes.push(h("span", { id: `${id}-hint`, className: "agent-vault-hint", text: hintText }));
  if (errEl) nodes.push(errEl);
  return h("div", { className: "agent-vault-field" }, nodes);
}

export function createVaultSubview({ api, onBack, onAnnounce, onSummaryChange }) {
  const backBtn = h("button", { type: "button", className: "btn btn-sm", on: { click: onBack } }, h("span", { "aria-hidden": "true", className: "agent-inline-icon" }, iconSvg("chevron-left")), "Back");
  const heading = h("h2", { id: "vault-title", className: "agent-subview-title", tabindex: "-1", text: "Secrets Vault" });
  const statusBanner = h("div", { id: "agent-vault-status-banner", className: "agent-vault-status", role: "status" });
  const addToggleBtn = h("button", {
    id: "agent-vault-add-toggle", type: "button", className: "btn btn-primary btn-sm", text: "+ Add Secret",
    on: { click: () => { setAddOpen(!addOpen); } },
  });
  const feedbackEl = h("p", { id: "agent-vault-feedback", className: "agent-vault-feedback", role: "status", "aria-live": "polite", hidden: true });
  const addHost = h("div", { id: "agent-vault-add-host", hidden: true });
  const listEl = h("ul", { id: "agent-vault-list", className: "agent-vault-list", role: "list" });
  const panelHost = h("div", { id: "agent-vault-panel-host", hidden: true });

  const body = h(
    "div", { className: "agent-vault-body" },
    h("div", { className: "agent-vault-top-row" }, statusBanner, addToggleBtn),
    h("p", { className: "agent-vault-hint", text: "Shared secrets added here can be used across sessions & automations. Secrets added from a chat are strictly session-only." }),
    feedbackEl, addHost, panelHost, listEl
  );
  const root = h(
    "section",
    { id: "agent-subview-vault", className: "agent-settings-view", dataset: { active: "false" }, inert: true, "aria-labelledby": "vault-title" },
    h("div", { className: "agent-subview-head" }, backBtn, heading),
    body
  );

  let vaultState = { backend: "file", locked: false, status_reason: "", secrets: [] };
  let addOpen = false;

  function showFeedback(msg, isErr = false) {
    const clean = String(msg || "").trim();
    feedbackEl.textContent = clean;
    feedbackEl.dataset.tone = isErr ? "error" : "ok";
    feedbackEl.hidden = !clean;
    if (clean) onAnnounce?.(clean, isErr ? "assertive" : "polite");
  }

  function setAddOpen(open) {
    addOpen = open;
    addToggleBtn.textContent = open ? "Close Form" : "+ Add Secret";
    if (!open) { addHost.replaceChildren(); addHost.hidden = true; return; }
    closePanel();
    renderAddForm();
  }

  function renderStatusBanner() {
    const info = backendBadgeInfo(vaultState);
    statusBanner.dataset.tone = info.tone;
    replaceContent(statusBanner, [
      h("span", { className: "agent-vault-badge", dataset: { tone: info.tone } }, h("span", { "aria-hidden": "true", className: "agent-inline-icon" }, iconSvg(info.icon)), info.label),
      h("span", { className: "agent-vault-status-note", text: info.note }),
    ]);
  }

  function renderAddForm() {
    const nameInput = h("input", {
      id: "vault-add-name", type: "text", name: "secret_name", className: "input mono select-sm",
      placeholder: "GITHUB_TOKEN", autocorrect: "off", autocapitalize: "none", spellcheck: false,
      required: true, "aria-invalid": "false",
    });
    const nameErr = h("span", { id: "vault-add-name-err", className: "agent-field-error", hidden: true });
    const descInput = h("input", { id: "vault-add-desc", type: "text", name: "description", className: "input select-sm" });
    const modeSel = h("select", { id: "vault-add-mode", className: "select select-sm" },
      EXPOSURE_MODES.map((m) => h("option", { value: m.id, text: m.label, selected: m.id === "http" }))
    );

    const valInput = h("input", {
      id: "vault-add-value", type: "password", name: "secret_value", className: "input mono select-sm",
      placeholder: "Paste token, key, or otpauth://totp/... (never shown again)", autocomplete: "new-password",
      autocorrect: "off", autocapitalize: "none", spellcheck: false, required: true, "aria-invalid": "false",
    });
    const valWrap = makeLabeledField("vault-add-value", "Secret Value * (no reveal)", valInput);
    const basicUser = h("input", { id: "vault-add-user", type: "text", className: "input mono select-sm", placeholder: "you@example.com", autocomplete: "off" });
    const basicPass = h("input", { id: "vault-add-pass", type: "password", className: "input mono select-sm", placeholder: "Password or API token (never revealed)", autocomplete: "new-password" });
    const basicWrap = h("div", { className: "agent-vault-grid", hidden: true },
      makeLabeledField("vault-add-user", "Username *", basicUser),
      makeLabeledField("vault-add-pass", "Password / Token * (no reveal)", basicPass)
    );
    const valErr = h("span", { id: "vault-add-value-err", className: "agent-field-error", hidden: true });

    const hostsInput = h("input", { id: "vault-add-hosts", type: "text", className: "input mono select-sm", placeholder: "api.github.com, *.example.com", autocorrect: "off", autocapitalize: "none", spellcheck: false });
    const hdrNameInput = h("input", { id: "vault-add-hdr-name", type: "text", className: "input mono select-sm", value: "Authorization", autocorrect: "off", autocapitalize: "none", spellcheck: false });
    const hdrFmtInput = h("input", { id: "vault-add-hdr-fmt", type: "text", className: "input mono select-sm", value: "Bearer {{secret}}", autocorrect: "off", autocapitalize: "none", spellcheck: false });
    const binsInput = h("input", { id: "vault-add-bins", type: "text", className: "input mono select-sm", placeholder: "gh, docker", autocorrect: "off", autocapitalize: "none", spellcheck: false });

    const httpFields = h("div", { className: "agent-vault-grid" },
      makeLabeledField("vault-add-hosts", "Allowed HTTPS Hosts", hostsInput, "Exact host or single-label wildcard (*.example.com)."),
      makeLabeledField("vault-add-hdr-name", "Header Name", hdrNameInput),
      makeLabeledField("vault-add-hdr-fmt", "Header Format", hdrFmtInput, "Use {{secret}}, {{basic}}, or {{signature}}.")
    );
    const binFields = h("div", { className: "agent-vault-grid", hidden: true },
      makeLabeledField("vault-add-bins", "Allowed Binaries", binsInput, "Non-interpreter binary basenames only (e.g. gh, docker, psql).")
    );
    const totpNote = h("p", { className: "agent-vault-hint", hidden: true, text: "Accepts an otpauth://totp/... URI or Base32 seed. Agent can mint a short-lived code via vault_totp without seeing the seed." });

    const syncModeFields = () => {
      const m = modeSel.value;
      const meta = modeDefaults(m);
      const isBasic = m === "http_basic";
      valWrap.hidden = isBasic;
      basicWrap.hidden = !isBasic;
      httpFields.hidden = !isHTTPMode(m);
      binFields.hidden = meta.kind !== "bin";
      totpNote.hidden = m !== "totp";
      if (meta.hdrName) hdrNameInput.value = meta.hdrName;
      if (meta.hdrFmt) hdrFmtInput.value = meta.hdrFmt;
      valInput.placeholder = m === "totp" ? "otpauth://totp/... or Base32 seed" : m === "http_hmac" ? "Webhook HMAC-SHA256 signing key" : "Paste token or key (never shown again)";
    };
    modeSel.addEventListener("change", syncModeFields);

    const syncNameErr = () => {
      nameInput.value = nameInput.value.trim().toUpperCase();
      const msg = validateVaultName(nameInput.value);
      nameErr.textContent = msg;
      nameErr.hidden = !msg;
      nameInput.setAttribute("aria-invalid", msg ? "true" : "false");
      if (msg) nameInput.setAttribute("aria-describedby", "vault-add-name-err");
      else nameInput.removeAttribute("aria-describedby");
      return msg;
    };
    nameInput.addEventListener("blur", syncNameErr);

    const clearInputs = () => { valInput.value = ""; basicUser.value = ""; basicPass.value = ""; };
    const saveBtn = h("button", { id: "vault-add-save-btn", type: "button", className: "btn btn-primary btn-sm", text: "Seal & Store Secret" });
    const cancelBtn = h("button", { type: "button", className: "btn btn-sm", text: "Cancel", on: { click: () => { clearInputs(); setAddOpen(false); } } });

    saveBtn.addEventListener("click", async () => {
      const nameMsg = syncNameErr();
      const mode = modeSel.value;
      const secretValue = mode === "http_basic" ? (basicUser.value.trim() && basicPass.value ? `${basicUser.value.trim()}:${basicPass.value}` : "") : valInput.value;
      const valMissing = !secretValue;
      valErr.textContent = valMissing ? (mode === "http_basic" ? "Enter both username and password." : "Enter the secret value to store.") : "";
      valErr.hidden = !valMissing;
      if (nameMsg) { nameInput.focus(); return; }
      if (valMissing) { (mode === "http_basic" ? basicUser : valInput).focus(); return; }

      const payload = {
        name: nameInput.value, description: descInput.value.trim(),
        value: secretValue, exposure_mode: mode, scope: "global",
      };
      if (isHTTPMode(mode)) {
        payload.allowed_hosts = splitCsv(hostsInput.value);
        payload.header_name = hdrNameInput.value.trim() || modeDefaults(mode).hdrName;
        payload.header_format = hdrFmtInput.value.trim() || modeDefaults(mode).hdrFmt;
      } else if (modeDefaults(mode).kind === "bin") {
        payload.allowed_bins = splitCsv(binsInput.value);
      }

      clearInputs();
      saveBtn.disabled = true;
      try {
        const created = await api.createSecret(payload);
        payload.value = "";
        setAddOpen(false);
        showFeedback(`Stored ${created?.name || "secret"} (${mode}, v${created?.key_version || 1}) blindly.`);
        await refresh();
      } catch (err) {
        payload.value = "";
        showFeedback(err?.message || "Failed to store secret.", true);
      } finally {
        saveBtn.disabled = false;
      }
    });

    addHost.hidden = false;
    replaceContent(addHost, [
      h("div", { id: "agent-vault-add-card", className: "agent-vault-card is-form", role: "region", "aria-labelledby": "vault-add-heading" },
        h("h3", { id: "vault-add-heading", className: "agent-vault-card-title", text: "Add Shared Secret (Write-Only)" }),
        h("p", { className: "agent-vault-hint", text: "Values are encrypted immediately on the daemon and can never be viewed again by you, the UI, or the agent." }),
        h("div", { className: "agent-vault-grid" },
          makeLabeledField("vault-add-name", "Name *", nameInput, "", nameErr),
          makeLabeledField("vault-add-desc", "Description", descInput)
        ),
        makeLabeledField("vault-add-mode", "Exposure Mode / Type", modeSel),
        valWrap, basicWrap, valErr, totpNote, httpFields, binFields,
        h("div", { className: "agent-row-actions" }, cancelBtn, saveBtn)
      ),
    ]);
    nameInput.focus({ preventScroll: true });
  }

  function closePanel() { panelHost.replaceChildren(); panelHost.hidden = true; }

  function openRotatePanel(sec) {
    const valInput = h("input", {
      id: "vault-rotate-value", type: "password", className: "input mono select-sm",
      placeholder: sec.exposure_mode === "http_basic" ? "New username:password (never revealed)" : "New secret value (never revealed)",
      autocomplete: "new-password", autocorrect: "off", autocapitalize: "none", spellcheck: false, required: true,
    });
    const saveBtn = h("button", { type: "button", className: "btn btn-primary btn-sm", text: "Rotate Secret" });
    saveBtn.addEventListener("click", async () => {
      if (!valInput.value) { valInput.focus(); return; }
      const nextVal = valInput.value;
      valInput.value = "";
      saveBtn.disabled = true;
      try {
        const res = await api.rotateSecret(sec.id, nextVal);
        closePanel();
        showFeedback(`Rotated ${sec.name} to v${res?.secret?.key_version || sec.key_version + 1}.`);
        await refresh();
      } catch (err) {
        showFeedback(err?.message || "Failed to rotate secret.", true);
      } finally {
        saveBtn.disabled = false;
      }
    });
    panelHost.hidden = false;
    replaceContent(panelHost, [
      h("div", { className: "agent-vault-card is-form", role: "region", "aria-label": `Rotate ${sec.name}` },
        h("h3", { className: "agent-vault-card-title", text: `Rotate ${sec.name}` }),
        makeLabeledField("vault-rotate-value", "New Value * (no reveal)", valInput),
        h("div", { className: "agent-row-actions" },
          h("button", { type: "button", className: "btn btn-sm", text: "Cancel", on: { click: () => { valInput.value = ""; closePanel(); } } }),
          saveBtn
        )
      ),
    ]);
    valInput.focus({ preventScroll: true });
  }

  function openEditPanel(sec) {
    const descInput = h("input", { id: "vault-edit-desc", type: "text", className: "input select-sm", value: sec.description || "" });
    const modeSel = h("select", { id: "vault-edit-mode", className: "select select-sm" },
      EXPOSURE_MODES.map((m) => h("option", { value: m.id, text: m.id, selected: sec.exposure_mode === m.id }))
    );
    const hostsInput = h("input", { id: "vault-edit-hosts", type: "text", className: "input mono select-sm", value: (sec.allowed_hosts || []).join(", ") });
    const binsInput = h("input", { id: "vault-edit-bins", type: "text", className: "input mono select-sm", value: (sec.allowed_bins || []).join(", ") });
    const saveBtn = h("button", { type: "button", className: "btn btn-primary btn-sm", text: "Save Policy" });
    saveBtn.addEventListener("click", async () => {
      saveBtn.disabled = true;
      const mode = modeSel.value;
      const patch = { description: descInput.value.trim(), exposure_mode: mode };
      if (isHTTPMode(mode)) patch.allowed_hosts = splitCsv(hostsInput.value);
      else if (modeDefaults(mode).kind === "bin") patch.allowed_bins = splitCsv(binsInput.value);
      try {
        const res = await api.updateSecretMeta(sec.id, patch);
        closePanel();
        const dis = Array.isArray(res?.disabled_automations) ? res.disabled_automations.length : 0;
        showFeedback(dis > 0 ? `Updated ${sec.name}. ${dis} automation(s) auto-disabled for review.` : `Updated policy for ${sec.name}.`);
        await refresh();
      } catch (err) {
        showFeedback(err?.message || "Failed to update secret policy.", true);
      } finally {
        saveBtn.disabled = false;
      }
    });
    panelHost.hidden = false;
    replaceContent(panelHost, [
      h("div", { className: "agent-vault-card is-form", role: "region", "aria-label": `Edit policy for ${sec.name}` },
        h("h3", { className: "agent-vault-card-title", text: `Edit Policy: ${sec.name}` }),
        h("p", { className: "agent-vault-hint", text: "Widening exposure mode, hosts, or binaries auto-disables referencing automations until re-approved." }),
        h("div", { className: "agent-vault-grid" },
          makeLabeledField("vault-edit-desc", "Description", descInput),
          makeLabeledField("vault-edit-mode", "Exposure Mode", modeSel),
          makeLabeledField("vault-edit-hosts", "Allowed Hosts (http*)", hostsInput),
          makeLabeledField("vault-edit-bins", "Allowed Binaries (pipe_fd / env)", binsInput)
        ),
        h("div", { className: "agent-row-actions" },
          h("button", { type: "button", className: "btn btn-sm", text: "Cancel", on: { click: closePanel } }),
          saveBtn
        )
      ),
    ]);
  }

  async function openAuditPanel(sec) {
    panelHost.hidden = false;
    replaceContent(panelHost, [h("div", { className: "agent-vault-card" }, h("p", { className: "agent-vault-hint", text: "Loading audit log…" }))]);
    try {
      const res = await api.listSecretAudit(sec.id);
      const entries = Array.isArray(res?.entries) ? res.entries : [];
      replaceContent(panelHost, [
        h("div", { className: "agent-vault-card", role: "region", "aria-label": `Audit log for ${sec.name}` },
          h("div", { className: "agent-vault-card-head" },
            h("h3", { className: "agent-vault-card-title", text: `Audit Log: ${sec.name}` }),
            h("button", { type: "button", className: "btn btn-sm", text: "Close", on: { click: closePanel } })
          ),
          entries.length === 0
            ? h("p", { className: "agent-vault-hint", text: "No audit events recorded yet." })
            : h("ul", { className: "agent-vault-audit-list", role: "list" }, entries.map((e) =>
              h("li", { className: "agent-vault-audit-row mono" },
                h("span", { text: formatTimeShort(e.created_at) }),
                h("span", { className: "agent-vault-badge", dataset: { tone: e.action === "denied" ? "error" : "muted" }, text: e.action }),
                h("span", { text: e.actor_kind || "system" }),
                h("span", { className: "agent-vault-audit-target", text: e.target || e.reason || "OK" })
              )
            ))
        ),
      ]);
    } catch (err) {
      showFeedback(err?.message || "Failed to load audit log.", true);
      closePanel();
    }
  }

  function openDeletePanel(sec) {
    const delBtn = h("button", { type: "button", className: "btn btn-danger btn-sm", text: `Delete ${sec.name}` });
    delBtn.addEventListener("click", async () => {
      delBtn.disabled = true;
      try {
        await api.deleteSecret(sec.id);
        closePanel();
        showFeedback(`Deleted ${sec.name}. Referencing automations were disabled.`);
        await refresh();
      } catch (err) {
        showFeedback(err?.message || "Failed to delete secret.", true);
      } finally {
        delBtn.disabled = false;
      }
    });
    panelHost.hidden = false;
    replaceContent(panelHost, [
      h("div", { className: "agent-vault-card is-danger", role: "region", "aria-label": `Delete ${sec.name}` },
        h("h3", { className: "agent-vault-card-title", text: `Delete ${sec.name}?` }),
        h("p", { className: "agent-vault-hint", text: "This permanently deletes the encrypted secret, revokes grants, and auto-disables referencing automations." }),
        h("div", { className: "agent-row-actions" },
          h("button", { type: "button", className: "btn btn-sm", text: "Cancel", on: { click: closePanel } }),
          delBtn
        )
      ),
    ]);
  }

  function renderList() {
    const items = Array.isArray(vaultState.secrets) ? vaultState.secrets : [];
    if (items.length === 0) {
      replaceContent(listEl, [h("li", { className: "agent-env-empty", text: "No shared secrets stored yet. Add an API key, token, Basic Auth, HMAC key, or TOTP seed above." })]);
      return;
    }
    replaceContent(listEl, items.map((sec) => {
      const targets = isHTTPMode(sec.exposure_mode) ? (sec.allowed_hosts || []) : sec.exposure_mode === "totp" ? ["RFC 6238"] : (sec.allowed_bins || []);
      return h("li", { className: "agent-vault-row" },
        h("div", { className: "agent-vault-row-main" },
          h("div", { className: "agent-vault-row-title" },
            h("code", { className: "mono agent-vault-name", text: sec.name }),
            h("span", { className: "agent-vault-badge", dataset: { tone: isHTTPMode(sec.exposure_mode) ? "ok" : "warn" }, text: exposureLabel(sec.exposure_mode) }),
            h("span", { className: "agent-vault-ver mono", text: `v${sec.key_version || 1}` })
          ),
          sec.description ? h("p", { className: "agent-vault-desc", text: sec.description }) : null,
          h("div", { className: "agent-vault-meta" },
            targets.length ? h("span", { className: "mono", text: targets.join(", ") }) : h("span", { text: "No targets configured" }),
            h("span", { text: `Last used: ${formatTimeShort(sec.last_used_at)}` })
          )
        ),
        h("div", { className: "agent-row-actions" },
          h("button", { type: "button", className: "btn btn-sm", "aria-label": `Rotate ${sec.name}`, text: "Rotate", on: { click: () => { setAddOpen(false); openRotatePanel(sec); } } }),
          h("button", { type: "button", className: "btn btn-sm", "aria-label": `Edit policy for ${sec.name}`, text: "Policy", on: { click: () => { setAddOpen(false); openEditPanel(sec); } } }),
          h("button", { type: "button", className: "btn btn-sm", "aria-label": `Audit log for ${sec.name}`, text: "Audit", on: { click: () => { setAddOpen(false); openAuditPanel(sec); } } }),
          h("button", { type: "button", className: "btn btn-danger btn-sm", "aria-label": `Delete ${sec.name}`, text: "Delete", on: { click: () => { setAddOpen(false); openDeletePanel(sec); } } })
        )
      );
    }));
  }

  async function refresh() {
    try {
      const res = await api.listSecrets();
      vaultState = {
        backend: res?.backend || "file",
        locked: Boolean(res?.locked),
        status_reason: res?.status_reason || "",
        secrets: Array.isArray(res?.secrets) ? res.secrets : [],
      };
      renderStatusBanner();
      renderList();
      onSummaryChange?.(vaultState);
    } catch (err) {
      showFeedback(err?.message || "Failed to load Secrets Vault.", true);
    }
  }

  return {
    root, heading, refresh,
    openAdd: () => { setAddOpen(true); },
    reset() { setAddOpen(false); closePanel(); showFeedback(""); },
  };
}
