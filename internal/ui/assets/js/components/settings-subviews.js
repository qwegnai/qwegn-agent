/**
 * Drill-down subviews for Agent Settings:
 * Tool Permissions, Network Access Rules, Browser Actuation Permissions, and Environment Variables.
 */

import { h, iconSvg, replaceContent } from "../dom.js";
import { createVaultSubview } from "./settings-vault.js";

const FORBIDDEN_ENV_KEYS = new Set([
  "QWG_API_KEY", "QWG_AGENT_TOKEN", "QWEN_API_KEY", "BASH_ENV", "ENV", "ZDOTDIR", "IFS", "SHELLOPTS",
  "NODE_OPTIONS", "PYTHONPATH", "PYTHONSTARTUP", "PYTHONDONTWRITEBYTECODE", "RUBYOPT", "PERL5OPT",
  "HOME", "PATH", "TMPDIR", "GOCACHE", "GOPATH", "GOMODCACHE",
  "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME",
  "GIT_SSH_COMMAND", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_NOSYSTEM", "GIT_TERMINAL_PROMPT",
  "NO_COLOR", "TERM", "LC_ALL", "LANG",
  "GOFLAGS", "DEVELOPER_DIR", "SDKROOT",
  "EXA_API_KEY", "TAVILY_API_KEY", "BRAVE_SEARCH_API_KEY", "SEARXNG_URL",
]);

function validateEnvKey(key) {
  if (!key) return "Enter an uppercase variable name (e.g. MY_CONFIG_FLAG).";
  if (!/^[A-Z0-9_]+$/.test(key)) return "Use only A–Z, 0–9, and underscores.";
  if (key.startsWith("QWG_") || key.startsWith("DYLD_") || key.startsWith("LD_") || key.startsWith("BASH_FUNC_") || FORBIDDEN_ENV_KEYS.has(key)) {
    return `${key} is reserved or blocked by sandbox policy.`;
  }
  return "";
}

function createSubviewShell(id, title, onBack) {
  const backBtn = h("button", { type: "button", className: "btn btn-sm", on: { click: onBack } }, h("span", { "aria-hidden": "true", className: "agent-inline-icon" }, iconSvg("chevron-left")), "Back");
  const heading = h("h2", { id: `${id}-title`, className: "agent-subview-title", tabindex: "-1", text: title });
  const body = h("div", { className: "agent-field-row" });
  const root = h(
    "section",
    { id: `agent-subview-${id}`, className: "agent-settings-view", dataset: { active: "false" }, inert: true, "aria-labelledby": `${id}-title` },
    h("div", { className: "agent-subview-head" }, backBtn, heading),
    body
  );
  return { root, heading, body };
}

function renderRuleList(items, emptyText) {
  if (!Array.isArray(items) || items.length === 0) {
    return h("p", { className: "agent-env-empty", text: emptyText });
  }
  return h("ul", { className: "agent-rule-list", role: "list" }, items.map((r) => h("li", { className: "agent-rule-item mono", text: r })));
}

function copySnippetButton(id, label, getText, onCopied) {
  const codeEl = h("code", { id, className: "sr-only" });
  const btn = h("button", {
    type: "button",
    className: "btn btn-sm",
    text: label,
    on: {
      click: async () => {
        const snippet = getText();
        codeEl.textContent = snippet;
        try {
          await navigator.clipboard.writeText(snippet);
          onCopied("Policy snippet copied.");
        } catch (_) {
          onCopied("Edit ~/.qwg/agent/settings.json directly to update locked rules.");
        }
      },
    },
  });
  return h("span", { className: "agent-copy-wrap" }, btn, codeEl);
}

export function createSettingsSubviews({ api, store, onBack, onOpenVault, onVaultSummaryChange, onEnvDeltaChange, onAnnounce }) {
  const toolsView = createSubviewShell("tools", "Tool Permissions", onBack);
  const netView = createSubviewShell("network", "Network Access Rules", onBack);
  const browserView = createSubviewShell("browser", "Browser Actuation Permissions", onBack);
  const envView = createSubviewShell("env", "Plain Environment Variables (Non-Secret)", onBack);
  const vaultView = createVaultSubview({ api, onBack, onAnnounce, onSummaryChange: onVaultSummaryChange });

  let envSnapshot = [];
  let pendingSet = new Map();
  let pendingDelete = new Set();
  let newRows = [];
  let envErrorCount = 0;

  function emitEnvDelta() {
    onEnvDeltaChange({ set: Object.fromEntries(pendingSet), del: Array.from(pendingDelete), hasErrors: envErrorCount > 0 });
  }

  function validateDraftEnvRow(keyVal, valStr) {
    const keyErr = validateEnvKey(keyVal);
    if (keyErr) return keyErr;
    if (new TextEncoder().encode(valStr).byteLength > 8192) return "Value must be <= 8 KiB.";
    return "";
  }

  function renderEnvSubview(settings) {
    const allowlist = Array.isArray(settings?.locked?.shell_env_allowlist) ? settings.locked.shell_env_allowlist : [];
    const listEl = h("ul", { id: "agent-env-editor-list", className: "agent-env-list", role: "list" });

    const rows = [];
    for (const entry of envSnapshot) {
      if (pendingDelete.has(entry.key)) continue;
      const valLabel = pendingSet.has(entry.key) ? "Modified (will save)" : "Saved (masked)";
      rows.push(
        h(
          "li",
          { className: "agent-env-item" },
          h(
            "div",
            { className: "agent-env-item-row" },
            h("code", { className: "mono agent-env-key", text: entry.key }),
            h("span", { className: "agent-setting-row-desc agent-env-val", text: valLabel }),
            h("button", {
              type: "button",
              className: "btn btn-danger btn-sm",
              "aria-label": `Remove ${entry.key}`,
              text: "Remove",
              on: {
                click: () => {
                  pendingDelete.add(entry.key);
                  pendingSet.delete(entry.key);
                  emitEnvDelta();
                  renderEnvSubview(settings);
                  onAnnounce(`${entry.key} marked for removal. Save Settings to apply.`);
                },
              },
            })
          )
        )
      );
    }

    envErrorCount = 0;
    for (const draft of newRows) {
      const keyInput = h("input", {
        type: "text",
        className: "input mono select-sm agent-env-key",
        placeholder: "KEY_NAME",
        value: draft.key,
        autocorrect: "off",
        autocapitalize: "none",
        spellcheck: false,
        "aria-label": "Environment variable name",
      });
      const valInput = h("input", {
        type: draft.reveal ? "text" : "password",
        className: "input mono select-sm agent-env-val",
        placeholder: "Value",
        value: draft.value,
        autocorrect: "off",
        autocapitalize: "none",
        spellcheck: false,
        "aria-label": draft.key ? `Value for ${draft.key}` : "Environment variable value",
      });
      const errEl = h("span", { className: "agent-field-error", hidden: !draft.error, text: draft.error || "" });
      const errId = `agent-env-err-${draft.id}`;
      errEl.id = errId;
      if (draft.error) {
        envErrorCount += 1;
        keyInput.setAttribute("aria-invalid", "true");
        keyInput.setAttribute("aria-describedby", errId);
      }
      const delBtn = h("button", {
        type: "button",
        className: "btn btn-danger btn-sm",
        "aria-label": `Discard ${draft.key || "new variable"}`,
        text: "×",
        on: {
          click: () => {
            if (draft.key) pendingSet.delete(draft.key);
            newRows = newRows.filter((r) => r.id !== draft.id);
            emitEnvDelta();
            renderEnvSubview(settings);
          },
        },
      });

      const syncDraft = (validateNow) => {
        const prevKey = draft.key;
        const nextKey = keyInput.value.trim().toUpperCase();
        keyInput.value = nextKey;
        draft.key = nextKey;
        draft.value = valInput.value;
        if (prevKey && prevKey !== nextKey) pendingSet.delete(prevKey);
        if (validateNow) {
          draft.error = validateDraftEnvRow(nextKey, draft.value);
          errEl.hidden = !draft.error;
          errEl.textContent = draft.error;
          if (draft.error) {
            keyInput.setAttribute("aria-invalid", "true");
            keyInput.setAttribute("aria-describedby", errId);
          } else {
            keyInput.removeAttribute("aria-invalid");
            keyInput.removeAttribute("aria-describedby");
          }
          envErrorCount = newRows.filter((r) => Boolean(r.error)).length;
        } else {
          draft.error = "";
          errEl.hidden = true;
          keyInput.removeAttribute("aria-invalid");
          keyInput.removeAttribute("aria-describedby");
          envErrorCount = newRows.filter((r) => Boolean(r.error)).length;
        }
        if (nextKey && !validateDraftEnvRow(nextKey, draft.value)) {
          pendingDelete.delete(nextKey);
          pendingSet.set(nextKey, draft.value);
        }
        emitEnvDelta();
      };

      keyInput.addEventListener("input", () => syncDraft(false));
      keyInput.addEventListener("blur", () => syncDraft(true));
      valInput.addEventListener("input", () => syncDraft(false));
      valInput.addEventListener("blur", () => syncDraft(true));

      rows.push(h("li", { className: "agent-env-item" }, h("div", { className: "agent-env-item-row" }, keyInput, valInput, delBtn), errEl));
    }

    const vaultCallout = h("div", { className: "agent-vault-callout" },
      h("span", { text: "Need to store API keys or tokens safely? Use the write-only Secrets Vault instead." }),
      h("button", { type: "button", className: "btn btn-sm", text: "Open Secrets Vault", on: { click: () => onOpenVault?.() } })
    );
    if (rows.length === 0) {
      replaceContent(envView.body, [
        vaultCallout,
        h("p", { className: "agent-env-empty", text: "No plain environment variables saved yet." }),
        h("button", { type: "button", className: "btn btn-primary btn-sm", text: "+ Add variable", on: { click: () => addNewEnvRow(settings) } }),
        h("p", { className: "agent-setting-row-desc", text: `Pass-through host keys (disk-locked): ${allowlist.length ? allowlist.join(", ") : "(none)"}` }),
      ]);
      return;
    }

    replaceContent(listEl, rows);
    replaceContent(envView.body, [
      vaultCallout,
      h("p", { className: "agent-setting-row-desc", text: "Values are stored in ~/.qwg/agent/settings.json (0600) and masked on read. Sandbox-managed keys (HOME, PATH, TMPDIR, etc.) are blocked." }),
      listEl,
      h("button", { type: "button", className: "btn btn-sm", text: "+ Add variable", on: { click: () => addNewEnvRow(settings) } }),
      h("p", { className: "agent-setting-row-desc", text: `Pass-through host keys (disk-locked): ${allowlist.length ? allowlist.join(", ") : "(none)"}` }),
    ]);
  }

  let nextRowId = 1;
  function addNewEnvRow(settings) {
    newRows.push({ id: nextRowId++, key: "", value: "", reveal: false, error: "" });
    renderEnvSubview(settings);
    emitEnvDelta();
  }

  function renderAllowRuleList(host, rules, emptyText, onRevoke, errMsg) {
    if (errMsg) {
      replaceContent(host, [h("p", { className: "agent-field-error", text: errMsg })]);
      return;
    }
    if (rules.length === 0) {
      replaceContent(host, [h("p", { className: "agent-env-empty", text: emptyText })]);
      return;
    }
    replaceContent(host, [
      h(
        "ul",
        { className: "agent-rule-list", role: "list" },
        rules.map((r) =>
          h(
            "li",
            { className: "agent-rule-item" },
            h("code", { className: "mono", text: `${r.tool_name}: ${r.pattern}${r.scope_level === "subcommand" ? " \u00b7 subcommand scope" : ""}` }),
            h("button", {
              type: "button",
              className: "btn btn-danger btn-sm",
              "aria-label": `Revoke ${r.tool_name} ${r.pattern}`,
              text: "Revoke",
              on: { click: () => onRevoke(r) },
            })
          )
        )
      ),
    ]);
  }

  async function renderToolsSubview(settings) {
    const tr = settings?.locked?.tool_rules || {};
    const sid = store.getState().activeSessionId;
    const sessionHost = h("div", { className: "agent-field-row" }, h("p", { className: "agent-env-empty", text: sid ? "Loading session allow rules…" : "Open a session to inspect or revoke session allow rules." }));
    const workspaceHost = h("div", { className: "agent-field-row" }, h("p", { className: "agent-env-empty", text: sid ? "Loading workspace allow rules…" : "Open a session to inspect or revoke workspace allow rules." }));
    replaceContent(toolsView.body, [
      h("p", { className: "agent-locked-note mono" }, h("span", { "aria-hidden": "true", className: "agent-inline-icon" }, iconSvg("lock")), " Disk tool_rules (deny / ask / allow) are edited in ~/.qwg/agent/settings.json."),
      h("h3", { className: "agent-field-label", text: "Deny rules" }),
      renderRuleList(tr.deny, "No custom deny rules."),
      h("h3", { className: "agent-field-label", text: "Ask rules" }),
      renderRuleList(tr.ask, "No custom ask rules."),
      h("h3", { className: "agent-field-label", text: "Allow rules" }),
      renderRuleList(tr.allow, "No default allow rules."),
      h("h3", { className: "agent-field-label", text: "Active session approvals" }),
      sessionHost,
      h("h3", { className: "agent-field-label", text: "Workspace approvals (this repo)" }),
      workspaceHost,
    ]);
    if (!sid) return;
    const [sessRes, wsRes] = await Promise.allSettled([
      api.listSessionAllowRules(sid),
      api.listWorkspaceAllowRules(sid),
    ]);
    const sessRules = sessRes.status === "fulfilled" && Array.isArray(sessRes.value?.rules) ? sessRes.value.rules : [];
    const sessErr = sessRes.status === "rejected" ? sessRes.reason?.message || "Failed to load session allow rules." : "";
    renderAllowRuleList(sessionHost, sessRules, "No session allow rules saved yet.", async (r) => {
      try {
        await api.deleteSessionAllowRule(sid, r.id);
        onAnnounce(`Revoked ${r.tool_name} allow rule.`);
        renderToolsSubview(settings);
      } catch (err) {
        onAnnounce(err?.message || "Failed to revoke rule.", "assertive");
      }
    }, sessErr);
    const wsRules = wsRes.status === "fulfilled" && Array.isArray(wsRes.value?.rules) ? wsRes.value.rules : [];
    const wsErr = wsRes.status === "rejected" ? wsRes.reason?.message || "Failed to load workspace allow rules." : "";
    renderAllowRuleList(workspaceHost, wsRules, "No workspace allow rules saved for this repo yet.", async (r) => {
      try {
        await api.deleteWorkspaceAllowRule(sid, r.id);
        onAnnounce(`Revoked workspace ${r.tool_name} allow rule.`);
        renderToolsSubview(settings);
      } catch (err) {
        onAnnounce(err?.message || "Failed to revoke workspace rule.", "assertive");
      }
    }, wsErr);
  }

  function renderNetworkSubview(settings) {
    const l = settings?.locked || {};
    replaceContent(netView.body, [
      h("p", { className: "agent-locked-note mono" }, h("span", { "aria-hidden": "true", className: "agent-inline-icon" }, iconSvg("lock")), " Network rules are disk-locked in ~/.qwg/agent/settings.json."),
      h("h3", { className: "agent-field-label", text: "Allowed domains (web_domain_allowlist)" }),
      renderRuleList(l.web_domain_allowlist, "All public domains allowed (SSRF still blocked)."),
      h("h3", { className: "agent-field-label", text: "Denied domains (web_domain_denylist)" }),
      renderRuleList(l.web_domain_denylist, "No denied domains configured."),
      h("p", { className: "agent-setting-row-desc mono", text: `web_search_endpoint: ${l.web_search_endpoint || "(none)"}` }),
      h("p", { className: "agent-setting-row-desc mono", text: `max_download_bytes: ${l.max_download_bytes || 0}` }),
      copySnippetButton("agent-net-snippet", "Copy JSON snippet", () => JSON.stringify({ locked: { web_domain_allowlist: l.web_domain_allowlist || [], web_domain_denylist: l.web_domain_denylist || [] } }, null, 2), onAnnounce),
    ]);
  }

  function renderBrowserSubview(settings) {
    const l = settings?.locked || {};
    replaceContent(browserView.body, [
      h("p", { className: "agent-locked-note mono" }, h("span", { "aria-hidden": "true", className: "agent-inline-icon" }, iconSvg("lock")), " Browser URL rules are disk-locked in ~/.qwg/agent/settings.json."),
      h("div", { className: "agent-drill-row" }, h("div", { className: "agent-setting-row-copy" }, h("span", { className: "agent-setting-row-title", text: "Execute URLs" }), h("span", { className: "agent-setting-row-desc", text: "Allow/deny agent browser actuation access to specific URLs." })), h("span", { className: "agent-count-badge mono", text: String((l.browser_url_allowlist?.length || 0) + (l.browser_url_denylist?.length || 0)) })),
      renderRuleList(l.browser_url_allowlist, "Allowlist empty (all non-denied URLs governed by approval mode)."),
      renderRuleList(l.browser_url_denylist, "No denied browser URLs."),
      h("div", { className: "agent-drill-row" }, h("div", { className: "agent-setting-row-copy" }, h("span", { className: "agent-setting-row-title", text: "Download files" }), h("span", { className: "agent-setting-row-desc", text: "Checks browser_url_* and web_domain_* rules before saving." })), h("span", { className: "agent-count-badge mono", text: String((l.web_domain_allowlist?.length || 0) + (l.web_domain_denylist?.length || 0)) })),
      copySnippetButton("agent-browser-snippet", "Copy JSON snippet", () => JSON.stringify({ locked: { browser_url_allowlist: l.browser_url_allowlist || [], browser_url_denylist: l.browser_url_denylist || [] } }, null, 2), onAnnounce),
    ]);
  }

  return {
    views: { tools: toolsView, network: netView, browser: browserView, env: envView, vault: vaultView },
    resetEnvDrafts(settings) {
      envSnapshot = Array.isArray(settings?.ergonomic?.shell_env_vars_masked) ? settings.ergonomic.shell_env_vars_masked : [];
      pendingSet = new Map();
      pendingDelete = new Set();
      newRows = [];
      envErrorCount = 0;
      emitEnvDelta();
    },
    open(name, settings, opts = {}) {
      if (name === "tools") renderToolsSubview(settings);
      else if (name === "network") renderNetworkSubview(settings);
      else if (name === "browser") renderBrowserSubview(settings);
      else if (name === "vault") {
        vaultView.reset();
        vaultView.refresh();
        if (opts.addNew) vaultView.openAdd();
      } else if (name === "env") {
        if (opts.addNew) addNewEnvRow(settings);
        else renderEnvSubview(settings);
      }
    },
    getEnvDelta() {
      return { set: Object.fromEntries(pendingSet), del: Array.from(pendingDelete), hasErrors: newRows.some((r) => Boolean(validateDraftEnvRow(r.key, r.value)) && (r.key || r.value)) };
    },
  };
}
