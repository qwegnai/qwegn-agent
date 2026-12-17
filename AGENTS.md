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

## Seatbelt Shell & Embedded WebUI Invariants
- Execute sandboxed shell commands with `/bin/sh -c --` (`LangPOSIX` parity; never `/bin/zsh` glob qualifiers). Keep `(deny ... AGENT_DATA_DIR)` before `(allow ... SCRATCH_ENV)` in SBPL and block sandbox-managed env vars (`HOME`, `PATH`, `TMPDIR`, `GOCACHE`, etc.) from `shell_env_allowlist`.
- Keep every file under `internal/ui/assets/` `<= 500` lines (`800` hard cap), 100% offline (zero `https://` outside W3C XML namespaces), zero `innerHTML`, and zero inline `on*=` handlers.
- Use `fetch()` + `ReadableStream` for SSE (never `EventSource`), keep `AGENT_MD_SANITIZER` `elements`-only with zero raw `style` attribute, and feature-detect `interestForElement` on `HTMLButtonElement.prototype`.
