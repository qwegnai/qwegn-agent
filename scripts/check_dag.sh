#!/usr/bin/env bash
# check_dag.sh — Enforce acyclic L0-L5 package DAG and direct dependency allowlist (Spec 01 §§3-4).
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

python3 - <<'PY'
import json
import os
import subprocess
import sys

MODULE = "github.com/qwegnai/qwegn-agent"

ALLOWED_INTERNAL = {
    "internal/config": set(),
    "internal/ui": set(),
    "internal/sandbox": {"internal/config"},
    "internal/store": {"internal/config"},
    "internal/engine": {"internal/config"},
    "internal/mcp": {"internal/config"},
    "internal/policy": {"internal/config", "internal/engine"},
    "internal/vault": {"internal/config", "internal/store"},
    "internal/tools": {"internal/config", "internal/sandbox", "internal/store", "internal/vault", "internal/mcp", "internal/engine"},
    "internal/loop": {"internal/config", "internal/store", "internal/vault", "internal/sandbox", "internal/policy", "internal/tools", "internal/engine"},
    "internal/automation": {"internal/config", "internal/store", "internal/vault", "internal/sandbox", "internal/policy", "internal/loop", "internal/engine"},
    "internal/server": {"internal/config", "internal/store", "internal/vault", "internal/engine", "internal/loop", "internal/ui", "internal/automation"},
    "cmd/qwg-agent": {
        "internal/config", "internal/ui", "internal/sandbox", "internal/store", "internal/vault",
        "internal/engine", "internal/mcp", "internal/policy", "internal/tools",
        "internal/loop", "internal/automation", "internal/server",
    },
}

ALLOWED_EXTERNAL = {
    "internal/config": set(),
    "internal/ui": set(),
    "internal/sandbox": {"golang.org/x/sys/unix"},
    "internal/store": {"modernc.org/sqlite"},
    "internal/vault": {"golang.org/x/sys/unix"},
    "internal/engine": set(),
    "internal/mcp": set(),
    "internal/policy": {"mvdan.cc/sh/v3/syntax"},
    "internal/tools": set(),
    "internal/loop": set(),
    "internal/automation": {
        "github.com/expr-lang/expr",
        "github.com/expr-lang/expr/ast",
        "github.com/expr-lang/expr/vm",
        "github.com/fsnotify/fsnotify",
        "github.com/robfig/cron/v3",
    },
    "internal/server": {"golang.org/x/sys/unix"},
    "cmd/qwg-agent": {"golang.org/x/sys/unix"},
}

ALLOWED_DIRECT_MODS = {
    "modernc.org/sqlite",
    "mvdan.cc/sh/v3",
    "golang.org/x/sys",
    "go.uber.org/goleak",
    "github.com/expr-lang/expr",
    "github.com/fsnotify/fsnotify",
    "github.com/robfig/cron/v3",
}

errors = []

# 1. Verify go.mod direct dependency allowlist.
mod_raw = subprocess.check_output(["go", "mod", "edit", "-json"], text=True)
mod = json.loads(mod_raw)
for req in mod.get("Require") or []:
    if req.get("Indirect"):
        continue
    path = req["Path"]
    if path not in ALLOWED_DIRECT_MODS:
        errors.append(f"go.mod: unauthorized direct dependency '{path}' (allowed: {sorted(ALLOWED_DIRECT_MODS)})")

# 2. Inspect all workspace packages via go list -json targeting darwin/arm64 and linux/amd64.
targets = [("darwin", "arm64"), ("linux", "amd64")]
checked_counts = []
for goos, goarch in targets:
    target_env = {**os.environ, "GOOS": goos, "GOARCH": goarch}
    raw = subprocess.check_output(["go", "list", "-json", "./..."], text=True, env=target_env)
    dec = json.JSONDecoder()
    idx = 0
    pkgs = []
    while idx < len(raw):
        while idx < len(raw) and raw[idx].isspace():
            idx += 1
        if idx >= len(raw):
            break
        obj, idx = dec.raw_decode(raw, idx)
        pkgs.append(obj)
    checked_counts.append(f"{goos}/{goarch}:{len(pkgs)}")

    for pkg in pkgs:
        imp_path = pkg["ImportPath"]
        if not imp_path.startswith(MODULE + "/"):
            errors.append(f"[{goos}/{goarch}] unexpected root package '{imp_path}'")
            continue
        rel = imp_path[len(MODULE) + 1:]
        if rel not in ALLOWED_INTERNAL:
            errors.append(f"[{goos}/{goarch}] unknown or disallowed package '{rel}' (no common/util/types catch-all packages allowed)")
            continue
        for dep in pkg.get("Imports") or []:
            if dep.startswith(MODULE + "/"):
                dep_rel = dep[len(MODULE) + 1:]
                if dep_rel not in ALLOWED_INTERNAL[rel]:
                    errors.append(f"[{goos}/{goarch}] DAG violation: '{rel}' must not import '{dep_rel}'")
            elif "." in dep.split("/")[0]:
                if dep not in ALLOWED_EXTERNAL[rel]:
                    errors.append(f"[{goos}/{goarch}] External import violation: '{rel}' must not import '{dep}'")

if errors:
    for e in errors:
        print(f"FAIL: {e}", file=sys.stderr)
    sys.exit(1)

print(f"check_dag.sh: PASS ({', '.join(checked_counts)} packages verified against L0-L5 DAG & go.mod allowlist)")
PY
