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
