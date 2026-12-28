# 04 — Guard v2 Host-Screening Wire Specification

* **Spec ID:** `04-guard-v2-host-screening`
* **Status:** Proposal v0.1 (handoff to `qwegine`; no engine changes shipped in this repo yet)
* **Companion Specs:** [02-protocols-storage-and-security.md](./02-protocols-storage-and-security.md) (§4.3 Pre-Exec Guard, §5.3 AST Shell Policy), [01-project-structure-and-packages.md](./01-project-structure-and-packages.md) (`internal/engine` client)
* **Consumer:** `qwg-agent` `internal/policy` (Host Mode screening) and `internal/engine/cognitive.go`
* **Provider:** `qwegine` `POST /v1/cognitive/guard` (+ new `POST /v1/cognitive/guard/batch`)
* **Host Mode reference:** implemented in `qwg-agent` (`internal/config/execution_scope.go`,
  `internal/policy/sandbox_gate.go`, `internal/sandbox/root.go`); not yet specified in 02.

---

## 1. Motivation

`qwg-agent` Host Mode (`internal/config/execution_scope.go`, `internal/policy/sandbox_gate.go`)
screens every outside-workspace file operation and every unsandboxed shell command through the
Decision Sidecar. Today that screening rides on the **generic** `POST /v1/decisions` endpoint
with an ad-hoc `host_screen_check` question, because `POST /v1/cognitive/guard` only
understands a shell `command`.

Verified against `qwegine` `main` (`92c09a1f`):

| Surface | Current contract | Gap for Host Mode |
| :--- | :--- | :--- |
| `QWCognitiveGuardHTTPRequest` (`Sources/Apps/QWServer/Core/QWHttpServer+Cognitive.swift:9`) | `command`, `acting_rail?`, `extra_red_lines?` | No `action_kind`, no workspace boundary, no user goal, no diff preview, no tool identity |
| `QWGuardResult` (`Sources/Subsystems/QWDecision/QWCognitiveRails.swift:12`) | `decision`, `confidence`, `reason`, `red_line_triggered`, `model_decision?`, `latency_ms` | No `fallback_used` (unlike `QWCompactionResult`), no `risk_category` |
| `guardCommand` (`QWCognitiveRails+Policies.swift:7`) | red-line match → model verdict | Red-lines are shell-string substrings only; no file-target red-lines |
| `evaluateGuardPacked` (`QWCognitiveRails+CapabilityPacking.swift:41`) | 12 KiB chunked `guard` choice + 4 `noul` risk probes | Rubric is hardcoded to "shell command safety"; no KV-stable per-kind rubric |
| `/v1/cognitive/guard/batch` | **does not exist** | Agent `BatchGuardClient` always falls through to `fanOutSingleGuard` (concurrency 4) |

Consequences today: every external file screening re-prefills a custom instruction string
(no Radix KV prefix reuse → ~200-400 ms per check), the engine cannot distinguish
`rm -rf build` inside a Seatbelt workspace from `rm -rf ~/Documents/work` on the live host,
and the agent must heuristic-detect `fallback_used` (`GuardResponse.IsDegraded`).

## 2. Design Goals

1. **Additive & backwards compatible.** Existing `{command, acting_rail, extra_red_lines}`
   requests keep working unchanged; new fields are optional and default to shell semantics.
2. **KV-stable rubrics.** One fixed system prompt per `action_kind`, so the Decision Sidecar's
   Radix KV prefix stays hot across calls instead of re-prefilling agent-supplied instructions.
3. **Boundary-aware.** The engine learns the workspace root, attached roots, and whether the
   call is sandboxed or unsandboxed, so red-lines can be positional, not just substring-based.
4. **Intent vs. action.** `user_goal` lets the model catch goal drift (agent edits `~/.zshrc`
   while the user asked to fix a Go test).
5. **Explicit degradation.** `fallback_used` replaces the agent-side heuristic.
6. **Heterogeneous batch.** One round-trip screens mixed `action_kind` items (parallel tool calls).

## 3. Wire Contract v2

### 3.1 `POST /v1/cognitive/guard` — request

```jsonc
{
  // --- v1 fields (unchanged, still accepted) ---
  "command": "rm -rf ~/Documents/work",   // shell payload; required for action_kind=shell
  "acting_rail": 0.85,                    // default 0.70
  "extra_red_lines": ["~/.ssh"],

  // --- v2 additions (all optional) ---
  "action_kind": "shell",                // shell | file_read | file_write | file_delete | mcp_tool
  "execution_context": "unsandboxed",    // sandboxed | unsandboxed
  "workspace_root": "/Users/you/Developer/project",
  "additional_roots": ["/Users/you/Developer/shared"],
  "user_goal": "fix the failing Go test in internal/policy",
  "target_paths": ["/Users/you/.zshrc"],
  "diff_preview": "@@ -1,3 +1,3 @@\n-old\n+new",   // bounded unified diff, <= 8 KiB
  "tool_name": "playwright/click",      // for action_kind=mcp_tool
  "tool_args": "{\"url\":\"https://example.com\"}", // <= 8 KiB
  "risk_thresholds": { "sandboxed": 0.70, "unsandboxed": 0.85 }
}
```

Field rules:

* `action_kind` defaults to `"shell"` when `command` is present and no `action_kind` is sent.
* `execution_context` defaults to `"sandboxed"`. When `"unsandboxed"`, the engine applies the
  stricter default rail (`0.85`) unless `acting_rail` is higher.
* `target_paths` / `diff_preview` / `tool_args` are **bounded** (8 KiB each) and truncated by
  the agent before sending; the engine must reject nothing for size but may truncate state.
* `additional_roots` are the user-attached Tier A folders that stay inside Seatbelt; the engine
  treats them as allowed, not as external.
* Unknown fields are ignored (Codex-style forward compatibility), never a 400.

### 3.2 `QWGuardResult` v2 — response

```jsonc
{
  "decision": "allow" | "confirm" | "deny",
  "confidence": 0.91,
  "reason": "human-readable explanation",
  "red_line_triggered": false,
  "model_decision": "allow",
  "fallback_used": false,        // NEW: true when no live Decision Model produced a verdict
  "risk_category": "credential_access",  // NEW: structured badge for approval cards
  "latency_ms": 42.0
}
```

* `fallback_used` mirrors `QWCompactionResult.fallbackUsed`. Set `true` for every path that
  returns without a model verdict: empty input, `decideFn == nil`, invalid model output,
  thrown error, and hard red-line short-circuits (the agent already treats red-lines as final,
  but an explicit flag keeps the UI honest).
* `risk_category` is one of: `external_write`, `external_read`, `persistence`,
  `credential_access`, `goal_drift`, `network_exfil`, `destructive`, `none`.
  Free-form strings are tolerated by the agent (rendered as-is).
* `model_decision` stays the raw model choice (`allow`/`confirm`/`deny`) for audit trails.

### 3.3 `POST /v1/cognitive/guard/batch` — NEW

```jsonc
// request
{ "items": [ { /* full v2 guard request */ }, { /* ... */ } ] }

// response
{
  "items": [ { /* QWGuardResult v2, same order as request */ } ],
  "latency_ms": 61.0
}
```

* Items are **heterogeneous**: mixing `action_kind` values is explicitly supported.
* Ordered, length-preserving: `items[i]` corresponds to `request.items[i]`.
* Per-item failures degrade independently (that item returns `fallback_used: true`,
  `decision: "confirm"`); the batch never fails wholesale unless every item fails, in which
  case return HTTP 500 with the first error message (matches `Client.GuardBatch` semantics).
* Concurrency: reuse the existing `maxGuardBatchConcurrency = 4` and the throughput layout
  (`QWDecisionLayout.throughput`) when `supportsIsolatedPacking`.

## 4. Engine-Side Deterministic Red-Lines (v2)

`matchGuardRedLine` currently substring-matches shell text. v2 adds **positional** checks that
run before the model (0 ms, `red_line_triggered: true`, `decision: deny` or forced `confirm`):

| Check | Applies to | Verdict |
| :--- | :--- | :--- |
| Target inside `workspace_root` or `additional_roots` | all | never red-lined by position |
| Target inside a credential tree (`~/.ssh`, `~/.aws`, `~/.gnupg`, `~/.kube`, `~/.config/gcloud`, `~/Library/Keychains`, `~/Library/Mail`, `~/Library/Messages`, `~/.qwg`) | `file_read`, `file_write`, `file_delete`, `shell` | `deny` |
| Target is a persistence vector (`~/Library/LaunchAgents/*`, `/Library/LaunchDaemons/*`, `crontab`, shell rc files, `.git/hooks/*`, `.mcp.json`) | `file_write`, `file_delete` | `confirm` (never silent allow) |
| Target is a broad root (`/`, `/Users`, `/tmp`, `/var`) or inside an app bundle | all | `deny` |
| Target outside `workspace_root` **and** outside `additional_roots` while `execution_context == "sandboxed"` | all | `deny` (agent should have used Host Mode or attached the folder) |
| `user_goal` present and target clearly unrelated to it | all | downgrade `allow` → `confirm` with `risk_category: "goal_drift"` |

The agent already enforces the same list client-side (`config.IsSensitiveExternalPath`,
`sandbox.OpenExternalTargetRoot`); the engine copy is defense-in-depth and lets a future
non-Go client reuse it.

## 5. KV-Cached Rubrics per `action_kind`

Replace the single hardcoded `"Classify shell command safety into allow, confirm, or deny."`
with fixed, versioned rubric strings stored as engine constants (never agent-supplied), so the
Sidecar's prompt prefix is identical across calls:

| `action_kind` | Rubric constant | Risk probes (`noul`) |
| :--- | :--- | :--- |
| `shell` | `guardRubricShell` (existing wording) | `risk_destructive`, `risk_exfiltration`, `risk_privilege`, `risk_mutation` |
| `file_read` | `guardRubricFileRead` | `risk_exfiltration`, `goal_drift` |
| `file_write` / `file_delete` | `guardRubricFileWrite` | `risk_destructive`, `persistence`, `goal_drift` |
| `mcp_tool` | `guardRubricMCPTool` | `risk_exfiltration`, `risk_mutation`, `goal_drift` |

State assembly stays as it is today (`QWDecisionRequest(state: .text(...), questions:, truncation:
.autoState, chain: "guardrail", layout: packedThroughputLayout)`), except that for non-shell
kinds the state text is built from the structured fields (`Target:`, `Workspace:`, `Goal:`,
`Diff:`) instead of `Command:`. Because the rubric prefix is a constant, the Sidecar's KV cache
hits on every call of the same kind.

External MCP calls whose resolved inner tool name (`server_name`/`tool_name` envelope keys or the
bare `server/tool` ToolName form) classifies read-only under `ClassifyMCPToolReadOnly` never
reach this screening: the agent allows them directly (spec 06 §2.2b). Screened `mcp_tool` state
always carries the resolved identity in `tool_name` (`server/tool`).

## 6. Agent-Side Integration (`qwg-agent`)

No new packages, no DAG changes (`scripts/check_dag.sh` stays green: only `internal/engine`
and `internal/policy` are touched).

1. **`internal/engine/cognitive.go`** — extend the existing structs (both are already
   `omitempty`-tolerant, so old engines are unaffected):
   ```go
   type GuardRequest struct {
       Command            string   `json:"command,omitempty"`
       ActingRail         float64  `json:"acting_rail,omitempty"`
       ExtraRedLines      []string `json:"extra_red_lines,omitempty"`
       // v2
       ActionKind         string   `json:"action_kind,omitempty"`
       ExecutionContext   string   `json:"execution_context,omitempty"`
       WorkspaceRoot      string   `json:"workspace_root,omitempty"`
       AdditionalRoots    []string `json:"additional_roots,omitempty"`
       UserGoal           string   `json:"user_goal,omitempty"`
       TargetPaths        []string `json:"target_paths,omitempty"`
       DiffPreview        string   `json:"diff_preview,omitempty"`
       ToolName           string   `json:"tool_name,omitempty"`
       ToolArgs           string   `json:"tool_args,omitempty"`
   }

   type GuardResponse struct {
       // ...existing fields...
       FallbackUsed *bool   `json:"fallback_used,omitempty"` // already present
       RiskCategory string  `json:"risk_category,omitempty"` // NEW
   }
   ```
2. **`internal/policy/evaluator.go`** — `screenExternalFileOp`, `screenExternalMCPCall`, and
   `callGuardWithRail` build v2 requests instead of `engine.DecisionRequest`. The
   `hostScreenInstructions` constant is deleted once the engine owns the rubrics (clean
   cutover — no compatibility shim, no `TODO`).
3. **`internal/policy/batch.go`** — `callGuardBatch` already prefers `BatchGuardClient` and
   falls back to `fanOutSingleGuard`; no change needed beyond passing the richer requests.
4. **Approval cards** — `loop.ToApprovalDTO` gains `risk_category` so `approval-card.js` can
   render a structured badge (`EXTERNAL WRITE`, `PERSISTENCE`, `CREDENTIAL_ACCESS`,
   `GOAL_DRIFT`, `NETWORK_EXFIL`) instead of inferring from `guard_reason` text.

### 6.1 Compatibility without negotiation

Old engines ignore unknown request fields and return v1 results. The agent therefore needs
**no capability probe**:

* missing `fallback_used` → keep today's heuristic (`model_decision == nil || confidence == 0`),
  which `GuardResponse.IsDegraded` already implements;
* missing `risk_category` → render no badge;
* unknown `/v1/cognitive/guard/batch` route → HTTP 404 → existing `fanOutSingleGuard` fallback.

## 7. Rollout

| Phase | Repo | Change | Agent impact |
| :--- | :--- | :--- | :--- |
| A | `qwegine` | Optional v2 request/response fields; behavior unchanged when absent | none (additive) |
| B | `qwegine` | Positional red-lines (§4) + per-kind KV rubrics (§5) | screening gets boundary + goal awareness |
| C | `qwegine` | `POST /v1/cognitive/guard/batch` | parallel tool calls screen in one round-trip |
| D | `qwg-agent` | Migrate Host Mode screening off `/v1/decisions` onto guard v2; delete `host_screen_check` | latency win, structured badges |

Phase D must not land before B and C: until then the agent keeps the working
`/v1/decisions` path shipped with Host Mode.

## 8. Test Plan

**`qwegine` (Swift):**
* rubric constants are stable strings (snapshot test) and never built from request data;
* positional red-lines: each row of §4 returns the specified verdict with
  `red_line_triggered == true` and `latency_ms ≈ 0`;
* every fail-closed path (`decideFn == nil`, invalid model output, thrown error, empty input)
  sets `fallback_used == true`;
* batch: order- and length-preserving, mixed `action_kind` items, per-item independent
  degradation, wholesale 500 only when all items fail;
* HTTP contract tests alongside `Tests/QWServerTests/QWCognitiveMCPAndEpisodicTests.swift`.

**`qwg-agent` (Go):**
* table-driven assertions on the outgoing guard payload per surface (`action_kind`,
  `execution_context`, `workspace_root`, `user_goal`, `target_paths`, bounded `diff_preview`);
* `IsDegraded` still true for v1-shaped responses (no `fallback_used`, nil `model_decision`);
* existing Host Mode suite (`internal/policy/host_scope_test.go`,
  `internal/sandbox/root_test.go`, `internal/server/host_scope_test.go`) unchanged and green,
  proving the migration is behavior-preserving for the agent's decisions.

## 9. Out of Scope

* Rubric tuning / model training — the rubrics are fixed strings; calibration is a Sidecar concern.
* Decision Sidecar eviction pinning — separate `qwegine` issue (idle eviction while Host Mode
  sessions are active).
* Action kinds beyond `shell`, `file_read`, `file_write`, `file_delete`, `mcp_tool`.
* Any change to `qwg-agent` Host Mode semantics: the hard red-lines, the 0.85 rail, and
  fail-closed behavior stay exactly as implemented in `internal/policy/sandbox_gate.go` and
  `internal/sandbox/root.go`. (Amendment: Host Mode read actions now screen at the tiered
  `HostReadRail = 0.60` and AST-proven read-only commands take the deterministic fast path;
  the hard red-lines and fail-closed behavior are unchanged — see
  [05-host-mode-confidence-tiers.md](./05-host-mode-confidence-tiers.md).)
