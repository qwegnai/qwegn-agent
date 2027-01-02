/**
 * View C inside #agent-automations-dialog: Manual Automation Form with
 * dirty-state guard, smart trigger templates, optional Phase 3A graph_spec JSON,
 * and AbortController validation preview.
 */

import { h } from "../dom.js";
import { createSegmentedRadios } from "./settings-groups.js";
import { exposureLabel } from "./vault-presets.js";

const TRIGGER_OPTIONS = [
  ["auto-trig-interval", "interval", "Interval"],
  ["auto-trig-cron", "cron", "Schedule"],
  ["auto-trig-watch", "fs_watch", "File watch"],
  ["auto-trig-hook", "webhook", "Webhook"],
  ["auto-trig-once", "oneshot", "One-shot"],
];

const TRIGGER_DEFAULTS = {
  interval: '{"every":"5m"}',
  cron: '{"expr":"0 * * * *","timezone":"UTC"}',
  fs_watch: '{"include":["**/*.go"]}',
  webhook: "{}",
  oneshot: '{"run_at":""}',
};
const DEFAULT_TEMPLATE_SET = new Set(Object.values(TRIGGER_DEFAULTS));

export function createAutomationsForm({ store, api, bridge, onCancel, onSaved, onGuideAutomation }) {
  let editingId = "";
  let dirty = false;
  let validateAbort = null;

  const dirtyBar = h(
    "div",
    { id: "agent-dirty-confirm", className: "agent-auto-dirty-bar", hidden: true },
    h("span", { text: "Discard unsaved automation changes?" }),
    h(
      "div",
      { className: "agent-row-actions" },
      h("button", { type: "button", className: "btn btn-sm", text: "Keep Editing", on: { click: () => { dirtyBar.hidden = true; } } }),
      h("button", { type: "button", className: "btn btn-danger btn-sm", text: "Discard", on: { click: () => { dirty = false; dirtyBar.hidden = true; onCancel?.(); } } })
    )
  );

  const nameInput = h("input", { id: "agent-auto-name", type: "text", className: "input select-sm", placeholder: "e.g. Run Go tests on change" });
  const wsInput = h("input", { id: "agent-auto-ws", type: "text", className: "input select-sm mono" });
  const trigLabel = h("span", { id: "agent-auto-trig-label", className: "agent-field-label", text: "Trigger Type" });
  const trigSeg = createSegmentedRadios("agent-auto-trig-type", TRIGGER_OPTIONS, "agent-auto-trig-label");
  const cfgInput = h("textarea", { rows: "3", className: "input mono", placeholder: '{"every":"5m"}' });
  const preflightInput = h("input", { type: "text", className: "input select-sm mono", placeholder: "Optional shell command" });
  const promptInput = h("textarea", { rows: "4", className: "input", placeholder: "Instructions executed inside Seatbelt sandbox…" });
  const graphInput = h("textarea", {
    rows: "5",
    className: "input mono",
    placeholder: '[{"node_key":"chk","role":"code","goal":"Run tests","command":"go test ./..."}]',
  });
  const graphDetails = h(
    "details",
    { className: "agent-auto-section" },
    h("summary", { text: "Execution Graph Spec (Advanced JSON, optional)" }),
    h("div", { className: "agent-auto-field-stack" },
      h("span", { className: "agent-vault-hint", text: "When set, runs this headless node DAG instead of a single prompt (1–8 nodes, no fork)." }),
      graphInput
    )
  );

  const secretsListEl = h("div", { id: "agent-auto-secrets-list", className: "agent-auto-secret-list" });
  const unscreenedHookCb = h("input", { id: "agent-auto-unscreened-hook", type: "checkbox" });
  const unscreenedHookNote = h("span", { className: "agent-vault-hint", text: "Skips prompt-injection screening; unavailable while secrets are bound." });
  const selectedSecrets = new Set();
  let availableSecrets = [];

  function syncUnscreenedHookGuard() {
    const hasSecrets = selectedSecrets.size > 0;
    unscreenedHookCb.disabled = hasSecrets;
    if (hasSecrets) unscreenedHookCb.checked = false;
    unscreenedHookNote.textContent = hasSecrets
      ? "Disabled while secrets are bound (screening is mandatory)."
      : "Skips prompt-injection screening on incoming webhook payloads.";
  }

  function renderSecretCheckboxes() {
    if (availableSecrets.length === 0) {
      secretsListEl.replaceChildren(h("span", { className: "agent-vault-hint", text: "No Secrets Vault entries yet. Add secrets in Settings → Secrets Vault." }));
      return;
    }
    const nodes = availableSecrets.map((s) => {
      const cb = h("input", { type: "checkbox", value: s.name, checked: selectedSecrets.has(s.name) });
      cb.addEventListener("change", () => {
        if (cb.checked) selectedSecrets.add(s.name);
        else selectedSecrets.delete(s.name);
        syncUnscreenedHookGuard();
        markDirty();
      });
      return h("label", { className: "agent-auto-secret-chip" }, cb, h("code", { className: "mono", text: s.name }), h("span", { className: "agent-vault-badge", dataset: { tone: "muted" }, text: exposureLabel(s.exposure_mode) }));
    });
    secretsListEl.replaceChildren(...nodes);
  }
  const previewOut = h("p", { className: "agent-auto-menu-sub mono", hidden: true });
  const errorBox = h("p", { className: "agent-auto-error-box", role: "alert", hidden: true });

  const setError = (msg) => {
    const clean = String(msg || "").trim();
    errorBox.textContent = clean;
    errorBox.hidden = !clean;
    if (clean) previewOut.hidden = true;
  };
  const setPreview = (msg) => {
    const clean = String(msg || "").trim();
    previewOut.textContent = clean;
    previewOut.hidden = !clean;
    if (clean) errorBox.hidden = true;
  };

  const markDirty = () => { dirty = true; };
  for (const el of [nameInput, wsInput, cfgInput, preflightInput, promptInput, graphInput]) el.addEventListener("input", markDirty);
  for (const inp of trigSeg.inputs) {
    inp.addEventListener("change", () => {
      markDirty();
      const cur = cfgInput.value.trim();
      if (!cur || DEFAULT_TEMPLATE_SET.has(cur)) {
        cfgInput.value = TRIGGER_DEFAULTS[inp.value] || "{}";
      }
    });
  }

  const pickBtn = h("button", {
    type: "button",
    className: "btn btn-sm",
    text: "Browse…",
    on: {
      click: async () => {
        try {
          const res = await api.pickWorkspace(wsInput.value.trim(), "Select automation workspace");
          if (!res?.cancelled && (res?.canonical_path || res?.path)) {
            wsInput.value = res.canonical_path || res.path;
            markDirty();
          }
        } catch (err) {
          bridge?.showToast?.(err?.message || "Failed to pick folder.", true);
        }
      },
    },
  });

  function readDraft() {
    const trigType = trigSeg.inputs.find((i) => i.checked)?.value || "interval";
    let triggerConfig = {};
    try {
      triggerConfig = JSON.parse(cfgInput.value.trim() || "{}");
    } catch (_) {
      triggerConfig = null;
    }
    let graphSpec;
    const rawGraph = graphInput.value.trim();
    if (rawGraph) {
      try {
        graphSpec = JSON.parse(rawGraph);
      } catch (_) {
        return { error: "Invalid graph_spec JSON." };
      }
    }
    const draft = {
      name: nameInput.value.trim(),
      workspace_path: wsInput.value.trim(),
      trigger_type: trigType,
      trigger_config: triggerConfig,
      preflight_script: preflightInput.value.trim(),
      prompt: promptInput.value,
      secret_bindings: Array.from(selectedSecrets).sort(),
      allow_unscreened_webhook: selectedSecrets.size === 0 && Boolean(unscreenedHookCb.checked),
    };
    if (graphSpec !== undefined) draft.graph_spec = graphSpec;
    return draft;
  }

  const validateBtn = h("button", {
    type: "button",
    className: "btn btn-sm",
    text: "Validate & Preview",
    on: {
      click: async () => {
        const draft = readDraft();
        if (draft.error) return setError(draft.error);
        if (draft.trigger_config === null) return setError("Invalid trigger_config JSON.");
        if (validateAbort) validateAbort.abort();
        validateAbort = new AbortController();
        setPreview("Validating…");
        try {
          const res = await api.validateAutomation(draft, validateAbort.signal);
          if (!res.valid) {
            setError((res.errors || ["Invalid"]).join("; "));
            return;
          }
          const parts = ["✓ Valid draft"];
          if (Array.isArray(res.next_fire_times) && res.next_fire_times.length > 0) parts.push(`Next: ${res.next_fire_times[0]}`);
          if (res.watched_dir_count) parts.push(`Dirs: ${res.watched_dir_count}`);
          setPreview(parts.join("  "));
        } catch (err) {
          if (err?.name !== "AbortError") setError(err?.message || "Validation failed.");
        }
      },
    },
  });

  const saveBtn = h("button", {
    type: "button",
    className: "btn btn-primary btn-sm",
    text: "Save Draft",
    on: {
      click: async () => {
        const draft = readDraft();
        if (draft.error) return setError(draft.error);
        if (draft.trigger_config === null) return setError("Invalid trigger_config JSON.");
        saveBtn.disabled = true;
        try {
          let resp;
          if (editingId) {
            const patch = {
              name: draft.name,
              workspace_path: draft.workspace_path,
              trigger_type: draft.trigger_type,
              trigger_config_json: JSON.stringify(draft.trigger_config),
              preflight_script: draft.preflight_script,
              prompt: draft.prompt,
              secret_bindings: draft.secret_bindings,
              allow_unscreened_webhook: draft.allow_unscreened_webhook,
              graph_spec_json: graphInput.value.trim(),
            };
            resp = await api.patchAutomation(editingId, patch);
          } else {
            resp = await api.createAutomation(draft);
          }
          if (resp?.automation) {
            dirty = false;
            dirtyBar.hidden = true;
            setError("");
            await onSaved?.(resp.automation);
          }
        } catch (err) {
          setError(err?.message || "Failed to save automation.");
        } finally {
          saveBtn.disabled = false;
        }
      },
    },
  });

  const guidedTipBtn = onGuideAutomation
    ? h("div", { className: "agent-auto-field-stack" },
      h("button", {
        type: "button",
        className: "btn btn-sm",
        text: "Switch to Guided Setup",
        on: { click: () => { dirty = false; dirtyBar.hidden = true; onGuideAutomation(); } },
      })
    )
    : null;

  const el = h(
    "section",
    { className: "agent-auto-view", dataset: { view: "form", active: "false" }, hidden: true },
    h(
      "div",
      { className: "agent-auto-form-grid" },
      guidedTipBtn,
      h("label", { for: "agent-auto-name" }, h("span", { className: "agent-field-label", text: "Name" }), nameInput),
      h("div", { className: "agent-auto-field-stack" }, h("label", { for: "agent-auto-ws", className: "agent-field-label", text: "Workspace" }), h("div", { className: "agent-auto-input-row" }, wsInput, pickBtn)),
      h("div", { className: "agent-auto-field-stack" }, trigLabel, trigSeg.groupEl),
      h("label", null, h("span", { className: "agent-field-label", text: "Trigger Config (JSON)" }), cfgInput),
      h("div", { className: "agent-auto-field-stack" },
        h("label", null, h("span", { className: "agent-field-label", text: "Preflight Script (optional)" }), preflightInput),
        h("span", { className: "agent-vault-hint", text: "Exit 0 runs, exit 2 skips quietly, any other non-zero fails." })
      ),
      h("label", null, h("span", { className: "agent-field-label", text: "Prompt" }), promptInput),
      graphDetails,
      h("fieldset", { className: "agent-vault-fieldset" }, h("legend", { text: "Secret Bindings (optional)" }), secretsListEl),
      h("div", { className: "agent-auto-field-stack" },
        h("label", { for: "agent-auto-unscreened-hook", className: "agent-vault-radio-opt" }, unscreenedHookCb, h("span", { text: "Allow unscreened webhook payloads" })),
        unscreenedHookNote
      ),
      errorBox,
      previewOut
    ),
    h(
      "div",
      { className: "agent-drawer-foot" },
      dirtyBar,
      h(
        "div",
        { className: "agent-row-actions" },
        h("button", { type: "button", className: "btn btn-sm", text: "Cancel", on: { click: () => { if (dirty) dirtyBar.hidden = false; else onCancel?.(); } } }),
        validateBtn,
        saveBtn
      )
    )
  );

  function load(existing) {
    dirty = false;
    dirtyBar.hidden = true;
    setError("");
    setPreview("");
    editingId = existing?.id || "";
    nameInput.value = existing?.name || "";
    wsInput.value = existing?.workspace_path || store.getState().activeSession?.workspace_root || "";
    const tType = existing?.trigger_type || "interval";
    for (const inp of trigSeg.inputs) inp.checked = inp.value === tType;
    cfgInput.value = existing?.trigger_config_json || TRIGGER_DEFAULTS[tType] || '{"every":"5m"}';
    preflightInput.value = existing?.preflight_script || "";
    promptInput.value = existing?.prompt || "";
    const rawGraph = String(existing?.graph_spec_json || "").trim();
    if (rawGraph) {
      try {
        graphInput.value = JSON.stringify(JSON.parse(rawGraph), null, 2);
      } catch (_) {
        graphInput.value = rawGraph;
      }
      graphDetails.open = true;
    } else {
      graphInput.value = "";
      graphDetails.open = false;
    }
    selectedSecrets.clear();
    try {
      const parsed = JSON.parse(existing?.secret_bindings_json || "[]");
      if (Array.isArray(parsed)) for (const n of parsed) selectedSecrets.add(String(n));
    } catch (_) {}
    unscreenedHookCb.checked = Boolean(existing?.allow_unscreened_webhook);
    syncUnscreenedHookGuard();
    renderSecretCheckboxes();
    api.listSecrets?.().then((res) => {
      availableSecrets = Array.isArray(res?.secrets) ? res.secrets : [];
      renderSecretCheckboxes();
    }).catch(() => {});
    saveBtn.textContent = editingId ? "Save Changes" : "Save Draft";
  }

  return {
    el,
    load,
    isEditing: () => Boolean(editingId),
    isDirty: () => dirty,
    requestDiscardConfirm: () => { dirtyBar.hidden = false; },
  };
}
