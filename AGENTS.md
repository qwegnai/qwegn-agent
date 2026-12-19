# qwegn-agent Workspace Guidelines

## Public `main` Release Contract
- `qwegnai/qwegn` clones `qwegnai/qwegn-agent` `main` directly during every Qwegn release build to compile and bundle `qwg-agent` into `Qwegn.app`.
- Keep `main` always green, Apache-2.0 clean, and free of hardcoded personal paths or ignored build/runtime artifacts (`bin/`, `out/`, `*.db*`).
- After pushing commits to `main`, verify the GitHub Actions `ci` run passes (`gh run watch <id> --repo qwegnai/qwegn-agent --exit-status`).

## Seatbelt Sandbox & Integration Test Portability
- Never weaken production `sandboxPATH` or `baselineSBPLHeader` to inherit host `PATH` or `$HOME` for CI toolchains (such as GitHub Actions `hostedtoolcache`).
- In `//go:build integration` tests, resolve probed binaries via `exec.LookPath`. When a binary's directory sits outside `sandboxPATH`, prepend that directory to `PATH` inside the test command and grant read-only access strictly to its toolchain root (e.g., `go env GOROOT`) via `ShellRequest.SandboxExtraReadPaths`.

## Go Integration Linting & Parallel Subtest Cleanup
- `make lint` runs `golangci-lint` without the `integration` build tag; after editing `//go:build integration` files, also run:
  `go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0 run --build-tags=integration ./...`
- When subtests call `t.Parallel()`, register shared resource teardown (such as `jail.Close()`) with `t.Cleanup(...)` instead of `defer` so cleanup executes after all parallel subtests complete.

## Pre-Push Verification
- Run `make ci` (package DAG, WebUI asset lint, `golangci-lint`, `-race` unit tests, static `CGO_ENABLED=0` `darwin/arm64` build + `otool -L`, and Seatbelt smoke) before pushing.

## Architecture & Dependency Boundaries
- Keep agent settings independent in `~/.qwg/agent/settings.json` (`0o600`, ergonomic vs disk-locked split). Never couple agent knobs into `qwegine`'s `QWKnobRegistry`.
- Keep Qwegn Vault strictly via stateless `POST /mcp` (`405`-safe on `GET`/`DELETE`) with the frozen 8-tool prefix (4 built-in Go tools + 4 curated Qwegn MCP tools) so Qwegn Radix KV prefixes never invalidate mid-session.
- Store sessions in daemon-owned zero-CGO SQLite (`state.db`, `umask 0077`, single writer) with global `sha256` `blobs` (protected by `blobMu` across `PutBlob` and GC) rather than browser `localStorage`.
- Pin Go `1.27` (`CGO_ENABLED=0`) and keep `go.mod` limited to the 4 allowlisted direct dependencies enforced by `./scripts/check_dag.sh`.

## Live `qwegine` Wire Parity Invariants
- Send explicit `Content-Length` (`[]byte` + `bytes.NewReader`, zero `Transfer-Encoding: chunked`) on every Go request to `qwg serve`; `QWHttpIncrementalParser` rejects chunked requests with `501`.
- Treat `RerankScreenResponse.Items` as a kept-only allowlist (quarantine any chunk ID omitted from `Items`, including `len(Items) == 0`); never fail open when `err == nil`.
- Detect unloaded decision sidecar on `QWGuardResult` via `!red_line_triggered && (model_decision == nil || confidence == 0.0)` (wire JSON has no `fallback_used` key) and drop `sandbox-auto` to `ask`.
- Decode `qwg_episodic_recover` as a top-level JSON array first (`[]turn`), fan out across rotated `_eN` shards, and send `video/*` attachments as `video_url` (never `image_url`).
- When calling `POST /v1/cognitive/supervise` for interactive or autonomous agent loops (not terminated background daemons), always pass `exit_code: nil` and include tool exit codes inside `tail_output` so `QWCognitiveRails` runs semantic `is_looping`/`goal_drift` checks instead of triggering the non-zero `exit_code` `factOverride`. Supervise only on `>= 2` consecutive error steps or periodic intervals, nudge on the first alert, and pause only on `>= 2` sustained alerts (clearing the streak on any clean step).
- Keep extended UDS proxy read timeouts (`185s`) in `qwegine`'s `QWHttpServer+AgentProxy.swift` for interactive host dialogs (such as macOS `NSOpenPanel` folder pickers).
- Preserve `store.PartReasoning` as `ChatMessage.ReasoningContent` (`reasoning_content`) on assistant turns so Qwen3.8/Qwen4 templates do not BPE-merge `\n\n` at token `N-1` and leak warm-RAM slots. When `reasoning_effort` is `"auto"`, latch the resolved effort from `X-Qwegn-Decision-Route` per `(sessionID, modelID, compactionID)` (clearing on compaction/`DropSession`) to avoid per-step routing latency and `qwegine`'s 32K sticky-guard `"auto"->"medium"` cache wipe. Assign non-forked sibling subagents of the same role a shared role-scoped `CacheSalt` (`parentSalt + ":role:" + role`).

## Agent Loop, Autopilot & Queue Invariants
- **Autopilot Seatbelt sweet spot:** Under `sandbox-auto` with Autopilot or `/goal` enabled, keep Tier-1 AST/disk red-lines (`DENY`) and Tier-2 high-risk/irreversible/remote operations (`ASK`: `git push`, `git reset --hard`, `git clean -f`, `rm -rf .git`, remote transfer/cluster CLIs, package publish, HTTP write flags, sensitive files, `download_file`, external mutating MCP) enforced, while auto-allowing ordinary workspace-confined `run_shell` commands inside the network-isolated Seatbelt jail even when `qwg_guard` returns soft `confirm` or sidecar is degraded. Never weaken non-Autopilot `sandbox-auto`, `ask`, or `read-only` modes.
- **Ephemeral nudges vs. persisted steers:** Keep internal loop nudges (verification-before-done, goal continuation, supervisor alerts) ephemeral on `activeRun` (cleared after `runLLMStepWithOverflowRetry` succeeds) so they never pollute `UndoLastTurn` or turn-duration timers; persist user-authored mid-turn `steer` messages as `store.RoleUser` so they stay append-only for Radix KV prefix cache reuse.
- **Step budgets & SQLite `pause_reason`:** Pass `0` from `StartTurn` so `initTurnLimitsAndAutopilot` resolves per-session Autopilot/Goal step budgets; `0` means unbounded (Autopilot/Goal default: run until the goal is complete — no turn or wall-clock cap). Keep `sessions.pause_reason` strictly within its SQLite `CHECK` constraint (`max_steps` / `repeated_tool_errors`) and carry rich reasons in SSE `pause_detail` and `warning` events. The only autonomous-stop guardrails are the repeated-identical-tool-error circuit breaker (`max_consecutive_tool_errors`), the Supervisor escalate verdict, and the compaction cap; interrupt and ask the user via `ask_user` when tools fail sequentially.
- **Turn-end release ordering:** Release `m.activeRuns` after `UpdateSessionStatus` and before publishing SSE `turn.completed` so immediate post-turn actions (`Undo`, `Continue`, queued auto-dispatch) never race with `ErrSessionBusy`.
- **Hermetic loop tests:** Pass `RealHomeDir: filepath.Join(base, "home")` (preventing host `~/.qwg/skills` leakage), `Plans: st` when testing `update_plan`, and a mock `sandbox.Runner` when unit-testing `run_shell` loops.
- **Autopilot UI mode upgrade:** Enabling Autopilot or `/goal` in `composer-toolbar.js` must auto-upgrade `ask`, `read-only`, or active `plan_mode` to `sandbox-auto` (storing `autopilot_return_mode` to restore `ask` on disable), while keeping raw server `PATCH /v1/agent/sessions/:id` strict so API `read-only` invariants stay intact.
- **Plan Mode screening & Planner persona:** When `plan_mode` is active, automatically switch the base system prompt (and toolbar preset display) to `architect-planner`. Under `ModeReadOnly`, always deny unconditionally mutating built-ins (`edit_file`, `download_file`, `qwg_vault_mount`, `manage_process` `stop`); evaluate `run_shell` and external MCP calls via `POST /v1/decisions` (`read_only` vs `mutating`, rail `>= 0.75`, Seatbelt enforced) when the Decision Model is loaded, and fall back to strict POSIX AST (`IsReadOnlyShellAST`) / `ClassifyMCPToolReadOnly` separation when unloaded. Never rely on `evaluateOtherToolStatic`'s `!req.Mutating` allow shortcut in read-only MCP screening, and keep `IsReadOnlyShellCommand` strictly simple for parallel tool execution safety.
- **Loop & subagent resilience:** Auto-retry silent empty reasoning-only assistant steps (up to 2× via ephemeral nudge) without persisting blank messages; trigger a single no-tools synthesis pass when a subagent pauses on `max_steps` or finishes with empty text (marking paused-empty runs `failed`); synthesize interrupted tool results for orphaned `tool_call` IDs in `buildChatMessages`.

## Seatbelt Shell & Embedded WebUI Invariants
- Execute sandboxed shell commands with `/bin/sh -c --` (`LangPOSIX` parity; never `/bin/zsh` glob qualifiers). Keep `(deny ... AGENT_DATA_DIR)` before `(allow ... SCRATCH_ENV)` in SBPL and block sandbox-managed env vars (`HOME`, `PATH`, `TMPDIR`, `GOCACHE`, etc.) from `shell_env_allowlist`.
- Keep every file under `internal/ui/assets/` `<= 500` lines (`800` hard cap), 100% offline (zero `https://` outside W3C XML namespaces), zero `innerHTML`, and zero inline `on*=` handlers.
- Use `fetch()` + `ReadableStream` for SSE (never `EventSource`), keep `AGENT_MD_SANITIZER` `elements`-only with zero raw `style` attribute, and feature-detect `interestForElement` on `HTMLButtonElement.prototype`.
- Mount question cards at the requesting assistant message's chronological position (`tool_run_id` → `message_id`) so answered tiles flow up in place instead of sticking to the history tail; unresolvable anchors fall back to the trailing bucket.
- Full Access mode (`locked.allow_full_access=true`, disk-only opt-in) forces Host scope for `run_shell`, skips the Decision Model rails, and still enforces hard red-lines, ask rules, and the destructive-operation sniff; never relax file/MCP/web screening (spec 06).

## External Stdio MCP & Workspace Path Invariants
- Enrich `PATH` lookup and child `cmd.Env` strictly inside `internal/mcp/stdio.go` for user-configured external stdio MCPs (never weakening Seatbelt `sandboxPATH` or `baselineSBPLHeader`). Decouple stdio startup (`45s` single-flight async probe, `1.5s` short sync wait returning `connecting`) from 15s UI polls so slow `npx`/`uvx`/`go run` servers are never SIGKILLed mid-startup; use `os.Pipe()` + a single `cmd.Wait()` goroutine for `IsAlive()` (never racing `cmd.Wait()` against `StdoutPipe()`) and retain a bounded `stderr` tail for diagnostics.
- Scope `.qwg` shell red-lines to home directories (`~/.qwg`, `$HOME/.qwg`, `/users/<user>/.qwg`, `<realHomeDir>/.qwg`) rather than bare `.qwg/` so workspace-local `./.qwg/` exclusions succeed. Normalize workspace-confined absolute paths via `sandbox.NormalizeWorkspacePath` before `os.Root` checks, default `""`/`"."`/`"/"` Vault `workspace_path` to `WorkspaceRoot`, and retry confined `root.RemoveAll` after `os.Root`-scoped `Chmod` (skipping symlinks) on `ErrPermission` (e.g., `gomodcache`).
