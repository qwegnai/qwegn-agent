# qwg-agent (`qwegn-agent`)

`qwg-agent` is the local AI coding agent sidecar and embedded offline WebUI for [Qwegn](https://github.com/qwegnai/qwegn), built as a single static Go (`CGO_ENABLED=0`, `darwin/arm64`) binary and bundled inside `Qwegn.app`.

## Requirements

- Apple Silicon Mac (`darwin/arm64`)
- macOS 26 or newer
- Go `1.27.5`

## Build & Verify

```bash
make build             # Build static CGO_ENABLED=0 darwin/arm64 bin/qwg-agent + verify Mach-O dylibs
make test              # Run unit tests with -race
make test-integration  # Run integration tests (sandbox-exec, SQLite WAL, UDS)
make lint              # Run package DAG, WebUI asset lint, and golangci-lint v2 (default + integration)
make vuln              # Run pinned govulncheck vulnerability scan
make check-cross       # Verify all packages and tests compile for linux/amd64
make seatbelt-smoke    # Run macOS sandbox-exec Seatbelt smoke verification (incl. FD 3)
make install-hooks     # Enable tracked .githooks/pre-push hook (runs make ci before push)
make ci                # Run full lint + vuln + check-cross + test + build + seatbelt-smoke gate
```

## CLI Commands

- `qwg-agent serve` — Run the agent daemon (supervised Unix domain socket via `--handshake-stdin` when launched by `qwg serve`, or standalone loopback HTTP).
- `qwg-agent doctor [--json]` — Run environment, Seatbelt, and engine connectivity diagnostics.
- `qwg-agent version [--json]` — Print build version, commit, and build date.

## Architecture Specs

- [01 — Project Structure, Packages, CLI, CI & `qwegine` Touchpoints](docs/specs/01-project-structure-and-packages.md)
- [02 — Protocols, Storage & Security](docs/specs/02-protocols-storage-and-security.md)
- [03 — Web UI & Reusable Components](docs/specs/03-web-ui-and-reusable-components.md)
- [Browser Automation via External MCP (`~/.qwg/agent-mcp.json`)](docs/browser-mcp.md)

## License

Apache License 2.0 — see [LICENSE](LICENSE).
