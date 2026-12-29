---
name: qwegn-agent-sdlc
description: >-
  Use when implementing features, fixing bugs, running verification gates,
  merging worktrees, or troubleshooting CI failures in the qwegn-agent repository.
---

# qwegn-agent SDLC, Worktree & CI Runbook

Follow this cadence on every `qwegn-agent` task so `main` stays green for `qwegnai/qwegn` release builds.

## Procedure

1. **Ground Read-Only From Artifacts:**
   - Read the relevant spec under `docs/specs/` (`01` packages/DAG, `02` protocols/storage/security, `03` WebUI, `04` guard v2, `05` host tiers, `06` full access, `07` background automations, `08` secrets vault).
   - Check primary checkout state before creating a worktree:
     ```bash
     git status --short && git branch --show-current && git worktree list
     ```
2. **Create an Isolated Worktree Off `main`:**
   - Never edit files in the primary checkout. Create a dedicated worktree under gitignored `out/worktrees/`:
     ```bash
     git worktree add -b <type>/<task> out/worktrees/<task> main
     ```
   - Leave any existing sibling worktrees untouched.
   - Worktrees under `out/worktrees/<task>` are strictly for repository edits and commits, not conversation-only plans, drafts, reviews, or helper scripts (store those in `@artifacts/` and `@scratch/` unless explicitly asked to commit them into the repo).
   - **Always pass `cwd` to `run_shell`:** the worktree path (e.g. `out/worktrees/<task>`) for every command inside the worktree, or `"."` for commands at the workspace root. This keeps the session context pill reflecting the active branch and avoids `cd` chains inside command strings.
3. **Implement Within Architecture & Style Boundaries:**
   - Keep `go.mod` limited to the 7 allowlisted direct dependencies (`./scripts/check_dag.sh`; 3 automation deps — `expr`, `fsnotify`, `robfig/cron/v3` — scoped strictly to `internal/automation`), `CGO_ENABLED=0`, and Go `1.27`.
   - Keep all Go packages `linux/amd64`-compilable (`make check-cross`): isolate darwin-only syscalls (e.g. `unix.Sysctl`) into `*_darwin.go`/`*_other.go`, keep host-specific tests (e.g. `doctor_test.go`) host-aware without weakening production checks, and place `//go:build ignore` on line 1 of any `.go` helper script under `scripts/`.
   - Keep every file under `internal/ui/assets/` `<= 500` lines (`800` hard cap), 100% offline, zero `innerHTML` (even inside JS comments — `internal/ui/embed_test.go` scans raw asset text), zero inline `on*=` handlers.
   - Write hermetic tests: use `RealHomeDir: filepath.Join(base, "home")`, inject `sandbox.WithHostEnvProvider` or mock `sandbox.Runner`, register shared teardown with `t.Cleanup(...)` when subtests call `t.Parallel()`, canonicalize temp paths via `filepath.EvalSymlinks` on macOS (`/var` -> `/private/var`), and keep `goleak` clean.
   - When changing policy rule loading or `EvalResult` fields, update both single-tool (`internal/policy/evaluator.go`, `internal/loop/tool_exec.go`) and batch/parallel-wave (`internal/policy/batch.go`, `internal/loop/parallel_tools.go`) paths in the same change.
   - Sync affected `docs/specs/*.md` if protocols, policy modes, storage schemas, or UI contracts changed.
4. **Run Full Verification Gates Inside the Worktree:**
   - Enable the tracked `.githooks/pre-push` hook once per clone with `make install-hooks` (`core.hooksPath=.githooks`; bypass only via `QWG_SKIP_PRE_PUSH=1`).
   - Format and run the full local CI pipeline (pass `cwd` instead of `cd`); `make ci` covers `dag`, `lint-webui`, `lint-go` (default + `--build-tags=integration`), pinned `govulncheck`, `check-cross` (`linux/amd64`), `-race` unit tests, `build` (`check_macho.go` + `otool -L`), and `seatbelt-smoke` (`TestSeatbeltSmoke` + `TestSeatbeltExtraFilesFD3`):
     ```bash
     run_shell(command="make fmt && make ci", cwd="out/worktrees/<task>")
     ```
   - Whenever touching `//go:build integration`, `internal/sandbox`, or `internal/policy`, also run the integration test suite (with `cwd="out/worktrees/<task>"`):
     ```bash
     run_shell(command="make test-integration", cwd="out/worktrees/<task>")
     ```
   - Remove build artifacts (`rm -rf bin`, with `cwd="out/worktrees/<task>"`) and verify `git status --short` contains only intended files.
5. **Commit, Fast-Forward Merge, Clean Up & Push:**
   - Commit inside the worktree using conventional commits (`feat|fix|docs|style|ci(scope): ...`).
   - From the primary repo root, merge fast-forward (rebase the worktree onto `main` and re-run `make ci` if `main` moved), delete **only your own** worktree and branch, then push `main`:
     ```bash
     git merge --ff-only <type>/<task>
     git worktree remove out/worktrees/<task>
     git branch -d <type>/<task>
     git push origin main
     ```
6. **Verify GitHub Actions `ci` on `main`:**
   - Watch the triggered run to completion:
     ```bash
     RUN_ID=$(gh run list --repo qwegnai/qwegn-agent --branch main --limit 1 --json databaseId --jq '.[0].databaseId')
     gh run watch "$RUN_ID" --repo qwegnai/qwegn-agent --exit-status
     ```
   - On failure, inspect `gh run view "$RUN_ID" --repo qwegnai/qwegn-agent --log-failed` and compare with the prior `main` run before retrying.

## Error Recovery

| Failure | Fix |
| :--- | :--- |
| `golangci-lint` flags `gocyclo` (>13), `nestif`, `modernize`, `nolintlint`, or `paralleltest` | Extract small helpers, replace `bytes.Index` slices with `bytes.Cut`, drop unused `//nolint`, and either add `t.Parallel()` or mark `//nolint:paralleltest // parent uses t.Setenv` when using `t.Setenv`. |
| Sandbox test fails comparing temp path against child `HOME` on macOS | Canonicalize `t.TempDir()` via `filepath.EvalSymlinks` (`/var` symlinks to `/private/var`). |
| `os/user.Current()` fails under `CGO_ENABLED=0` on macOS | Never rely on `os/user` for Open Directory users; resolve via `$USER`/`$LOGNAME`/`/usr/bin/id -un`, `/usr/bin/dscl`, `/bin/launchctl`, and `/usr/bin/getconf`. |
| `goleak.VerifyTestMain` fails in `internal/sandbox` | Give every helper/probe subprocess a tight `context.WithTimeout`, `Setpgid: true`, pipe close/drain, and process-group teardown before returning. |
| `git merge --ff-only` fails because `main` advanced | Rebase `<type>/<task>` onto `main` inside the worktree, re-run `make ci`, then retry `git merge --ff-only`. |
| GitHub Actions `ci` fails after push | Check `gh run view <id> --log-failed` and `gh run list --branch main --limit 3`. Distinguish runner-pool starvation (`steps: []`) and pre-existing unrelated flakes from regressions; after 2 identical fix failures, stop and escalate. |
| `make ci` leaves untracked `bin/qwg-agent` | Run `rm -rf bin` before `git commit` and `git worktree remove`. |
| GitHub Actions `ci` cancelled at ~15m with `steps: []` | macOS arm64 (`macos-26`) runner starvation — keep `ci.yml` split across `ubuntu-latest` (`verify`) and `macos-15-intel` (`macos-verify`); never export `GOOS=darwin` around `go run` on Linux (`go install` first, then pass `GOOS=darwin GOARCH=arm64` to the installed binary). |
| `TestSeatbeltSmoke/git_init_and_status` fails inside git hooks with `extra read path must not reside inside an app bundle` | Git prepends `$(git --exec-path)` (`Xcode.app/.../git-core`) to hook `PATH`; keep the `git --exec-path` stripping logic in `.githooks/pre-push`. |
| `make check-cross` fails for `linux/amd64` | Isolate darwin-only syscalls (e.g. `unix.Sysctl`) in `*_darwin.go`/`*_other.go` and avoid `_darwin.go` suffixes when code has no darwin-only imports. |
| `check_dag.sh` fails with `unknown or disallowed package 'scripts'` | Add `//go:build ignore` + blank line at the top of any `.go` helper script under `scripts/`. |
| `internal/ui/embed_test.go` fails on a JS comment | Never write the literal token `innerHTML` even inside comments under `internal/ui/assets/`. |
| `internal/ui/embed_test.go` fails on asset `> 500` lines or missing manifest entry | Extract focused sub-modules (e.g., `css/agent-responsive.css`, `js/components/*.js`) so every file stays `<= 500` lines and register every added file in `internal/ui/assets/manifest.json`. |
| Agent WebUI style/token diverges from host `/ui` | Consume `qwegine` `base.css` `:root` tokens via `var(--token, <fallback>)` (never fork `:root`) and coordinate matching host CSS updates in `qwegine` (`base.css`/`panels.css` + `QWModernWebPlatformParityTests`). |
| `go test -race ./internal/policy` reports a data race on `stubGuard.calls`/`lastReq` | Construct a fresh `stubGuard` + `Evaluator` inside each `t.Parallel()` subtest instead of sharing one across parallel subtests. |
