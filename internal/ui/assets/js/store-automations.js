/**
 * Automation state slice spread into createAgentStore() to keep store.js under 499 lines.
 */

export function createAutomationStoreSlice(state, emit) {
  state.automationsById = new Map();
  state.automationSummary = null;
  state.automationRunsById = new Map();
  state.globalWatermarkSeq = 0;
  state.includeAutomationRuns = false;
  state.automationsDrawerOpen = false;
  state.activeAutomationId = "";

  function setAutomations(list, summary = null) {
    const next = new Map();
    for (const item of Array.isArray(list) ? list : []) {
      if (item?.ID || item?.id) {
        const norm = normalizeAutomation(item);
        next.set(norm.id, norm);
      }
    }
    state.automationsById = next;
    if (summary && typeof summary === "object") state.automationSummary = { ...summary };
    emit("automations");
  }

  function upsertAutomation(item) {
    if (!item?.ID && !item?.id) return;
    const norm = normalizeAutomation(item);
    state.automationsById.set(norm.id, norm);
    emit("automations");
  }

  function removeAutomation(id) {
    if (state.automationsById.delete(id)) {
      if (state.activeAutomationId === id) state.activeAutomationId = "";
      emit("automations");
    }
  }

  function setAutomationSummary(summary) {
    if (!summary || typeof summary !== "object") return;
    state.automationSummary = { ...summary };
    emit("automations");
  }

  function setIncludeAutomationRuns(include) {
    state.includeAutomationRuns = Boolean(include);
    emit("sessions");
  }

  function setAutomationsDrawerOpen(open) {
    state.automationsDrawerOpen = Boolean(open);
    emit("automations");
  }

  function setGlobalWatermarkSeq(seq) {
    if (Number.isInteger(seq) && seq >= 0) state.globalWatermarkSeq = seq;
  }

  function hasActiveAutomationRun() {
    if ((state.automationSummary?.active_runs || 0) > 0) return true;
    for (const r of state.automationRunsById.values()) {
      if (r.status === "queued" || r.status === "running") return true;
    }
    return false;
  }

  function applyAutomationSseEvent(eventType, payload, seq) {
    if (Number.isInteger(seq) && seq >= 0) state.globalWatermarkSeq = seq;
    if (eventType === "automation.run.updated" && payload?.run_id) {
      state.automationRunsById.set(payload.run_id, { ...(state.automationRunsById.get(payload.run_id) || {}), ...payload });
    }
    emit("automations");
  }

  return {
    setAutomations,
    upsertAutomation,
    removeAutomation,
    setAutomationSummary,
    setIncludeAutomationRuns,
    setAutomationsDrawerOpen,
    setGlobalWatermarkSeq,
    hasActiveAutomationRun,
    applyAutomationSseEvent,
  };
}

export function normalizeAutomation(raw) {
  if (!raw || typeof raw !== "object") return raw;
  return {
    id: raw.id ?? raw.ID ?? "",
    name: raw.name ?? raw.Name ?? "",
    description: raw.description ?? raw.Description ?? "",
    enabled: Boolean(raw.enabled ?? raw.Enabled),
    workspace_path: raw.workspace_path ?? raw.WorkspacePath ?? "",
    trigger_type: raw.trigger_type ?? raw.TriggerType ?? "",
    trigger_config_json: raw.trigger_config_json ?? raw.TriggerConfigJSON ?? "{}",
    prompt: raw.prompt ?? raw.Prompt ?? "",
    graph_spec_json: raw.graph_spec_json ?? raw.GraphSpecJSON ?? "",
    secret_bindings_json: raw.secret_bindings_json ?? raw.SecretBindingsJSON ?? "[]",
    session_mode: raw.session_mode ?? raw.SessionMode ?? "ephemeral",
    policy_mode: raw.policy_mode ?? raw.PolicyMode ?? "sandbox-auto",
    preflight_script: raw.preflight_script ?? raw.PreflightScript ?? "",
    no_agent: Boolean(raw.no_agent ?? raw.NoAgent),
    checkpoint_git: Boolean(raw.checkpoint_git ?? raw.CheckpointGit),
    allow_unscreened_webhook: Boolean(raw.allow_unscreened_webhook ?? raw.AllowUnscreenedWebhook),
    idle_timeout_sec: raw.idle_timeout_sec ?? raw.IdleTimeoutSec ?? 600,
    retention_runs: raw.retention_runs ?? raw.RetentionRuns ?? 20,
    max_runs_per_hour: raw.max_runs_per_hour ?? raw.MaxRunsPerHour ?? 12,
    max_steps: raw.max_steps ?? raw.MaxSteps ?? 0,
    max_tokens_in: raw.max_tokens_in ?? raw.MaxTokensIn ?? 0,
    max_tokens_out: raw.max_tokens_out ?? raw.MaxTokensOut ?? 0,
    max_attempts: raw.max_attempts ?? raw.MaxAttempts ?? 0,
    notify_policy: raw.notify_policy ?? raw.NotifyPolicy ?? "always",
    allow_on_battery: Boolean(raw.allow_on_battery ?? raw.AllowOnBattery),
    webhook_slug: raw.webhook_slug ?? raw.WebhookSlug ?? null,
    webhook_secret_gen: raw.webhook_secret_gen ?? raw.WebhookSecretGen ?? 0,
    spec_sha256: raw.spec_sha256 ?? raw.SpecSHA256 ?? "",
    consecutive_failures: raw.consecutive_failures ?? raw.ConsecutiveFailures ?? 0,
    auto_paused_reason: raw.auto_paused_reason ?? raw.AutoPausedReason ?? null,
    revision: raw.revision ?? raw.Revision ?? 1,
    updated_at: raw.updated_at ?? raw.UpdatedAt ?? "",
  };
}
