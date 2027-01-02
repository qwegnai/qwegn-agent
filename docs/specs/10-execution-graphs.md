# 10 — Execution Graphs (`delegate_task` Phase 1 & Roadmap)

* **Status:** Phase 1 & Phase 3A Implemented (`CurrentSchemaVersion = 16`)
* **Companion Specs:** [01-project-structure-and-packages.md](./01-project-structure-and-packages.md), [02-protocols-storage-and-security.md](./02-protocols-storage-and-security.md), [07-automations-and-triggers.md](./07-automations-and-triggers.md)

## 1. Purpose & Architecture

`qwegn-agent` evolves the existing `delegate_task` tool and `subagentCoordinator` in place into an Execution Graph engine backed by `agent_runs` and `agent_edges` — no new top-level prefix tools, no external script runtimes, and zero new `go.mod` dependencies.

Pure-Go graph node types and DAG validation (`ValidateGraphSpecs`, `CheckMutatorSerialization`, `DependsTransitively`, `DefaultVerifierVerdictSchema`) live in `internal/store/agent_graph_models.go` (L1) so both `internal/tools` (L2) and future `internal/automation` (L4.5) share one validator without violating `scripts/check_dag.sh`.

## 2. Node Roles, Worktree Binding & Failure Taxonomy (Schema v15)

| Role | `child_session_id` | Execution Path | Default Workspace |
| :--- | :--- | :--- | :--- |
| `research` | UUIDv7 session | LLM turn (read-only) | `parent` |
| `verifier` | UUIDv7 session | LLM turn (read-only) | `parent` or `workspace_from` |
| `challenger` | UUIDv7 session | LLM turn (read-only) | `parent` or `workspace_from` |
| `coder` | UUIDv7 session | LLM turn (mutating) | `inherit` or isolated CoW `worktree` |
| `code` | `NULL` (SQL) | `tools.Execute("run_shell")` inside Seatbelt (0 LLM tokens) | `parent` or `workspace_from` (`read_only: true` default) |

- **`workspace_from`:** Allowed on `code`, `verifier`, and `challenger`. Explicit targets must be a transitive `depends_on` ancestor with `role='coder' && workspace='worktree'`. Auto-binds across transitive `depends_on` ancestors when omitted and exactly one worktree coder ancestor exists; rejected when >1 distinct transitive worktree ancestors exist without explicit `workspace_from`. Child session/worktree binding occurs lazily in `launchReadyNodes` so downstream nodes observe the live upstream `WorktreePath` (failing closed if missing).
- **`ReadOnlyWorkspace` SBPL:** `code` nodes default to `read_only: true`, emitting an explicit `(deny file-write* (subpath (param "WORKSPACE")))` after allow blocks and omitting `SandboxExtraWritePaths` while keeping `SCRATCH_ENV` (`TMPDIR`, `GOCACHE`, `GOMODCACHE`) writable so build/test caches do not enter merged coder diffs. Mutating (`read_only: false`) `code` nodes join `CheckMutatorSerialization`, acquire `workspaceLock`, and are blocked in `ModeReadOnly`.
- **`failure_class` (separate from `status`):** Non-empty only when `status = 'failed'`:
  - `blocked_env` (timeout, `SEATBELT_DENIED`, exit `126`/`127`, startup/profile error, missing workspace/worktree) — never retried.
  - `blocked_policy` (`DecisionDeny` or fail-closed `DecisionAsk`) — never retried.
  - `failed_verification` (non-zero command exit or `verifier` `passed: false` / invalid verdict) — eligible for `on_fail`.
  - `budget_exhausted` (`max_attempts` > 1 exhausted, graph-wide `24`-execution cap, or `TOKEN_BUDGET_EXCEEDED`).
- **`attempts_json`:** Archives each completed attempt (`<= 2 KiB` summary per entry) before resetting a node row for `on_fail` or `retry_branch`; both live `agent_runs.output_blob_id` and archived `attempts_json` `output_blob_id` entries are protected from blob GC and readable by parent, producing child, and sibling subagent sessions via `BlobOwnedBySession`.

## 3. `code` Node Policy Matrix

Every `code` node evaluates `m.policy.Evaluate` with `ToolName: "run_shell"` (closing the `policy.isReadOnlyTool` bypass on `delegate_task`) and executes strictly inside Seatbelt (`HostExec: false`, `AllowLoopback: false`, `FullAccessHostEnv: false`):

| Parent Mode | `read_only: true` | `read_only: false` | `DecisionAsk` |
| :--- | :--- | :--- | :--- |
| `read-only` / Plan Mode | Screened via `ModeReadOnly` | Denied at spawn | Fail closed (`blocked_policy`) |
| `ask` / `sandbox-auto` / Autopilot | Screened via Seatbelt policy | Screened via Seatbelt policy | Fail closed (`blocked_policy`) |
| `full-access` / Host Mode | Clamped to `sandbox-auto` + `ScopeSandbox` | Clamped to `sandbox-auto` + `ScopeSandbox` | Fail closed (`blocked_policy`) |
| `unattended` | Seatbelt + `Unattended: true` | Seatbelt + `Unattended: true` | Fail closed (`blocked_policy`) |

`spec_json` stores normalized node specs only — never resolved Vault secrets or volatile permission grants.

## 4. Correction Loops (`on_fail`), `retry_branch` & Coordinator Invariants

- **`buildDAGState` edge partitioning:** Counts only `edge_kind = 'depends_on'` for topological dependencies; stores `on_fail` edges separately to prevent cycles/deadlocks.
- **Coder-owned retries & diamond safety:** `max_attempts` (`1..3`) is valid only on `role='coder'`. When `on_fail` omits `max_attempts` and the coder also omits it, the coder promotes to `2`; if `on_fail.max_attempts` is set and the coder omitted it, the coder promotes to `on_fail.max_attempts` (explicit `on_fail.max_attempts > coder.max_attempts` is rejected). Multiple downstream `code`/`verifier` nodes may point `on_fail` to the same `coder`. When a check fails with `failed_verification`, the coordinator waits for in-flight descendants of that `coder`, coalesces all defects into one valid-JSON `DefectPacket` (`<= 4096` bytes, including `stderr_tail` for `code` nodes), archives attempts into `attempts_json`, increments `attempt` on target + descendants, resets the `coder` and **all transitive `depends_on` descendants** (recomputing `remDeps` strictly inside the reset scope so settled external deps never stall), and continues the `coder` in its existing session and worktree with a `beforeSeq` watermark so stale attempt-1 text is never returned. Unrelated parallel branches remain untouched.
- **`verifier` strict-boolean `passed`:** When a `verifier` has `on_fail`, omitted `output_schema` receives `DefaultVerifierVerdictSchema()`. Custom schemas must declare `properties.passed.type == "boolean"` in `required`. Parsing uses the untruncated normalized JSON output and fails closed (`failed_verification`) on `false` or invalid/missing boolean `passed` (including schema retry failure).
- **`action: "retry_branch"` & HTTP endpoint:** Accepts `subagent_id` or (`group` + `node_key`), acquires `activeGroups` (`ErrSessionBusy` on collision), enforces live `ModeReadOnly` + approval-mode tightening + upstream `succeeded` + worktree existence preconditions, rebuilds nodes from persisted `spec_json` with the *current* parent turn's live security envelope, resets target + transitive descendants (`Attempt = 1`, prior run archived in `attempts_json`), emits `subagent.started`, and preserves passing siblings. `POST /v1/agent/subagents/{id}/retry-branch` exposes the same async branch recovery to the UI without consuming a parent LLM turn (`404` `SUBAGENT_NOT_FOUND`, `409` `SESSION_BUSY`/`WORKTREE_MISSING`, `400` `RETRY_BRANCH_INVALID`, `200` `{"result": ...}`; rejects active parent turns).
- **Live `code` output & WebUI DAG observability:** `code` nodes stream a redacted, UTF-8-safe rolling 4096-byte `output_tail` (throttled `250ms`) over SSE `subagent.progress`. `AgentRunDTO.attempts` decodes archived `attempts_json` entries alongside `attempts_count`. `internal/ui/assets/js/components/subagent-dag.js` renders an offline Light-DOM `<svg>` DAG (`depends_on` solid forward curves, `on_fail` dashed amber back-arcs, keyboard-accessible node selection) toggled from `subagent-panel.js`, which also surfaces live output tails, collapsible attempt history, and one-click `Retry Branch` controls.
- **Coordinator hardening:** `batchStops` and `activeGroups` key by `(parentSessionID, groupID)` (preventing cross-session collisions and fixing multi-batch cancellation clobber); `MergeSubagent`/`DiscardSubagent` reject active groups with `ErrSessionBusy`; `code` nodes acquire `c.sem`, register in `registerActiveExec`, use `c.mgr.agentDataDir`, load effective allow rules, wire `parentRun.redactor`, and classify `context.Canceled` as `cancelled`; `groupTokenBudget` charges `parentRun.tokenUsedIn/Out` atomically (handling `0` remaining cap accurately); cancelled dirty worktrees and unreferenced zero-diff worktrees are removed at batch settlement.
- **Zero-migration Phase 2 quick wins shipped:** `compactSession` freezes a deduplicated `<= 2048`-byte `[Active Plan Snapshot]` from `session_plans` into `compactions.summary_text` strictly at compaction commit time (0% Radix KV drift), and `formatUpstreamSummary` exposes `blob:<sha256>` (`read_file(blob_id=...)`) references readable by sibling subagents.

## 5. Hard Limits

| Limit | Value |
| :--- | :--- |
| `maxDelegateTasks` per batch | `8` |
| `max_attempts` per coder / `on_fail` | `1..3` |
| `maxTotalNodeExecutions` per batch | `24` |
| `code` node `timeout_sec` | `1..600` (default `120`) |
| `code` node `command` length | `<= 4096` chars |
| `DefectPacket` size | `<= 4096` bytes |
| `attempts_json` per-entry summary | `<= 2048` bytes |

## 6. Deferred Phases

- **Phase 2 (Remaining Optional — Schema v16):** Extend `session_plans` with optional `acceptance_criteria` and `hypotheses` (preserve-when-omitted on `update_plan`) only if real compacted Autopilot traces outgrow existing `SessionPlan` items/notes. *(Slim `SessionPlan` compaction snapshot and blob-first sibling handoffs are already implemented.)*
- **Phase 3A (Implemented — Schema v16):** Headless `Manager.ExecuteGraph(ctx, GraphRunConfig)` runs `automations.graph_spec_json` inside unattended Seatbelt-sealed sessions using a dedicated `autoSem` (cap `2`) so background graphs never starve interactive subagent slots (`sem`). `store.ParseAndValidateAutomationGraphSpec` is shared across L1/L4.5, rejects `fork: true`, and `graph_spec_json` is canonically hashed into `automations.spec_sha256` (TOCTOU `/enable`). *(Offline SVG rendering `subagent-dag.js` and live `code` output streaming are also implemented.)*
- **Explicit Non-Goals:** `role: "human_gate"` (use parent `ask_user` + `subagent-panel.js` Diff/Merge/Discard), boot-resumable `paused` graphs via `RecoverOnBoot`, external JS/Python workflow runtimes, SQLite `knowledge_edges` / Neo4j (GraphRAG stays in `qwegine` Cognitive Vault v2 behind `qwg_vault_query`).
