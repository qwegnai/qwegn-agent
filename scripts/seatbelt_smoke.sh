#!/usr/bin/env bash
# seatbelt_smoke.sh — Run live macOS 26 sandbox-exec Seatbelt smoke tests (Phase 0 / CI gate).
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

[[ "$(uname -s)" == "Darwin" ]] || { echo "seatbelt_smoke.sh: macOS required" >&2; exit 1; }
[[ -x "/usr/bin/sandbox-exec" ]] || { echo "seatbelt_smoke.sh: /usr/bin/sandbox-exec missing" >&2; exit 1; }

go test -v -mod=readonly -race -tags=integration -count=1 -shuffle=on -run '^TestSeatbelt' ./internal/sandbox/...
