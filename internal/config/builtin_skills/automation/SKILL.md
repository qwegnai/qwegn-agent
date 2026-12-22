---
name: automation
description: >-
  Guide the user step-by-step to design, validate, and create scheduled, file-watch,
  or webhook background automations in the current workspace using ask_user and
  manage_automation.
---

# Qwegn Agent Automations — Guided Setup Skill

Use this skill whenever the user asks to create, inspect, or edit a recurring schedule,
one-shot reminder, file-change watcher, or local webhook automation (or invokes `/automation`).

## Rules

1. **Always guide with `ask_user`**: Ask one focused question per turn using `ask_user`
   for any missing details (trigger kind, schedule/path, prompt, or notification policy).
   Skip questions the user already answered in their request.
2. **Validate before saving**: Call `manage_automation` with `action: "validate"` before
   `create` or `update_draft`. If validation returns an error (bad `expr` field, invalid
   cron/timezone, or directory-cap exceeded), fix the spec and re-validate before replying.
3. **Always created DISABLED**: `manage_automation` cannot enable automations and cannot
   run `dry_run` directly. After creating a draft, present a plain-English summary of what
   will trigger, show the matched-file preview (for `fs_watch`) or next fire times (for
   `cron`), and tell the user to click **Run Dry-Run** on the automation card to harvest
   permissions, then click **Enable**.
4. **Stay inside the active workspace**: `manage_automation` only accesses automations for
   the current session's workspace. Never try to enable or edit automations via `run_shell`.
5. **Shell command grants**:
   - Ordinary workspace-confined shell commands and pipelines (e.g., `go test ./... | head -n 40`)
     run inside Seatbelt under `sandbox-auto` without extra grants.
   - High-risk/external simple commands (e.g., `gh pr list`) or external MCP tools
     (`call_mcp_tool:<server>/<tool>`) are harvested during the user's **Dry-Run**.
   - Avoid embedding high-risk commands like `git push` inside compound `&&` chains if they
     need a harvested grant; invoke them as standalone commands or avoid destructive actions
     in unattended prompts.

## Guided 5-Step Workflow

1. **Trigger & Cadence** (`ask_user`):
   - `cron` (5-field POSIX cron + IANA timezone, e.g. `0 9 * * 1-5`, `Asia/Dubai`)
   - `interval` (Go duration >= `1m`, e.g. `30m`, `2h`)
   - `oneshot` (future RFC 3339 timestamp)
   - `fs_watch` (watch `root` inside workspace + typed `glob`, `ignore`, `events`, `debounce_ms`, optional `condition`)
   - `webhook` (local authenticated HMAC endpoint `/v1/agent/webhooks/<slug>`)
2. **Scope & Optional Preflight** (`ask_user`):
   - For `fs_watch`, narrow `root` to the smallest relevant subdirectory (e.g. `internal/` rather than repo root) to stay well below the 128-dir per-automation / 256-dir global `kqueue` cap.
   - Offer an optional Seatbelt `preflight_script` (exit `0` = run LLM with stdout, exit `2` = skip waking Qwegn when there is nothing to do; set `no_agent: true` for script-only jobs).
3. **Self-Contained Task Prompt & Notifications**:
   - Write a clear, self-contained prompt specifying inputs, actions, and desired concise summary.
   - Confirm `notify_policy` (`on_error` | `always` | `never`) and optional `checkpoint_git` (non-destructive snapshot before mutating runs).
4. **Validate & Create Draft**:
   - Call `manage_automation(action: "validate", spec: ...)`.
   - Once valid, call `manage_automation(action: "create", spec: ...)`.
5. **Dry-Run & Enable Handoff**:
   - Tell the user the automation is created **DISABLED**.
   - Direct them to click **Run Dry-Run** on the inline Automation Card to test the task and harvest any required permissions, review the grants, and click **Enable**.

## File-Watch & Webhook Trigger Reference

Prefer typed fields (`root`, `glob`, `ignore`, `events`, `debounce_ms`) for 90% of rules.
Use optional `condition` (`expr`, <= 512 chars, <= 64 AST nodes, no `..` range operator) only
when boolean logic across event fields is needed.

### Available `EventEnv` Fields (strings capped to 4 KiB)
- `event.type` (`"fs_watch"` | `"webhook"` | `"cron"`)
- `event.path` (absolute path)
- `event.rel_path` (path relative to watch root, slash-separated)
- `event.name` (file basename)
- `event.ext` (lowercase extension, e.g. `".go"`)
- `event.op` (`"create"` | `"write"` | `"remove"` | `"rename"`)
- `event.size_bytes` (`int64`, `0` on remove)
- `event.is_dir` (`bool`)
- `event.branch` (current git branch)
- `event.headers` (`map[string]string`, lowercase HTTP headers for webhooks)
- `event.body` (`map[string]any`, parsed JSON body for webhooks)

### Available Safe `expr` Functions
`hasPrefix(s, p)`, `hasSuffix(s, p)`, `contains(s, sub)`, `lower(s)`, `upper(s)`, `trim(s)`, `strLen(s)`, `matchesGlob(pattern, value)`.

### Copy-Pasteable Examples

1. **Watch non-test Go files in `internal/`:**
```json
{
  "trigger_type": "fs_watch",
  "trigger_config": {
    "root": "internal",
    "glob": "**/*.go",
    "ignore": ["**/*_test.go"],
    "events": ["write", "create"],
    "debounce_ms": 750,
    "condition": "event.size_bytes > 0 && event.size_bytes < 500000"
  }
}
```
2. **Watch Markdown specs on `main` branch only:**
```json
{
  "trigger_type": "fs_watch",
  "trigger_config": {
    "root": "docs/specs",
    "glob": "**/*.md",
    "events": ["write"],
    "debounce_ms": 1000,
    "condition": "event.branch == 'main'"
  }
}
```
3. **Daily weekday morning PR summary (IANA TZ):**
```json
{
  "trigger_type": "cron",
  "trigger_config": {
    "schedule": "0 9 * * 1-5",
    "timezone": "Asia/Dubai",
    "grace_ms": 900000,
    "misfire_policy": "run_once"
  }
}
```
4. **GitHub workflow failure webhook:**
```json
{
  "trigger_type": "webhook",
  "trigger_config": {
    "slug": "ci-failure",
    "condition": "event.headers['x-github-event'] == 'workflow_run' && event.body['action'] == 'completed'"
  }
}
```
