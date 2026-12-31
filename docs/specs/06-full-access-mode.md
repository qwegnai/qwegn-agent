# 06 — Full Access Mode

* **Spec ID:** `06-full-access-mode`
* **Status:** Implemented (agent-side, `qwg-agent` main)
* **Companion Specs:** [02-protocols-storage-and-security.md](./02-protocols-storage-and-security.md) (§5.3 AST Shell Policy), [04-guard-v2-host-screening.md](./04-guard-v2-host-screening.md), [05-host-mode-confidence-tiers.md](./05-host-mode-confidence-tiers.md)

---

## 1. Motivation

Host Mode (specs 04/05) still screens every outside-workspace command through the
Decision Model: either the verdict clears the 0.85 rail or the user gets an approval
card. For operators who explicitly opt into full-trust local execution (authenticated
CLIs, trusted workstations, disposable environments), that per-command gate is the
remaining friction. Every mature local agent surveyed on macOS pairs an unsandboxed
posture with a destructive-operation guard rather than raw YOLO:

| Agent | Unsandboxed posture | Guard rail |
| :--- | :--- | :--- |
| Antigravity IDE | "No Sandbox" per-command checkbox + permanent settings disable + "Commands Outside Sandbox" allow/deny list | Seatbelt wrapper; terminal auto-execution policy OFF/ON/EAGER; enterprise `sandboxModeRequired` admin controls |
| MiniMax Code | `bypassPermissions` permission mode | Destructive-op sniff (deletes refused auto-run, routed to recoverable trash), bypass-immune asks, safe-command whitelist, plugin-hook vetoes |
| opencode | `allow` permission rules (no OS sandbox) | Ordered allow/ask/deny rules per tool + command patterns |

Full Access adopts the same principle: unsandboxed execution **plus** a hard
destructive-operation sniff.

## 2. Design

### 2.1 New approval mode

* `ModeFullAccess = "full-access"` (`internal/config/settings.go`).
* Opt-in only: `locked.allow_full_access=true` (default false), set either by a
  disk edit or by the Agent Settings drawer toggle — the only PATCH-able locked
  key; the UI requires an explicit confirmation modal and the server audit-logs
  every flip (`allow_full_access toggled via settings API`).
* HTTP `PATCH /v1/agent/settings` accepts `default_approval_mode=full-access`
  only when `locked.allow_full_access=true` is already on disk or unlocked by
  the same patch; otherwise 403 `SETTING_LOCKED`. `ValidateErgonomic` enforces
  the gate on disk loads without the locked key.
* Session creation/PATCH `approval_mode=full-access` is rejected with 403
  `SETTING_LOCKED` unless `locked.allow_full_access=true`
  (`validateApprovalModeInput`).
* The evaluator fails closed: without the disk key, `full-access` degrades to
  `ask` (`resolveModeWithLocks`).
* `IsUIAllowed()` stays false (like `auto`); the settings select shows the option
  enabled once `locked.allow_full_access=true` (disk edit or confirmed drawer
  toggle), otherwise disabled with a title explaining the opt-in.
* The status-bar session mode selector (`#agent-mode-select`) also lists
  "Full Access", disabled unless `locked.allow_full_access=true` is on disk;
  if the disk key is removed mid-session the selector displays the effective
  fallback (`ask`), matching the evaluator's fail-closed behavior.

### 2.2 run_shell evaluation order (`internal/policy/evaluator.go`)

Full Access applies to `run_shell` only and forces Host scope
(`wantsHost = fullAccess || hostScopeRequested(...)`):

1. **Hard red-lines** (`checkShellStaticDenies`) → Deny. Always first; unchanged.
2. **Disk ask rules** (`explicitAsk`) → Ask. Unchanged; ask rules win over Full Access.
3. **Destructive sniff** (`fullAccessShellDecision` → `matchAutopilotHighRiskShell`):
   force push, `rm .git`, package publish, sudo-class network tools, destructive
   SQL, and destructive subcommands of subcommand-aware CLIs (`gh release create`,
   `kubectl delete`, `helm uninstall`, `terraform apply`, `launchctl bootstrap`,
   non-dry-run `rsync`) → Ask with a session-approvable card. Curated read-only
   subcommands (`gh repo view`, `kubectl get`, `helm list`, `terraform plan`,
   `launchctl list`, `rsync --dry-run`) clear the sniff and run immediately.
   Unclassified subcommands of subcommand-aware CLIs fail closed to Ask because
   Full Access skips the Decision Model. The sniff never calls the Decision
   sidecar.
4. **Everything else** → immediate `Allow` with `AllowHostExec=true`; no rail, no
   sidecar call, no approval card.
5. **Host disk lock** (`locked.allow_unsandboxed_exec=false`) → Full Access is
   skipped and the command falls through to the normal guarded path; the
   `finalizeShellDecision` full-access branch fails closed to an in-Seatbelt Ask.

`Evaluate` and `EvaluateBatch` share `fullAccessShellDecision`, so single and
parallel tool batches behave identically.

### 2.2b External MCP evaluation (inner-tool identity + Full Access parity)

`call_mcp_tool` envelopes carry `server_name`/`tool_name`; the evaluator resolves
that identity (`mcpCallIdentity` over `unwrapMCPServerAndToolName`,
`internal/policy/automation.go`) before any screening, and the same resolution
feeds `unwrapMCPToolName` for classification:

1. **Read-only inner tools skip the host rail.** When the resolved inner tool
   name classifies read-only under `ClassifyMCPToolReadOnly` (curated token
   lists; unknown names fail closed), the call is allowed directly in every
   attended mode — no Decision Model call, no approval card, no false denials.
   Unattended runs apply the same classification: only *mutating* inner tools
   require explicit `call_mcp_tool:<server>/<tool>` grants (spec 07 §5).
2. **Full Access parity.** When the session mode is `full-access` with
   `locked.allow_full_access=true` and `locked.allow_unsandboxed_exec=true`,
   mutating inner tools skip the per-call Decision rail and run immediately,
   mirroring `fullAccessShellDecision`. Inner tool names matching the
   destructive-verb sniff (`matchHighRiskMCPTollName`: delete/kill/push/deploy/
   publish/send/exec/replay/… fragments) stop on a session-approvable card
   (`fullAccessMCPAskResult`, pattern `call_mcp_tool:<server>/<tool>`,
   `HostApprovalRequired: true`); the sniff never calls the Decision sidecar.
3. **Screening state carries the resolved identity.** `action_kind=mcp_tool`
   state sets `tool_name` to `server/tool` (spec 04 §5 contract) plus explicit
   `server` and `tool` keys, so deny reasons and approval cards name the real
   tool instead of the opaque `call_mcp_tool` wrapper.

### 2.3 Invariants

* Hard red-lines and disk policy are never bypassed by Full Access.
* Destructive/irreversible commands always stop for explicit approval.
* File tools, web tools, and vault operations keep Host Mode screening
  (specs 04/05). External MCP calls gain Full Access parity (§2.2b): read-only
  inner tools skip the host rail in every mode, and mutating inner tools skip
  the per-call Decision rail under Full Access — hard red-lines, ask rules,
  the destructive-verb sniff, and RerankScreen output quarantine are never
  relaxed.
* The Decision Model remains the gate for everything Full Access does not cover;
  degraded-sidecar fail-closed behavior is unchanged elsewhere.
* Capability tools keep their Full Access parity boundary (spec 09): `manage_mcp_servers`
  mutations stay ask-card gated under Full Access (installing a server persists
  external code — the same tier as package publish), and `manage_skills` global
  `promote`/`remove` stay ask-card gated; project-scoped skill writes follow the
  normal workspace-confinement rules.

## 3. Tradeoffs

* **Unscreened execution:** non-destructive commands run with the user's full host
  privileges and no model review. Accepted because it requires an explicit
  two-key opt-in (`locked.allow_full_access=true` — set on disk or via the
  confirmed drawer toggle — plus the session choosing the mode) and the
  destructive sniff covers irreversible operations.
* **Sniff reuse:** the destructive set is the Autopilot high-risk regex list plus
  the curated subcommand classifier (`internal/policy/autopilot_policy.go`,
  `internal/policy/subcommand_risk.go`), keeping one curated definition; extending
  it affects both Autopilot and Full Access.
* **No per-session "always allow" for destructive commands beyond Approve Session:**
  the sniff card stays session-approvable for simple commands, so repeated
  destructive operations still require one click per session.

## 4. Tests

* `internal/policy/full_access_test.go`: unlocked fail-closed to ask, locked benign
  allow with zero guard calls, destructive sniff Ask (git push, rm .git, gh release
  create, kubectl delete), read-only subcommand allow (gh repo view), unclassified
  subcommand fail-closed (gh api), red-line Deny, ask-rule precedence,
  host-disk-lock fail-closed, EvaluateBatch parity.
* `internal/policy/subcommand_risk_test.go`: curated subcommand classification for
  gh/kubectl/helm/terraform/launchctl/rsync (read-only vs destructive vs unknown)
  and sniff integration via `matchAutopilotHighRiskShell`.
* `internal/policy/mcp_parity_test.go`: bridge-envelope identity resolution
  variants, read-only inner-tool rail skip (zero Decision calls), mutating
  inner-tool rail screening with resolved `server/tool` state, Full Access MCP
  parity (non-destructive allow, destructive-verb session-approvable Ask,
  unlocked/host-lock fail-closed to the rail), unattended read-only allow vs
  mutating deny-without-grant.
* `internal/config`: `ValidateErgonomic` full-access gating (locked/unlocked),
  `PatchErgonomic` gates `default_approval_mode=full-access` on the unlocked key
  (disk or same-patch atomic unlock), and the `allow_full_access` toggle
  persists to disk (`TestManager_PatchAllowFullAccessToggle`).
* `internal/server`: settings PATCH 403 for full-access; session creation 403
  (`TestCreateSession_FullAccessLockedRejected`).