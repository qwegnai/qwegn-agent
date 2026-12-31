# 09 — Agent Capability Tools (`manage_mcp_servers` & `manage_skills`)

* **Spec ID:** `09-agent-capability-tools`
* **Status:** Implemented (agent-side, `qwegn-agent` main)
* **Companion Specs:** [02-protocols-storage-and-security.md](02-protocols-storage-and-security.md) (tool registry & frozen prefix), [06-full-access-mode.md](06-full-access-mode.md), [07-automations-and-triggers.md](07-automations-and-triggers.md)

---

## 1. Motivation

Two capability-setup workflows were previously human-only or infeasible:

* **MCP server catalog:** the model had no tool to inspect/add/enable/remove external MCP servers, and the HTTP surface had no upsert endpoint (custom servers required hand-editing `~/.qwg/agent-mcp.json` + `POST /v1/agent/mcp/reload`).
* **Skill authoring:** the model could hand-write project `SKILL.md` via `edit_file`, but without frontmatter/uniqueness validation, palette-refresh guarantees, or any path to the user-global `~/.qwg/skills` root (correctly red-lined for the sandbox shell).

Both now close through **typed, approval-gated daemon-side tools** — the Seatbelt `AGENT_DATA_DIR` red-line (`internal/sandbox/seatbelt.go`) stays absolute; the sandboxed shell still cannot read or write `~/.qwg`.

## 2. Tool Contracts

### 2.1 `manage_mcp_servers` (post-prefix, `internal/tools/mcp_servers_tool.go`)

| action | class | behavior |
| :--- | :--- | :--- |
| `list` | read | Servers (built-in + external, live status), externals from `~/.qwg/agent-mcp.json`, curated presets, `config_path` |
| `get` | read | One external entry by `name` |
| `presets` | read | Curated presets with enabled status |
| `reconnect` | read | Force-reconnect a named server (catalog diagnostic) |
| `enable_preset` | **mutation** | Upsert curated preset config (enabled) |
| `upsert` | **mutation** | Create/replace an external server; strict agent secret gate (§3.1) |
| `set_enabled` | **mutation** | Toggle `enabled` for a named server |
| `remove` | **mutation** | Remove a named server |

Execution: `env.ManageMCPServers` callback → `Server.HandleManageMCPServersTool` (`internal/server/routes_catalog.go`), reusing the same `config.UpsertExternalMCPServer` / `SetExternalMCPServerEnabled` / `RemoveExternalMCPServer` + `MCPCatalog.Reload` under `mcpConfigMu` as the HTTP handlers, and logging every mutation (session, workspace, action, name).

New UI-parity endpoint: `POST /v1/agent/mcp/servers` (`handleUpsertMCPServer`) — standard (non-strict) validation for human-driven edits.

### 2.2 `manage_skills` (post-prefix, `internal/tools/manage_skills.go`)

| action | class | behavior |
| :--- | :--- | :--- |
| `list` | read | `DiscoverSkillsWithBuiltins` (name/source/description/path) |
| `read` | read | Full `SKILL.md` body via catalog (`SKILL_NOT_FOUND` when missing) |
| `create` | mutation (project) | Write `<workspace>/.qwg/skills/<name>/SKILL.md` through the `edit_file` jail |
| `update` | mutation (project) | Overwrite an existing project skill |
| `promote` | **mutation (global)** | Copy a project skill to `~/.qwg/skills/<name>/SKILL.md` (daemon-side) |
| `remove` | mutation | Delete a project skill (`scope=project`, default) or a global skill (`scope=global`) |

Write safety (project scope): `WorkspaceJail.Resolve` → `ensureParentDirsNoSymlinks` (symlink-component walk) → `atomicWriteInRoot` (temp + rename, `0o644`); body ≤ 32 KiB; `config.ValidateSkillMarkdown` enforces `---` frontmatter with `name` (equal to the requested name) and non-empty `description`; `create` rejects duplicate names across all discovery roots and existing target files. Every mutation reloads the `SkillCatalog` and fires `env.OnSkillsReloaded` (palette refresh). Global writes (`promote`, `remove scope=global`) use `os.OpenRoot(RealHomeDir)` and touch only `.qwg/skills/<name>/SKILL.md` — never via shell.

## 3. Policy & Approval Matrix (`internal/policy/capability_tools.go`)

Dispatched from `evaluatePreModeReadOnly` (all modes) and `evaluateReadOnlyMode` (plan mode), mirroring `manage_automation`:

| context | MCP reads | MCP mutations | skill reads | project mutations | `promote` / global `remove` |
| :--- | :--- | :--- | :--- | :--- | :--- |
| unattended automation | deny | deny | deny | deny | deny |
| subagent (non-forked) | not exposed | not exposed | not exposed | not exposed | not exposed |
| `read-only` / plan mode | **allow** | deny | **allow** | deny | deny |
| `ask` | allow | **ask card** | allow | **ask card** | **ask card** |
| `sandbox-auto` / `auto` | allow | **ask card** | allow | allow (workspace-confined) | **ask card** |
| `full-access` | allow | **ask card** | allow | allow | **ask card** |

* Disk `tool_rules.deny` / `tool_rules.ask` for both tool names take precedence over everything (Deny → Ask → mode rules).
* MCP mutations are **always** ask-card gated in every interactive mode — installing a server persists external code (the same ASK tier as package publish under Autopilot/Full Access). The card shows the exact config (header/env values as `secret://` refs or `***`) plus the stdio command line.
* Tool defs are exposed only on interactive root turns: `shouldExposeManageMCPServers` additionally requires the wired handler; `shouldExposeManageSkills` requires an interactive root run. Exec-time guards (`internal/loop/tool_exec.go`) re-refuse unattended runs and `subagentDepth > 0`.

### 3.1 Strict agent-origin secret gate

`config.ValidateExternalMCPServerForAgent` (agent `upsert` path only) runs the standard `validateExternalMCPConfig` and additionally rejects env/header values matching credential-shaped literals (`Bearer <token>`, provider prefixes `sk|ghp|gho|ghu|ghs|ghr|github_pat|xox*|AKIA|ASIA|AIza|glpat|npm|ya29`, JWTs). `secret://` vault references remain the only accepted secret form, mirroring the vault philosophy (spec 08): secret values never enter model context.

## 4. Security Invariants

* The frozen 8-tool Radix KV prefix is byte-identical; both tools register post-prefix (`internal/tools/registry.go`) and their defs append in `appendOptionalTurnTools`.
* The `~/.qwg` Seatbelt red-line is untouched: `(deny file-read* file-write* (subpath AGENT_DATA_DIR))` still precedes every carve-out; `manage_skills` global writes happen daemon-side behind an ask card, never from a sandbox shell.
* Workspace-scoped skill paths never trigger the home `.qwg` red-line (project `.qwg/` stays agentic).
* All MCP config writes remain atomic `0o600`; all skill file writes use symlink-safe temp+rename.
* Both tools register `mutating:false` (mixed read/mutation actions) — the dedicated policy evaluators own screening, exactly like `manage_automation`.

## 5. Competitive Review & Adopted Ideas

Surveyed agents (knowledge-based at draft time; repo corroboration in spec 06 §1):

* **Claude Code / Codex CLI:** MCP install is human-mediated (`claude mcp add`, `codex mcp add`); model-driven install is not a tool. Skill authoring = model writes `SKILL.md` under file permissions.
* **opencode:** No OS sandbox — the model edits `opencode.json` directly under permission rules (the exposure our red-line + typed-API design avoids).
* **Antigravity:** Seatbelt wrapper + per-command "No Sandbox" opt-out + user-managed outside-sandbox list; MCP via IDE settings.
* **Hermes** (`~/.hermes`, inspected live on this host): three risk mechanisms worth adopting —
  1. `hermes security audit` — OSV.dev supply-chain scan of the venv, plugins, and **pinned npx/uvx MCP servers** in `config.yaml`, with a `--fail-on {low..critical}` severity gate and `--skip-*` flags.
  2. `hermes approvals suggest|test` — mines past approval decisions from the session DB into `command_allowlist` proposals, and dry-runs a command against the real runtime guards (exit 0 allow / 2 ask / 3 deny) without executing.
  3. `hermes egress` — iron-proxy egress credential-injection firewall (secrets never present in agent-visible process env).

**Adopted now:** the strict secret gate (§3.1) implements the Hermes egress philosophy (credentials never enter agent context — `secret://` refs only); every mutation is audit-logged (the data source Hermes mines for allowlist proposals); ask-card-first install matches the human-mediated bar all vendors set.

**Future work (not in this change):**

* OSV.dev-style supply-chain audit of pinned MCP package specs on `upsert`, surfaced as a card section (Hermes `security audit` parity) with a `--fail-on`-style severity floor.
* Extend `HarvestDryRunGrants` (spec 07) to mine repeated `manage_mcp_servers:<action>` approvals into session/workspace allow-rule proposals (Hermes `approvals suggest` parity).
* A dry-run verdict affordance over the existing policy evaluator (Hermes `approvals test` parity).

## 6. Tests

* `internal/policy/capability_tools_test.go` — evaluator matrix (unattended deny, disk rules, read-only, always-ask MCP mutations, promote/global ask, project-scope tiers).
* `internal/tools/capability_tools_test.go` — skill jail write/read/list/update/remove/promote/global-remove, name+frontmatter validation, reload callback, MCP dispatch allowlist & nil-handler refusal.
* `internal/loop/capability_hooks_test.go` — def exposure (root yes; unattended/subagent no; MCP def requires handler).
* `internal/server/mcp_upsert_test.go` — `POST /v1/agent/mcp/servers` (200 + `0o600` atomic write + reload), reserved-name 400, strict secret gate (literal rejected, `secret://` accepted), list/get/remove/set_enabled round-trip.
* Updated `internal/loop/loop_test.go` baseline turn-tool counts (12 → 13) for the new always-on `manage_skills` def.