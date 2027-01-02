# 07 — Background Automations & Triggers

## 1. Overview & Architecture

`qwegn-agent` implements macOS-native background automations in the daemon-owned `internal/automation` (L4.5) package, keeping all scheduling, `fsnotify`/`kqueue` watches, HMAC-authenticated local webhooks, unattended Seatbelt enforcement, and dry-run permission harvesting independent of browser tabs.

### Dependencies (Scoped Strictly to `internal/automation`)
- `github.com/expr-lang/expr` (`expr`, `expr/ast`, `expr/vm`) — DoS-hardened boolean filter expressions.
- `github.com/fsnotify/fsnotify` — single shared `kqueue` watcher with directory refcounting.
- `github.com/robfig/cron/v3` — standard 5-field cron parsing with IANA timezones.

## 2. Schema v6 (`state.db`)

Schema v6 adds:
- `sessions.origin` (`'interactive' | 'automation'`, default `'interactive'`). `GET /v1/agent/sessions` filters to `origin = 'interactive'` unless `?include_automations=true`.
- `automations`: definition, trigger config, `policy_mode` (`'read-only' | 'sandbox-auto'`), `execution_scope` (`'sandbox'`), `preflight_script`, `no_agent`, `checkpoint_git`, `allow_unscreened_webhook`, `webhook_slug`, `webhook_secret_gen`, `spec_sha256`, `consecutive_failures`, `auto_paused_reason`, and soft-delete `deleted_at`.
- `automation_grants`: two-tier permission grants (`status`: `'active' | 'candidate'`, `harvested_from`: `'dry_run_session' | 'dry_run_once' | 'user_manual'`).
- `scheduler_jobs`: durable next-run scheduling state (`grace_ms`, `misfire_policy`: `'run_once' | 'skip'`, `state`: `'active' | 'paused' | 'completed' | 'expired'`).
- `automation_runs`: queued/running/terminal run ledger with `UNIQUE` duplicate-trigger protection and hourly event rate limits.
- `automation_steps`: 4-step pipeline records (`git_checkpoint`, `preflight`, `agent_turn`, `notify`) with `output_blob_sha256` protected from blob GC.

## 2b. Schema v14 (Phase 0 budgets & retry)

Schema v14 adds to `automations`: `max_steps` (0–100, 0 = unbounded), `max_tokens_in`, `max_tokens_out` (0 = unbounded, judged on **per-turn delta** vs the session's turn-start baseline, never on cumulative counters), and `max_attempts` (0–5, 0 = default 2; budget edits are executable fields — they recompute `spec_sha256` and auto-disable). It widens `notify_policy` to `always | on_error | on_change | silent | never` (the tool already advertised `on_change`/`silent`; the DB previously rejected them) and adds `next_attempt_at_ms` to `automation_runs`.

Retry semantics: only transient `agent_turn` failures (`IDLE_TIMEOUT`, `TURN_START_FAILED`, `SESSION_CREATE_FAILED`, `STORE_ERROR`) are retried; policy denials, preflight failures, screening blocks, and budget/step caps are terminal. Requeue reuses the **same run row** (resets `started_at`/`finished_at`, clears the attempt's steps and error), with exponential backoff 30s→5m and a claim filter on `next_attempt_at_ms` and `attempt < max_attempts`. `FinalizeAutomationRun` and `notify` are deferred until terminal exhaustion/cancellation, so `consecutive_failures` and auto-pause count only exhausted runs. Interval triggers anchor on `last_scheduled_ms` by whole durations (wall clock), coalescing missed intervals.

## 3. Guided Authoring & Post-Prefix Tool

- Built-in skill `builtin://automation/SKILL.md` (`config.WithBuiltinSkills()`) guides users via `ask_user` cards.
- Post-prefix tool `manage_automation` (registered outside the frozen 8-tool Radix KV prefix) exposes `validate`, `create`, `update_draft`, `list`, and `get` only. It never exposes `enable` or synchronous `dry_run`, is disabled in unattended runs, and blocks `update_draft` when an automation is enabled.
- All created/edited automations save **disabled**. Editing executable fields auto-disables the automation and recomputes `spec_sha256`.

## 4. Dry-Run Permission Harvesting & Human Enable

- `POST /v1/agent/automations/{id}/dry-run` opens an interactive `ModeAsk` session (`origin = 'automation'`).
- On completion, `HarvestDryRunGrants` persists:
  - `approved_session` (`session_allow_rules`) -> `active` grants.
  - `approved_once` approvals -> `candidate` grants (1-click promotion via `/grants/{grant_id}/promote`).
  - Blank patterns, wildcards, bare `call_mcp_tool`, and persistence vectors are rejected by `policy.SanitizeHarvestedPattern`.
- `POST /v1/agent/automations/{id}/enable` requires TOCTOU `expected_spec_sha256` matching the persisted hash (`409 CONFLICT` on mismatch).

## 5. Unattended Sandbox Seal & Concurrency

- `EvalRequest.Unattended = true` forces `ExecutionScope = sandbox`, clamps mode to `ModeReadOnly` or `ModeSandboxAuto`, ignores global `sandbox_enabled: false`, denies outside-workspace file access (`UNATTENDED_HOST_ACCESS_DENIED`), requires explicit per-tool `call_mcp_tool:<server>/<tool>` grants for mutating external MCP calls, and converts every `DecisionAsk` to `DecisionDeny` (`UNATTENDED_PERMISSION_REQUIRED`) in both `Evaluate` and `EvaluateBatch`.
- Subagents inherit parent `unattended`, `autopilot`, and `grants`; `role: "code"` nodes in `delegate_task` are always pinned to Seatbelt (`HostExec: false`, `ReadOnlyWorkspace: true` by default) and fail closed to `failure_class = 'blocked_policy'` on any `DecisionAsk` (see [10-execution-graphs.md](./10-execution-graphs.md)).
- `ask_user` fast-fails with `UNATTENDED_NO_USER_PRESENT`.
- Ergonomic setting `max_concurrent_automations` defaults to `1` (`1..8`). Background workers yield while any interactive session turn is active (`HasInteractiveActiveRun()`) and auto-pause an automation after 3 consecutive failures.

## 6. Triggers, Webhooks & Security

- **Scheduler:** 20s wall-clock ticker + `POST /v1/agent/system/wake` (`low_power` flag updates battery-aware scheduling).
- **`fs_watch`:** `os.Lstat` walk (never follows directory symlinks), mandatory auto-ignores (`.git`, `.qwg`, `node_modules`, `out`, `vendor`, `dist`, `.DS_Store`, `*.tmp`, `*.swp`, `*~`), max `128` dirs/automation, global cap `min(256, max(64, softNofile/4))`, `750ms` debounce, active run suppression + `5s` post-run cooldown.
- **Safe `expr`:** `len <= 512`, `..` range operator banned, `expr.DisableAllBuiltins()`, `expr.MaxNodes(64)`, `expr.AsBool()`, registered O(N) scalar helpers (`hasPrefix`, `hasSuffix`, `contains`, `lower`, `upper`, `trim`, `strLen`, `matchesGlob`).
- **Webhooks (`POST /v1/agent/webhooks/{slug}`):** strict pre-mux route check (`p == path.Clean(p)`, single segment) preserves loopback Host checks, exempts Bearer/Origin/strict-JSON CT, verifies HMAC-SHA256 derived from `0o600` `<dataDir>/webhook_master.key` + `(automation_id, webhook_secret_gen)` (`±300s` skew), charges replay cache and `10 req/min` rate limit **only after** HMAC succeeds, screens `12_000`-rune chunks fail-closed via `RerankScreen` (unless `allow_unscreened_webhook = true`), and escapes `</untrusted_trigger_payload`.

## 7. Global SSE (`/v1/agent/events`) & WebUI

- `EventHub` maintains a dedicated `globalRing` (`SubscribeGlobal` / `GlobalSnapshotSeq`), omitting `session_id` when empty so payload `session_id` fields are preserved.
- Separate quota `defaultMaxGlobalSSEConns = 8` with `429 Retry-After`.
- Embedded WebUI opens `/v1/agent/events` on-demand (while the Automations drawer is open or a run is active) and piggybacks summary refreshes onto the 15s health poll.

## Secrets Vault Integration (Spec 08)
- `automations.secret_bindings_json` binds named Vault secrets and is hashed canonically into `spec_sha256` (`SecretBindingsSnapshot`: `{name, secret_id, exposure_mode, allowed_hosts, allowed_bins}`).
- Deleting a referenced secret or widening its `exposure_mode`, `allowed_hosts`, or `allowed_bins` transactionally auto-disables referencing automations, revokes stale secret grants, and recomputes `spec_sha256` so stale `/enable` requests fail with `409 Conflict`.
- Dry-run grant harvesting forces `status = "candidate"` for all `vault_http`, `run_shell_with_secrets`, `use_secret`, and `secret:*` patterns — even when approved for the dry-run session (`approved_session`).
- `allow_unscreened_webhook = true` is rejected when `secret_bindings` is non-empty.
- `env`-mode secrets are rejected on unattended enable/execution unless disk-locked `locked.allow_unattended_env_secrets = true`.
- `preflight_script` receives **zero** Vault secrets; `agent_turn` outcomes, permission hits, and summaries are scrubbed through the run's isolated `vault.SessionRedactor`.
- Guided setup (`+ New Automation` / `builtin://automation/SKILL.md`) derives `trigger_type` and plain-English preflight rules automatically (event filter, Seatbelt `preflight_script` exit `0`/`2`, or Step-1 `vault_http` check when secrets are needed) and requires a plain-English Pre-Save Review confirmation via `ask_user` before creating a disabled draft.
- Session-scoped secrets (`scope = 'session'`) cannot be bound to automations.

## 8. Schema v16 — Headless Automation Graphs (Phase 3A)

- `automations.graph_spec_json` (default `''`, Schema v16) stores a canonically validated `[]store.GraphNodeSpec` array (`1..8` nodes, `fork: true` rejected, `code` commands screened via `policy.ValidatePreflightScript`, `read-only` automations reject `coder` and mutating `code` nodes).
- `graph_spec_json` is hashed canonically into `automations.spec_sha256`: edits via `PATCH /v1/agent/automations/{id}` (`graph_spec` / `graph_spec_json`) or `manage_automation` (`graph_spec`) recompute `spec_sha256` and auto-disable the automation.
- When `graph_spec_json` is non-empty, `stepGraphRun` still runs `git_checkpoint`, `preflight`, `no_agent`, and fail-closed multi-chunk webhook `RerankScreen` **before** calling `loop.Manager.ExecuteGraph`. Trigger context is injected only into root non-`code` nodes (never into `code` commands).
- `ExecuteGraph` uses a dedicated `autoSem` (cap `2`) separate from interactive `subagentCoordinator.sem`, enforces `Unattended: true` Seatbelt clamping (failing closed to `GRAPH_POLICY_BLOCKED` on `DecisionAsk`), and records `group_id`, `node_count`, `failed_count`, `tokens_input`, `tokens_output`, `permission_hits`, `runs`, and `summary` on the `agent_turn` `automation_steps` row. `StartDryRun` executes graph automations via `ExecuteGraph` on the dry-run session.
