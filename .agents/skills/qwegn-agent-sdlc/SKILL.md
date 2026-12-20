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
   - Read the relevant spec under `docs/specs/` (`01` packages/DAG, `02` protocols/storage/security, `03` WebUI, `04` guard v2, `05` host tiers, `06` full access).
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
   - **Always pass `cwd` to `run_shell`:** the worktree path (e.g. `out/worktrees/<task>`) for every command inside the worktree, or `"."` for commands at the workspace root. This keeps the session context pill reflecting the active branch and avoids `cd` chains inside command strings.
3. **Implement Within Architecture & Style Boundaries:**
   - Keep `go.mod` limited to the 4 allowlisted direct dependencies (`./scripts/check_dag.sh`), `CGO_ENABLED=0`, and Go `1.27`.
   - Keep every file under `internal/ui/assets/` `<= 500` lines (`800` hard cap), 100% offline, zero `innerHTML`, zero inline `on*=` handlers.
   - Write hermetic tests: use `RealHomeDir: filepath.Join(base, "home")`, inject `sandbox.WithHostEnvProvider` or mock `sandbox.Runner`, register shared teardown with `t.Cleanup(...)` when subtests call `t.Parallel()`, canonicalize temp paths via `filepath.EvalSymlinks` on macOS (`/var` -> `/private/var`), and keep `goleak` clean.
   - Sync affected `docs/specs/*.md` if protocols, policy modes, storage schemas, or UI contracts changed.
4. **Run Full Verification Gates Inside the Worktree:**
   - Format and run the full local CI pipeline (pass `cwd` instead of `cd`):
     ```bash
     run_shell(command="make fmt && make ci", cwd="out/worktrees/<task>")
     ```
   - Whenever touching `//go:build integration`, `internal/sandbox`, or `internal/policy`, also run integration lint and targeted integration tests (with `cwd="out/worktrees/<task>"`):
     ```bash
     run_shell(command="go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0 run --build-tags=integration ./...", cwd="out/worktrees/<task>")
     run_shell(command="go test -race -tags=integration -count=1 ./internal/sandbox/... ./internal/policy/...", cwd="out/worktrees/<task>")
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
