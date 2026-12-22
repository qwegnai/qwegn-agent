# 08 — Zero-Disclosure Secrets Vault (Spec v2 — EGM-Hardened)

* **Status:** Accepted & Implemented (v1)
* **Module:** `github.com/qwegnai/qwegn-agent` | **New Package:** `internal/vault` (L1.5)
* **Toolchain:** Go `1.27` (`CGO_ENABLED=0`, static `darwin/arm64`), **0 new external `go.mod` direct dependencies** (`golang.org/x/sys/unix` is already in `ALLOWED_DIRECT_MODS`)
* **Companion Specs:** [01-project-structure-and-packages.md](docs/specs/01-project-structure-and-packages.md), [02-protocols-storage-and-security.md](docs/specs/02-protocols-storage-and-security.md), [03-web-ui-and-reusable-components.md](docs/specs/03-web-ui-and-reusable-components.md), [07-automations-and-triggers.md](docs/specs/07-automations-and-triggers.md)
* **Audit & Plan:** [egm_secrets_review_report.md](file:///Users/andrei/.gemini/antigravity/brain/4019f303-455f-4cd9-b50f-8e9098ac6660/egm_secrets_review_report.md) | [secrets_vault_implementation_plan.md](file:///Users/andrei/.gemini/antigravity/brain/4019f303-455f-4cd9-b50f-8e9098ac6660/secrets_vault_implementation_plan.md)

---

## 0. EGM Blocker & Major Resolution Matrix

| ID | Issue | Concrete Resolution in Spec v2 | Section |
| :--- | :--- | :--- | :--- |
| **B1** | L1.5→L2 `ssrfDialControl` DAG cycle & missing `check_dag.sh` edges | Make direct **`vault_http`** (inside `internal/tools`, L2) the v1 default HTTP channel; defer loopback `http_proxy` to v1.1. Explicitly list all `ALLOWED_INTERNAL` / `ALLOWED_EXTERNAL` updates for `scripts/check_dag.sh`. | §2, §4.1 |
| **B2** | `/usr/bin/security -i` ACL, raw-byte quoting, exit-code lie & hangs | Store KEK as **64-char ASCII lowercase hex**; `^[a-zA-Z0-9._-]+$` service/account regex; `context.WithTimeout` (`5s` read / `10s` write); read-back verify writes & confirm `errSecItemNotFound` (`-25300`) on rollback; map `-25308`/`-25293`/timeout straight to `VaultStateLocked`; document standalone same-UID ACL limitation honestly until Phase 5 signed `Qwegn.app`. | §1.2, §3.1 |
| **B3** | Automation `approved_session -> active` conflict, `SanitizeHarvestedPattern` gaps & weak `spec_sha256` | Force `status = 'candidate'` for **all** `use_secret` / `secret:*` dry-run harvests; add dedicated `"secret:"` parser rejecting bare `use_secret`, `*`, `?`, interpreters; hash canonical `(name, secret_id, exposure_mode, sorted_hosts, sorted_bins)` into `spec_sha256`; auto-disable referencing automations on secret delete or policy widening; ban `allow_unscreened_webhook = true` when secrets are bound; give `preflight_script` **zero** secrets in v1. | §6.4 |
| **B4** | `pipe_fd` macOS deadlock, FD-3 grandchild leak & `sandbox.Runner` ownership | Cap `pipe_fd` payloads to `<= 16 KiB` (`PIPE_SIZE`); `SetWriteDeadline` + close `w` on cancel/exit so `defer clear(buf)` runs; `ShellRequest.ExtraFiles` owned/closed inside `RunShell`; `ShellRequest.DirectExec` invokes target binary directly (**no `/bin/sh -c --`**); mandatory non-interpreter `allowed_binaries`; gated on Phase 1 macOS 26 integration test. | §4.2 |
| **B5** | `run_shell_with_secrets` / `vault_http` bypass `Evaluate`/`EvaluateBatch` | Adopt **Option B (`run_shell_with_secrets` post-prefix)** keeping frozen 8-tool Radix KV prefix untouched; wire explicit `case` handlers in **both** `evaluator.go` and `batch.go` (syncing `ModeFullAccess` downgrade in `batch.go`); add only `vault_list_secrets` to `isReadOnlyTool`; define subagent inheritance & `SUBAGENT_NO_USER_PRESENT`. | §6.2 |
| **B6** | Streaming redactor chunk-splits, escape gaps, UTF-8 offset bug & DoS | Raise min length to **`>= 6` bytes** (derived encodings `>= 8` bytes), emit `[REDACTED]` (no handle leak); pure-Go **Aho-Corasick** O(N) single-pass matcher with per-stream overlap sized over longest encoded variant (`6×` JSON escape) + explicit `Flush()` before `BudgetOutput`/`blobs.PutBlob`; replace streaming `shadowToOrig []int` with stateful escape/invisible stripper (`maxEscapeLen = 256`) redacting the entire offending line. | §5.1–§5.2 |
| **B7** | `http_proxy` handle leak, URL smuggling, downgrade, custom-header redirect & gzip bypass | Deferred to v1.1 with locked-down mandatory contract: custom `http.Handler` (no `ServeMux`), `X-Qwg-Secret-Handle` header + registered in redactor, `ErrUseLastResponse`, `ForceAttemptHTTP2: false`, strip `Accept-Encoding`, single-label wildcards, RFC 9110 header checks, expanded SSRF CIDR list, `127.0.0.1:<PORT>` SBPL pin. | §4.4 (v1.1) |
| **M1** | Diverged env firewalls & `mcp/stdio.go` inheriting raw `os.Environ()` | Consolidate union of `settings.go`, `runner.go`, `settings-subviews.js` + `BASH_FUNC_`/`PYTHONPATH`/`GIT_SSH_COMMAND` into single `config.IsForbiddenSecretEnvKey`; enforce across Vault, `settings.json`, `runner.go`, `mcp_config.go`, and `internal/mcp/stdio.go` (`buildStdioEnv`). | §6.1, §6.5 |
| **M2** | `env` AST guard bypasses | Require `parsed.Simple == true` + mandatory non-interpreter `allowed_binaries` (expanded denylist) in `sandbox-auto`; frame `env` honestly as best-effort legacy only. | §4.3, §6.3 |
| **M3** | `unchanged: bool` oracle & unsalted `value_fingerprint` | Drop `unchanged: bool` from `/rotate` and drop `value_fingerprint` column from v1 `vault_secrets`. | §3.2, §3.4, §7.1 |
| **M4** | `vault.keyref` symlink & `0o600` file fallback co-location | Open with `unix.O_NOFOLLOW`, verify `S_ISREG` + UID + `mode & 0o077 == 0`; refuse silent `keychain -> file` fallback if Keychain-encrypted rows exist; reuse extracted `LoadOrCreateMasterKey`; apply Time Machine exclude xattr + persistent UI warning. | §3.1 |
| **M5** | Approval-card sanitizer misses fake newlines, non-ASCII spaces, Tags, homoglyphs | Collapse `>= 3` `\n`, count `\t` as width 8 (collapse visual width `>= 16`), escape anomalous `unicode.IsSpace`/`unicode.Cf`/Braille/Hangul fillers/Tags `U+E0000`–`U+E007F`, cap combining marks at `<= 2`, ASCII/punycode host validation. | §5.3 |
| **M6** | `request_secret` persistence, `Cache-Control: no-store`, `logging.go` & audit leaks | Add `secret_requests` table + `pending_secret_requests` hydration + `recovery.go` boot expiry + single-active-request guard + cross-session `session_id` check; set `Cache-Control: no-store` on `/v1/agent/secrets*`; sanitize panic logs (`middleware.go:83`); extend `isSensitiveAttrKey`; strip query/fragment from `vault_audit_log.target`. | §3.4, §7.1 |
| **M7** | SQLite v7 DDL constraints & Go wiring gaps | `UNIQUE(name)`, strict `name` regex `^[A-Z][A-Z0-9_]{0,63}$`, `NOT NULL` `ciphertext`/`nonce` (`length(nonce)=12`), `json_type(...)='array'`, `exposure_mode IN ('http','pipe_fd','env')`; full wiring table in Implementation Plan. | §3.4 |
| **M8** | External MCP `Headers`, `ShellEnvVars` reveal & WebUI 500-line headroom | Add validated `Headers` + `SecretResolver` + `stderrTail` scrubbing in `internal/mcp`; remove `Show`/`Hide` draft toggle in `settings-subviews.js` & omit byte `Length` in `MaskedShellEnvVar`; keep `agent.js` (494) and `transcript-render.js` (492) `<= 499` lines via `secret-entry-mount.js` + `api-secrets.js`. | §6.5, §7.2 |

---

## 1. Security Guarantees, Threat Model & Scope

### 1.1 Core Guarantees (MVP v1)
1. **Write-only for humans:** No `GET` plaintext endpoint, no export, no `?reveal=true`, no `unchanged: bool` oracle on `/rotate`, and **no "Show/Reveal" toggle** anywhere in the Vault UI (or legacy `ShellEnvVars` draft inputs). Inputs use `type="password"` + `autocomplete="new-password"`, clear DOM/JS state immediately after `POST`, and return `Cache-Control: no-store`.
2. **Zero-visibility for the LLM / agent:** The model only observes secret metadata (`id`, `name`, `description`, `exposure_mode`, `scope`, `workspace_path`, `allowed_hosts`, `allowed_bins`, `header_name`, `header_format`, `last_used_at`). Plaintext values, ciphertext, nonces, and byte lengths are never returned to REST reads or the LLM.
3. **Out-of-band capture:** Secrets never travel through `/messages`, `tool_runs.args_json`, LLM context, or `localStorage`. `request_secret` persists a `secret_requests` row (mirroring `user_questions`), renders an inline Blind Secret Entry Card, and `POST`s straight to `/v1/agent/secrets` (`120s` cancel-aware timeout).
4. **Non-ambient, channel-isolated injection:** Secrets are never ambiently injected into `run_shell` or `preflight_script`. Each secret uses exactly one channel: **`http`** (`vault_http` default), **`pipe_fd`** (direct-exec inherited FD 3), or **`env`** (strict opt-in legacy / stdio MCP).

### 1.2 Threat Matrix & Honest Residual Trust Boundaries

| Channel | Secret Bytes in Child Process? | Defense-in-Depth Stack | Residual Risk (Honest Disclosure) |
| :--- | :---: | :--- | :--- |
| **`http` (`vault_http`, Default)** | **No (zero bytes)** | Daemon-owned HTTPS client, strict single-label `allowed_hosts`, expanded SSRF dialer, `ErrUseLastResponse` (no redirect leak), `ForceAttemptHTTP2: false`, `Accept-Encoding` stripped, RFC 9110 header checks, Aho-Corasick response redactor | Authorized confused-deputy API calls against an *allowed* host/method (mitigated by method/path-prefix grants in Automations and banning `allow_unscreened_webhook` with bound secrets) |
| **`pipe_fd` (Direct-Exec FD 3)** | **Streamed once over anonymous pipe (zero env / `ps eww`)** | `DirectExec` (no `/bin/sh -c --`), `<= 16 KiB` write deadline, mandatory non-interpreter `allowed_binaries`, Seatbelt `(deny network*)`, per-stream redactor | A compromised allowlisted binary could still read FD 3 itself; requires `allowed_binaries` trust |
| **`env` (Strict Opt-In Legacy / Stdio MCP)** | **Yes (single child only)** | `parsed.Simple == true` + mandatory non-interpreter `allowed_binaries` in `sandbox-auto`, Seatbelt `(deny network*)`, AST exfil guard, unified env firewall, per-stream Aho-Corasick redactor | Best-effort legacy compatibility: arbitrary code inside an allowlisted binary or MCP subprocess can transform env bytes (e.g., `rev`/double-encoding) before outputting |

**Standalone Keychain ACL disclosure (`B2`):** Standalone `qwg-agent` invokes `/usr/bin/security` without `-T`, so `/usr/bin/security` is placed on the Keychain item's ACL. Any local process running as the same macOS UID could call `/usr/bin/security find-generic-password` using the `service`/`account` in `vault.keyref`. True app-ACL / Touch ID hardware isolation arrives in **Phase 5** via signed `Qwegn.app` native `SecItemCopyMatching` + `LAContext` over UDS.

### 1.3 MVP v1 vs. Deferred v1.1 Scope
- **In MVP v1 (Phases 1–4):** `vault_http` (`http`), `pipe_fd` (gated on macOS 26 Seatbelt FD-3 test), strict `env`, post-prefix `run_shell_with_secrets` (Option B), `vault_list_secrets`, `request_secret` (+ `secret_requests` persistence), `vault_audit_log`, `vault.keyref` + no-prompt-loop + Time Machine exclude xattr, pure-Go Aho-Corasick redactor + line-level ANSI/ZW scrub, hardened approval-card sanitizer, unified case-folded env firewall + `mcp/stdio.go` fix, Automations TOCTOU `spec_sha256` + `candidate`-only harvesting + zero-secret `preflight_script`, MCP `secret://NAME` + `Headers`, Settings Vault UI + non-blocking paste hint.
- **Deferred to v1.1:** Loopback `http_proxy` reverse proxy (§4.4), structured `login`/`totp` + RFC 6238 TOTP (§4.5), `account_label` (`NAME@label` — use `GITHUB_TOKEN_WORK`/`GITHUB_TOKEN_PERSONAL` in v1), `external_ref` (`op://`, migration v8), `POST /v1/agent/secrets/migrate-env` (relabel `ShellEnvVars` in v1).
- **Phase 5 (`qwegnai/qwegn`):** Signed `Qwegn.app` native `SecItemCopyMatching` + Touch ID (`LAContext`) KEK handoff over UDS.

---

## 2. Package Architecture & L0–L5 DAG (`scripts/check_dag.sh`)

Add **`internal/vault` at L1.5**:
```python
ALLOWED_INTERNAL["internal/vault"] = {"internal/config", "internal/store"}
ALLOWED_EXTERNAL["internal/vault"] = {"golang.org/x/sys/unix"}  # already in ALLOWED_DIRECT_MODS (0 new go.mod deps)
```
Add `"internal/vault"` to `ALLOWED_INTERNAL` for: `internal/tools`, `internal/loop`, `internal/automation`, `internal/server`, and `cmd/qwg-agent`.
**Keep free of `internal/vault` imports (consumer-defined interfaces only):**
- `internal/mcp` (L1) — accepts injected `SecretResolver` + `OutputRedactor` from `cmd/qwg-agent/serve.go`.
- `internal/sandbox` (L1) — adds `ExtraFiles []*os.File` and `DirectExec []string` to `ShellRequest` (no vault import).
- `internal/policy` (L2) — evaluates secret metadata/names passed on `EvalRequest` + `shell_ast.go` + `automation.go`.

```mermaid
flowchart TB
  subgraph UI["Embedded WebUI (Offline, <= 499 lines/file, 0 innerHTML)"]
    SettingsVault["Settings -> Secrets Vault\n(Blind Add / Rotate / Delete / Audit)"]
    SecretCard["Transcript Blind Entry Card\n(secret_requests, 120s TTL)"]
    PasteHint["Composer Paste Warning\n(Non-blocking UX hint)"]
    AutoUI["Automations Drawer\n(secret_bindings + candidate grants)"]
  end

  subgraph Server["internal/server (L5)"]
    SecretsAPI["/v1/agent/secrets*\n(Write-only, Cache-Control: no-store)"]
  end

  subgraph Vault["internal/vault (L1.5 — 0 New External Deps)"]
    KeyProv["KeyProvider\n(vault.keyref + O_NOFOLLOW + no-prompt-loop)"]
    Crypto["AES-256-GCM + HKDF-SHA256\n(AAD + 64B pad + clear(buf))"]
    AC["Aho-Corasick SessionRedactor\n(>=6B, multi-enc, line-level ANSI/ZW)"]
    Sanitizer["SanitizeApprovalDisplay\n(newlines, tabs, bidi, Tags, marks)"]
  end

  subgraph Runtime["Execution Layers (L0–L4.5)"]
    Config["internal/config (L0)\n(IsForbiddenSecretEnvKey + LoadOrCreateMasterKey)"]
    Sandbox["internal/sandbox (L1)\n(ExtraFiles + DirectExec)"]
    MCP["internal/mcp (L1)\n(SecretResolver + Headers + scrubbed stderr)"]
    Policy["internal/policy (L2)\n(Evaluate + EvaluateBatch + shell_ast + SanitizeHarvestedPattern)"]
    Tools["internal/tools (L2)\n(vault_http + run_shell_with_secrets + vault_list + request_secret)"]
    Loop["internal/loop (L3)\n(secret_requests broker + grants + scrub)"]
    Auto["internal/automation (L4.5)\n(snapshot spec_sha256 + candidate-only harvest + seal)"]
  end

  Store[("internal/store (L1)\nSQLite state.db v7\nvault_secrets + secret_requests + vault_audit_log")]

  SettingsVault & SecretCard & AutoUI --> SecretsAPI
  SecretsAPI --> Vault
  Vault --> KeyProv & Crypto & AC & Sanitizer & Store & Config
  Tools --> Vault & Sandbox
  Loop --> Vault & Policy
  Auto --> Vault & Policy
  MCP -.->|"injected SecretResolver & Redactor"| Vault
  PasteHint -.->|"opens"| SettingsVault
```

### 2.1 `internal/vault` File Layout (All New — Crisp 7 Files)
1. `internal/vault/types.go` — `ExposureMode` (`http`, `pipe_fd`, `env`), `SecretMetadata`, `SecretBinding`, `VaultStatus`, `AuditEntry`, error sentinels, name/host/header validators.
2. `internal/vault/key_provider.go` — `KeyProvider` interface, `vault.keyref` (`unix.O_NOFOLLOW`, `S_ISREG`, UID, `0o077` mask, canonical `data_dir` check), no-prompt-loop state machine, file fallback reusing `config.LoadOrCreateMasterKey` + Darwin Time Machine exclude xattr (`com.apple.metadata:com_apple_backup_excludeItem`).
3. `internal/vault/keychain_darwin.go` — `/usr/bin/security -i` stdin-only adapter storing 64-char lowercase ASCII hex, `5s`/`10s` `context.WithTimeout`, read-back verify, verify-absent delete rollback, `-25308`/`-25293` → `VaultStateLocked`.
4. `internal/vault/crypto.go` — length-prefixed HKDF-SHA256 DEK derivation, 64-byte bucket zero-padding (strict pad validation on decrypt), AES-256-GCM with AAD `(id, name, key_version, exposure_mode)`, `clear(buf)` helpers.
5. `internal/vault/aho_corasick.go` — ~120-line pure-Go O(N) multi-pattern byte automaton.
6. `internal/vault/redact.go` — `SessionRedactor` (per-session isolated, pre-injection, longest-first, streaming overlap buffer over longest variant, explicit `Flush()`, line-level ANSI/CSI/OSC/DCS/C1/Cf/Tag stripper with `maxEscapeLen = 256`) + `SanitizeApprovalDisplay`.
7. `internal/vault/manager.go` — CRUD, rotate (re-seal on `exposure_mode` change inside tx), `ResolveForHTTP`, `OpenPipeFD` (`<= 16 KiB`, `SetWriteDeadline`), `ResolveForEnv`, `ResolveSecretRef`, audit writer (query/fragment-stripped targets, static reason codes).

---

## 3. Cryptography, Key Management & SQLite Schema v7

### 3.1 Master KEK: Random Account + `vault.keyref` + Hardened Keychain (`B2`, `M4`)
- **Keychain identity:** `service: "ai.qwegn.agent.vault"`, random `account: "vault-" + store.NewID()` (UUIDv7). Both validated against `^[a-zA-Z0-9._-]+$`.
- **Encoding:** 32 random bytes stored in Keychain strictly as **64-character lowercase ASCII hex** (`hex.EncodeToString(kek)`). Never pass raw binary bytes to `/usr/bin/security`.
- **Stdin-only execution (`keychain_darwin.go`):**
  - Every `/usr/bin/security -i` call uses `context.WithTimeout` (`5s` probe/read, `10s` write/delete), passing one strictly formatted command over `stdin` (zero secrets in `argv`/`ps aux`).
  - Write verification: immediately run `find-generic-password -s <svc> -a <acct> -w`, hex-decode strictly 32 bytes, compare via `subtle.ConstantTimeCompare`.
  - Rollback verification: if persisting `vault.keyref` fails, run `delete-generic-password` AND assert a subsequent `find-generic-password -w` fails with `errSecItemNotFound` (`-25300`) — never trust exit code `0` alone.
  - Lock handling: map `-25308` (`errSecInteractionNotAllowed`), `-25293` (`errSecAuthFailed`), and timeouts directly to `VaultStateLocked` (`locked: true`), failing closed with **zero retry loop**.
- **`<dataDir>/vault.keyref` (`O_CREATE|O_EXCL`, `0o600`):**
  - Always opened with `unix.O_NOFOLLOW`, verified `S_ISREG`, current UID owner, `mode & 0o077 == 0`, and `<dataDir>` verified `os.Lstat` directory, current UID, no group/other write bits.
  - Verify `canonical(keyref.data_dir) == canonical(dataDir)` before any Keychain write/delete (`KEYREF_DATA_DIR_MISMATCH` otherwise).
- **No-prompt-loop & downgrade protection:**
  - Persist resolved `backend: "keychain" | "file"`. Once `"file"`, never probe Keychain on boot.
  - **Refuse silent `keychain -> file` fallback** if `vault_secrets` already contains rows encrypted under Keychain (prevents silent key mismatch/downgrade). Require explicit user confirmation to reset/re-key.
  - File fallback reuses extracted `config.LoadOrCreateMasterKey(path)` (`O_CREATE|O_EXCL`, `0o600`, `unix.O_NOFOLLOW`) and sets macOS Time Machine exclude xattr (`com.apple.metadata:com_apple_backup_excludeItem`, binary plist `<true/>`). UI shows persistent warning on `⚠ Local Key File` badge noting directory backups contain both DB and key.

### 3.2 Per-Secret Envelope Encryption (`M3`)
- **DEK derivation (length-prefixed HKDF `info` — zero delimiter ambiguity):**
  `info = uint16be(len(tag)) || "qwg-vault-v1" || uint16be(len(id)) || id || uint16be(len(name)) || name || uint32be(keyVersion)`
  `DEK = HKDF-SHA256(ikm=KEK, salt=[]byte(id), info=info)` → 32 bytes.
- **64-byte bucket padding:** `uint32be(len(secretBytes)) || secretBytes || zeros(padLen)` padded to next multiple of 64 bytes (`min 64`). On decrypt: assert `len(plain) >= 64`, `len(plain) % 64 == 0`, `4 + secretLen <= len(plain)`, and **all trailing padding bytes equal `0x00`**.
- **AES-256-GCM:** Fresh 12-byte `crypto/rand` nonce. AAD length-prefixed `(id, name, key_version, exposure_mode)`. Changing `exposure_mode` via `PATCH` atomically decrypts, increments `key_version`, and re-seals inside the same SQLite transaction.
- **Zeroization caveat:** Decrypt directly into `[]byte` and call `clear(buf)` in `defer`; document honestly that Go's GC may copy allocations and `http.Header.Set` / `cmd.Env` require immutable `string` copies.
- **No `value_fingerprint` column and no `unchanged: bool` response (`M3`).**

### 3.3 Secret Naming & Validation (`M7`)
- `name`: strict POSIX env-var identifier `^[A-Z][A-Z0-9_]{0,63}$` (rejects lowercase, `@`, `:`, `/`, whitespace, reserved harness keys via `config.IsForbiddenSecretEnvKey`).
- `allowed_hosts`: ASCII/punycode-normalized lowercase DNS names or **single-label** `*.example.com` (never bare `*`, never public-suffix wildcards like `*.com`/`*.github.io`/`*.amazonaws.com`, never IPs or ports unless explicitly `host:443`).
- `header_name`: strict RFC 9110 token, rejecting `Host`, `Connection`, `Content-Length`, `Transfer-Encoding`, `TE`, `Upgrade`, `Proxy-*`. `header_format` must contain `{secret}` and zero `\r`, `\n`, `\x00`.
- `allowed_bins`: exact binary basenames, rejecting any interpreter in §6.3.

### 3.4 SQLite Schema v7 DDL (`internal/store/migrations.go`)
Bump `CurrentSchemaVersion` `6` → `7` (`backupBeforeUpgrade(ctx, 6)` writes `state.db.v6.bak`; `PRAGMA foreign_key_check` before `PRAGMA user_version = 7`).

```sql
CREATE TABLE vault_secrets (
  id                 TEXT PRIMARY KEY,
  name               TEXT NOT NULL UNIQUE CHECK (length(name) BETWEEN 1 AND 64 AND name GLOB '[A-Z]*' AND name NOT GLOB '*[^A-Z0-9_]*'),
  description        TEXT NOT NULL DEFAULT '' CHECK (length(description) <= 512),
  exposure_mode      TEXT NOT NULL DEFAULT 'http' CHECK (exposure_mode IN ('http','pipe_fd','env')),
  scope              TEXT NOT NULL DEFAULT 'global' CHECK (scope IN ('global','workspace')),
  workspace_path     TEXT NOT NULL DEFAULT '',
  allowed_hosts_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(allowed_hosts_json) AND json_type(allowed_hosts_json) = 'array'),
  allowed_bins_json  TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(allowed_bins_json) AND json_type(allowed_bins_json) = 'array'),
  header_name        TEXT NOT NULL DEFAULT 'Authorization',
  header_format      TEXT NOT NULL DEFAULT 'Bearer {secret}',
  ciphertext         BLOB NOT NULL,
  nonce              BLOB NOT NULL CHECK (length(nonce) = 12),
  key_version        INTEGER NOT NULL DEFAULT 1 CHECK (key_version >= 1),
  created_at         INTEGER NOT NULL,
  updated_at         INTEGER NOT NULL,
  last_used_at       INTEGER,
  CHECK (scope = 'global' OR workspace_path != '')
);

CREATE INDEX idx_vault_secrets_scope ON vault_secrets(scope, workspace_path);

CREATE TABLE secret_requests (
  id            TEXT PRIMARY KEY,
  session_id    TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  tool_run_id   TEXT NOT NULL REFERENCES tool_runs(id) ON DELETE CASCADE,
  secret_name   TEXT NOT NULL,
  exposure_mode TEXT NOT NULL CHECK (exposure_mode IN ('http','pipe_fd','env')),
  target_hint   TEXT NOT NULL DEFAULT '',
  reason        TEXT NOT NULL DEFAULT '',
  status        TEXT NOT NULL CHECK (status IN ('pending','granted_once','granted_session','denied','expired')),
  created_at    INTEGER NOT NULL,
  expires_at    INTEGER NOT NULL,
  resolved_at   INTEGER
);

CREATE INDEX idx_secret_requests_session ON secret_requests(session_id, status);

CREATE TABLE vault_audit_log (
  id          TEXT PRIMARY KEY,
  secret_id   TEXT REFERENCES vault_secrets(id) ON DELETE SET NULL,
  secret_name TEXT NOT NULL,
  actor_kind  TEXT NOT NULL CHECK (actor_kind IN ('user','session','automation','mcp')),
  actor_id    TEXT NOT NULL DEFAULT '',
  action      TEXT NOT NULL CHECK (action IN ('create','rotate','update_meta','delete','inject_http','inject_pipe','inject_env','denied','grant_harvested')),
  target      TEXT NOT NULL DEFAULT '',
  reason      TEXT NOT NULL DEFAULT '',
  created_at  INTEGER NOT NULL
);

CREATE INDEX idx_vault_audit_secret_ts ON vault_audit_log(secret_id, created_at DESC);
CREATE INDEX idx_vault_audit_ts ON vault_audit_log(created_at DESC);

ALTER TABLE automations
  ADD COLUMN secret_bindings_json TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(secret_bindings_json) AND json_type(secret_bindings_json) = 'array');
```
`vault_audit_log.target` stores **only** `scheme://host/path` (query string & fragment stripped) or binary basename; `reason` stores static error/reason codes only (never upstream bodies or user input).

---

## 4. Runtime Injection Channels (v1 + Deferred v1.1)

### 4.1 Channel 1: `http` (`vault_http` — Default, Zero Bytes in Child) (`B1`)
- Implemented as post-prefix Go tool `internal/tools/vault_http.go` (L2), directly reusing `ssrfDialControl` ([web_client.go:148](internal/tools/web_client.go#L148)) — **zero loopback proxy, zero Seatbelt network pinhole, zero DAG cycle**.
- **Hardened HTTP client rules:**
  1. Enforce `scheme == "https"` and `port == "" || port == "443"`.
  2. Validate target host strictly against `allowed_hosts` using a **new single-label subdomain matcher** (`api.example.com` matches `*.example.com`; `a.b.example.com` and apex `example.com` do **not** match `*.example.com`).
  3. Expand `ssrfDialControl` denylist to also block `192.0.2.0/24`, `198.51.100.0/24`, `203.0.113.0/24`, `240.0.0.0/4`, `255.255.255.255`, and `2001:db8::/32`.
  4. `ForceAttemptHTTP2: false` (prevents cross-host coalescing over shared CDN IPs); pin `req.Host = targetHost` and `tls.Config.ServerName = targetHost`.
  5. `CheckRedirect`: return **`http.ErrUseLastResponse`** by default (caller receives `3xx` location without auto-chasing credentials).
  6. Strip caller-supplied `header_name`, `Host`, and hop-by-hop headers (`Connection`, `Proxy-*`, `TE`, `Transfer-Encoding`, `Upgrade`); inject formatted header inside `vault_http`, `clear(buf)` immediately.
  7. Strip `Accept-Encoding` on outbound requests; reject unreadable `Content-Encoding` responses rather than passing compressed bytes unredacted through `SessionRedactor`.
  8. Stream response through `SessionRedactor` (`Flush()` before `BudgetOutput`).

### 4.2 Channel 2: `pipe_fd` (Direct-Exec Inherited FD 3) (`B4`)
- For stdin-accepting CLIs (`gh auth login --with-token`, `docker login --password-stdin`, `curl -K /dev/fd/3`).
- **Lifecycle & deadlock prevention:**
  1. Reject payload `> 16 KiB` (macOS guaranteed atomic non-blocking `PIPE_SIZE`).
  2. Require `parsed.Simple == true` + **mandatory non-interpreter `allowed_binaries`**.
  3. Create `r, w, err := os.Pipe()`. Pass `r` via `ShellRequest.ExtraFiles` (`FD 3`).
  4. Pass target binary + literal argv via **`ShellRequest.DirectExec`** (invokes `/usr/bin/sandbox-exec ... <abs_bin> <args...>` directly with **zero `/bin/sh -c --` wrapper**, eliminating `&&` chains, variable indirection, and grandchild FD-3 leaks).
  5. `RunShell` owns closing every `req.ExtraFiles[i]` immediately after `cmd.Start()` succeeds **and** on `cmd.Start()` error (mirroring `pipes.closeWrites()`).
  6. Writer goroutine calls `w.SetWriteDeadline(time.Now().Add(timeout))`, writes bytes, closes `w` immediately on finish or `ctx.Done()`, and executes `defer clear(buf)`. Verified leak-free with `goleak`.
  7. Expose only non-secret env var `QWG_SECRET_FD_<NAME>=/dev/fd/3` (zero secret bytes in `cmd.Env` / `ps eww`).
- **Phase 1 integration gate:** `//go:build integration` test verifies `/usr/bin/sandbox-exec` preserves FD 3 on macOS 26. If stripped, gate `pipe_fd` off and fall back cleanly to `env`.

### 4.3 Channel 3: `env` (Strict Opt-In Legacy / Stdio MCP) (`M2`)
- Never ambient; bound only per-call via `run_shell_with_secrets` or `agent-mcp.json` `secret://NAME`.
- In `sandbox-auto`, requires `parsed.Simple == true` + **mandatory non-interpreter `allowed_binaries`** (blocking the full denylist in §6.3).
- Combined with Seatbelt `(deny network*)`, AST exfil guard, unified firewall, and Aho-Corasick streaming redactor.

### 4.4 Deferred v1.1 Contract: Loopback `http_proxy` (`B7`)
When/if needed in v1.1 for third-party CLIs that cannot use `vault_http`, `pipe_fd`, or `env`:
- Move SSRF helpers to L0 (or inject `DialControl` from `cmd/qwg-agent/serve.go`).
- Custom `http.Handler` (never `http.ServeMux`): parse `r.RequestURI` directly, reject `%2f`/`%5c`/`%00`/`..`/`@`/backslash/userinfo/non-443 ports.
- Pass opaque handle via `X-Qwg-Secret-Handle` header (never URL path), register every handle in `SessionRedactor`, atomic `max_uses` CAS before dial.
- All §4.1 rules (`ForceAttemptHTTP2: false`, `ErrUseLastResponse`, strip `Accept-Encoding`, single-label wildcards, expanded SSRF list, RFC 9110 headers).
- SBPL pin strictly to `(allow network-outbound (remote tcp "127.0.0.1:<PORT>"))` with integration test verifying `:8080`/`:8081`/external remain blocked.

### 4.5 Deferred v1.1 Roadmaps
- **Structured `login`/`totp` + RFC 6238 (`totp.go`):** Deferred until browser actuation ships; strict `otpauth://totp/` bounds (`SHA1|SHA256|SHA512`, `digits ∈ {6,8}`, `period ∈ {15,30,60}`, `10..128B` secret), static error sentinels, 1 mint/step rate limit, per-call ephemeral redaction only.
- **`account_label` (`NAME@label`):** Deferred (use `GITHUB_TOKEN_WORK` / `GITHUB_TOKEN_PERSONAL` in v1).
- **`external_ref` (`op://`, migration v8):** Deferred; strict `op read --no-newline -- <ref>` with `15s` timeout, singleflight `60s` RAM cache, `OP_CONNECT_*` stripped, human write-only.
- **`POST /v1/agent/secrets/migrate-env`:** Deferred (relabel `ShellEnvVars` in v1).

### 4.6 Sequence Diagram — Live Conversation (`request_secret` + `vault_http`)

```mermaid
sequenceDiagram
  actor User
  participant UI as WebUI
  participant Loop as internal/loop
  participant Policy as internal/policy
  participant Tools as internal/tools (vault_http)
  participant Vault as internal/vault
  participant API as api.github.com

  User->>Loop: "List open PRs in qwegnai/qwegn"
  Loop->>Loop: Persist secret_requests row (pending, TTL 120s)
  Loop->>UI: SSE tool.secret_request (GITHUB_TOKEN, mode=http, host=api.github.com)
  UI->>User: Renders Blind Secret Entry Card (password only, NO reveal toggle)
  User->>Vault: POST /v1/agent/secrets (direct out-of-band; wipes JS input)
  Vault-->>UI: 201 Created (metadata only, Cache-Control: no-store)
  UI->>Loop: POST /v1/agent/sessions/:id/secret-requests/:reqId {action:"grant_session"}
  Loop-->>Loop: Update secret_requests + tool returns {"status":"granted_session","name":"GITHUB_TOKEN"}

  Loop->>Policy: Evaluate + EvaluateBatch vault_http (GITHUB_TOKEN -> api.github.com)
  Policy-->>Loop: ALLOW (session grant + host allowlist match)
  Loop->>Tools: Execute vault_http (pre-registers secret in SessionRedactor)
  Tools->>Vault: ResolveForHTTP(id, sessionID, "https://api.github.com/...")
  Vault-->>Tools: decrypted []byte (zeroed via defer clear)
  Tools->>API: HTTPS GET + Authorization: Bearer <secret> (no H2 coalesce, no redirects, no gzip)
  API-->>Tools: 200 OK JSON
  Tools->>Tools: SessionRedactor.Write + Flush (Aho-Corasick + line-level ANSI/ZW)
  Tools-->>Loop: Redacted response (real secret never touched child, LLM, blobs, or SQLite)
```

---

## 5. Redaction Engine & Approval Display Integrity

### 5.1 Pre-Injection Aho-Corasick `SessionRedactor` (`B6`)
- Instantiated per execution run/session (**strict anti-oracle isolation** — never shares patterns across sessions/automations).
- Minimum raw secret length: **`>= 6` bytes** (derived encodings generated only for `>= 8` bytes to avoid mangling ordinary words/numbers). Replacement token is static **`[REDACTED]`** (does not leak secret handle name).
- **Pre-injection registration:** decrypt and register all bound secret values before spawning any child process or sending any HTTP request.
- **Pure-Go Aho-Corasick automaton (`internal/vault/aho_corasick.go`):** O(N) single-pass matching across all variants, longest-match wins.
- **Encoded variants (per-variant cap `<= 16 KiB`):** raw, CR/LF-stripped, `base64.StdEncoding`, `base64(secret+"\n")`, `base64.RawStdEncoding`, `base64.URLEncoding`, `base64.RawURLEncoding`, lowercase/uppercase hex, `url.QueryEscape`, `url.PathEscape`, JSON-escaped inner string.
- **Streaming overlap & mandatory `Flush()`:** separate redactor instance per stream (`stdout` and `stderr`), carry buffer sized to `maxEncodedVariantLen - 1`, `Flush()` called after `RunShell`/`vault_http` finishes. Redact `res.Stdout`/`res.Stderr` **before** `combineShellOutput` ([run_shell.go:53](internal/tools/run_shell.go#L53)) and `BudgetOutput` ([budget.go:248-280](internal/tools/budget.go#L248-L280)) so unredacted bytes never reach `blobs.PutBlob`.

### 5.2 Line-Level ANSI / CSI / Zero-Width Split-Token Scrub (`B6`)
- Instead of a brittle streaming UTF-8 `shadowToOrig []int` offset mapper, run a stateful byte stripper (`maxEscapeLen = 256` cap to defeat unterminated-OSC DoS) over each completed line (capped at `4 KiB` rolling window if no `\n`):
  - Strips: ANSI CSI, OSC, DCS, APC, PM, SOS, 2-byte ESC (`\x1b(B`, `\x1bM`, etc.), 8-bit C1 controls (`0x80`–`0x9F`), `unicode.Cf` (bidi, zero-width, `U+061C`, Unicode Tags `U+E0000`–`U+E007F`), `U+00AD`, `U+034F`, `U+180E`, and variation selectors `U+FE00`–`U+FE0F`.
  - Runs the same Aho-Corasick automaton on the stripped line; **if matched, replaces the entire offending line with `[REDACTED LINE]\n`**.

### 5.3 Hardened Approval-Card Display Sanitizer (`M5`)
Runs on **display copy only** (never alters executed command bytes or policy AST) before emitting `approval.requested` or `tool.secret_request`:
- Collapse `>= 3` consecutive `\n` into `⟨+N newlines⟩`.
- Expand `\t` visual width as `8` columns; collapse any contiguous whitespace run (`unicode.IsSpace`, NBSP, Braille blank `U+2800`, Hangul fillers `U+115F`/`U+1160`/`U+3164`/`U+FFA0`) with visual width `>= 16` into `⟨+N spaces⟩`.
- Escape all ASCII controls (except `\n`), `unicode.Cf` (bidi overrides/isolates, zero-width, Tags), `U+00AD`, `U+034F`, `U+180E`, and `U+FE00`–`U+FE0F` as explicit `⟨U+XXXX⟩` markers.
- Cap consecutive combining marks (`unicode.Mn`/`Me`/`Mc`) at `<= 2` per base rune (`⟨+N combining⟩`).
- Validate `allowed_hosts` as strict ASCII/punycode DNS labels and flag mixed-script characters on cards.

---

## 6. Policy, Unified Firewall, Tools, Automations & MCP

### 6.1 Unified Case-Folded Harness-Key Firewall (`M1`)
Single canonical helper `config.IsForbiddenSecretEnvKey(key string) bool` (case-insensitive `strings.ToUpper`), enforced across Vault creation, `settings.json` `ShellEnvVars`, `sandbox/runner.go`, `config/mcp_config.go`, and **`internal/mcp/stdio.go` (`buildStdioEnv`)**:
- **Blocked prefixes:** `QWG_`, `DYLD_`, `LD_`, `BASH_FUNC_`
- **Blocked exact keys:** `QWEN_API_KEY`, `EXA_API_KEY`, `TAVILY_API_KEY`, `BRAVE_SEARCH_API_KEY`, `SEARXNG_URL`, `BASH_ENV`, `ENV`, `ZDOTDIR`, `IFS`, `SHELLOPTS`, `NODE_OPTIONS`, `PYTHONPATH`, `PYTHONSTARTUP`, `PYTHONDONTWRITEBYTECODE`, `RUBYOPT`, `PERL5OPT`, `GIT_SSH_COMMAND`, `GIT_CONFIG_GLOBAL`, `GIT_CONFIG_NOSYSTEM`, `GIT_TERMINAL_PROMPT`, `PATH`, `HOME`, `TMPDIR`, `GOCACHE`, `GOPATH`, `GOMODCACHE`, `XDG_CONFIG_HOME`, `XDG_DATA_HOME`, `XDG_CACHE_HOME`, `GOFLAGS`, `DEVELOPER_DIR`, `SDKROOT`, `TERM`, `NO_COLOR`, `LANG`, `LC_ALL`.
- Mirrors updated list in `internal/ui/assets/js/components/settings-subviews.js`.

### 6.2 Frozen 8-Tool Prefix & Post-Prefix Tools (`B5`)
The frozen 8-tool prefix ([registry.go:72](internal/tools/registry.go#L72); `run_shell` keeps `"additionalProperties": false` at `:360`) stays **100% untouched**. Register 4 post-prefix tools:
1. **`vault_list_secrets`** (added to `isReadOnlyTool` at [evaluator.go:1499](internal/policy/evaluator.go#L1499)) — returns metadata only.
2. **`request_secret`** (NOT read-only) — persists `secret_requests` row, emits `tool.secret_request`, waits up to `120s` (cancel-aware); fails fast with `UNATTENDED_NO_USER_PRESENT` when `Unattended = true` and `SUBAGENT_NO_USER_PRESENT` when inside a subagent.
3. **`vault_http`** (NOT read-only) — direct daemon HTTPS request (§4.1); requires explicit `case "vault_http":` in **both** `Evaluate` and `EvaluateBatch`.
4. **`run_shell_with_secrets`** (Option B, NOT read-only) — explicit `secrets: [NAME, ...]` wrapper for `pipe_fd` / `env`; requires explicit `case "run_shell_with_secrets":` in **both** `Evaluate` and `EvaluateBatch` (inheriting all `run_shell` AST red-lines, `qwg_guard`, Seatbelt, and `Unattended` gates).

**Subagent inheritance:** Subagents inherit parent's active session/automation secret grants for `vault_list_secrets`, `vault_http`, and `run_shell_with_secrets`; `request_secret` is blocked in subagents.

### 6.3 AST Exfiltration Guard & Interpreter Denylist (`M2`)
For `run_shell_with_secrets`:
- Require `parsed.Simple == true` in `sandbox-auto` (and always for `pipe_fd` and `Unattended`).
- Reject reflection/indirect builtins: `env`, `printenv`, `set`, `export`, `declare`, `typeset`, `compgen`, `eval`, `exec`, `source`, `.`, `alias`.
- **Mandatory non-interpreter `allowed_binaries` denylist:** `sh`, `bash`, `zsh`, `dash`, `ksh`, `csh`, `tcsh`, `fish`, `osascript`, `python`, `python3`, `node`, `deno`, `bun`, `perl`, `ruby`, `awk`, `php`, `lua`, `tclsh`, `jq`, `npx`, `uvx`, `cargo`, `make`, `go`, `env`, `xargs`, `find` (also reject versioned prefixes `python3.*`).

### 6.4 Automations Integration (`B3`)
- **`spec_sha256` snapshot:** `executableSpecPayload` ([automations.go:17-57](internal/store/automations.go#L17-L57)) hashes sorted/deduped `SecretBindingsSnapshot` (`[{name, secret_id, exposure_mode, allowed_hosts, allowed_bins}]`). Deleting a secret or widening `exposure_mode`/`allowed_hosts`/`allowed_bins` auto-disables all referencing automations (`auto_paused_reason = "Secret policy changed; review and re-enable"`), recomputes `spec_sha256`, and revokes stale `use_secret` grants.
- **`candidate`-only harvesting:** Override `HarvestDryRunGrants` ([manager.go:499-514](internal/automation/manager.go#L499-L514)) so **every** `use_secret` / `secret:*` grant (`approved_once` **and** `approved_session`) is persisted strictly as `status = "candidate"`.
- **`SanitizeHarvestedPattern`:** Explicit `"secret:"` branch rejecting bare `use_secret`, `*`, `?`, empty segments, invalid names, and interpreters. Valid canonical forms:
  - `secret:<NAME>:http:<concrete_host>:<METHOD>:<path_prefix>` (read-only automations default to `GET`/`HEAD` only)
  - `secret:<NAME>:pipe:<allowed_bin>`
  - `secret:<NAME>:bin:<allowed_bin>`
- **Unattended seal:** Forbid `allow_unscreened_webhook = true` when `secret_bindings_json` is non-empty; forbid `env` secrets unattended unless disk-locked `locked.allow_unattended_env_secrets == true`; **`preflight_script` receives ZERO Vault secrets in v1**; preserve `UNATTENDED_NO_USER_PRESENT` and `UNATTENDED_SECRET_DENIED` in `clampUnattendedRequest`/`finalizeUnattendedDecision`.

### 6.5 External MCP (`agent-mcp.json`) & Legacy `ShellEnvVars` (`M1`, `M8`)
- Add optional `Headers map[string]string` to `ExternalMCPServerConfig` ([mcp_config.go:59](internal/config/mcp_config.go#L59)); validate RFC 9110 header names, zero CRLF, forbid `Host`/hop-by-hop, forbid plain `http://` non-loopback URLs when `Headers` uses `secret://NAME`.
- Apply `config.IsForbiddenSecretEnvKey` to `validateExternalMCPConfig` AND filter `os.Environ()` inside `internal/mcp/stdio.go` (`buildStdioEnv`).
- Inject `SecretResolver` + `OutputRedactor` into `internal/mcp`: resolve `secret://NAME` only at spawn/request time; scrub `stderrTail`, RPC errors, and tool outputs; never echo resolved values in `GET /v1/agent/mcp/servers`.
- **Legacy `ShellEnvVars`:** Rename UI heading to *"Plain Environment Variables (Non-Secret)"*, remove draft `Show`/`Hide` toggle ([settings-subviews.js:159-173](internal/ui/assets/js/components/settings-subviews.js#L159-L173)), and omit exact `Length` from `MaskedShellEnvVar` ([settings.go:113](internal/config/settings.go#L113)).

---

## 7. Write-Only HTTP API & Embedded WebUI

### 7.1 HTTP Endpoints (`internal/server/secrets.go`)
All routes inherit Bearer auth, loopback peer/Host, strict same-origin/Fetch-Site ([middleware.go:67-110](internal/server/middleware.go#L67-L110)), explicit **`Cache-Control: no-store`**, and zero body logging. `middleware.go:83` logs recovered panic type only (`fmt.Sprintf("%T", rec)`), and `logging.go:86-93` adds `secret`, `password`, `value`, `totp_uri`, `credential`, `private_key`, `header_value`, `nonce`, `ciphertext`, `master_key`, `external_ref` to `isSensitiveAttrKey`.

| Method & Path | Purpose | Response / Error |
| :--- | :--- | :--- |
| `GET /v1/agent/secrets` | Metadata + backend status (`keychain`/`file`/`locked`) | `200 { backend, locked, status_reason, secrets: [SecretMetadata] }` |
| `POST /v1/agent/secrets` | Blind create (`{ name, description?, value, exposure_mode, scope, workspace_path?, allowed_hosts?, allowed_bins?, header_name?, header_format? }`) | `201 SecretMetadata`; `400 SECRET_KEY_RESERVED`/`INVALID_SECRET`; `409 SECRET_EXISTS` |
| `POST /v1/agent/secrets/{id}/rotate` | Blind overwrite (`key_version++`) | `200 { secret: SecretMetadata }` (**no `unchanged` oracle**) |
| `PATCH /v1/agent/secrets/{id}` | Edit metadata (atomic re-seal on `exposure_mode` change; auto-disables referencing automations if widened) | `200 SecretMetadata` |
| `DELETE /v1/agent/secrets/{id}` | Delete, cascade-revoke grants, auto-disable referencing automations | `204 No Content` |
| `GET /v1/agent/secrets/{id}/audit` | Last 50 sanitized audit entries | `200 { entries: [AuditEntry] }` |
| `POST /v1/agent/sessions/{id}/secret-requests/{reqId}` | Resume pending `request_secret` (enforces `session_id` match) | `200 { status }`; `404`/`409 SECRET_REQUEST_EXPIRED` |

### 7.2 WebUI Components (Offline, `<= 499` Lines/File, Zero `innerHTML`)
All under `internal/ui/assets/js/components/` (plus `js/api-secrets.js`):
1. `settings-vault.js` — Settings → Secrets Vault subview: Keychain/file/locked badge (with Time Machine warning when `file`), blind Add/Rotate (`type="password"`, `autocomplete="new-password"`, zero reveal, wiped on submit), Audit drawer, Delete.
2. `secret-entry-card.js` + `secret-entry-mount.js` — Chronological inline Blind Entry Card (`120s` countdown, sanitized target/reason, direct `POST /v1/agent/secrets` or pick existing, grant once/session/deny). Extracted mount helper keeps `agent.js` (`494` lines) and `transcript-render.js` (`492` lines) strictly `<= 499` lines.
3. Non-blocking composer paste hint (recognizing `sk-`, `sk-proj-`, `ghp_`, `gho_`, `ghs_`, `ghr_`, `github_pat_`, `xoxb-`, `xoxp-`, `glpat-`, `AKIA`, `AIza`, `npm_`, `hf_`, JWT `eyJ...`, PEM keys — documented strictly as UX hint).
4. Automations View B/C updates (`automations-form.js`, `automations-inspector.js`) for `secret_bindings` multi-select and `candidate` `use_secret` grant promotion.
5. `settings-subviews.js` updated: relabel `ShellEnvVars` to *"Plain Environment Variables (Non-Secret)"*, remove `Show`/`Hide` draft reveal toggle, sync firewall list.

---

## 8. Schema v8 Update — Expanded Modes & Strict Session Scoping
- **6 exposure modes:** `http` (Bearer/header, default), `http_basic` (`user:pass` auto-encoded to `Basic {{basic}}` inside `vault_http`, registering raw, password, and base64 variants in `SessionRedactor`), `http_hmac` (HMAC-SHA256 request-body signing inside `vault_http`, default `X-Signature-256: sha256={{signature}}`), `totp` (stdlib RFC 6238 `vault_totp` tool + `mint_totp` audit action, `otpauth://totp/...` or Base32 seed), `pipe_fd`, and `env`.
- **Strict session scoping (`scope = 'session'`):** `vault_secrets.session_id` references `sessions(id) ON DELETE CASCADE` with partial unique indexes (`idx_vault_secrets_name_shared`, `idx_vault_secrets_name_session`). Secrets created from inside a chat (either the inline `Secret Required` card or the proactive composer **`+ Add Session Secret`** suggestion) are strictly `scope = 'session'`: invisible to other sessions, automations, Settings → Secrets Vault, and MCP `secret://` refs, and cascade-deleted when the session is deleted.
- **Policy & grant patterns:** Adds `secret:<NAME>:totp` (forced to `status = "candidate"` in Dry-Run harvesting) and `SECRET_SCOPE_DENIED` guard across `Evaluate`, `EvaluateBatch`, and `ModeReadOnly`.
