# Automation Roadmap — Implementation Plan (v3, post two-pass Goldfish review)

Status: **FINAL DRAFT after two adversarial (Goldfish/challenger) review passes.**
Pass 1 verdict: REJECT (14 findings). Pass 2 verdict: APPROVE-WITH-CHANGES
(0 unresolved P0s, 8 confirmed fixed, 10 new P1/P2s — all incorporated here
and tracked in §8/§9). Nothing here is authorized for implementation until
the user approves this v3.

Baseline: `main` @ `f49ad23`. Schema `CurrentSchemaVersion = 12`
(`internal/store/models.go:11`; migrations registered to `applySchemaV12Tx`,
`internal/store/migrations.go:364-365`).

## 1. Goals / Non-goals

Goals, in priority order:
1. Bound unattended runs: enforce step and token budgets; retry only transient
   failures.
2. Multi-trigger automations (any-of) and native GitHub triggers that do not
   weaken the unattended seal.
3. Reachable, authenticated external triggers (webhook ingress) with
   delivery-level dedup.
4. External notification destinations and a message-existing-session action.

Non-goals (explicitly deferred): cloud/self-hosted remote execution, email/SMTP,
LLM preflight, templates/marketplace, self-improving automation groups, org
admin toggles, multi-repo targets. Rationale: remote execution contradicts the
daemon-owned single-writer SQLite invariant; email has no library inside the
7-dependency allowlist (`scripts/check_dag.sh`); all other items are out of
scope for this roadmap, not merely postponed silently.

## 2. Current-state anchors (corrected after review)

- Single trigger: `automations.trigger_type` + `trigger_config_json`
  (`internal/store/migrations.go:395-396`); `DraftInput.TriggerType` scalar
  (`internal/automation/types.go:111`); `scheduler_jobs` PK is
  `automation_id` (1:1, `internal/store/migrations.go:444`) — the hard
  constraint for `triggers[]`. All single-row scheduler call sites must be
  converted: `EnqueueScheduledRunTx`, `AdvanceSchedulerOnly`, `EnableAutomation`,
  `GetSchedulerJob`, `processDueSchedulerJob` (`internal/automation/cron.go:49-86`).
- Scheduler: 20s tick + wake channel (`internal/automation/cron.go:14-31`);
  interval `computeNextFireMS` drifts (`after.Add(dur)`, `cron.go:101-107`);
  cron/interval/oneshot only.
- Enqueue: `EnqueueEventRunTx` rate-limits only `fs_watch`/`webhook` by
  `max_runs_per_hour` (`internal/store/automations_runs.go:236-257`);
  `ClaimNextQueuedRunTx` increments `attempt` on claim
  (`automations_runs.go:320-323`) and has **no** `next_attempt_at_ms` filter;
  `FinalizeAutomationRun` increments `consecutive_failures` on every failure
  (`internal/store/automations_steps.go:291-295`); `automation_runs` has
  `UNIQUE(automation_id, scheduled_at_ms)` (`migrations.go:486-487`) and a
  queued-state CHECK requiring `finished_at IS NULL` (`migrations.go:479-483`).
  `trigger_source` CHECK is limited to `scheduled|fs_watch|webhook|manual|dry_run`
  (`migrations.go:465`).
- Budgets gap: `manage_automation` schema advertises `max_steps` 1–100
  (`internal/tools/automation_tool.go:50`) but `DraftInput` has no field,
  `validator.go` does not validate it, and `step_runner.go:277-290` calls
  `StartAutomationTurn` without `MaxSteps` (0 = unbounded). Token usage is
  cumulative on the session (`internal/store/sessions.go:243`:
  `tokens_input = tokens_input + ?`); `collectAutomationOutcome` runs only
  **after** `executeTurn` returns (`internal/loop/automation_hooks.go:140-144`);
  `AutomationTurnRequest` has `MaxSteps` but no token-cap fields.
- Idle timeout is an **activity-reset watchdog**, not a wall-clock deadline
  (`internal/automation/step_runner.go:268-274`).
- Pipeline is 4 steps: `git_checkpoint → preflight → agent_turn → notify`
  (`step_runner.go:43-83`). Notify is SSE-only (`stepNotify`,
  `step_runner.go:420-459`) and sanitizes only a `whsec_` substring
  (`step_runner.go:560-588`).
- Pre-existing `NotifyPolicy` enum mismatch: DB CHECK allows only
  `always|on_error|never` (`migrations.go:411`) while the tool advertises
  `on_change|silent` (`internal/tools/automation_tool.go:51`) and `stepNotify`
  handles both (`step_runner.go:423-432`). Tool-valid drafts can fail at INSERT.
- Webhook: HMAC-SHA256 from `0o600` master key, ±300s skew, replay cache,
  post-HMAC rate limit (`internal/automation/secrets.go:13-66,100-145`);
  handler `Manager.HandleWebhook` (`internal/automation/manager.go:429-478`).
  Server deps validation allows only `ListenUnixSocket|ListenLoopbackTCP`
  (`internal/server/server.go:330-331`); TCP listener enforces loopback
  (`openTCPListener`, `server.go:474-479`); loopback peer/Host gates run for
  TCP mode **including webhooks** (`internal/server/middleware.go:120-139,
  142-144, 257-260`; webhook-route detection at `middleware.go:245-255`).
- Authoring gates to preserve: disabled-by-default, dry-run grant harvesting
  (two-tier `active|candidate`), TOCTOU `expected_spec_sha256` on enable,
  unattended seal (Ask→Deny, sandbox-only, `UNATTENDED_*` denies),
  `spec_sha256` recomputation on executable edits. WebUI files ≤500 lines,
  zero `innerHTML`, manifest-registered; the automations drawer is already
  367 lines, so trigger UI must go into new manifest-registered ≤500-line
  files, verified with `make lint-webui` per phase.

## 3. Schema version map (single source of truth — review P0)

SQLite table rebuilds (new CHECK / new PK) use: `PRAGMA foreign_keys=OFF`
**before** opening the transaction (the migrator already does this at
`internal/store/migrations.go:326-334`; rebuilds must not re-enable FKs
inside the transaction) → `CREATE TABLE …_new` → copy preserving indexes
and `schedule_generation` → `DROP` old → `RENAME` → after commit:
`PRAGMA foreign_key_check` + `integrity_check` → stamp `user_version`.
`migrate()` applies **all pending steps in one loop and returns early when
`user_version == CurrentSchemaVersion`**, so one version number must never
be split across releases. `migrate()` refuses newer databases, so schema is
**forward-only**; rollback is backup-restore (§7), not downgrade.

| Version | Contents |
|---|---|
| v13 | **Single Phase 0 release.** Budget columns on `automations`: `max_steps` (0–100), `max_tokens_in`, `max_tokens_out`. Retry columns on `automation_runs`: `next_attempt_at_ms`, `max_attempts`. `NotifyPolicy` CHECK widened to `always\|on_error\|on_change\|silent\|never` (rebuild). All budget/retry columns backfilled 0; existing rows unchanged in behavior. |
| v14 | `automation_triggers` child table (`id, automation_id, kind, config_json, enabled, position`); `scheduler_jobs` rebuilt with PK `trigger_id` + kept `automation_id` join column; `trigger_source` CHECK extended to `github_poll\|github_webhook`; **`trigger_id` column on `automation_runs`** (threaded through `EnqueueScheduledRunTx`, `EnqueueEventRunTx`, fsWatch `onFire`/`flush`, and the poll gate); **`delivery_id` column + `UNIQUE(automation_id, delivery_id)` (partial, `WHERE delivery_id IS NOT NULL`)** on `automation_runs` (needed by Phase 2, so it cannot wait for v15); **`automation_poll_cursors`** (`trigger_id, seen_item_ids_json, etag, last_poll_at_ms, next_poll_at_ms` — the backoff field). Backfill: one trigger row per existing automation; one `scheduler_jobs` row per scheduled trigger. |
| v15 | Notify destinations (`notify_destinations_json`) + action columns on `automations` (`action_kind`, `action_session_id`). |

Version map is frozen at approval; no phase may introduce an unversioned column.

## 4. Design decisions

- **D1 Ingress reality:** no hosted relay exists in this repo. GitHub triggers
  ship as (a) durable polling (§5, Phase 1) and (b) webhook via user-operated
  tunnel (Cloudflare Tunnel / Tailscale Funnel) documented in the skill.
  A hosted relay is a separate product decision, out of scope.
- **D2 Trigger storage — single source of truth:** `automation_triggers` is
  authoritative. Legacy `trigger_type`/`trigger_config_json` become read-only
  denormalized caches of the first trigger, written from the trigger rows
  inside the same store transaction (single write path; no dual-write window)
  paths; a `TestTriggersCacheParity` invariant test asserts cache == first
  trigger after every write, and Phase 1 migrates all legacy-field readers
  to the trigger table. `spec_sha256` is computed over the canonical
  triggers array (sorted by `position`, config canonicalized); any trigger
  edit recomputes the hash and force-disables the automation (no exclusion of
  new fields).
- **D3 Token/step contract:** `AutomationTurnRequest` gains
  `MaxTokensIn`/`MaxTokensOut`. `step_runner` snapshots session
  `TokensInput`/`TokensOutput` baseline before `StartAutomationTurn`; the
  `loop` accumulates **per-step usage deltas** and checks them against caps
  mid-turn in `executeTurn` (not only the post-turn `collectAutomationOutcome`)
  and aborts through a dedicated `finish` path that sets
  `MAX_STEPS_EXCEEDED` / `TOKEN_BUDGET_EXCEEDED` as the failed result's error
  code. Token caps propagate to subagents spawned by the unattended turn
  (children inherit the remaining delta budget). A reused session must
  therefore be judged on delta, never on cumulative counters.
- **D4 Retry:** **same-row requeue.** On a transient failure, reset
  `status='queued'`, `finished_at`/`started_at` to NULL, set
  `next_attempt_at_ms` (exponential backoff 30s→5m, jitter), leave `attempt`
  as-is (claim already incremented it), and the non-terminal attempt step
  rows are reset/deleted so a requeued run shows no stale `failed` steps.
  Both `FinalizeAutomationRun` and `stepNotify` are deferred until terminal
  exhaustion or cancellation (no notification for a run that will be
  retried), so `consecutive_failures` counts only exhausted
  runs. Claim filter: `next_attempt_at_ms IS NULL OR next_attempt_at_ms <= now`
  AND `attempt < max_attempts` (off-by-one test: `attempt == max_attempts`
  is terminal). Transient-vs-terminal classifier is an explicit allowlist of
  `agent_turn` error codes (runner/transport/idle-timeout class); policy
  denials, preflight failures, and screening blocks are never retried.
  `max_attempts` default 2, max 5 (v13).
- **D5 Dedup:** `delivery_id` (`UNIQUE(automation_id, delivery_id)`, **v14**)
  filled from GitHub `X-GitHub-Delivery` or a body hash; distinct from the
  HMAC replay cache (per-signature, RAM-only).
- **D6 Notify destinations:** signed HTTP POST only, **https/443 only**,
  DNS resolved **once**, all returned IPs validated (private/loopback/
  link-local blocked), connection **pinned to the validated IP** via a custom
  `DialContext` with SNI/`Host` preserved (defeats DNS rebinding); all
  redirects rejected (`CheckRedirect`), 10s timeout, 16 KiB response cap,
  per-destination HMAC secret derived like webhook secrets (keyed by
  `(automation_id, destination_id, gen)`). The loop's `SessionRedactor` is
  cleared in `StartAutomationTurn` **before** `stepNotify` runs, so
  `stepNotify` must receive a **fresh redactor populated from the automation's
  bound secrets** (or restrict payloads to already-redacted summary/error
  text) — never the cleared one. One destination's failure never fails the run; the
  failure is recorded in the `notify` step output.
- **D7 GitHub polling (durable, not preflight theater):** new
  `github_poll` trigger. A persistent `automation_poll_cursors` table
  (`trigger_id, seen_item_ids_json, etag, last_poll_at_ms, next_poll_at_ms`) stores seen items
  so dedup survives retention pruning and restarts. A pre-enqueue gate
  checks for new items (ETag + Vault-bound GitHub API read, secret read only
  by the gate, never by `preflight_script`, which still receives zero Vault
  secrets) and enqueues **only on genuinely new items** — never a full agent
  turn per poll. Rate-limit/403 responses advance `next_poll_at_ms` with backoff.
- **D8 ListenHTTPS:** new `ListenConfig` mode with TLS cert/key fields
  served via `ServeTLS` (not plain `Serve`); loopback-only validation is
  relaxed **only** for this mode. The peer/Host exemption is scoped
  **strictly** to `isWebhookRoute` (`internal/server/middleware.go:245-255`)
  while HMAC + delivery dedup remain mandatory, and **bearer auth is required
  on every non-webhook route in HTTPS mode** (the current auth skip for
  non-`/v1/agent` routes must not carry over) so the UI/asset surface is not
  exposed unauthenticated on a non-loopback bind. UDS and loopback modes are
  untouched. Non-loopback-peer
  webhook integration tests are required.
- **D9 message_existing validation (fail-closed):** target session must be
  automation-origin, same `workspace_path`, not archived, and have no active
  interactive turn; otherwise the action fails with `ACTION_TARGET_INVALID`
  and no turn is started. If validation cannot be fully implemented in
  Phase 3, the action is deleted from scope, not half-shipped.
- **D10 Budgets are per-automation and authoritative in `state.db`.**
  `LockedSettings` is a single global settings.json section, so it cannot
  hold per-automation budgets. Instead: budget/retry columns on
  `automations` are authoritative, re-read from the persisted row at claim
  time (never from request or cache); editing a budget through the tool or
  HTTP requires elevated confirmation, and a budget can never be raised by an
  unattended path. A flag-off must never relax a persisted budget.
- **D11 Feature flags:** per-phase flags in locked settings (`budgets`,
  `multi_trigger`, `github`, `notify_dest`), default off, monotonic — a flag
  gates *new* capabilities only, never weakens a persisted budget or seal.
  Unattended runs never honor a relaxed flag.

## 5. Phases

### Phase 0 — Budgets, retry, wall-clock intervals (ONE schema v13 release)
This is a **single v13 release** (the migrator applies pending
steps in one loop and early-returns at `CurrentSchemaVersion`, so a split
v13 would silently lose the second half).
Files: `internal/tools/automation_tool.go`, `internal/automation/types.go`,
`internal/automation/validator.go` (validate `max_steps` 0–100),
`internal/automation/manager.go` (`draftToPatch`, create path),
`internal/automation/step_runner.go` (pass `MaxSteps` + token caps, snapshot
baseline, transient-vs-terminal classifier, defer `stepNotify` until
terminal), `internal/loop/automation_hooks.go` (`MaxTokensIn/Out` fields,
per-step delta accumulation, `finish` path, subagent propagation),
`internal/store/migrations.go` (v13 budget + retry columns +
`NotifyPolicy` CHECK rebuild), `internal/store/models.go`,
`internal/store/automations_runs.go` (same-row requeue, deferred
`FinalizeAutomationRun`, claim filter), `internal/store/automations_steps.go`,
`internal/automation/worker.go`, `internal/automation/cron.go` (interval
anchored on `last_scheduled_ms` by whole durations, **not** `after`; missed
intervals coalesce to a single run via the existing `misfire_policy`).
Tests: `manage_automation` round-trip preserves `max_steps`; unattended turn
stops at step cap with `MAX_STEPS_EXCEEDED`; token delta aborts on a reused
session with pre-existing cumulative tokens; subagents inherit the remaining
delta budget; transient failure requeues once with backoff, no notification
and no auto-pause count until exhaustion; policy deny never retried;
`attempt == max_attempts` is terminal; `on_change`/`silent` drafts now INSERT
successfully; interval fires on wall-clock boundaries after sleep/wake;
v12→v13 fixture backfills 0.
Gate: `make ci`.

### Phase 1 — `triggers[]` + GitHub polling (schema v14)
Files: `internal/store/migrations.go` (v14 child table + `scheduler_jobs`
rebuild + `trigger_source` CHECK + `trigger_id`/`delivery_id` on
`automation_runs` + `automation_poll_cursors`), `internal/store/automations.go`
(CRUD over triggers, canonical `spec_sha256`, cache-parity invariant —
cache synced in the same transaction), all five single-row scheduler call
sites listed in §2 converted to `trigger_id`-keyed operations and
`trigger_id` threaded through the enqueue functions,
`internal/automation/types.go` (`Triggers []TriggerInput`),
`internal/automation/validator.go` (per-trigger validation; fs_watch budget
= sum across **all** fs triggers + runtime `dirRefs`), `internal/automation/manager.go`
(register/enable/disable per trigger; `Start` re-registers every enabled
trigger), `internal/automation/cron.go` (multi-job tick),
`internal/automation/fswatch.go` (watch entries keyed by `trigger_id`,
`trigger_id` threaded through `onFire`/`flush`; trigger-scoped unregister),
new `internal/automation/github_poll.go` (D7), UI: trigger list in new manifest-registered
≤500-line files.
Tests: v12→v13→v14 fixture chain preserves enabled automation and next fire;
two triggers (cron + fs_watch) fire independently; disabling one trigger
leaves the other firing; two fs_watch triggers do not double-count dir refs;
spec hash changes when any trigger config changes; GitHub poll enqueues only
on new items and survives cursor persistence across restarts.
Gate: `make ci` + `make test-integration` + `make lint-webui`.

### Phase 2 — Webhook ingress hardening + GitHub webhook trigger
Files: `internal/server/server.go` + `ListenConfig` (D8 `ListenHTTPS` + TLS),
`internal/server/middleware.go` (webhook-only peer/Host exemption),
`internal/server/routes_automations.go`, `internal/automation/manager.go`
(`HandleWebhook` accepts `delivery_id`, per-trigger rate limit),
`internal/automation/secrets.go` (GitHub `X-Hub-Signature-256` verifier,
separate from timestamped webhook HMAC; per-slug secrets keyed by
`(automation_id, trigger_id, gen)`), tunnel documentation in
`builtin_skills/automation/SKILL.md`.
Tests: GitHub signature verification; delivery replay rejected; non-loopback
peer webhook accepted **only** in HTTPS mode and only on the webhook route;
loopback default unchanged (regression).
Gate: `make ci` + `make test-integration`.

### Phase 3 — Notify destinations + message-existing-session (schema v15)
Files: `internal/automation/step_runner.go` (`stepNotify` dispatches
destinations after SSE; `message_existing` action with D9 validation),
`internal/store` (v15 columns), UI drawer + skill.
Tests: destination POST is https/443-only and SSRF-blocked for private IPs;
one destination's failure does not fail the run; `message_existing` appends
to a reused session and fails closed on archived/cross-workspace/interactive
targets.
Gate: `make ci` + `make lint-webui`.

### Phase 4 — Remote/self-hosted worker (spike only, decision gate)
No implementation committed without a separate approved design. Spike
deliverable: threat model + multi-host claim-fencing schema. Blocked on:
daemon-owned SQLite single-writer invariant, Seatbelt locality, secret
scoping. Default outcome if the spike fails: keep local-only and document.

## 6. Acceptance criteria

- `max_steps=5` automation stops at 5 steps with `MAX_STEPS_EXCEEDED` and a
  `failed` run; token cap aborts on delta, including on a reused session.
- A 2-trigger automation (cron + fs_watch) fires from either trigger;
  disabling one leaves the other firing.
- GitHub polling enqueues only on new items, across restarts; webhook via
  tunnel is authenticated and delivery-deduped.
- A notify destination receives a signed, redacted https POST on `on_error`;
  private-IP destinations are rejected before any request.
- Existing single-trigger automations survive v12→v13→v14→v15 unchanged in
  behavior, verified by the fixture chain.

## 7. Rollback

Forward-only schema: rollback = stop daemon → restore `state.db` from the
pre-migration backup (backup taken automatically before each migration and
retained for 7 days) → start daemon. Each migration logs the backup path.
Feature flags (D11) allow disabling new capabilities without a restore.

## 8. Goldfish findings → resolutions

| # | Finding (severity) | Resolution in v2 |
|---|---|---|
| 1 | Schema version collision; unversioned Phase 1; CHECK/PK rebuild unspecified (P0) | §3 single version map v13/v14/v15 + rebuild procedure + fixture chain. |
| 2 | Token cap impossible post-turn; cumulative counters (P0) | D3 baseline snapshot + mid-turn delta check in `executeTurn`. |
| 3 | Single-row scheduler call sites make triggers[] ambiguous (P0) | §2/Phase 1: all five call sites converted to `trigger_id`-keyed. |
| 4 | Retry conflicts with claim-time `attempt++`, unconditional `Finalize`, queued CHECK, occurrence UNIQUE (P0) | D4 same-row requeue, deferred finalize, claim filter, classifier, off-by-one test. |
| 5 | `ListenHTTPS` still fails loopback peer/Host gates (P0) | D8 webhook-route-scoped exemption + non-loopback tests. |
| 6 | GitHub polling conflates zero-secret preflight with `vault_http`; no durable seen state (P0) | D7 persistent poll cursors + pre-enqueue gate. |
| 7 | Notify destinations: no SSRF/transport/secret design; weak sanitization (P0) | D6 https/443, private-IP block, no redirects, per-destination HMAC, Vault redaction. |
| 8 | Section 2 anchors wrong (server.go:331, idle timeout semantics) (P1) | §2 corrected anchors. |
| 9 | `NotifyPolicy` DB/tool/stepNotify enum mismatch (P1) | Phase 0 widens CHECK. |
| 10 | fs_watch multi-trigger budget/keying underspecified (P1) | Phase 1: `trigger_id` keying, summed budget, trigger-scoped unregister. |
| 11 | Webhook multi-slug secrets underspecified (P1) | Phase 2: secrets keyed by `(automation_id, trigger_id, gen)`. |
| 12 | Budget/seal flags must not relax persisted budgets (P1) | D10 locked settings, D11 monotonic flags. |
| 13 | No tested rollback; `migrate()` refuses newer DBs (P1) | §7 backup-restore + automatic pre-migration backups. |
| 14 | Trigger UI headroom (drawer 367 lines) (P2) | Phase 1/3: new ≤500-line manifest files, `lint-webui` per phase. |

**Sound elements kept from v1:** goal prioritization (bounds first, then
multi-trigger/GitHub, then ingress, then notify); disabled-by-default +
dry-run harvesting + TOCTOU enable + unattended seal; child-table
direction; smallest-first Phase 0; hermetic tests; spec 07 sync in the same
change; no new dependencies; `delivery_id` separate from HMAC replay;
destination failures isolated from run outcome; Phase 4 as spike-only.

## 9. Second-pass (v3) Goldfish resolutions

Pass 2 verdict: APPROVE-WITH-CHANGES, 0 unresolved P0s, 8 confirmed fixed.
All 10 new findings incorporated:

| # | Finding (severity) | Resolution in v3 |
|---|---|---|
| 1 | v13 split across Phase 0/1; migrator early-return would lose half (P1) | Phase 0 is a single v13 release (§5); §3 states the one-loop early-return rule. |
| 2 | D3 budget mapping incomplete: no finish path, no subagent propagation (P1) | D3: dedicated `finish` path sets typed codes; caps propagate to subagents. |
| 3 | Deferred `Finalize` still notified non-terminal attempts (P1) | D4: `stepNotify` also deferred until terminal; step rows reset on requeue. |
| 4 | `ListenHTTPS` would expose non-webhook routes unauthenticated (P1) | D8: `ServeTLS`, bearer auth on all non-webhook routes, loopback relaxed only for HTTPS. |
| 5 | SSRF DNS-rebinding + redactor cleared before `stepNotify` (P1) | D6: resolve-once, pinned-IP `DialContext`, no redirects, fresh bound-secret redactor. |
| 6 | D10 conflated per-automation budgets with global `LockedSettings` (P1) | D10: DB columns authoritative, re-read at claim time, elevated edit confirmation. |
| 7 | v14 omitted poll cursors and run `trigger_id` (P1) | §3 v14 includes `automation_poll_cursors` (with `next_poll_at_ms`) and `trigger_id` on `automation_runs`. |
| 8 | Phase 2 dedup preceded v15 `delivery_id`; pragma ordering wrong (P1) | `delivery_id` moved to v14; §3 requires `foreign_keys=OFF` before the transaction. |
| 9 | Cache-parity dual-write hazard (P2) | D2: cache synced in the same store transaction; legacy readers migrated in Phase 1. |
| 10 | Interval epoch undefined (P2) | Phase 0: anchor on `last_scheduled_ms` by whole durations; missed intervals coalesce via `misfire_policy`. |
