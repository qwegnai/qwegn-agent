# 01 — Project Structure, Packages, CLI, CI & `qwegine` Touchpoints

* **Status:** Specification (v1.0 MVP) | **Module:** `github.com/qwegnai/qwegn-agent` | **Binary:** `qwg-agent`
* **Toolchain:** Go `1.27` (`go1.27.5 darwin/arm64`), `CGO_ENABLED=0`, macOS 26+ (Apple Silicon)
* **Companion Specs:** [02-protocols-storage-and-security.md](./02-protocols-storage-and-security.md), [03-web-ui-and-reusable-components.md](./03-web-ui-and-reusable-components.md), [07-automations-and-triggers.md](./07-automations-and-triggers.md), [10-execution-graphs.md](./10-execution-graphs.md)
* **Governing ADRs:** `ADR-001`–`ADR-006` (`qwegn-agent`), `ADR-023` / `qwegine` `ADR-026` (bounded Swift proxy)

This specification defines the Go module layout, dependency rules, acyclic package graph, exported Go interfaces, CLI contract, build/CI gates, and `qwegine` packaging touchpoints for `qwg-agent`.

---

## 1. Architectural Principles

1. **Single static modular monolith:** `qwg-agent` ships as one `CGO_ENABLED=0` `darwin/arm64` Mach-O binary. Export no `pkg/` library API.
2. **Manual constructor injection:** `cmd/qwg-agent` wires all dependencies explicitly. Ban DI frameworks, `init()` side effects, and mutable package globals.
3. **Consumer-defined interfaces:** Higher layers define narrow interfaces for lower layers. Verify every concrete binding at compile time with `var _ Interface = (*Type)(nil)`.
4. **Validating functional options:** Use `type Option func(*T) error` on extensible constructors. Catch invalid config at construction time.
5. **Explicit context and lifecycle:** Pass `context.Context` as parameter 1 on all I/O and blocking methods. Never store `context.Context` in structs (`containedctx`). Every resource holder exposes `Close() error` or `Shutdown(ctx) error`.
6. **File and function caps:** Keep every Go file `<= 800` lines (`qwegine` Law 20 parity) and every function `<= 120` lines (`funlen`).

---

## 2. Repository Directory Layout

```text
qwegn-agent/
├── go.mod                              # Go 1.27, minimal direct deps
├── go.sum                              # Verified dependency checksums
├── .githooks/pre-push                  # Opt-in git hook running make ci before push (make install-hooks)
├── Makefile                            # build, test, lint, lint-go, vuln, dag, check-cross, seatbelt-smoke, ci
├── .golangci.yml                       # golangci-lint v2 config (security, resources, style, depguard)
├── .gitignore                          # bin/, out/, coverage.out, *.db*, .DS_Store
├── .github/workflows/
│   ├── ci.yml                          # ubuntu-latest (lint/vuln/test/cross-build) + macos-15-intel (race/otool/seatbelt)
│   └── release.yml                     # tag v*: build, codesign, notarize, publish binary + SHA256SUMS.txt
├── cmd/qwg-agent/
│   ├── main.go                         # Entrypoint only: os.Exit(run(ctx, os.Args[1:], ...))
│   ├── root.go                         # Subcommand router (serve, doctor, version) + exit codes
│   ├── serve.go                        # Supervised UDS (--handshake-stdin) and standalone :8081 wiring
│   ├── doctor.go                       # Diagnostic checks (--json / table output)
│   ├── version.go                      # Build metadata (-ldflags injection, --json)
│   └── *_test.go                       # 1:1 source-to-test files (root_test.go, serve_test.go, ...)
├── internal/
│   ├── config/                         # L0: settings.json (0o600), split ergonomic/security, safe-root denylist
│   │   ├── settings.go                 # ApprovalMode, Settings, ErgonomicSettings, LockedSettings, SettingsPatch
│   │   ├── manager.go                  # Atomic 0o600 read/write Manager + patch validation
│   │   ├── workspace.go                # ValidateWorkspaceRoot (QWHttpSecurity parity + ~/.qwg block), ValidateLoopbackURL
│   │   ├── instructions.go             # Common/Qwegn-only AGENTS.md discovery (4 paths, os.OpenRoot, 16/24 KiB budgets)
│   │   └── bootstrap.go                # Supervised stdin JSON bootstrap decoder
│   ├── ui/                             # L0: embed.FS static Agent WebUI (/ui/agent/*)
│   │   ├── embed.go                    # //go:embed assets/*, hardened http.Handler (nosniff, no dir listing)
│   │   └── assets/                     # Zero-build ES modules + CSS (specified in Spec 03)
│   ├── sandbox/                        # L1: Go 1.27 os.OpenRoot jails + inline -p Seatbelt runner
│   │   ├── root.go                     # WorkspaceJail (workspace RW, scratch RO, blobs RO via os.OpenRoot)
│   │   ├── seatbelt.go                 # Inline (deny default) .sb profile renderer + scratch env redirect
│   │   ├── runner.go                   # sandbox-exec runner, env scrubbing, Setpgid process-group kill
│   │   └── smoke.go                    # Runtime Seatbelt smoke probe (used by doctor + integration tests)
│   ├── store/                          # L1: zero-CGO SQLite WAL (umask 0077, single writer, 8 tables)
│   │   ├── store.go                    # Open (DSN _pragma=, SetMaxOpenConns(1)), Close, transaction helper
│   │   ├── migrations.go               # PRAGMA user_version upgrades, state.db.v<N>.bak, downgrade guard
│   │   ├── migrations_v15.go           # Schema v15 agent_runs rebuild (code role, nullable child_session_id, failure_class, attempts_json)
│   │   ├── agent_graph_models.go       # Pure-Go graph node specs, failure classes, shared DAG validator & mutator serialization
│   │   ├── models.go                   # Domain structs + validated status enums for all 8 tables
│   │   ├── uuidv7.go                   # Pure-Go RFC 9562 monotonic UUIDv7 over crypto/rand
│   │   ├── sessions.go                 # Session CRUD + localStorage import transaction
│   │   ├── messages.go                 # Messages + message_parts ordered read/write
│   │   ├── blobs.go                    # Global sha256 content-addressed blobs + mark-and-sweep GC
│   │   ├── tool_runs.go                # ToolRun CRUD + undo state updates
│   │   ├── approvals.go                # Approval CRUD + session_allow_rules persistence
│   │   ├── compactions.go              # Compaction records CRUD
│   │   └── recovery.go                 # Boot crash recovery (cancel running/pending, preserve paused/archived)
│   ├── engine/                         # L1: Qwegn :8080 HTTP/SSE client
│   │   ├── client.go                   # Loopback-locked HTTP client, X-Qwegn-Client/Request-ID/Session-ID headers
│   │   ├── info.go                     # GET /v1/engine/info (contextBudget, sidecar) + GET /v1/settings
│   │   ├── chat.go                     # POST /v1/chat/completions SSE stream (cache_salt, cache_prompt: true)
│   │   └── cognitive.go                # POST /v1/cognitive/{guard,compact,rerank-screen}
│   ├── mcp/                            # L1: Stateless POST /mcp client (4 curated Qwegn tools)
│   │   ├── transport.go                # Transport interface (ready for v1.1 stdio Seatbelt + idle TTL)
│   │   ├── http.go                     # Stateless POST /mcp JSON-RPC 2.0 (never GET/DELETE, 405-safe)
│   │   ├── client.go                   # Allowlist-enforced tool discovery + CallTool
│   │   └── curated.go                  # Frozen 4-tool Qwegn allowlist constants
│   ├── policy/                         # L2: Tool authorization, AST shell parser, qwg_guard, approvals
│   │   ├── evaluator.go                # 3+1 modes, Deny -> Ask -> Allow, session_allow_rules, degraded-sidecar fallback
│   │   ├── shell_ast.go                # mvdan.cc/sh/v3/syntax parser (rejects &&, ||, ;, |, subshells, redirects)
│   │   ├── guard.go                    # extra_red_lines builder + GuardClient wrapper
│   │   └── broker.go                   # In-RAM pending approval wait/resolve/expiry broker
│   ├── tools/                          # L2: 4 built-in Go tools + 4 curated MCP adapters + output budgets
│   │   ├── registry.go                 # Tool interface, Registry, FrozenDefinitions() (8 deterministic schemas)
│   │   ├── budget.go                   # <= 64 KiB SQLite / blob spill + <= 8 KiB head+tail LLM excerpt
│   │   ├── read_file.go                # os.OpenRoot read (400-line / 32 KiB cap) + scratch/blob spill reads
│   │   ├── search_files.go             # os.OpenRoot walker (100 matches / 32 KiB cap, binary NUL guard)
│   │   ├── gitignore.go                # Pure-Go .gitignore matcher operating directly on *os.Root
│   │   ├── edit_file.go                # Exact replace/create/delete over os.OpenRoot + hash-checked UndoEdit
│   │   ├── diff.go                     # Pure-Go unified diff generator for UI Tool Execution Cards
│   │   ├── run_shell.go                # SeatbeltRunner wrapper returning structured denial/timeout tags
│   │   └── mcp_adapter.go              # Wraps 4 curated Qwegn MCP tools + /v1/cognitive/rerank-screen filter
│   ├── loop/                           # L3: Decoupled turn loop, atomic compaction, RAM SSE ring buffer
│   │   ├── manager.go                  # Per-session single-writer turn locks, StartTurn, Stop, Undo, Shutdown
│   │   ├── turn.go                     # 25-step / 3-repeat-error paused rails, tool dispatch, approval wait
│   │   ├── instructions_prompt.go      # Per-(session, workspace, compaction) latched AGENTS.md prompt block
│   │   ├── compactor.go                # 75% contextBudget atomic (assistant+tool) compaction + 2-step fallback
│   │   ├── subagents.go                # subagentCoordinator lifecycle, handleSpawn/Continue/Stop, group locks
│   │   ├── subagents_graph.go          # DAG execution, diamond-safe on_fail coalesced retries, retry_branch
│   │   ├── subagents_code.go           # Zero-token Seatbelt role='code' execution, groupTokenBudget, DefectPacket
│   │   ├── subagents_stage2.go         # Worktree finalize/merge/discard, output_schema retry, prompts, DTO/SSE helpers
│   │   ├── events.go                   # EventHub (1,024-event RAM ring buffer, snapshot_seq, Last-Event-ID)
│   │   └── undo.go                     # Active-run guard + tools.UndoEdit + store state persistence
│   └── server/                         # L4: HTTP + SSE server (/v1/agent/*, /ui/agent/*), auth, watchdog
│       ├── server.go                   # UDS (0o600) or loopback TCP listener, graceful Shutdown
│       ├── routes.go                   # Go 1.22+ http.ServeMux method+path handlers
│       ├── middleware.go               # Constant-time bearer auth, zero CORS, loopback/same-origin guard, Request-ID
│       ├── sse.go                      # SSE framing, Last-Event-ID replay, ring-overflow resync, heartbeat
│       ├── watchdog.go                 # Parent-death stdin pipe EOF + --parent-pid polling fallback
│       ├── lock.go                     # Exclusive non-blocking unix.Flock single-instance daemon lock
│       └── logging.go                  # Redacted log/slog handler writing single-line logs to stderr
├── docs/specs/                         # 01, 02, 03 architecture specifications
└── scripts/
    ├── check_dag.sh                    # Enforces L0-L5 acyclic DAG and go.mod dependency allowlist
    ├── seatbelt_smoke.sh               # Runs Phase 0 / CI real macOS 26 sandbox-exec smoke checks
    └── notarize_check.sh               # Validates hardened-runtime codesign + notarytool acceptance
```

### Testing File Conventions

* Co-locate one `<source>_test.go` per source file (`evaluator.go` -> `evaluator_test.go`). Keep test functions in the same order as tested symbols.
* Mark tests requiring real `sandbox-exec` or live `qwg serve` with `//go:build integration`. Keep default `go test ./...` strictly offline and under `< 1 ms` per unit test.
* Use Go 1.27 `testing/synctest` (`synctest.Test`, `synctest.Sleep`) and `httptest.NewTestServer` for deterministic timer, SSE ring, approval expiry, and watchdog tests.
* Use `t.TempDir()`, `t.Setenv()`, and Go 1.26+ `t.ArtifactDir()` for test files. Add `goleak.VerifyTestMain(m)` to `TestMain` in `loop`, `server`, `sandbox`, `engine`, and `policy`.

---

## 3. Go 1.27 Toolchain & Dependency Policy (`go.mod`)

### 3.1 `go.mod` Directive

```go
module github.com/qwegnai/qwegn-agent

go 1.27

toolchain go1.27.5
```

### 3.2 Go 1.27 Stdlib Capabilities Required

| Feature | Package | Role in `qwg-agent` |
| :--- | :--- | :--- |
| Kernel path confinement | `os.OpenRoot` | TOCTOU-free `openat`/`O_NOFOLLOW` workspace and scratch access (`ADR-003`). |
| Method + wildcard HTTP routing | `net/http.ServeMux` | Declarative `/v1/agent/*` routes without third-party router deps. |
| Structured redacted logging | `log/slog` | Single-line `stderr` logs forwarded via `logger.log(.info, "[qwg-agent] ...")`. |
| Embedded static UI | `embed.FS` | Zero-build `/ui/agent/*` assets compiled into `qwg-agent` (`ADR-001`). |
| Constant-time auth compare | `crypto/subtle` | Timing-safe bearer token verification. |
| Deterministic concurrency tests | `testing/synctest`, `httptest.NewTestServer` | Zero-socket, instant fake-clock tests for SSE, approvals, and watchdogs. |
| Automatic stdlib version vet | `go test` (`stdversion`) | Fails CI if code calls APIs newer than `go 1.27`. |

### 3.3 Allowed vs. Banned Dependencies

| Category | Module | Justification / Replacement |
| :--- | :--- | :--- |
| **Direct (Prod)** | `modernc.org/sqlite` | Mandatory pure-Go `CGO_ENABLED=0` SQLite 3 driver (`ADR-005`). |
| **Direct (Prod)** | `mvdan.cc/sh/v3` | Mandatory pure-Go POSIX/bash AST parser (`mvdan.cc/sh/v3/syntax`, `ADR-003`). |
| **Direct (Prod)** | `golang.org/x/sys` | `golang.org/x/sys/unix` for `Flock`, `Umask`, and `Kill` on Darwin (already transitive via `modernc.org/sqlite`; zero extra module footprint). |
| **Direct (Test)** | `go.uber.org/goleak` | Goroutine leak assertions in `TestMain`; never linked into production binary. |
| **Banned** | `spf13/cobra`, `spf13/viper` | Only 3 CLI subcommands; stdlib `flag.NewFlagSet` + `internal/config` avoids 25+ transitive packages. |
| **Banned** | `gin`, `chi`, `echo`, `fiber` | Stdlib `net/http.ServeMux` handles every route cleanly. |
| **Banned** | `gorm`, `sqlx`, `ent` | 8 fixed tables use explicit parameterized `database/sql` queries. |
| **Banned** | `google/uuid` | Pure-Go 30-line RFC 9562 monotonic UUIDv7 in `internal/store/uuidv7.go`. |
| **Banned** | `stretchr/testify` | Stdlib `testing`, `cmp`, `slices`, `maps`, and `testing/synctest` keep tests lean. |
| **Banned** | `wire`, `fx`, `dig`, `samber/do` | Manual constructor injection in `cmd/qwg-agent/serve.go`. |
| **Banned** | Third-party `.gitignore` / diff libs | Pure-Go implementations operate directly over `*os.Root` (`fs.FS`) without host `os.Open` escapes. |

**Linking and Supply-Chain Gate:** Build strictly with `CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 -mod=readonly`. Because macOS requires dynamic syscall linking via `libSystem`, CI inspects `otool -L bin/qwg-agent` and allows only `/usr/lib/libSystem.B.dylib` (and optional `/usr/lib/libresolv.9.dylib`), rejecting any Homebrew or non-system dylib. CI runs `govulncheck ./...` on every PR.

---

## 4. Acyclic Package DAG

Dependencies point strictly downward from higher layers to lower layers. Same-layer imports and catch-all packages (`internal/common`, `internal/types`, `internal/util`) are forbidden.

```mermaid
flowchart TD
    CMD["L5: cmd/qwg-agent"] --> SRV["L4: internal/server"]
    CMD --> LOOP["L3: internal/loop"]
    CMD --> POL["L2: internal/policy"]
    CMD --> TOOLS["L2: internal/tools"]
    CMD --> SBX["L1: internal/sandbox"]
    CMD --> STR["L1: internal/store"]
    CMD --> ENG["L1: internal/engine"]
    CMD --> MCP["L1: internal/mcp"]
    CMD --> CFG["L0: internal/config"]
    CMD --> UI["L0: internal/ui"]

    SRV --> LOOP
    SRV --> STR
    SRV --> ENG
    SRV --> CFG
    SRV --> UI

    AUTO["L4.5: internal/automation"] --> LOOP
    AUTO --> VAULT["L1: internal/vault"]

    LOOP --> POL
    LOOP --> TOOLS
    LOOP --> SBX
    LOOP --> STR
    LOOP --> ENG
    LOOP --> VAULT
    LOOP --> CFG

    POL --> ENG
    POL --> CFG

    TOOLS --> SBX
    TOOLS --> STR
    TOOLS --> MCP
    TOOLS --> ENG
    TOOLS --> VAULT
    TOOLS --> CFG

    VAULT --> STR
    VAULT --> CFG

    SBX --> CFG
    STR --> CFG
    ENG --> CFG
    MCP --> CFG
```

### Package Dependency Matrix

| Layer | Package | Allowed Internal Imports | Allowed External Imports | Forbidden |
| :---: | :--- | :--- | :--- | :--- |
| **L0** | `internal/config` | None | Stdlib only | Any `internal/*`, network I/O |
| **L0** | `internal/ui` | None | Stdlib only (`embed`, `io/fs`, `net/http`) | Any `internal/*` |
| **L1** | `internal/sandbox` | `config` | Stdlib, `golang.org/x/sys/unix` (`Kill`) | `store`, `engine`, `policy`, `tools`, `loop`, `server` |
| **L1** | `internal/store` | `config` | `modernc.org/sqlite` | `sandbox`, `engine`, `mcp`, `policy`, `tools`, `loop`, `server` |
| **L1** | `internal/engine` | `config` | Stdlib only | `store`, `sandbox`, `mcp`, `policy`, `tools`, `loop`, `server` |
| **L1** | `internal/mcp` | `config` | Stdlib only | `store`, `sandbox`, `engine`, `policy`, `tools`, `loop`, `server` |
| **L1** | `internal/vault` | `config`, `store` | Stdlib only | `sandbox`, `engine`, `mcp`, `policy`, `tools`, `loop`, `server` |
| **L2** | `internal/policy` | `config`, `engine` | `mvdan.cc/sh/v3/syntax` | `store`, `sandbox`, `mcp`, `tools`, `loop`, `server` |
| **L2** | `internal/tools` | `config`, `sandbox`, `store`, `mcp`, `engine`, `vault` | Stdlib only | `policy`, `loop`, `server`, `ui` |
| **L3** | `internal/loop` | `config`, `store`, `sandbox`, `policy`, `tools`, `engine`, `vault` | Stdlib only | `server`, `ui`, `mcp` (goes via `tools`) |
| **L4** | `internal/server` | `config`, `store`, `engine`, `loop`, `ui`, `vault` | `golang.org/x/sys/unix` (`Flock`, `Kill`) | `sandbox`, `policy`, `tools`, `mcp` |
| **L4.5** | `internal/automation` | `config`, `store`, `vault`, `sandbox`, `policy`, `loop`, `engine` | `expr`, `fsnotify`, `robfig/cron/v3` | `tools`, `mcp`, `server`, `ui` |
| **L5** | `cmd/qwg-agent` | All `internal/*` | Stdlib, `golang.org/x/sys/unix` (`Umask`) | Business logic (wiring and CLI dispatch only) |

Enforce this table automatically via `scripts/check_dag.sh` (using `go list -json ./...`) and `depguard` in `.golangci.yml`.

---

## 5. Package Responsibilities & Exported Go Interfaces

Every package contract below aligns 1:1 with the wire DTOs, SQLite schema, and security policies in [02-protocols-storage-and-security.md](./02-protocols-storage-and-security.md).

### 5.1 `internal/config` (L0)

**Responsibility:** Owns `~/.qwg/agent/settings.json` (`0o600`), atomic temp-file + `rename` writes, strict separation between HTTP-patchable ergonomic knobs and disk/CLI-locked security policy, workspace root validation matching `QWHttpSecurity.validateSafeWorkspaceRoot` plus `~/.qwg` blocking, loopback URL validation, and stdin bootstrap decoding.

```go
package config

type ApprovalMode string

const (
    ModeReadOnly    ApprovalMode = "read-only"
    ModeAsk         ApprovalMode = "ask"
    ModeSandboxAuto ApprovalMode = "sandbox-auto"
    ModeAuto        ApprovalMode = "auto" // Disk/CLI opt-in only; rejected by HTTP PATCH.
    ModeFullAccess  ApprovalMode = "full-access" // Opt-in via locked.allow_full_access (disk edit or confirmed Web UI toggle); forces Host scope, skips Decision rails.
)

func (m ApprovalMode) Valid() bool
func (m ApprovalMode) IsUIAllowed() bool // True for read-only, ask, sandbox-auto.

type ErgonomicSettings struct {
    DefaultApprovalMode      ApprovalMode `json:"default_approval_mode"`
    MaxStepsPerTurn          int          `json:"max_steps_per_turn"`          // Default 25
    MaxConsecutiveToolErrors int          `json:"max_consecutive_tool_errors"` // Default 3
    CompactionThresholdRatio float64      `json:"compaction_threshold_ratio"`  // Default 0.75
    ToolTimeoutSeconds       int          `json:"tool_timeout_seconds"`        // Default 60
    ScratchTTLDays           int          `json:"scratch_ttl_days"`            // Default 7
    DefaultSystemPrompt      string       `json:"default_system_prompt"`
    DefaultReasoningEffort   string       `json:"default_reasoning_effort"`
    DefaultTemperature       *float64     `json:"default_temperature,omitempty"`
}

type ToolRules struct {
    Deny  []string `json:"deny"`
    Ask   []string `json:"ask"`
    Allow []string `json:"allow"`
}

type LockedSettings struct {
    EngineURL             string    `json:"engine_url"`              // Loopback only
    AllowAutoMode         bool      `json:"allow_auto_mode"`         // Must be true on disk to use ModeAuto
    AllowFullAccess       bool      `json:"allow_full_access"`       // Must be true (disk edit or confirmed Web UI toggle) to use ModeFullAccess (spec 06)
    ShellEnvAllowlist     []string  `json:"shell_env_allowlist"`     // Explicit host env keys passed into Seatbelt
    ToolRules             ToolRules `json:"tool_rules"`
    AllowedWorkspaceRoots []string  `json:"allowed_workspace_roots"` // Optional allowlist beyond safe-root denylist
    SandboxExtraReadPaths []string  `json:"sandbox_extra_read_paths"`// Optional extra RO paths (e.g. ~/go/pkg/mod)
    ApprovalTTLSeconds    int       `json:"approval_ttl_seconds"`    // Default 300
}

type Settings struct {
    Version      int               `json:"version"`
    Ergonomic    ErgonomicSettings `json:"ergonomic"`
    Locked       LockedSettings    `json:"locked"`
    LockedKeys   []string          `json:"locked_keys"`
    SettingsPath string            `json:"settings_path"`
    UpdatedAt    time.Time         `json:"updated_at"`
}

// Optional represents a tri-state JSON patch field: omitted (Set=false), null (Set=true, Value=nil), or value.
type Optional[T any] struct {
    Set   bool
    Value *T
}

func (o *Optional[T]) UnmarshalJSON(data []byte) error

// SettingsPatch exposes ergonomic keys only; PATCH returns 403 SETTING_LOCKED on locked keys
// and rejects unknown keys via DisallowUnknownFields().
type SettingsPatch struct {
    DefaultApprovalMode      *ApprovalMode     `json:"default_approval_mode,omitempty"`
    MaxStepsPerTurn          *int              `json:"max_steps_per_turn,omitempty"`
    MaxConsecutiveToolErrors *int              `json:"max_consecutive_tool_errors,omitempty"`
    CompactionThresholdRatio *float64          `json:"compaction_threshold_ratio,omitempty"`
    ToolTimeoutSeconds       *int              `json:"tool_timeout_seconds,omitempty"`
    ScratchTTLDays           *int              `json:"scratch_ttl_days,omitempty"`
    DefaultSystemPrompt      *string           `json:"default_system_prompt,omitempty"`
    DefaultReasoningEffort   *string           `json:"default_reasoning_effort,omitempty"`
    DefaultTemperature       Optional[float64] `json:"default_temperature"`
}

// BootstrapConfig decodes the single-line <= 4 KiB stdin handshake payload from QWAgentSupervisor.
type BootstrapConfig struct {
    ProtocolVersion int    `json:"protocol_version"` // Must equal 1
    AgentToken      string `json:"agent_token"`      // 64-hex bearer token
    EngineURL       string `json:"engine_url"`       // Loopback URL (e.g. http://127.0.0.1:8080)
    EnginePort      int    `json:"engine_port"`
    EngineAPIKey    string `json:"engine_api_key,omitempty"`
}

var (
    ErrForbiddenWorkspace = errors.New("config: workspace root forbidden")
    ErrLockedSetting      = errors.New("config: security setting is disk-locked")
    ErrNonLoopbackURL     = errors.New("config: url must target loopback")
)

type Option func(*Manager) error

func NewManager(dataDir string, opts ...Option) (*Manager, error)
func (m *Manager) Get() Settings
func (m *Manager) PatchErgonomic(ctx context.Context, patch SettingsPatch) (Settings, error)
func (m *Manager) Reload() (Settings, error)
func (m *Manager) Path() string

// DecodeBootstrap reads one newline-terminated <= 4 KiB JSON line using 1-byte reads (never bufio.Reader)
// so no bytes past '\n' are buffered before handing the underlying reader to server.WatchParent.
func DecodeBootstrap(r io.Reader) (BootstrapConfig, error)
func ValidateWorkspaceRoot(rawPath string, allowedRoots []string) (string, error)
func ValidateLoopbackURL(rawURL string) (*url.URL, error)
```

**Workspace Denylist Parity (`ValidateWorkspaceRoot`):** Rejects empty/NUL paths, `/`, `/Users`, `/Volumes`, `$HOME`, `/tmp`, `/private/tmp`, `/var`, `/private/var`, any path inside an `.app` bundle, `/etc`, `/private/etc`, `/System`, `/Library`, `/Applications`, `/usr`, `/bin`, `/sbin`, `/private/var/root`, `/dev`, credential and user-data trees under `$HOME` (`.ssh`, `.aws`, `.gnupg`, `.kube`, `.config/gcloud`, `~/.qwg`, `Library/Keychains`, `Library/Cookies`, `Library/Application Support/Keychain`, `Library/Mail`, `Library/Messages`), and non-user-owned directories.

### 5.2 `internal/ui` (L0)

**Responsibility:** Embeds the zero-build Modern Web Platform UI (`/ui/agent/*`) compiled into `qwg-agent` and serves assets with hardened headers.

```go
package ui

func Assets() fs.FS
func Handler() http.Handler // Serves manifest.json, agent.js, agent.css, and sub-modules under /ui/agent/ with zero CORS, Cache-Control: no-cache, X-Content-Type-Options: nosniff, and no directory listing.
```

### 5.3 `internal/sandbox` (L1)

**Responsibility:** Enforces all kernel isolation boundaries: Go 1.27 `os.OpenRoot` (`openat`/`O_NOFOLLOW`) workspace/scratch/blob jails and inline `-p` macOS Seatbelt shell execution (`/bin/sh -c -- <cmd>`, exact `LangPOSIX` parity) with `(deny ... AGENT_DATA_DIR)` ordered before `(allow ... SCRATCH_ENV)`, terminal denies for all 10 sensitive `$HOME` trees plus `/usr/bin/open`, scratch-redirected toolchain home, and process-group reaping.

```go
package sandbox

var (
    ErrSeatbeltDenied = errors.New("sandbox: SEATBELT_DENIED")
    ErrEnvScrubbed    = errors.New("sandbox: ENV_SCRUBBED")
    ErrTimeout        = errors.New("sandbox: TIMEOUT")
    ErrPathEscaped    = errors.New("sandbox: PATH_ESCAPED")
)

type WorkspaceJail struct { /* unexported *os.Root fields */ }

// OpenWorkspaceJail allows workspaceRoot == "" (sets WorkspaceRoot() == nil without error or panic
// so workspace-less sessions run cleanly while rejecting local file/shell tools).
func OpenWorkspaceJail(workspaceRoot, sessionScratchDir, blobsDir string) (*WorkspaceJail, error)
func (j *WorkspaceJail) WorkspacePath() string
func (j *WorkspaceJail) ScratchEnvDir() string
func (j *WorkspaceJail) WorkspaceRoot() *os.Root // Read-write workspace confinement; nil when no workspace set
func (j *WorkspaceJail) ScratchRoot() *os.Root   // Read-only session scratch spill access
func (j *WorkspaceJail) BlobsRoot() *os.Root     // Read-only blob spill access
func (j *WorkspaceJail) Close() error

type ProfileOptions struct {
    WorkspaceRoot         string
    ScratchEnvDir         string   // Writable scratch/<session_id>/env/
    AgentDataDir          string   // Canonical ~/.qwg/ (hard-denied)
    RealHomeDir           string   // Used to emit REAL_HOME_{SSH,AWS,GNUPG,KUBE} denies
    SandboxExtraReadPaths []string // Explicit RO SDK/cache paths (EXTRA_READ_i)
}

type ShellRequest struct {
    Command               string
    WorkspaceRoot         string
    ScratchEnvDir         string
    AgentDataDir          string
    RealHomeDir           string
    EnvAllowlist          []string
    SandboxExtraReadPaths []string
    Timeout               time.Duration
    MaxOutputBytes        int64
}

type ShellResult struct {
    Stdout    []byte
    Stderr    []byte
    ExitCode  int
    Truncated bool
    Duration  time.Duration
    ErrorCode string // "", "SEATBELT_DENIED", "TIMEOUT"
}

type Runner interface {
    RenderProfile(opts ProfileOptions) (string, error)
    RunShell(ctx context.Context, req ShellRequest) (ShellResult, error)
    SmokeTest(ctx context.Context, scratchDir string) error
}

type Option func(*SeatbeltRunner) error

func NewSeatbeltRunner(opts ...Option) (*SeatbeltRunner, error)
```

### 5.4 `internal/store` (L1)

**Responsibility:** Owns zero-CGO SQLite persistence (`state.db` opened via URI-escaped `url.URL` `file:` DSN), `0o700`/`0o600` file-mode checks (relying on process-startup `unix.Umask(0o077)` in `cmd/qwg-agent` so concurrent tests stay race-free), DSN pragmas (`foreign_keys(1)`, `journal_mode(WAL)`, `busy_timeout(5000)`, `synchronous(NORMAL)`), `SetMaxOpenConns(1)`, versioned migrations with `.v<N>.bak` snapshots and downgrade rejection, global `sha256` content-addressed blob storage (`ON CONFLICT(sha256) DO UPDATE SET created_at = excluded.created_at` + `BEGIN IMMEDIATE` mark-and-sweep GC), RFC 9562 monotonic UUIDv7 generation, atomic approval resolution, and boot crash recovery across 8 tables.

```go
package store

const CurrentSchemaVersion = 15

var (
    ErrNotFound                = errors.New("store: not found")
    ErrSchemaNewerThanBinary   = errors.New("store: database schema newer than binary")
    ErrConflict                = errors.New("store: state conflict")
    ErrApprovalExpired         = errors.New("store: approval expired")
    ErrApprovalAlreadyResolved = errors.New("store: approval already resolved")
)

type SessionStatus string

const (
    SessionIdle             SessionStatus = "idle"
    SessionRunning          SessionStatus = "running"
    SessionAwaitingApproval SessionStatus = "awaiting_approval"
    SessionPaused           SessionStatus = "paused"
    SessionError            SessionStatus = "error"
    SessionArchived         SessionStatus = "archived"
)

type PauseReason string

const (
    PauseReasonNone               PauseReason = ""
    PauseReasonMaxSteps           PauseReason = "max_steps"
    PauseReasonRepeatedToolErrors PauseReason = "repeated_tool_errors"
)

type ToolRunStatus string

const (
    ToolRunPendingApproval ToolRunStatus = "pending_approval"
    ToolRunRunning         ToolRunStatus = "running"
    ToolRunSucceeded       ToolRunStatus = "succeeded"
    ToolRunFailed          ToolRunStatus = "failed"
    ToolRunDenied          ToolRunStatus = "denied"
    ToolRunCancelled       ToolRunStatus = "cancelled"
    ToolRunTimedOut        ToolRunStatus = "timed_out"
)

type ApprovalStatus string

const (
    ApprovalPending         ApprovalStatus = "pending"
    ApprovalApprovedOnce    ApprovalStatus = "approved_once"
    ApprovalApprovedSession ApprovalStatus = "approved_session"
    ApprovalDenied          ApprovalStatus = "denied"
    ApprovalExpired         ApprovalStatus = "expired"
)

type GuardVerdict string

const (
    GuardVerdictAllow   GuardVerdict = "allow"
    GuardVerdictConfirm GuardVerdict = "confirm"
    GuardVerdictDeny    GuardVerdict = "deny"
    GuardVerdictSkipped GuardVerdict = "skipped"
)

type EditAction string

const (
    EditActionCreate EditAction = "create"
    EditActionModify EditAction = "modify"
    EditActionDelete EditAction = "delete"
)

type BlobPurpose string

const (
    BlobPurposeMedia      BlobPurpose = "media"
    BlobPurposeEditBefore BlobPurpose = "edit_before"
    BlobPurposeEditAfter  BlobPurpose = "edit_after"
    BlobPurposeToolOutput BlobPurpose = "tool_output"
)

// Domain structs map 1:1 to the 8 SQLite tables defined in Spec 02 §3.3:
// sessions, blobs, messages, message_parts, tool_runs, approvals, session_allow_rules, compactions.
type Session struct { /* ID, ParentSessionID, ForkFromSeq, Title, WorkspacePath, ApprovalMode, ModelID, SystemPrompt, ParamsJSON, CacheSalt, QwgSessionID, QwgNodeID, ImportSourceID, EnabledMCPsJSON, TokensInput, TokensOutput, TokensCacheRead, LastPromptTokens, SummaryFiles, Status, PauseReason, InterruptedOnRestart, CreatedAt, UpdatedAt, ArchivedAt */ }
type Blob struct { /* SHA256, Purpose, MIME, Bytes, Name, CreatedAt */ }
type Message struct { /* ID, SessionID, Seq, Role, QwgNodeID, QwgResponseID, CompactionState, UsageJSON, CreatedAt */ }
type MessagePart struct { /* ID, MessageID, Seq, Kind, TextBody, PayloadJSON, BlobID */ }
type ToolRun struct { /* ID (UUIDv7), ToolCallID, SessionID, MessageID, Source, ServerName, ToolName, ArgsJSON, GuardVerdict, GuardConfidence, GuardReason, GuardRedLine, GuardDegraded, Status, ExitCode, ErrorCode, OutputInline, OutputBlobID, OutputBytes, EditedPath, EditAction, DiffUnified, BeforeBlobID, AfterBlobID, UndoneAt, CreatedAt, StartedAt, FinishedAt */ }
type Approval struct { /* ID (UUIDv7), SessionID, ToolRunID, Decision (ApprovalStatus), RiskSummary, CreatedAt, DecidedAt, ExpiresAt */ }
type SessionAllowRule struct { /* ID (UUIDv7), SessionID, ToolName, Pattern, CreatedAt */ }
type Compaction struct { /* ID (UUIDv7), SessionID, CoversThroughSeq, SummaryText, FallbackUsed, ArchivedCount, TokensBefore, TokensAfter, CreatedAt */ }

type SessionPatch struct {
    Title         *string
    WorkspacePath *string
    ApprovalMode  *config.ApprovalMode
    SystemPrompt  *string
    ParamsJSON    *string
    Archived      *bool // Toggles archived/idle only; prevents forging running/paused via PATCH. Archive stamps ArchivedAt and clears PauseReason; unarchive clears ArchivedAt.
}

type SessionListFilter struct {
    IncludeArchived bool
    OnlyArchived    bool // Archived-only listing; wins over IncludeArchived when both set.
    Limit           int  // Default 50
    Cursor          string
    Query           string
}

type SessionListPage struct {
    Sessions   []Session
    NextCursor string
}

type ImportedSession struct {
    SourceID     string
    SessionID    string
    Title        string
    MessageCount int
}

type SkippedSession struct {
    SourceID  string
    SessionID string
    Reason    string
}

type ImportWarning struct {
    SourceID string
    Message  string
}

type ImportResult struct {
    Imported []ImportedSession
    Skipped  []SkippedSession
    Warnings []ImportWarning
}

// ApprovalView joins approvals with tool_runs metadata required by ApprovalDTO.
type ApprovalView struct {
    Approval
    ToolName          string
    ArgsPreview       string
    CanApproveSession bool // True only when !GuardRedLine and edit_file/MCP/AST-simple run_shell.
    GuardVerdict      GuardVerdict
    GuardConfidence   *float64
    GuardReason       *string
    GuardRedLine      bool
    GuardDegraded     bool
}

type RecoveryReport struct {
    CancelledToolRuns int
    ExpiredApprovals  int
    ResetSessions     int
}

type Option func(*Store) error

func NewID() string // Pure-Go RFC 9562 monotonic UUIDv7 over crypto/rand.
func Open(ctx context.Context, dataDir string, opts ...Option) (*Store, error)
func (s *Store) Close() error
func (s *Store) RecoverOnBoot(ctx context.Context) (RecoveryReport, error)

// Session & transcript operations
func (s *Store) CreateSession(ctx context.Context, sess Session) (Session, error)
func (s *Store) GetSession(ctx context.Context, id string) (Session, error)
func (s *Store) ListSessions(ctx context.Context, filter SessionListFilter) (SessionListPage, error)
func (s *Store) UpdateSessionStatus(ctx context.Context, id string, status SessionStatus, pauseReason PauseReason, interruptedOnRestart *bool) error
func (s *Store) UpdateSessionQwgSessionID(ctx context.Context, id, qwgSessionID string) error
func (s *Store) UpdateSessionTokens(ctx context.Context, id string, inputDelta, outputDelta, cacheReadDelta, lastPromptTokens int) error
func (s *Store) UpdateSession(ctx context.Context, id string, patch SessionPatch) (Session, error)
func (s *Store) DeleteSession(ctx context.Context, id string) error
func (s *Store) AppendMessage(ctx context.Context, msg Message, parts []MessagePart) (Message, error)
func (s *Store) ListMessages(ctx context.Context, sessionID string) ([]Message, map[string][]MessagePart, error)
func (s *Store) ImportChats(ctx context.Context, sessions []Session, messagesBySession map[string][]Message, partsByMsg map[string][]MessagePart, skipExisting bool) (ImportResult, error)

// Tool runs, approvals, allow-rules & compactions
func (s *Store) CreateToolRun(ctx context.Context, run ToolRun) (ToolRun, error)
func (s *Store) UpdateToolRun(ctx context.Context, run ToolRun) error
func (s *Store) GetToolRun(ctx context.Context, id string) (ToolRun, error)
func (s *Store) ListToolRuns(ctx context.Context, sessionID string) ([]ToolRun, error)
func (s *Store) MarkToolRunUndone(ctx context.Context, id string, undoneAt time.Time) error
func (s *Store) CreateApproval(ctx context.Context, ap Approval) (Approval, error)
func (s *Store) GetApprovalView(ctx context.Context, id string) (ApprovalView, error)
// ResolveApproval executes atomic UPDATE ... WHERE id=? AND decision='pending' AND expires_at>=? (rowsAffected==1).
func (s *Store) ResolveApproval(ctx context.Context, id string, decision ApprovalStatus, resolvedAt time.Time) (ApprovalView, error)
func (s *Store) ListPendingApprovals(ctx context.Context, sessionID string) ([]ApprovalView, error)
func (s *Store) AddSessionAllowRule(ctx context.Context, rule SessionAllowRule) error
func (s *Store) ListSessionAllowRules(ctx context.Context, sessionID string) ([]SessionAllowRule, error)
// CommitCompaction atomically marks summarized/dropped messages and inserts the compactions row in BEGIN IMMEDIATE.
func (s *Store) CommitCompaction(ctx context.Context, sessionID string, summarizedMsgIDs, droppedMsgIDs []string, c Compaction) (Compaction, error)
func (s *Store) LatestCompaction(ctx context.Context, sessionID string) (Compaction, bool, error)
func (s *Store) ListCompactions(ctx context.Context, sessionID string) ([]Compaction, error)

// Global content-addressed blobs
func (s *Store) PutBlob(ctx context.Context, purpose BlobPurpose, mime, name string, data []byte) (Blob, error)
func (s *Store) GetBlob(ctx context.Context, sha256Hex string) (Blob, []byte, error)
func (s *Store) GetBlobRange(ctx context.Context, sha256Hex string, offset, limit int64) (Blob, []byte, error)
func (s *Store) BlobOwnedBySession(ctx context.Context, sessionID, sha256Hex string) (bool, error)
func (s *Store) SweepUnreferencedBlobs(ctx context.Context, olderThan time.Time) ([]string, error)
```

### 5.5 `internal/engine` (L1)

**Responsibility:** Talks strictly to loopback Qwegn Engine (`:8080`) over HTTP/SSE. Injects `X-Qwegn-Client: qwg-agent`, `Authorization: Bearer <apiKey>` (when configured), `X-Request-ID`, and `X-Session-ID`. Every `POST` serializes JSON into `[]byte` and passes `bytes.NewReader(body)` so `Content-Length` is always explicit and `Transfer-Encoding: chunked` is never sent (`QWHttpIncrementalParser.swift:165-167` returns `501` on any `Transfer-Encoding`).

```go
package engine

type ToolDef struct {
    Type     string         `json:"type"` // "function"
    Function ToolFunction   `json:"function"`
}

type ToolFunction struct {
    Name        string          `json:"name"`
    Description string          `json:"description"`
    Parameters  json.RawMessage `json:"parameters"`
}

type EngineInfo struct {
    ModelLoaded   bool
    ModelName     string
    ContextBudget int // From GET /v1/engine/info parameters.contextBudget (camelCase)
}

type DecisionStatus struct {
    Loaded        bool    `json:"loaded"` // From GET /v1/decisions/status (snake_case)
    Status        string  `json:"status"`
    ModelName     *string `json:"model_name"`
    BackendKind   string  `json:"backend_kind"`
    MeanLatencyMS float64 `json:"mean_latency_ms"`
    FailureDetail *string `json:"failure_detail"`
}

type EngineSettingsSnapshot struct {
    AllowedWorkspaceRoots []string
}

type ChatRequest struct {
    Model             string        `json:"model,omitempty"`
    Messages          []ChatMessage `json:"messages"`
    Tools             []ToolDef     `json:"tools,omitempty"`
    Stream            bool          `json:"stream"`
    MaxTokens         *int          `json:"max_tokens,omitempty"`
    Temperature       *float64      `json:"temperature,omitempty"`
    ReasoningEffort   string        `json:"reasoning_effort,omitempty"` // Omit when "" or "inherit"
    CachePrompt       bool          `json:"cache_prompt"`               // Always true in v1.0 (ADR-002)
    CacheSalt         string        `json:"cache_salt"`                 // Session cache_salt for Radix KV reuse
    SessionID         string        `json:"session_id"`                 // Also sent as X-Session-ID header
    ParallelToolCalls bool          `json:"parallel_tool_calls"`        // Default true
    RequestID         string        `json:"-"`                          // Sent as X-Request-ID header
}

type ChatChunk struct { /* TextDelta, ReasoningDelta, ToolCallDeltas, FinishReason, Usage */ }

// GuardRequest matches live QWHttpServer+Cognitive.swift POST /v1/cognitive/guard.
type GuardRequest struct {
    Command       string   `json:"command"`
    ActingRail    float64  `json:"acting_rail,omitempty"`
    ExtraRedLines []string `json:"extra_red_lines,omitempty"`
}

// GuardResponse mirrors live QWGuardResult wire JSON (no fallback_used key today; tolerated if added).
// Sidecar degradation: (FallbackUsed != nil && *FallbackUsed) || (!RedLineTriggered && (ModelDecision == nil || Confidence == 0.0)).
type GuardResponse struct {
    Decision         string  `json:"decision"` // "allow", "confirm", "deny"
    Confidence       float64 `json:"confidence"`
    Reason           string  `json:"reason"`
    RedLineTriggered bool    `json:"red_line_triggered"`
    ModelDecision    *string `json:"model_decision,omitempty"`
    FallbackUsed     *bool   `json:"fallback_used,omitempty"`
    LatencyMS        float64 `json:"latency_ms"`
}

type CompactTurnInput struct {
    Index  int    `json:"index"`
    Role   string `json:"role"`
    Text   string `json:"text"`
    Pinned bool   `json:"pinned"`
}

type CompactRequest struct {
    Turns              []CompactTurnInput `json:"turns"`
    KeepTailCount      int                `json:"keep_tail_count"`
    DropConfidenceRail float64            `json:"drop_confidence_rail"`
    ArchiveSessionID   *string            `json:"archive_session_id,omitempty"`
}

type CompactDecision struct {
    Index        int     `json:"index"`
    Action       string  `json:"action"` // "keep", "summarize", "drop"
    Confidence   float64 `json:"confidence"`
    PinnedByRail bool    `json:"pinned_by_rail"`
}

// CompactResponse matches live QWCognitiveCompactHTTPResponse (QWCognitiveRails.swift:115-137, QWHttpServer+Cognitive.swift:190-195).
type CompactResponse struct {
    Decisions           []CompactDecision `json:"decisions"`
    FallbackUsed        bool              `json:"fallback_used"`
    ArchivedCount       int               `json:"archived_count"`
    LatencyMS           float64           `json:"latency_ms"`
    EpisodicRejected400 bool              `json:"-"` // Set on HTTP 400 "episodic archive exceeds"
}

type ScreenPassage struct {
    ID       string            `json:"id"`
    Text     string            `json:"text"`
    Metadata map[string]string `json:"metadata,omitempty"`
}

type RerankScreenRequest struct {
    Query              string          `json:"query"`
    Passages           []ScreenPassage `json:"passages"`
    RelevanceThreshold float64         `json:"relevance_threshold"` // Always 0.0 for injection-only gate
    InjectionThreshold float64         `json:"injection_threshold"` // Default 0.50
    TopK               int             `json:"top_k"`
}

type RerankScreenItem struct {
    ID            string  `json:"id"`
    Text          string  `json:"text"`
    Relevance     float64 `json:"relevance"`
    Injection     float64 `json:"injection"`
    Kept          bool    `json:"kept"`
    DroppedReason *string `json:"dropped_reason,omitempty"`
}

// RerankScreenResponse matches live QWRerankScreenResult (QWCognitiveRails.swift:56-81).
type RerankScreenResponse struct {
    Items        []RerankScreenItem `json:"items"`
    DroppedCount int                `json:"dropped_count"`
    Mode         string             `json:"mode"`
    LatencyMS    float64            `json:"latency_ms"`
}

type Option func(*Client) error

func NewClient(baseURL, apiKey string, opts ...Option) (*Client, error)
func (c *Client) Info(ctx context.Context) (EngineInfo, error)
func (c *Client) DecisionStatus(ctx context.Context) (DecisionStatus, error)
func (c *Client) EngineSettings(ctx context.Context) (EngineSettingsSnapshot, error)
func (c *Client) StreamChat(ctx context.Context, req ChatRequest, onChunk func(ChatChunk) error) error
func (c *Client) Guard(ctx context.Context, req GuardRequest) (GuardResponse, error)
func (c *Client) Compact(ctx context.Context, req CompactRequest) (CompactResponse, error)
func (c *Client) RerankScreen(ctx context.Context, req RerankScreenRequest) (RerankScreenResponse, error)
```

### 5.6 `internal/mcp` (L1)

**Responsibility:** Implements a stateless `POST /mcp` JSON-RPC 2.0 client (`405`-safe: never calls `GET` or `DELETE`) restricted in v1.0 to the 4 curated Qwegn MCP tools (`ADR-006`). Serializes every `POST` body into `[]byte` + `bytes.NewReader` so `Content-Length` is always explicit (never chunked `Transfer-Encoding`). Exposes `Transport` so v1.1 adds stdio Seatbelt and idle-TTL reaping without changing callers.

```go
package mcp

// CuratedQwegnTools returns a defensive copy of the 4 frozen v1.0 Qwegn MCP tool names.
func CuratedQwegnTools() []string

type ToolSchema struct {
    Name        string          `json:"name"`
    Description string          `json:"description"`
    InputSchema json.RawMessage `json:"inputSchema"`
}

type CallResult struct {
    Content []byte
    IsError bool
}

type Transport interface {
    Call(ctx context.Context, sessionID, requestID, method string, params any) (json.RawMessage, error)
    Close() error
}

type Option func(*HTTPTransport) error

func NewHTTPTransport(endpointURL, apiKey string, opts ...Option) (*HTTPTransport, error)

func NewClient(transport Transport, allowlist []string) (*Client, error)
func (c *Client) CuratedDefinitions(ctx context.Context) ([]ToolSchema, error)
func (c *Client) CallTool(ctx context.Context, sessionID, requestID, name string, args json.RawMessage) (CallResult, error)
```

### 5.7 `internal/policy` (L2)

**Responsibility:** Evaluates tool calls under `Deny -> Ask -> Allow`, parses shell commands with `mvdan.cc/sh/v3/syntax` (`LangPOSIX`, enforcing exact command names for `sudo`/`su`/`osascript`/`security`/`open` including wrapper commands `env`/`command`/`nohup`/`nice`/`exec`/`time`/`xargs`, and rejecting compound operators or shell metacharacters `(`, `)`, `` ` ``, `$`, `;`, `&`, `|`, `<`, `>`, `\n`, leading `~`/`=` from allow-globs), calls `qwg_guard` with unambiguous canonical `extra_red_lines` (never bare `"sudo"`), drops `sandbox-auto` to `ask` on sidecar degradation (`GuardDegraded: true`), and brokers live approval resolutions with buffered-1 channels and explicit `timer.Stop()` cleanup.

```go
package policy

type Decision uint8

const (
    DecisionUnknown Decision = iota
    DecisionAllow
    DecisionAsk
    DecisionDeny
)

type Resolution uint8

const (
    ResolutionUnknown Resolution = iota
    ResolutionApproveOnce
    ResolutionApproveSession
    ResolutionDeny
    ResolutionExpired
)

type SettingsProvider interface {
    Get() config.Settings
}

type GuardClient interface {
    Guard(ctx context.Context, req engine.GuardRequest) (engine.GuardResponse, error)
}

type ParsedShell struct {
    Simple       bool
    Program      string
    Args         []string
    RejectReason string // Non-empty on &&, ||, ;, |, subshells, redirects, or parse error.
}

type EvalRequest struct {
    SessionID         string
    Mode              config.ApprovalMode
    WorkspaceRoot     string
    ToolName          string
    Mutating          bool
    ArgsJSON          string
    Command           string // Populated for run_shell
    SessionAllowRules []string
}

type EvalResult struct {
    Decision          Decision
    Reason            string
    ErrorCode         string // "", "GUARD_DENIED", "POLICY_DENIED", "READ_ONLY_MODE"
    CanApproveSession bool   // True only when !GuardRedLine and edit_file/MCP/AST-simple run_shell
    GuardVerdict      string // "allow", "confirm", "deny", "skipped"
    GuardConfidence   float64
    GuardReason       string
    GuardRedLine      bool
    GuardDegraded     bool // True when fallback_used==true || (!RedLineTriggered && (ModelDecision == nil || Confidence == 0.0))
}

type ApprovalOutcome struct {
    Resolution Resolution
    ResolvedAt time.Time
}

type Option func(*Evaluator) error

func ParseShellCommand(command string) (ParsedShell, error)
// DefaultExtraRedLines returns unambiguous canonical paths under realHomeDir (<home>/.ssh, .aws, .gnupg, .kube, .qwg,
// library/keychains, /usr/bin/sudo, security find-); omits bare "sudo" to prevent substring false positives.
func DefaultExtraRedLines(realHomeDir string) []string

func NewEvaluator(settings SettingsProvider, guard GuardClient, opts ...Option) (*Evaluator, error)
func (e *Evaluator) Evaluate(ctx context.Context, req EvalRequest) (EvalResult, error)

// ApprovalBroker wakes blocked tool runs via a buffered-1 channel per approval and calls timer.Stop() on Resolve/CancelSession.
// SQLite atomic ResolveApproval is the sole concurrency arbiter between user decision and expiry.
func NewApprovalBroker(defaultTTL time.Duration) *ApprovalBroker
func (b *ApprovalBroker) Register(approvalID, sessionID string, ttl time.Duration) (<-chan ApprovalOutcome, error)
func (b *ApprovalBroker) Resolve(approvalID string, outcome ApprovalOutcome) error
func (b *ApprovalBroker) CancelSession(sessionID string)
```

### 5.8 `internal/tools` (L2)

**Responsibility:** Implements the 4 built-in workspace-jailed Go tools (`read_file`, `search_files`, `edit_file` with component-wise `root.Lstat` symlink checks before sensitive-file `.git/hooks/*`/`.git/config`/`.env`/`.mcp.json` policy evaluation plus hash-checked `UndoEdit`, `run_shell`) plus adapters for the 4 curated Qwegn MCP tools. Freezes the 8-tool schema slice in deterministic order (`0%` Radix KV drift), applies two-tier output budgets (`<= 64 KiB` inline SQLite / blob spill; `<= 8 KiB` head+tail LLM excerpt), and screens MCP outputs via `/v1/cognitive/rerank-screen`.

```go
package tools

const (
    MaxInlineOutputBytes = 64 * 1024 // SQLite output_inline cap
    MaxLLMExcerptBytes   = 8 * 1024  // Prompt excerpt cap (~2K tokens head+tail)
    MaxReadFileLines     = 400
    MaxReadFileBytes     = 32 * 1024
    MaxSearchMatches     = 100
    MaxSearchBytes       = 32 * 1024
)

var (
    ErrUnknownTool = errors.New("tools: unknown tool")
    ErrUndoDrift   = errors.New("tools: file hash drifted since edit")
    ErrBinaryFile  = errors.New("tools: binary file detected")
)

type UndoDriftError struct {
    RelPath        string
    ExpectedSHA256 string
    ActualSHA256   string
}

func (e *UndoDriftError) Error() string
func (e *UndoDriftError) Unwrap() error // Returns ErrUndoDrift.

type BlobStore interface {
    PutBlob(ctx context.Context, purpose store.BlobPurpose, mime, name string, data []byte) (store.Blob, error)
    GetBlob(ctx context.Context, sha256Hex string) (store.Blob, []byte, error)
    BlobOwnedBySession(ctx context.Context, sessionID, sha256Hex string) (bool, error)
}

type MCPCaller interface {
    CuratedDefinitions(ctx context.Context) ([]mcp.ToolSchema, error)
    CallTool(ctx context.Context, sessionID, requestID, name string, args json.RawMessage) (mcp.CallResult, error)
}

type ScreenClient interface {
    RerankScreen(ctx context.Context, req engine.RerankScreenRequest) (engine.RerankScreenResponse, error)
}

// ExecEnv carries immutable per-call resources; never holds context.Context.
type ExecEnv struct {
    SessionID             string
    QwgSessionIDs         []string // Active session archive shard IDs (<id>..<id>_eN) for episodic fan-out
    RequestID             string
    WorkspaceRoot         string // Canonical workspace path; "" when no workspace attached
    AgentDataDir          string // Canonical ~/.qwg/ (passed to Seatbelt deny)
    RealHomeDir           string // Canonical user $HOME (passed to Seatbelt sensitive denies)
    Jail                  *sandbox.WorkspaceJail
    EnvAllowlist          []string
    SandboxExtraReadPaths []string
    ToolTimeout           time.Duration
}

type EditMeta struct {
    Path         string
    Action       store.EditAction
    BeforeBlobID string
    AfterBlobID  string
    UnifiedDiff  string
}

type Output struct {
    Raw          []byte
    ExitCode     *int
    ErrorCode    string
    Edit         *EditMeta
    FromExternal bool // True for MCP outputs; triggers rerank-screen.
}

type BudgetedOutput struct {
    OutputInline string
    OutputBlobID string
    OutputBytes  int64
    LLMExcerpt   string
    Truncated    bool
    ExitCode     *int
    ErrorCode    string
    Edit         *EditMeta
}

type UndoResult struct {
    ToolRunID      string
    RelPath        string
    EditAction     store.EditAction
    RestoredBlobID string
    Forced         bool
}

type Tool interface {
    Name() string
    Definition() engine.ToolDef
    Mutating() bool
    Execute(ctx context.Context, env ExecEnv, args json.RawMessage) (Output, error)
}

type RegistryDeps struct {
    Runner   sandbox.Runner
    Blobs    BlobStore
    MCP      MCPCaller
    Screener ScreenClient
}

func NewRegistry(deps RegistryDeps) (*Registry, error)
func (r *Registry) FrozenDefinitions() []engine.ToolDef // Deterministic 8-tool slice (0% KV invalidation)
func (r *Registry) Get(name string) (Tool, bool)
func (r *Registry) Execute(ctx context.Context, env ExecEnv, name string, args json.RawMessage) (BudgetedOutput, error)

func BudgetOutput(ctx context.Context, raw []byte, blobs BlobStore) (inline, excerpt, blobID string, truncated bool, err error)
func UndoEdit(ctx context.Context, jail *sandbox.WorkspaceJail, blobs BlobStore, run store.ToolRun, force bool) (UndoResult, error)
```

### 5.9 `internal/loop` (L3)

**Responsibility:** Orchestrates agent turns detached from browser SSE sockets (`StopSession`, timeout, or `Shutdown` only). Enforces 25-step and 3-repeated-error `paused` rails, atomic `(assistant + tool)` 75% auto-compaction with 2-step deterministic fallback on `fallback_used: true` or `16 MiB` episodic `400`, per-session active-run locks, hash-checked undo coordination, and the 1,024-event in-RAM SSE ring buffer (`EventHub`).

```go
package loop

const DefaultEventRingCapacity = 1024

var (
    ErrSessionBusy         = errors.New("loop: session already has an active run")
    ErrSessionNotPaused    = errors.New("loop: session is not paused")
    ErrApprovalExpired     = errors.New("loop: approval expired or not pending")
    ErrIdempotencyConflict = errors.New("loop: idempotency key reused with different payload")
)

type Event struct {
    Seq       uint64          `json:"seq"`
    SessionID string          `json:"session_id"`
    TurnID    string          `json:"turn_id,omitempty"`
    Type      string          `json:"type"`
    Payload   json.RawMessage `json:"payload"`
    Timestamp time.Time       `json:"ts"`
}

type EventHub struct { /* mutex-guarded per-session ring buffers + subscribers */ }

func NewEventHub(ringCapacity int) *EventHub
func (h *EventHub) Publish(sessionID string, ev Event) uint64
func (h *EventHub) SnapshotSeq(sessionID string) uint64
func (h *EventHub) RingOldestSeq(sessionID string) uint64
// Subscribe distinguishes nil afterSeq (live tail at headSeq) from explicit *afterSeq == 0 (replay seq > 0).
func (h *EventHub) Subscribe(ctx context.Context, sessionID string, afterSeq *uint64) (ch <-chan Event, ringOldestSeq uint64, overflowed bool, unsubscribe func())
func (h *EventHub) DropSession(sessionID string)

type AttachmentInput struct {
    MIME       string `json:"mime"`
    Name       string `json:"name"`
    DataBase64 string `json:"data_base64"`
}

type TurnRequest struct {
    Content        string
    Attachments    []AttachmentInput
    IdempotencyKey string
}

type TurnInfo struct {
    TurnID      string
    SessionID   string
    UserMessage store.Message
    SnapshotSeq uint64
}

type LiveTurnSnapshot struct {
    TurnID           string
    Step             int
    Reasoning        string
    Content          string
    ActiveToolRunIDs []string
    StartedAt        time.Time
}

type SessionSnapshot struct {
    Session             store.Session
    ActiveWorktreePath  string // Linked-worktree path the session most recently ran run_shell inside ("" when none); overrides the context pill's branch resolution
    Messages            []store.Message
    PartsByMessage   map[string][]store.MessagePart
    ToolRuns         []store.ToolRun
    PendingApprovals []store.ApprovalView
    Compactions      []store.Compaction
    LiveTurn         *LiveTurnSnapshot
    SnapshotSeq      uint64 // Captured BEFORE reading SQLite + LiveTurn so reload replay never misses intervening events
    RingOldestSeq    uint64
    ContextTokens    int
    ContextBudget    int
}

// Consumer-defined interfaces for deterministic synctest unit testing.
type SessionStore interface { /* subset of *store.Store methods */ }
type EngineClient interface { /* Info, StreamChat, Compact */ }
type PolicyEvaluator interface {
    Evaluate(ctx context.Context, req policy.EvalRequest) (policy.EvalResult, error)
}
type ToolExecutor interface {
    FrozenDefinitions() []engine.ToolDef
    Get(name string) (tools.Tool, bool)
    Execute(ctx context.Context, env tools.ExecEnv, name string, args json.RawMessage) (tools.BudgetedOutput, error)
}

type Deps struct {
    Store    SessionStore
    Settings policy.SettingsProvider
    Engine   EngineClient
    Policy   PolicyEvaluator
    Broker   *policy.ApprovalBroker
    Tools    ToolExecutor
    Hub      *EventHub
    DataDir  string
    Logger   *slog.Logger
}

type Option func(*Manager) error

func NewManager(deps Deps, opts ...Option) (*Manager, error)
func (m *Manager) StartTurn(ctx context.Context, sessionID string, req TurnRequest) (TurnInfo, error)
func (m *Manager) ContinuePaused(ctx context.Context, sessionID string, extraSteps int) (TurnInfo, error)
func (m *Manager) StopSession(ctx context.Context, sessionID string) error
func (m *Manager) CompactNow(ctx context.Context, sessionID string, keepTailCount int) (store.Compaction, bool, error) // bool = noop (retained tail only, or no savings); compaction runs detached from ctx (manager lifecycle), so client disconnects never discard the commit
func (m *Manager) ResolveApproval(ctx context.Context, approvalID string, res policy.Resolution) (store.ApprovalView, error)
func (m *Manager) UndoToolRun(ctx context.Context, toolRunID string, force bool) (tools.UndoResult, error)
func (m *Manager) SessionSnapshot(ctx context.Context, sessionID string) (SessionSnapshot, error)
func (m *Manager) ActiveRunCount() int
func (m *Manager) PendingApprovalCount() int
func (m *Manager) Subscribe(ctx context.Context, sessionID string, afterSeq *uint64) (<-chan Event, uint64, bool, func())
func (m *Manager) Shutdown(ctx context.Context) error
```

### 5.10 `internal/server` (L4)

**Responsibility:** Serves `/v1/agent/*` and `/ui/agent/*` over `0o600` UDS (supervised) or loopback TCP `:8081` (standalone) behind constant-time bearer auth, zero CORS headers, explicit `Content-Length` on all non-SSE responses, exact-port loopback/same-origin defense-in-depth, single-instance `unix.Flock`, parent-death watchdog (`stdin` EOF + `unix.Kill`), and redacted `slog` logging to `stderr`.

```go
package server

type SessionStore interface {
    CreateSession(ctx context.Context, sess store.Session) (store.Session, error)
    GetSession(ctx context.Context, id string) (store.Session, error)
    ListSessions(ctx context.Context, filter store.SessionListFilter) (store.SessionListPage, error)
    UpdateSession(ctx context.Context, id string, patch store.SessionPatch) (store.Session, error)
    DeleteSession(ctx context.Context, id string) error
    ImportChats(ctx context.Context, sessions []store.Session, messagesBySession map[string][]store.Message, partsByMsg map[string][]store.MessagePart, skipExisting bool) (store.ImportResult, error)
    GetBlobRange(ctx context.Context, sha256Hex string, offset, limit int64) (store.Blob, []byte, error) // Blob.Bytes feeds X-Blob-Total-Bytes / X-Blob-Has-More.
}
type LoopController interface { /* StartTurn, ContinuePaused, StopSession, CompactNow, ResolveApproval, UndoToolRun, SessionSnapshot, ActiveRunCount, PendingApprovalCount, Subscribe */ }
type SettingsController interface {
    Get() config.Settings
    PatchErgonomic(ctx context.Context, patch config.SettingsPatch) (config.Settings, error)
}
type EngineHealthClient interface {
    Info(ctx context.Context) (engine.EngineInfo, error)
    DecisionStatus(ctx context.Context) (engine.DecisionStatus, error)
    EngineSettings(ctx context.Context) (engine.EngineSettingsSnapshot, error)
}
type MCPHealthProbe interface {
    Health(ctx context.Context) (ready bool, curatedTools []string)
}

type ListenMode uint8

const (
    ListenUnknown ListenMode = iota
    ListenUnixSocket
    ListenLoopbackTCP
)

type ListenConfig struct {
    Mode        ListenMode
    Address     string // Socket path (0o600) or 127.0.0.1:8081
    AuthToken   string // Required; verified via crypto/subtle.ConstantTimeCompare
    MaxSSEConns int    // Default 8 (matches QWServer sub-quota)
}

type Deps struct {
    Listen   ListenConfig
    Loop     LoopController
    Store    SessionStore
    Settings SettingsController
    Engine   EngineHealthClient
    MCPProbe MCPHealthProbe
    UI       http.Handler
    Version  string
    Logger   *slog.Logger
}

type Option func(*Server) error

func New(deps Deps, opts ...Option) (*Server, error)
func (s *Server) Handler() http.Handler
func (s *Server) ListenAndServe(ctx context.Context) error
func (s *Server) Shutdown(ctx context.Context) error

type InstanceLock struct { /* *os.File */ }

func AcquireInstanceLock(lockPath string) (*InstanceLock, error)
func (l *InstanceLock) Close() error

// WatchParent monitors controlPipe for EOF and polls unix.Kill(parentPID, 0) every 2 s;
// callers close controlPipe on shutdown/test teardown so the reader goroutine exits cleanly for goleak.
func WatchParent(ctx context.Context, parentPID int, controlPipe io.Reader, onParentExit func())
func NewRedactedLogger(w io.Writer, level slog.Level, secrets []string) *slog.Logger
```

---

## 6. CLI Subcommands (`cmd/qwg-agent`)

`qwg-agent` parses flags with stdlib `flag.NewFlagSet`. Program output writes strictly to `stdout`; structured logs and errors write strictly to `stderr`. Never call `os.Exit` outside `main()`.

### 6.1 Subcommand Matrix

| Subcommand | Purpose | Flags | Output Stream |
| :--- | :--- | :--- | :--- |
| `qwg-agent serve` | Run HTTP + SSE daemon (supervised UDS or standalone TCP). | `--socket PATH`, `--listen 127.0.0.1:8081`, `--handshake-stdin`, `--parent-pid PID`, `--engine-url URL`, `--data-dir DIR`, `--workspace PATH`, `--auth-token-file PATH`, `--log-level debug\|info\|warn\|error` | Logs to `stderr`; silent `stdout`. |
| `qwg-agent doctor` | Verify Seatbelt, permissions, SQLite, engine, and MCP health. | `--json`, `--data-dir DIR`, `--engine-url URL`, `--engine-api-key-env VAR` | Human table or JSON report to `stdout`; diagnostics to `stderr`. |
| `qwg-agent version` | Print version, commit, build date, Go version, and target arch. | `--json` | Text or JSON to `stdout`. |

### 6.2 Supervised vs. Standalone `serve` Rules

1. **Supervised mode (`--socket` + `--handshake-stdin`):**
   * `QWAgentSupervisor` spawns `qwg-agent serve --socket ~/.qwg/agent/agent.sock --handshake-stdin --parent-pid <qwg_pid>`.
   * `qwg-agent` sets process-wide `unix.Umask(0o077)` before creating goroutines or opening files, reads one newline-delimited JSON `BootstrapConfig` (`<= 4 KiB`) from `stdin` (`protocol_version: 1`, `agent_token`, `engine_url`, `engine_port`, `engine_api_key`), validates that `engine_url` is loopback and matches `engine_port`, acquires `unix.Flock` on `~/.qwg/agent/agent.lock`, removes any stale socket owned by current UID, binds `agent.sock` (`0o600`), and keeps `stdin` open as the parent-death pipe.
   * When `stdin` returns EOF or `--parent-pid` exits, `WatchParent` cancels the root context and triggers graceful `Shutdown(ctx)` (cancels active shells, closes SQLite WAL cleanly, unlinks `agent.sock`, releases `agent.lock`).
2. **Standalone CLI mode (`--listen`):**
   * Rejects any non-loopback `--listen` address (`127.0.0.1` / `[::1]` only) and any non-loopback `--engine-url`.
   * Rejects simultaneous `--socket` and `--listen`.
   * Resolves bearer token in order: `--auth-token-file` > `QWG_AGENT_TOKEN` env > fresh 256-bit `crypto/rand` token written to `~/.qwg/agent/standalone.token` (`0o600`). Reads optional `QWG_API_KEY` env for upstream engine calls. Never prints raw tokens to `stdout` or logs.

### 6.3 `doctor` Checks

| Check ID | Verifies | Pass / Warn / Fail |
| :--- | :--- | :--- |
| `runtime` | `darwin/arm64`, macOS 26+, `/usr/bin/sandbox-exec` executable. | Fail if missing. |
| `seatbelt` | Inline `-p` smoke: `/usr/bin/true` + scratch write pass; `~/.ssh`, `~/.qwg`, and `127.0.0.1:8080` TCP fail. | Fail if any probe violates isolation. |
| `storage` | `~/.qwg/agent` (`0o700`), `settings.json` (`0o600`) valid, `state.db` `PRAGMA quick_check` + `user_version <= CurrentSchemaVersion`. | Fail on corruption/downgrade; Warn on loose perms. |
| `engine` | `GET /v1/engine/info` and `GET /v1/decisions/status` reachable; reports `contextBudget` and decision sidecar readiness. | Warn if engine offline or decision sidecar unloaded. |
| `mcp` | Stateless `POST /mcp` lists all 4 curated Qwegn tools (`qwg_vault_query`, `qwg_vault_status`, `qwg_vault_mount`, `qwg_episodic_recover`). | Warn if engine offline; Fail if engine online but curated tools missing. |
| `lock` | Reports whether `agent.lock` and `agent.sock` indicate a live daemon. | Info/Pass. |

### 6.4 Exit Codes

| Code | Meaning |
| :---: | :--- |
| `0` | Success (or `doctor` pass / warn-only). |
| `1` | Runtime error, failed `doctor` check, or startup failure. |
| `2` | CLI usage error (unknown subcommand, invalid or conflicting flags). |
| `3` | Single-instance `flock` contention (`agent.lock` held by active daemon). |
| `128+N` | Terminated by OS signal (`130` = `SIGINT`, `143` = `SIGTERM`). |

---

## 7. `Makefile`, `.golangci.yml` & CI Gates

### 7.1 `Makefile` Targets

| Target | Exact Command / Action | Gate Purpose |
| :--- | :--- | :--- |
| `build` | `CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -mod=readonly -ldflags "-s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.buildDate=$(BUILD_DATE)" -o bin/qwg-agent ./cmd/qwg-agent` + `go run ./scripts/check_macho.go bin/qwg-agent` (+ `otool -L` when available) | Reproducible static Apple Silicon binary; verifies CPU=arm64 and zero third-party dylibs on both Linux and macOS. |
| `test` | `go test -mod=readonly -race -count=1 -shuffle=on ./...` | Unit suite with race detector, shuffled test order, Go 1.27 `stdversion` vet, `synctest`, `goleak`. |
| `test-integration` | `go test -mod=readonly -race -tags=integration -count=1 -shuffle=on ./...` | Real `sandbox-exec` + SQLite WAL + UDS lifecycle integration tests. |
| `lint-go` | `golangci-lint run ./...` (`darwin/arm64` default + `--build-tags=integration`, and `linux/amd64`) | Pinned `golangci-lint` v2 (`v2.16.0`) gate cached host-natively under `GOCACHE/qwg-agent-tools` across both targets and build tags. |
| `lint` | `dag`, `lint-webui`, `lint-go` | Acyclic `darwin/arm64` + `linux/amd64` DAG + dependency allowlist + WebUI asset lint + `golangci-lint` v2. |
| `fmt` | `golangci-lint fmt ./...` | Applies `gofumpt` (extra rules) + `goimports`. |
| `vuln` | `govulncheck ./...` (`darwin/arm64` + `linux/amd64`) | Pinned `govulncheck@v1.11.0` vulnerability scan cached host-natively under `GOCACHE/qwg-agent-tools` across both targets. |
| `check-cross` | `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -mod=readonly -exec=true -run='^$' ./...` | Verifies every package and test compiles cleanly for `linux/amd64` (`ubuntu-latest` CI parity). |
| `seatbelt-smoke` | `./scripts/seatbelt_smoke.sh` | Runs `-mod=readonly -race -tags=integration -count=1 -shuffle=on -run '^TestSeatbelt'` (`TestSeatbeltSmoke` + `TestSeatbeltExtraFilesFD3`) under real `/usr/bin/sandbox-exec` with isolated per-subtest workspaces. |
| `notarize-check` | `./scripts/notarize_check.sh bin/qwg-agent` | `codesign --force --options runtime --timestamp`, `--verify --deep --strict`, `xcrun notarytool submit --wait` (when creds set). |
| `install-hooks` | `git config core.hooksPath .githooks && chmod +x .githooks/pre-push` | Installs tracked `.githooks/pre-push` hook that rejects dirty tracked trees and runs `make ci` before pushing. |
| `ci` | `lint`, `vuln`, `check-cross`, `test`, `build`, `seatbelt-smoke` | Full local and CI verification gate. |
| `clean` | `rm -rf bin/ out/ coverage.out` | Removes generated build artifacts. |

### 7.2 `.golangci.yml` Policy (`version: "2"`, `golangci-lint` v2.13+)

* **Correctness & Errors:** `govet`, `staticcheck`, `unused`, `errcheck` (`check-type-assertions: true`), `errorlint`, `nilerr`, `forcetypeassert`, `copyloopvar`, `durationcheck`, `reassign`, `exhaustive`.
* **Security & Resources (never `//nolint` without justification):** `gosec`, `bidichk`, `asciicheck`, `bodyclose`, `noctx`, `containedctx`, `fatcontext`, `sqlclosecheck`, `rowserrcheck`.
* **Architecture & Complexity:** `depguard` (enforces Section 3.3 dep allowlist and Section 4 package DAG), `gocyclo` (`min-complexity: 13`), `nestif`, `funlen` (`lines: 120`, `statements: 80`), `gochecknoinits`, `gochecknoglobals` (with test-file exclusion).
* **Logging, Testing & Style:** `sloglint`, `loggercheck`, `thelper`, `usetesting`, `paralleltest`, `gocritic`, `revive`, `godot`, `misspell`, `dupword`, `predeclared`, `errname`, `nolintlint` (`require-explanation: true`, `require-specific: true`), `modernize`, `intrange`, `usestdlibvars`.
* **Formatters:** `gofumpt` (`extra-rules: true`), `goimports`.

### 7.3 CI & Release Workflows (`.github/workflows/`)

* **`ci.yml` (`ubuntu-latest` + `macos-15-intel`):** Uses `actions/checkout@v7` and `actions/setup-go@v7` (`go-version-file: go.mod`), `permissions: contents: read`, `concurrency` cancellation for PRs, and `workflow_dispatch`.
  * `verify` (`ubuntu-latest`, `timeout-minutes: 15`): runs `make dag lint-webui`, installs pinned `golangci-lint@v2.16.0` and `govulncheck@v1.11.0`, runs `make lint-go` (`darwin/arm64` default + integration, and `linux/amd64`) and `make vuln` (`darwin/arm64` + `linux/amd64`), runs `make test` (`-mod=readonly -race -count=1 -shuffle=on`), and cross-compiles `make build` (`check_macho.go`).
  * `macos-verify` (`macos-15-intel`, `timeout-minutes: 20`): avoids GitHub's capacity-starved macOS arm64 pool while running native macOS `make test` (`-race`), `make build` (`check_macho.go` + `otool -L`), and `make seatbelt-smoke` (`TestSeatbeltSmoke` + `TestSeatbeltExtraFilesFD3`).
* **`release.yml` (on `push.tags: ["v*"]`, `runs-on: macos-15-intel`, `timeout-minutes: 30`):** Uses `actions/checkout@v7` and `actions/setup-go@v7`, runs `make ci`, signs `bin/qwg-agent` with `APPLE_DEVELOPER_ID_APP` (`--options runtime --timestamp`), runs `notarytool` check when Apple credentials exist, uploads `qwg-agent-v<X.Y.Z>-darwin-arm64` and `SHA256SUMS.txt` to GitHub Releases. `qwegine/agent.lock` pins this exact release tag and SHA-256.

---

## 8. Bounded `qwegine` Swift & Packaging Touchpoint Checklist

### 8.1 Governance & ADR Numbering Note

`concepts_brief.md` refers to the `qwegine` governance record as `ADR-023`. Live inspection of `~/Developer/ai/qwegine` shows `ADR-023` is already allocated in `specs/04-hal-memory-and-metal-ceilings.md` (Sliding-Window Split-KV) and `ADR-025` in `specs/01-architecture-and-dag.md` (`QWRuntimeDoorPlanner`). Land the `qwegine` governance record under **`ADR-026`** (in `qwegine/specs/05-http-server-security-and-streaming.md`, cross-referencing `qwegn-agent` `ADR-001`–`ADR-006`) to avoid ADR collision.

### 8.2 Hard `qwegine` Budget & Law Invariants

| Constraint | Hard Ceiling | Live `qwegine` Baseline |
| :--- | :--- | :--- |
| Total new/edited Swift LOC | `<= 500 LOC` | `0` new SwiftPM targets in `Package.swift`. |
| UI & knob sprawl (Law 31) | `0` new `/ui` tabs, `0` new `440pt` menu cards, `0` new `QWKnobRegistry` knobs | Rename `Chat` -> `Agent`; preserve `?tab=chat` and parity DOM IDs. |
| File length cap (Law 20) | `<= 800` lines/file | `QWHttpServer.swift` (790), `QwgReplAndServe.swift` (790), `controlbar.html` (783), `chat.js` (781). Hook edits stay `<= 6` lines each. |
| Swift 6 / ABI hygiene (Law 25) | `-warnings-as-errors`, `lock.withLock`, no throwing `defer` | `Scripts/check_swifterror_abi.py` scans Swift binaries only (exclude Go `qwg-agent`). |
| Graceful close (Law 30) | `.finalMessage`, `isComplete: true`, synchronous hub cleanup | Applies to all `403`, `503`, `OPTIONS`, and proxied agent responses. |

### 8.3 `qwegine/agent.lock` Format

`qwegine/agent.lock` pins the exact release binary bundled into `Qwegn.app` (overridable in local sibling dev via `--agent-bin PATH` or `QWG_AGENT_BIN`):

```json
{
  "schema_version": 1,
  "repo": "qwegnai/qwegn-agent",
  "tag": "v0.1.0",
  "asset": "qwg-agent-v0.1.0-darwin-arm64",
  "sha256": "<64-lowercase-hex-digest>",
  "go_version": "1.27.5",
  "min_macos": "26.0"
}
```

### 8.4 File-by-File `qwegine` Touchpoint Checklist

| Area | Live `qwegine` File | Exact Change | Budget / Gate |
| :--- | :--- | :--- | :--- |
| **Supervisor** | `Sources/Apps/QWServer/Core/QWAgentSupervisor.swift` *(new)* | Single-flight `actor` spawning sibling `Contents/MacOS/qwg-agent` lazily on first `/v1/agent/*` or `/ui/agent/*` hit (unless `--no-agent` / `QWG_DISABLE_AGENT=1`). Writes `BootstrapConfig` over stdin pipe, retains pipe for EOF death, forwards redacted stderr lines via `logger.log(.info, "[qwg-agent] \(line)")` (never `logChildOutputLine`, which hardcodes `[qwg]`), exposes `hasActiveRun()` and synchronous lock-protected `stopSynchronously(timeoutSeconds: 3.0)` so `Darwin.exit(0)` never races child teardown. | `~184 LOC`, Law 25 clean. |
| **Proxy** | `Sources/Apps/QWServer/Core/QWHttpServer+AgentProxy.swift` *(new)* | Handles `/v1/agent`, `/v1/agent/*`, `/ui/agent`, `/ui/agent/*` over `~/.qwg/agent/agent.sock`. Runs constant-time `apiKey` check (when set) plus all 5 gates (loopback peer IP, exact loopback `Host`, exact-port `Origin`, `Sec-Fetch-Site` including on `OPTIONS /v1/agent/*`, zero CORS) through a dedicated zero-CORS Law-30 sender (`sendAgentRawData`, never `sendRawData`/`sendJsonResponse`). Decodes HTTP/1.1 `Transfer-Encoding: chunked` from UDS before `QWSSEWriter.sendRaw`, caps non-SSE UDS bodies at `<= 32 MiB`, enforces UDS connect (`2 s`), non-SSE read (`30 s`), and SSE idle (`45 s`) timeouts, and reserves an 8-stream SSE sub-quota (`429 SSE_QUOTA_EXCEEDED`, `Retry-After: 2`; `503 Retry-After: 1` on spawn error). | `~224 LOC`, Law 30 clean. |
| **Server Hooks** | `Sources/Apps/QWServer/Core/QWHttpServer.swift` *(790/800)* | Hold optional `agentSupervisor`; compute `cleanPath` before L416 and intercept `/v1/agent`, `/v1/agent/*`, `/ui/agent`, `/ui/agent/*` before L416 (`OPTIONS`), L443 (`apiKey`), and L463 (`validateMutationRequest`) into `handleAgentProxy`; add `PATCH` to non-agent `OPTIONS` `Access-Control-Allow-Methods` (L419); call `agentSupervisor?.stopSynchronously(timeoutSeconds: 3.0)` in `stop()`. | `+6 LOC` (`<= 796/800`). |
| **CLI Shutdown** | `Sources/Apps/qwg/QwgReplAndServe.swift` *(790/800)* | Add `--no-agent` flag (wired to `QWHttpServer`); call `server.stop()` inside `parentSource` exit handler (L758–762) so `qwg-agent` reaps synchronously before `Darwin.exit(0)`. | `+4 LOC` (`<= 794/800`). |
| **Client Trace** | `Sources/Apps/QWServer/Core/QWClientIdentity.swift` | Add `(["qwg-agent"], "qwg-agent")` to `knownAgentMatchers` (L86–104). | `+1 LOC`. |
| **Update Route** | `Sources/Apps/QWServer/Core/QWHttpServer+Updates.swift` *(132/800)* | Query `agentSupervisor?.hasActiveRun()` in `handleUpdateInstallRoute` (L116), pass `agentActive:` to `installVerifiedPackage`, and call `agentSupervisor?.stopSynchronously(timeoutSeconds: 3.0)` before forced swap. | `+8 LOC` (`<= 140/800`). |
| **Update Guard** | `Sources/Apps/QWServer/Core/QWServerUpdateService.swift` | Extend `installVerifiedPackage` (L190) with `agentActive: Bool` -> return `409 ACTIVE_RUN_CONFLICT` when `active_runs > 0` unless `force=true`. | `+12 LOC`. |
| **App Updater** | `Sources/Foundation/QWCore/QWAppBundleUpdater.swift` | Verify `Contents/MacOS/qwg-agent` is executable inside `validateStagedAppBundle` (L162–167). | `+4 LOC`. |
| **CLI Symlink** | `Sources/Apps/QWMenuBar/QWCLIInstaller.swift` | Link `/usr/local/bin/qwg-agent` alongside `/usr/local/bin/qwg` when bundled `qwg-agent` exists. | `+18 LOC`. |
| **Thin WebUI** | `Sources/Apps/QWServer/Resources/{controlbar.html,css/base.css,js/{state,dashboard,chat,chat-presets,agent-mount}.js}` | Rename `Chat` -> `Agent`, keep `?tab=chat` alias and `QWModernWebPlatformParityTests` DOM IDs, lazy-mount `/ui/agent/*` via `agent-mount.js` (~135 lines) with `localStorage` fallback (exact DOM and hook lines in Spec 03 §2.2). | Every file stays `<= 800` lines; passes `lint_dead_code.py --check-webui --strict`. |
| **Lockfile** | `agent.lock` *(new)* | Pin `qwegn-agent` release tag and SHA-256 checksum. | Verified before signing. |
| **App Bundle** | `Scripts/build_app.sh` | Add `--agent-bin PATH` (fallback: fetch + SHA-256 verify `agent.lock`); copy to `$APP/Contents/MacOS/qwg-agent` (`chmod 755`); run `codesign "${SIGN_FLAGS[@]}" "$APP/Contents/MacOS/qwg-agent"` before signing `$APP` and `--verify --deep --strict`. | `codesign --verify --deep --strict`. |
| **DMG Builder** | `Scripts/build_dmg.sh` | Add `--agent-bin PATH` flag and forward to `build_app.sh`. | Signed + notarized DMG. |
| **PKG Builder** | `Scripts/build_pkg.sh` | Add `--agent-bin PATH` passthrough; install and sign `/usr/local/bin/qwg-agent` (`CLI_SIGN_FLAGS`); stop `qwg-agent` in `preinstall`; `chmod 755` in `postinstall`; document `/usr/local/bin/qwg-agent` in strict 7-bit ASCII `welcome.html`/`conclusion.html`. | ASCII check + notarized PKG. |
| **Homebrew Cask** | `Scripts/render_homebrew_cask.py` | Emit `binary "#{appdir}/Qwegn.app/Contents/MacOS/qwg-agent"` beside `qwg`. | Strict cask audit clean. |
| **Uninstaller** | `Scripts/uninstall.sh` | Terminate `qwg-agent` and remove `${ROOT_PREFIX}/usr/local/bin/qwg-agent`; preserve `~/.qwg` (including `~/.qwg/agent`). | `--root` test clean. |
| **Release CI** | `.github/workflows/release.yml` | Resolve + SHA-256 verify `qwg-agent` from `agent.lock`; pass `--agent-bin` to `build_{dmg,pkg,app}.sh`; include `qwg-agent` in portable `.tar.gz`; keep `check_swifterror_abi.py` strictly on Swift binaries (`qwg`, `qwg-menu`, `qwg-smc-helper`). | Full `macos-26` release run. |
| **Governance** | `specs/05-http-server-security-and-streaming.md` | Record `ADR-026` justifying out-of-the-box local agent sidecar under Law 31 with `--no-agent` kill switch and `<= 500 LOC` cap. | Verified by `make lint && make test`. |

**Total Swift Delta Budget:** `~461 LOC` (`<= 500 LOC` cap; `39 LOC` headroom).

**Final `qwegine` Verification Gate:** `make lint` (`lint_style.py`, `lint_package_dag.py`, `lint_dead_code.py --check-webui --strict`) + `make test` (`QWServerTests` including `QWModernWebPlatformParityTests` and cross-port CSRF `403` tests for `localhost:3000` -> `:8080/v1/agent/*`).

---

## L1.5 Secrets Vault Addendum (Spec 08)
- Added `internal/vault` (L1.5), importing only `internal/config`, `internal/store`, and `golang.org/x/sys/unix` (zero new `go.mod` dependencies).
- Allowed internal consumers of `internal/vault`: `internal/tools`, `internal/loop`, `internal/automation`, `internal/server`, and `cmd/qwg-agent`.
- `internal/config` (L0), `internal/ui` (L0), `internal/sandbox` (L1), `internal/store` (L1), `internal/engine` (L1), `internal/mcp` (L1), and `internal/policy` (L2) remain strictly free of `internal/vault` imports.
- See [08-secrets-vault.md](08-secrets-vault.md) for the full design and threat model.
