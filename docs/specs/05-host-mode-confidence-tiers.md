# 05 — Host Mode Confidence Tiers & Approval-Fatigue Fixes

* **Spec ID:** `05-host-mode-confidence-tiers`
* **Status:** Implemented (agent-side, `qwg-agent` main)
* **Companion Specs:** [02-protocols-storage-and-security.md](./02-protocols-storage-and-security.md) (§5.3 AST Shell Policy), [04-guard-v2-host-screening.md](./04-guard-v2-host-screening.md)
* **Consumer:** `qwg-agent` `internal/policy` (Host Mode screening), `internal/loop` (approval flow)
* **Provider:** none — all changes are agent-local; guard v2 fields from spec 04 remain optional upgrades

---

## 1. Motivation

Autopilot sessions with Host escape enabled (`execution_scope=host`) exhibited severe
confirmation fatigue:

1. **Every** host-scope `run_shell` call was screened by the Decision sidecar at a single
   strict rail (`HostActingRail = 0.85`), including AST-provable read-only commands
   (`ls`, `git status`, `cat file | wc -l`). Each screening re-prefills the rubric
   (~200–400 ms, spec 04 §1) and any verdict below 0.85 became an interactive prompt.
2. **Host approval cards could not be approved for a session.** `hostApprovalAsk` and the
   Autopilot host branch hard-set `CanApproveSession=false`, so `approve_session` was
   refused and the same command re-prompted on every invocation for the whole session.
3. **Session allow rules were ignored on the host path.** Rules persisted from earlier
   approvals were never consulted for host-scope `run_shell` or external file tools, so
   even an approved command re-screened every time.
4. A degraded or unloaded Decision sidecar failed closed to Ask for *everything*,
   multiplying prompts during sidecar hiccups.

## 2. Design

### 2.1 Tiered confidence rails (`internal/policy/sandbox_gate.go`, `evaluator.go`)

| Action tier | Rail | Applies to |
| :--- | :--- | :--- |
| `HostReadRail = 0.60` | permissive | `file_read` screening of **non-sensitive** external targets |
| `HostActingRail = 0.85` | strict (unchanged) | `file_write` / `file_delete`, sensitive-target reads, mutating external MCP calls, shell commands that do not take the fast path |

`hostScreenRailFor(actionKind, sensitive)` selects the tier inside
`screenExternalFileOp`. Reads of sensitive targets (credential stores, startup files,
persistence vectors, agent-state trees) keep the strict rail. MCP host screening keeps
`HostActingRail` and remains non-session-approvable.

### 2.2 Benign host-command fast path (`hostShellFastAllow`)

A Host Mode `run_shell` command skips the Decision sidecar entirely when **all** hold:

* Host Mode is requested and not disk-blocked (`locked.allow_unsandboxed_exec=true`);
* no disk `tool_rules.ask` / `tool_rules.deny` hit (`explicitAsk == ""`, static denies first);
* no Autopilot high-risk pattern match (`matchAutopilotHighRiskShell == ""`), which
  is subcommand-aware for CLIs with mixed read-only/destructive subcommands
  (`internal/policy/subcommand_risk.go`): read-only subcommands such as `gh repo view`
  or `kubectl get` clear the sniff, destructive subcommands such as `gh release create`
  or `kubectl delete` decline the fast path, and unclassified subcommands fall
  through to the Decision sidecar;
* `IsReadOnlyShellAST(command, parsed)` — LangPOSIX-clean, exclusively read-only simple
  commands / pipelines / lists, no output redirection beyond `/dev/null`, no command
  substitution, no `eval`/`exec`/`xargs`;
* `CommandReferencesSensitivePath(command, realHome)` is false — no word resolves
  (after `~` expansion) to a sensitive external path, broad root (`IsBlockedBroadRoot`),
  or app bundle (`IsInsideAppBundle`); dynamic expansions and `~user` forms conservatively
  report true.

Allowed results carry `AllowHostExec=true` (Host Mode was explicitly enabled; the command
is non-mutating) and `GuardVerdict="skipped"`. This mirrors Plan Mode's established
precedent of AST-only separation when the Decision Model is unloaded, and keeps the
fail-closed invariant for everything the AST cannot prove.

`fastShellAllow` unifies the zero-latency allow paths and is called identically from
`Evaluate` (`evaluateRunShell`) and `EvaluateBatch` (`classifyBatchShell`).

### 2.3 Session-approvable host cards + host path honors session rules

* `hostApprovalAsk` and `applyAutopilotSandboxShell`'s host branch now carry
  `CanApproveSession=true` with `AllowPattern` = canonical shell command
  (`parsed.Canonical`) or `toolName:canonicalTarget` for file tools, whenever no red-line
  triggered. The UI "Approve Session" button is server-gated on `can_approve_session`,
  so no client change was needed.
* `screenExternalFileOp` and `hostShellFastAllow` consult `req.SessionAllowRules`
  **before** any sidecar/guard call; a matching rule yields `DecisionAllow` with
  `AllowHostExec=true` ("approve once, never re-prompt this target this session").
* `hostShellFastAllow` and `fullAccessShellDecision` also consult **subcommand-scoped** rules (`req.SessionAllowSubcommands`, `scope_level = 'subcommand'`, schema v11): token-anchored positional prefix matching restricted to curated subcommand-structured CLIs, rejecting leading value-taking flags and destructive git flags (rule `git push` approves `git push origin main` but never `git pull` or `git push --force`; program-only patterns never auto-allow). `screenExternalFileOp` consults exact `req.SessionAllowRules` only.
* Disk `tool_rules.allow` rules remain Seatbelt-only; host execution requires an explicit
  per-session approval or the deterministic read-only proof above.
* `internal/loop/approvals.go`: a host approval card whose live `pendingMeta` is gone
  (daemon restart, recognized via the persisted `[host approval]` reason prefix) fails
  closed on `approve_session` instead of persisting a broad tool-level pattern.

## 3. Invariants preserved

* Hard red-lines (`checkShellStaticDenies`, `checkExternalFileRedLines`) run **before**
  every fast path and session-rule check; red-line targets deny or force Ask and can
  never be session-approved.
* Disk locks disable host fast paths; host-scope commands fall back to Seatbelt
  enforcement with the documented fallback codes (unchanged).
* A degraded sidecar still fails closed to interactive Ask for every mutating or
  unclassified host action (AGENTS.md wire-parity invariant). Only AST-proven read-only
  commands bypass the sidecar, on a deterministic proof rather than a model verdict.
* The 0.85 rail still gates all mutating and unclassified host execution.

## 4. Tradeoffs

* Read-only host commands referencing **non-sensitive** host paths now execute without
  model screening: Host escape is explicitly user-enabled, reads cannot mutate, and the
  sensitive-path, broad-root, app-bundle, and red-line guards still apply. The goal-drift
  check (`user_goal` alignment) is therefore skipped for these commands — an accepted
  cost of removing ~200–400 ms per-call screening latency.
* `approve_session` on a host card persists a **session-scoped** allow pattern (never a
  global rule); revoking it ends with the session.

## 5. Tests

* `internal/policy/host_scope_test.go`: read-only fast path (simple, git status,
  pipeline), degraded-sidecar fast path, protected-target decline (startup file, netrc,
  broad root, agent-state red-line), session rules skipping guard/sidecar for shell and
  file tools, tiered rails (read clears 0.60, write below 0.85 becomes a
  session-approvable card, sensitive read keeps 0.85), Autopilot host card
  session-approvability, mutating-autopilot no-soft-allow.
* `internal/policy/sandbox_gate_test.go`: rail and degradation assertions now use
  mutating commands, since read-only host commands take the fast path.
* `internal/policy/subcommand_risk_test.go`: curated subcommand classification for
  subcommand-aware CLIs (gh, kubectl, helm, terraform, launchctl, rsync) — read-only
  subcommands clear the sniff, destructive subcommands decline the fast path, and
  unclassified subcommands fall through to the Decision sidecar.
* `make lint` (DAG + golangci-lint) and the full unit suite pass; the only failures in
  an agent sandbox are pre-existing `TMPDIR`-under-`~/.qwg` workspace-validation
  artifacts unrelated to Host Mode policy.