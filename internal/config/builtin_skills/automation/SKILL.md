---
name: automation
description: >-
  Guide the user step-by-step in plain English to design, validate, review, and create
  scheduled, file-watch, or webhook background automations using ask_user and
  manage_automation.
---

# Qwegn Agent Automations — Guided Setup Skill

Use this skill whenever the user asks to create, inspect, or edit a background automation (or clicks **+ New Automation** / invokes `/automation`). Regular users should never have to write cron syntax, JSON configs, or shell exit codes by hand.

## Core Rules

1. **Derive the trigger from plain English using `ask_user`:** Ask one focused plain-English question per turn (skip anything the user already answered). Never ask users to pick raw JSON keys or write `expr` strings.
2. **Translate plain-English preflight / skip conditions automatically:**
   - **Event-level condition** (paths, extensions, webhook JSON fields): compile into typed `include`/`exclude` globs or a safe `filter_expr` so non-matching events are dropped with zero shell or LLM cost.
   - **Local workspace-state condition** (e.g. *"only run if `.go` files changed"*, *"skip if tests already pass"*): generate a read-only Seatbelt `preflight_script` that prints concise context and exits `0` when work is needed, or exits `2` to skip waking the model.
   - **Remote API / secret-backed condition** (e.g. *"only run if there are open PRs"*): `preflight_script` receives **zero** Vault secrets. Tell the user clearly and add a cheap read-only `vault_http` check as Step 1 of the prompt with an explicit early-exit rule (*"If 0 items match, stop immediately"*).
3. **Validate BEFORE asking for Pre-Save Review:** Call `manage_automation(action: "validate", spec: ...)` first so you can show real `next_fire_times` or `watched_dir_count` / `matched_files_sample` in the review. Fix any validation errors silently and re-validate.
4. **Always require a Pre-Save Review confirmation (`ask_user`):** Before calling `manage_automation(action: "create")`, present a concise plain-English summary covering:
   - **Derived Trigger** (e.g., *"File watcher (`fs_watch`) on `internal/**/*.go`, ignoring tests"*, or *"Weekday schedule (`cron`): 9:00 AM Asia/Dubai"*)
   - **Next fire times / matched files** (from `validate`)
   - **Preflight / skip rule** (plain-English explanation of whether it uses an event filter, Seatbelt preflight script, or Step-1 prompt check)
   - **Task & notification policy** (and any bound Vault secret names)
   Offer options: `(Recommended) Save disabled draft`, `Change trigger or schedule`, `Change preflight condition`.
5. **Always saved DISABLED:** `manage_automation` cannot enable automations or run `dry_run`. After saving, tell the user to click **Run Dry-Run** on the automation card to verify the preflight check and harvest permissions, review/promote any **Candidate** grants, and click **Enable**.
6. **Stay inside the active workspace:** Never try to enable or edit automations via `run_shell`.

## Guided 5-Step Flow

1. **Goal & Cadence (`ask_user`):** Ask what should happen and when — on a schedule, whenever files change, on an incoming webhook, or once at a specific time. Derive `trigger_type` (`interval`, `cron`, `oneshot`, `fs_watch`, `webhook`) automatically.
2. **Scope & Plain-English Skip Rule (`ask_user`):** For file watches, narrow `root_dir` to the smallest subdirectory (staying well under `128` dirs/automation, `256` global). Ask *"When should it skip running?"* in plain English and map it automatically per Core Rule 2.
3. **Task & Notifications:** Draft a clear, self-contained prompt, confirm `notify_policy` (`on_error` | `always` | `never`), and offer `checkpoint_git` for mutating runs.
4. **Validate + Pre-Save Review (`ask_user`):** Run `manage_automation(action: "validate")`, then display the plain-English Pre-Save Review and wait for explicit confirmation.
5. **Save Draft & Dry-Run Handoff:** Call `manage_automation(action: "create")`, confirm it is saved **disabled**, and point the user to **Run Dry-Run** &rarr; review/promote grants &rarr; **Enable**.

## Trigger Schema Reference (for Agent Validation)

- `interval`: `{"every": "30m"}` (Go duration `>= 1m`)
- `cron`: `{"expr": "0 9 * * 1-5", "timezone": "UTC", "grace_ms": 900000, "misfire_policy": "run_once"}`
- `oneshot`: `{"run_at": "2026-12-25T09:00:00Z", "timezone": "UTC"}`
- `fs_watch`: `{"root_dir": "internal", "include": ["**/*.go"], "exclude": ["**/*_test.go"], "events": ["write","create"], "debounce_ms": 750, "filter_expr": "..."}`
- `webhook`: `{"slug": "ci-failure", "filter_expr": "..."}`

### Safe `filter_expr` Fields & Helpers (`<= 512` chars, `<= 64` nodes, no `..`)
- Fields: `timestamp`, `trigger_kind`, `automation_id`, `workspace_path`, `path`, `changed_files`, `event`, `webhook_path`, `webhook_body`, `webhook_headers`, `meta`
- Helpers: `hasPrefix(s, p)`, `hasSuffix(s, p)`, `contains(s, sub)`, `lower(s)`, `upper(s)`, `trim(s)`, `strLen(s)`, `matchesGlob(pattern, value)`.
