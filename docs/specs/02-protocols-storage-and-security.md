# `qwegn-agent` Protocols, Storage & Security Specification

* **Spec ID:** `02-protocols-storage-and-security`
* **Status:** Draft v1.0 (aligned with `ADR-001`–`ADR-006`, `qwegine` `ADR-026` [drafted as `ADR-023`], and live `qwegine` server contracts)
* **Runtime Target:** Go `1.27` (`go1.27.5 darwin/arm64`, `CGO_ENABLED=0`), Apple Silicon macOS 26+
* **Cross-References:** `docs/specs/01-project-structure-and-packages.md` (Go packages/interfaces), `docs/specs/03-web-ui-and-reusable-components.md` (Embedded Web UI)

---

## 1. `/v1/agent/*` HTTP & SSE Wire Protocol

### 1.1 Wire Rules & Headers

* **Media types:** JSON endpoints return `Content-Type: application/json; charset=utf-8`. SSE returns `Content-Type: text/event-stream; charset=utf-8`, `Cache-Control: no-cache, no-transform`, `X-Accel-Buffering: no`.
* **Mutation content-type:** Every `POST` or `PATCH` with a non-empty body MUST send `Content-Type: application/json` (charset optional). Reject any other media type with `415 UNSUPPORTED_MEDIA_TYPE`. Body-optional routes (`POST .../stop`, `POST .../continue`, `POST .../compact`, `POST .../undo`) accept an empty body with no `Content-Type` header or `{}` with `application/json`.
* **Strict JSON decoding:** All `POST` and `PATCH` handlers wrap `r.Body` with `http.MaxBytesReader` (`1 MiB` for control routes; `32 MiB` for `POST .../turns` and `POST .../import`) and decode with `dec.DisallowUnknownFields()`. Unknown keys fail with `400 INVALID_REQUEST` (except known disk-locked settings keys on `PATCH /v1/agent/settings`, which fail with `403 SETTING_LOCKED`). **Legacy import exception:** `POST /v1/agent/sessions/import` enforces `DisallowUnknownFields()` on the outer envelope (`source`, `skip_existing`, `sessions`), but decodes each element of `sessions[]` (and nested `params`/`messages[]`) ignoring unknown legacy `qwg.webui.chats.v1` UI keys (`presetId`, `harnessEnabled`, `useMemoryPackHarness`, `isStreaming`, `isRaw`, `usage`, `elapsedMs`, `requestId`, `decisionRoute`, `error`, etc.).
* **Explicit `Content-Length` on non-SSE responses:** `qwg-agent` serializes non-SSE responses (`application/json`, `/ui/agent/*`, blob slices/downloads) with an explicit `Content-Length` header so `QWHttpServer+AgentProxy` never needs chunked decoding for control responses. SSE (`text/event-stream`) streams over HTTP/1.1 chunked framing, which `QWHttpServer+AgentProxy` decodes before forwarding (§2.2).
* **Correlation headers:** Accept and echo `X-Request-ID` (ASCII `[A-Za-z0-9._:-]`, max 48 chars; generate `req_<uuidv7>` if absent) and `X-Session-ID` on session routes.
* **Timestamps & IDs:** API timestamps use RFC 3339 UTC milliseconds (`2026-12-16T22:51:12.400Z`); SQLite stores Unix epoch milliseconds (`INTEGER`). All generated IDs (`sessions`, `messages`, `message_parts`, `tool_runs`, `approvals`, `session_allow_rules`, `compactions`) use RFC 9562 lowercase UUIDv7 (`[0-9a-f-]{36}`), which satisfies `QWEpisodicTranscriptStore.validateSessionId` (`^[A-Za-z0-9_-]{1,128}$`).
* **Zero CORS headers:** Every `/v1/agent/*` and `/ui/agent/*` response MUST omit all `Access-Control-Allow-*` headers and set `Vary: Origin, Sec-Fetch-Site` and `X-Content-Type-Options: nosniff`.

### 1.2 Canonical Error Envelope

Matches Qwegn's OpenAI-compatible `{"error": {...}}` envelope (`QWHttpServer+Routes.swift` `ServerErrorPayload` and `chat.js` error extractor) with stable string error codes:

```json
{
  "error": {
    "code": "UNDO_DRIFT_CONFLICT",
    "type": "conflict_error",
    "message": "Workspace file changed since edit; retry with force=true to overwrite.",
    "request_id": "req_019b2e8a-...",
    "details": {
      "rel_path": "internal/store/db.go",
      "expected_sha256": "a3f1...",
      "actual_sha256": "9c04..."
    }
  }
}
```

| HTTP | `error.type` | `error.code` | Trigger |
| :---: | :--- | :--- | :--- |
| `400` | `invalid_request_error` | `INVALID_REQUEST`, `INVALID_WORKSPACE`, `INVALID_MODE`, `IMPORT_INVALID` | Malformed JSON, unknown field, out-of-range knob, invalid ID |
| `401` | `authentication_error` | `UNAUTHORIZED` | Missing/invalid UDS `agent_token`, standalone token, or `QWServer` `apiKey` |
| `403` | `permission_error` | `REMOTE_FORBIDDEN` | Non-loopback TCP peer (UI enters `403-remote` state) |
| `403` | `permission_error` | `ORIGIN_FORBIDDEN` | Failed `Host`, exact-port `Origin`, or `Sec-Fetch-Site` gate |
| `403` | `permission_error` | `SETTING_LOCKED` | `PATCH /v1/agent/settings` includes a disk-locked key (except `allow_full_access`) or `auto` mode |
| `403` | `permission_error` | `WORKSPACE_DENIED` | Workspace violates safe-root denylist or `allowed_workspace_roots` |
| `404` | `not_found_error` | `SESSION_NOT_FOUND`, `TOOL_RUN_NOT_FOUND`, `APPROVAL_NOT_FOUND`, `BLOB_NOT_FOUND`, `ROUTE_NOT_FOUND` | Unknown resource |
| `409` | `conflict_error` | `SESSION_BUSY` | New turn, compaction, undo, or workspace change while `running`/`awaiting_approval` |
| `409` | `conflict_error` | `IDEMPOTENCY_CONFLICT` | Same `idempotency_key` reused within TTL with a different request payload |
| `409` | `conflict_error` | `SESSION_NOT_PAUSED` | `POST .../continue` when `status != "paused"` |
| `409` | `conflict_error` | `SESSION_ARCHIVED` | Turn, continue, or compaction against `status = "archived"` (unarchive first) |
| `409` | `conflict_error` | `APPROVAL_ALREADY_RESOLVED`, `APPROVAL_EXPIRED` | Approval clicked twice or past `expires_at` |
| `409` | `conflict_error` | `UNDO_DRIFT_CONFLICT`, `UNDO_UNSUPPORTED` | File hash mismatch (unless `force: true`), already undone, or non-`edit_file` run |
| `409` | `conflict_error` | `ACTIVE_RUN_CONFLICT` | `QWServer` `/v1/update/install` blocked while `active_runs > 0` |
| `413` | `invalid_request_error` | `PAYLOAD_TOO_LARGE` | Request body exceeds route cap (`1 MiB` / `32 MiB`) |
| `415` | `invalid_request_error` | `UNSUPPORTED_MEDIA_TYPE` | Mutation body sent without `Content-Type: application/json` |
| `429` | `rate_limit_error` | `SSE_QUOTA_EXCEEDED` | Active agent SSE streams reached `8`-stream sub-quota (`Retry-After: 2`) |
| `502` | `server_error` | `ENGINE_ERROR` | Upstream `qwg serve` returned non-2xx or broken stream |
| `503` | `unavailable_error` | `AGENT_STARTING`, `AGENT_DISABLED`, `AGENT_UNAVAILABLE`, `ENGINE_UNAVAILABLE` | Cold-boot wait (`Retry-After: 1`), `--no-agent`, missing binary, or engine down |

### 1.3 Complete Route Matrix

| Method | Path | Success | Purpose |
| :--- | :--- | :---: | :--- |
| `GET` | `/v1/agent/health` | `200` | Daemon readiness, active run count, engine/sidecar degraded status |
| `GET` | `/v1/agent/settings` | `200` | Return split `ergonomic` + disk-locked `locked` settings |
| `PATCH` | `/v1/agent/settings` | `200` | Partial update of `ergonomic` keys only (atomic write `0o600`) |
| `POST` | `/v1/agent/workspaces/validate` | `200` | Validate directory against denylist and check Engine Vault authorization |
| `GET` | `/v1/agent/sessions` | `200` | List sessions (`?include_archived=false&limit=50&cursor=&q=`) |
| `POST` | `/v1/agent/sessions` | `201` | Create session with canonical workspace and `cache_salt` |
| `POST` | `/v1/agent/sessions/import` | `200` | Idempotent 1-click import from browser `qwg.webui.chats.v1` |
| `GET` | `/v1/agent/sessions/:id` | `200` | Full reload snapshot (`session`, `messages`, `tool_runs`, `pending_approvals`, `compactions`, `live_turn`, `snapshot_seq`) |
| `PATCH` | `/v1/agent/sessions/:id` | `200` | Update `title`, `workspace_root`, `approval_mode`, `system_prompt`, `params`, or `archived` (`bool`) |
| `DELETE` | `/v1/agent/sessions/:id` | `200` | Stop active run, delete session rows, prune `scratch/<id>/`, schedule blob GC |
| `POST` | `/v1/agent/sessions/:id/turns` | `202` | Append user message (with optional media attachments) and start decoupled turn loop |
| `POST` | `/v1/agent/sessions/:id/continue` | `202` | Resume a `paused` session (25-step or 3-error rail) without adding a user turn |
| `POST` | `/v1/agent/sessions/:id/stop` | `200` | Explicit cancellation of active LLM stream, pending approval, and Seatbelt shell |
| `POST` | `/v1/agent/sessions/:id/compact` | `200` | Trigger manual atomic-group compaction while session is idle/paused |
| `GET` | `/v1/agent/sessions/:id/events` | `200` | Live SSE stream with `Last-Event-ID` / `?after=` replay from 1,024-event RAM ring |
| `POST` | `/v1/agent/approvals/:id` | `200` | Resolve pending approval (`approve_once`, `approve_session` with optional `scope` and `persist`, `deny`) |
| `POST` | `/v1/agent/tool-runs/:id/undo` | `200` | Hash-checked Undo for completed `edit_file` run (`{ "force": false }`) |
| `GET` | `/v1/agent/blobs/:sha256` | `200` | Fetch raw blob (`?offset=&limit=`) for full tool output viewer or media preview |
| `GET` | `/ui/agent/*` | `200` | Serve Go `embed.FS` Agent UI (`manifest.json`, `agent.js`, `agent.css`, sub-modules) |

### 1.4 Core JSON Request & Response DTOs

#### `GET /v1/agent/health`

```json
{
  "status": "ok",
  "version": "0.1.0",
  "pid": 12345,
  "uptime_ms": 42100,
  "transport": "uds",
  "active_runs": 1,
  "pending_approvals": 0,
  "engine": {
    "reachable": true,
    "model_loaded": true,
    "model_name": "Qwen3-32B-Q4",
    "context_budget": 32768
  },
  "sidecar": {
    "loaded": false,
    "degraded": true,
    "model_name": null,
    "reason": "Decision sidecar not loaded; sandbox-auto falls back to ask for shell commands."
  },
  "mcp": {
    "qwegine_ready": true,
    "curated_tools": [
      "qwg_vault_query",
      "qwg_vault_status",
      "qwg_vault_mount",
      "qwg_episodic_recover"
    ]
  },
  "schema_version": 15
}
```

#### `GET /v1/agent/settings` & `PATCH /v1/agent/settings`

`GET` response:

```json
{
  "version": 1,
  "ergonomic": {
    "default_approval_mode": "sandbox-auto",
    "max_steps_per_turn": 25,
    "max_consecutive_tool_errors": 3,
    "compaction_threshold_ratio": 0.75,
    "tool_timeout_seconds": 60,
    "scratch_ttl_days": 7,
    "default_system_prompt": "",
    "default_reasoning_effort": "inherit",
    "default_temperature": null
  },
  "locked": {
    "engine_url": "http://127.0.0.1:8080",
    "allow_auto_mode": false,
    "shell_env_allowlist": [],
    "tool_rules": {
      "deny": [],
      "ask": [],
      "allow": ["git status", "git diff*", "go test*"]
    },
    "allowed_workspace_roots": [],
    "sandbox_extra_read_paths": [],
    "approval_ttl_seconds": 300
  },
  "locked_keys": [
    "engine_url",
    "allow_auto_mode",
    "shell_env_allowlist",
    "tool_rules",
    "allowed_workspace_roots",
    "sandbox_extra_read_paths",
    "approval_ttl_seconds"
  ],
  "settings_path": "~/.qwg/agent/settings.json",
  "updated_at": "2026-12-16T22:50:00.000Z"
}
```

`PATCH /v1/agent/settings` accepts a flat JSON object containing **only** keys from `ergonomic` (partial merge; omitted keys stay unchanged). `default_temperature` is tri-state: omitted keeps current value, explicit `null` clears back to engine default, float `0.0..2.0` sets override. Sending `"default_approval_mode": "auto"` or any key in `locked_keys` fails with `403 SETTING_LOCKED`. **Exception:** `allow_full_access` (the `locked` key with a Web UI toggle) is accepted as a flat patch key and maps to `locked.allow_full_access`; the drawer requires an explicit confirmation modal and the server audit-logs every flip. `default_approval_mode=full-access` is accepted only when that key is unlocked on disk or by the same patch.

#### `POST /v1/agent/workspaces/validate`

Request: `{ "path": "~/Developer/my-repo" }`. Response `200`:

```json
{
  "canonical_path": "/Users/alice/Developer/my-repo",
  "exists": true,
  "is_dir": true,
  "agent_allowed": true,
  "vault_authorized": false,
  "deny_reason": null
}
```

`vault_authorized` checks canonical containment against `QWServer`'s live `GET /v1/settings` `allowedWorkspaceRoots` plus `~/.qwg/workspaces`. When `false`, the UI shows the 1-click "Authorize for Engine Vault" action, which updates `QWServer`'s existing loopback `POST /v1/settings` endpoint (zero new Swift endpoints).

#### Sessions CRUD (`GET/POST /v1/agent/sessions`, `GET/PATCH/DELETE /v1/agent/sessions/:id`)

* **`GET /v1/agent/sessions`** query params: `include_archived` (`bool`, default `false`), `only_archived` (`bool`, default `false`; when `true` returns archived sessions only and takes precedence over `include_archived`), `limit` (`1..200`, default `50`), `cursor` (opaque `<updated_at_ms>:<id>`), `q` (optional case-insensitive title substring), `project_id` (optional, presence-sensitive: absent = no project filter; empty value = project-less sessions only; otherwise exact project match). Response `200 OK`:
  ```json
  {
    "sessions": [ { "...SessionSummary (identical shape to session object below)..." } ],
    "next_cursor": "1734389472400:019b2e8a-1234-7abc-8def-0123456789ab"
  }
  ```
* **`POST /v1/agent/sessions`** request:
  ```json
  {
    "title": "Fix WAL lock",
    "workspace_root": "/Users/alice/Developer/my-repo",
    "approval_mode": "sandbox-auto",
    "system_prompt": "",
    "model_id": null,
    "params": { "temperature": null, "reasoning_effort": "inherit" }
  }
  ```
  `workspace_root` may be `""` or omitted (disables local file/shell tools until set). `approval_mode` defaults to `settings.ergonomic.default_approval_mode`; `"auto"` is rejected with `403 SETTING_LOCKED` unless `settings.locked.allow_auto_mode == true`. Response `201 Created`: full `SessionDetail` wrapper (`{ "session": SessionSummary, "messages": [], "tool_runs": [], "pending_approvals": [], "compactions": [], "live_turn": null, "snapshot_seq": 0, "ring_oldest_seq": 0 }`).
* **`PATCH /v1/agent/sessions/:id`** request (all fields optional; browsers cannot set raw `status` directly):
  ```json
  {
    "title": "New title",
    "workspace_root": "/Users/alice/Developer/other-repo",
    "approval_mode": "ask",
    "system_prompt": "",
    "params": { "temperature": 0.2, "reasoning_effort": "medium" },
    "archived": false
  }
  ```
  Rejects changing `workspace_root`, `system_prompt`, or `archived` while `status IN ('running','awaiting_approval')` with `409 SESSION_BUSY`. `archived: true` transitions `idle|paused|error -> archived`, stamps `archived_at`, and clears `pause_reason`; `archived: false` transitions `archived -> idle` and clears `archived_at`. Turns, continue, and compaction against an archived session fail with `409 SESSION_ARCHIVED`. Response `200 OK`: `{ "session": SessionSummary }`.
* **`DELETE /v1/agent/sessions/:id`** cancels any active turn first, deletes the session row (cascading child rows), removes `scratch/<id>/`, and triggers async blob GC. Response `200 OK`: `{ "deleted": true, "session_id": "019b2e8a-..." }`.
* **`GET /v1/agent/sessions/:id`** hydration response (MUST capture `snapshot_seq` from `EventHub` **before** reading SQLite + `live_turn`, so any concurrent event emitted mid-read has `seq > snapshot_seq` and replays idempotently without drops):
  ```json
  {
    "session": {
      "id": "019b2e8a-1234-7abc-8def-0123456789ab",
      "title": "Fix WAL lock",
      "workspace_root": "/Users/alice/Developer/my-repo",
      "vault_authorized": true,
      "approval_mode": "sandbox-auto",
      "status": "running",
      "pause_reason": null,
      "interrupted_on_restart": false,
      "system_prompt": "",
      "model_id": "Qwen3-32B-Q4",
      "params": { "temperature": null, "reasoning_effort": "inherit" },
      "cache_salt": "cs_9f8a7b6c5d4e3f2a1b0c9d8e7f6a5b4c",
      "qwg_session_id": "019b2e8a-1234-7abc-8def-0123456789ab",
      "parent_session_id": null,
      "fork_from_seq": null,
      "qwg_node_id": null,
      "tokens_input": 14200,
      "tokens_output": 820,
      "tokens_cache_read": 11900,
      "last_prompt_tokens": 14200,
      "context_budget": 32768,
      "compaction_threshold_ratio": 0.75,
      "step_count": 3,
      "max_steps": 25,
      "summary_files": 2,
      "created_at": "2026-12-16T22:50:00.000Z",
      "updated_at": "2026-12-16T22:51:12.400Z"
    },
    "messages": [
      {
        "id": "019b2e8a-...",
        "seq": 1,
        "role": "user",
        "compaction_state": "active",
        "parts": [
          { "id": "019b2e8a-...", "seq": 1, "kind": "text", "text_body": "Run go test", "payload": null, "blob_id": null }
        ],
        "usage": null,
        "created_at": "2026-12-16T22:50:01.000Z"
      }
    ],
    "tool_runs": [
      {
        "id": "019b2e8b-...",
        "tool_call_id": "call_0",
        "message_id": "019b2e8a-...",
        "source": "builtin",
        "server_name": "builtin",
        "tool_name": "edit_file",
        "args": { "path": "db.go", "target": "...", "replacement": "..." },
        "guard_verdict": "skipped",
        "guard_confidence": null,
        "guard_reason": null,
        "guard_red_line": false,
        "guard_degraded": false,
        "status": "succeeded",
        "exit_code": null,
        "error_code": null,
        "output_inline": "Applied edit to db.go (+3/-1 lines).",
        "output_blob_id": null,
        "output_bytes": 38,
        "edited_path": "db.go",
        "edit_action": "modify",
        "diff_unified": "--- a/db.go\n+++ b/db.go\n...",
        "before_blob_id": "e3b0...",
        "after_blob_id": "9f1c...",
        "undoable": true,
        "undone_at": null,
        "created_at": "2026-12-16T22:50:03.000Z",
        "started_at": "2026-12-16T22:50:03.005Z",
        "finished_at": "2026-12-16T22:50:03.012Z"
      }
    ],
    "pending_approvals": [
      {
        "id": "019b2e8c-...",
        "session_id": "019b2e8a-...",
        "tool_run_id": "019b2e8b-...",
        "tool_name": "run_shell",
        "args_preview": "git commit -m 'fix wal'",
        "decision": "pending",
        "can_approve_session": true,
        "approval_scopes": [
          { "level": "exact", "pattern": "git commit -m fix wal" },
          { "level": "subcommand", "pattern": "git commit" }
        ],
        "risk_summary": "Mutates git repository history",
        "guard_verdict": "confirm",
        "guard_confidence": 0.88,
        "guard_reason": "model verdict 'confirm' cleared rail",
        "guard_red_line": false,
        "guard_degraded": false,
        "created_at": "2026-12-16T22:51:11.000Z",
        "decided_at": null,
        "expires_at": "2026-12-16T22:56:11.000Z"
      }
    ],
    "compactions": [
      {
        "id": "019b2e8d-...",
        "covers_through_seq": 14,
        "summary_text": "...",
        "fallback_used": false,
        "archived_count": 10,
        "tokens_before": 25100,
        "tokens_after": 8400,
        "created_at": "2026-12-16T22:50:55.000Z"
      }
    ],
    "live_turn": {
      "turn_id": "019b2e8e-...",
      "step": 3,
      "reasoning": "Checking test output...",
      "content": "",
      "active_tool_run_ids": ["019b2e8b-..."],
      "started_at": "2026-12-16T22:51:10.000Z"
    },
    "snapshot_seq": 412,
    "ring_oldest_seq": 1
  }
  ```
* `live_turn` is `null` when `session.status` is not `running` or `awaiting_approval`. For `edit_file` runs, `edit_action == "create"` stores `before_blob_id = null` and `edit_action == "delete"` stores `after_blob_id = null` (distinct from a 0-byte file whose SHA-256 is `e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855`). `can_approve_session` on `ApprovalDTO` is `true` ONLY when `!guard_red_line` and the tool is `edit_file`, a curated MCP tool, an AST-simple `run_shell` command, or a strictly literal `CompoundSimple` (`&&`/`;`) chain with zero redirects/pipes/or-chains/expansions (piped, redirected, or unparseable shell commands set `can_approve_session: false`). When `can_approve_session` is true, `approval_scopes` lists the selectable session scopes: `exact` (canonical command text or `&&`-joined compound chain) and, when derivable, `subcommand` (e.g. `git commit` for `git commit -m 'fix wal'`, or `git push` for `git status && git push origin main` when exactly one unique non-read-only subcommand is present). `prior_approvals` reports the count of prior `approved_once` decisions for the same target in the session (omitted when 0).

#### `POST /v1/agent/sessions/import` (`qwg.webui.chats.v1`)

Request mirrors `chat.js` `localStorage["qwg.webui.chats.v1"]` (`chat.js:31-41`, `618`, `669`, `707`):

```json
{
  "source": "qwg.webui.chats.v1",
  "skip_existing": true,
  "sessions": [
    {
      "id": "chat-m1abc-xyz12",
      "title": "Metal 4 debug",
      "systemPrompt": "",
      "workspacePath": "/Users/alice/Developer/qwegine",
      "params": { "temperature": 0.2, "reasoningEffort": "medium" },
      "messages": [
        {
          "id": "msg-...",
          "role": "user",
          "content": "Inspect this crash",
          "reasoning": "",
          "toolCalls": [],
          "toolCallId": "",
          "toolName": "",
          "images": [{ "name": "err.png", "dataUrl": "data:image/png;base64,..." }],
          "videos": [],
          "createdAt": 1734389400000
        }
      ],
      "createdAt": 1734389400000,
      "updatedAt": 1734389500000
    }
  ]
}
```

Response `200`:

```json
{
  "imported": [{ "source_id": "chat-m1abc-xyz12", "session_id": "019b2e8f-...", "title": "Metal 4 debug", "message_count": 1 }],
  "skipped": [{ "source_id": "chat-old", "session_id": "019b2e00-...", "reason": "already_imported" }],
  "warnings": [{ "source_id": "chat-m1abc-xyz12", "message": "workspacePath denied; imported without workspace" }]
}
```

* Data URLs matching strict media allowlist (`image/png`, `image/jpeg`, `image/webp`, `image/gif`, `video/mp4`, `video/webm`, verified via decoded magic bytes, `<= 16 MiB` decoded each) decode into global `blobs` (`purpose = 'media'`) and `message_parts` (`kind = 'blob'`). Unsupported/oversized data URLs are skipped with a warning. Unknown legacy fields inside `sessions[]` (such as `presetId`, `harnessEnabled`, `useMemoryPackHarness`, `isStreaming`, `isRaw`, `usage`, `elapsedMs`, `requestId`, `decisionRoute`, `error`) are ignored cleanly. Clients batch large histories to `<= 24 MiB` per request (`32 MiB` hard server cap). Browser `localStorage` is never deleted automatically so offline plain-chat fallback stays intact.

#### `POST /v1/agent/sessions/:id/turns`, `.../continue`, `.../stop`, `.../compact`

* **`POST /v1/agent/sessions/:id/turns`** request:
  ```json
  {
    "content": "Fix the failing unit test and re-run go test.",
    "attachments": [
      { "mime": "image/png", "name": "trace.png", "data_base64": "..." }
    ],
    "idempotency_key": "opt-client-key"
  }
  ```
  Returns `202 Accepted`: `{ "session_id", "turn_id", "user_message": MessageDTO, "status": "running", "snapshot_seq": 413 }`. Rejects empty `content` + empty `attachments` with `400 INVALID_REQUEST`. Resets `pause_reason` and `interrupted_on_restart = 0`.
  * **Attachment limits:** Max `8` attachments per turn, `<= 16 MiB` decoded bytes each (within `32 MiB` route body cap). Allowed MIME types: `image/png`, `image/jpeg`, `image/webp`, `image/gif`, `video/mp4`, `video/webm`, verified against decoded magic bytes (`http.DetectContentType` + ISO-BMFF `ftyp` / WebM EBML header check; reject mismatch with `400 INVALID_REQUEST`).
  * **`idempotency_key` contract:** Optional ASCII string (`^[A-Za-z0-9._:-]{1,64}$`). Stored per-session in a bounded RAM LRU (max `64` entries, `5 min` TTL) mapping `(session_id, key) -> (payload_sha256, TurnAcceptedResponse)`. Identical replay within TTL returns the cached `202` response without spawning a second turn; mismatched payload hash returns `409 IDEMPOTENCY_CONFLICT`.
* **`POST /v1/agent/sessions/:id/continue`** request: `{}` or `{ "extra_steps": 25 }` (clamped to `1..settings.ergonomic.max_steps_per_turn`). Requires `status == "paused"` (else `409 SESSION_NOT_PAUSED`). Resets step and consecutive-error counters, sets `status = "running"`, returns `202 Accepted` `{ "session_id", "turn_id", "status": "running", "snapshot_seq" }`.
* **`POST /v1/agent/sessions/:id/stop`** request: empty or `{}`. Idempotent `200 OK`: `{ "session_id", "stopped": true|false, "status": "idle" }`. This route is the **only** user trigger that kills active shells (browser tab close / SSE disconnect never stops a turn).
* **`POST /v1/agent/sessions/:id/compact`** request: empty or `{ "keep_tail_count": 6 }`. Requires `status NOT IN ('running','awaiting_approval')`. Returns `200 OK`: `{ "compaction": CompactionDTO, "prompt_tokens_before", "prompt_tokens_after", "fallback_used", "archived_count", "noop" }`. `noop: true` means the compaction was skipped — either every message group fit inside the retained tail, or the minimum-savings guard found the replacement material no smaller than the folded content: no `compactions` row is persisted, `tokens_before == tokens_after`, and the UI must not badge messages as summarized or list the returned DTO as a compaction entry. Manual compaction runs detached from the request context, so a client disconnect mid-compaction never discards the commit (the result surfaces via SSE `compaction.completed` and hydration).

#### `POST /v1/agent/approvals/:id` & `POST /v1/agent/tool-runs/:id/undo` & `GET /v1/agent/blobs/:sha256`

* **`POST /v1/agent/approvals/:id`** request: `{ "decision": "approve_once" | "approve_session" | "deny", "scope"?: "exact" | "subcommand", "persist"?: "session" | "workspace" }`.
  * Maps imperative request to durable DB state: `approve_once -> approved_once`, `approve_session -> approved_session`, `deny -> denied`. Rejects `approve_session` with `400 INVALID_REQUEST` if `can_approve_session == false`. `scope` applies to `approve_session` only (omitted = `exact`): `subcommand` persists the generalized subcommand pattern (e.g. `git push` for `git push origin main`) with `scope_level = 'subcommand'`; unknown scopes and non-derivable subcommand scopes reject with `400 INVALID_REQUEST`.
  * **Atomic SQLite arbiter (zero race with expiry timer):** Both `POST /v1/agent/approvals/:id` and the expiry timer compete via one conditional SQL update inside `BEGIN IMMEDIATE`:
    `UPDATE approvals SET decision = ?, decided_at = ? WHERE id = ? AND decision = 'pending' AND expires_at >= ?` (human click) vs `... WHERE id = ? AND decision = 'pending' AND expires_at < ?` (expiry). Only the transaction with `rowsAffected == 1` wins. If `rowsAffected == 0`, re-read `approvals.decision`: return `409 APPROVAL_EXPIRED` if `'expired'` or past `expires_at`, else `409 APPROVAL_ALREADY_RESOLVED`. `ApprovalBroker` delivers outcomes over a buffered-1 channel (`make(chan ApprovalOutcome, 1)`) and calls `timer.Stop()` on resolution/cancel (zero deadlock, zero `goleak`).
  * `approve_session` inserts a session-scoped pattern into `session_allow_rules` (ONLY for AST-simple commands, `edit_file`, or curated MCP tool names; never for hard red-lines, never promoted to `settings.json`) with `scope_level` `'exact'` (default) or `'subcommand'` when the request selects the card's subcommand scope.
  * Response `200 OK`: `{ "approval": ApprovalDTO }`.
* **`POST /v1/agent/tool-runs/:id/undo`** request: empty or `{ "force": false }`.
  * Allowed only when `tool_name == "edit_file"`, `status == "succeeded"`, `undone_at == null`, and session is not busy (returns `409 SESSION_BUSY` if `running`/`awaiting_approval`). Non-`edit_file` runs (including `run_shell`) fail with `409 UNDO_UNSUPPORTED` (`"run_shell filesystem changes cannot be undone automatically."`).
  * Verifies current file SHA-256 inside `os.OpenRoot` against `after_blob_id` (or non-existence when `edit_action == "delete"` and `after_blob_id == null`). On drift with `force == false`, returns `409 UNDO_DRIFT_CONFLICT` with `details: { "rel_path", "expected_sha256", "actual_sha256" }` (`actual_sha256: null` if missing).
  * On success, removes file (`edit_action == "create"`, `before_blob_id == null`) or atomically restores `before_blob_id` (`modify`/`delete`), sets `tool_runs.undone_at`, emits `tool.undone` SSE event, and returns `200 OK`: `{ "tool_run_id", "rel_path", "edit_action", "restored_blob_id", "undone_at", "forced" }`.
* **`GET /v1/agent/blobs/:sha256`** (`sha256` matches `^[0-9a-f]{64}$`):
  * **Viewer slice mode (default):** `?offset=<uint64>&limit=<uint64>` (default `offset=0`, default `limit=262144` / `256 KiB`, max `limit=1048576` / `1 MiB`). Returns `200 OK` with raw slice bytes, explicit `Content-Length`, `X-Blob-Total-Bytes: <total_bytes>`, and `X-Blob-Has-More: true|false`.
  * **Full download mode (`?download=1`):** Ignores `offset`/`limit`, returns full blob up to `16 MiB` with `Content-Disposition: attachment; filename="<sanitized_name_or_sha256>"`, explicit `Content-Length`, `X-Blob-Total-Bytes: <total_bytes>`, `X-Blob-Has-More: false`.
  * Security headers (both modes): `X-Content-Type-Options: nosniff`, `Content-Security-Policy: default-src 'none'; sandbox`, `Cache-Control: private, max-age=31536000, immutable`.
  * Without `?download=1`, `Content-Disposition: inline` is allowed ONLY for `text/plain`, `image/png`, `image/jpeg`, `image/webp`, `image/gif`, `video/mp4`, `video/webm`; `attachment` for all other MIME types (never serve `text/html` or `image/svg+xml` inline).

### 1.5 SSE Wire Format, 1,024-Event Ring Buffer & Reload Replay

* **Endpoint:** `GET /v1/agent/sessions/:id/events` (clients use `fetch()` + `ReadableStream` with `Accept: text/event-stream`, `Last-Event-ID`, `X-Request-ID`, `X-Session-ID` so `429 SSE_QUOTA_EXCEEDED` + `Retry-After`, `401`, `403`, and `503` are directly inspectable).
* **Replay cursor precedence (absent vs explicit `0`):**
  1. If header `Last-Event-ID` is present and valid uint64 -> `hasCursor = true, afterSeq = val` (`Last-Event-ID` MUST win over `?after=` on reconnects).
  2. Else if query `?after=<uint64>` is present and valid uint64 -> `hasCursor = true, afterSeq = val` (explicit `?after=0` replays all buffered events `seq > 0`, or emits `sync.required` if `ringOldestSeq > 1`).
  3. Else (neither header nor query present) -> `hasCursor = false` (live tail only starting at `headSeq`, zero historical replay).
* **RAM ring buffer:** Each active session maintains a mutex-protected circular buffer of the last **`1,024`** events with a monotonically increasing `uint64` `seq` starting at `1` per daemon run. Events are NOT written to SQLite.
* **Reload sequence:**
  1. Browser fetches `GET /v1/agent/sessions/:id` -> server captures `snapshot_seq` **before** reading SQLite + `live_turn` so concurrent events are never dropped.
  2. Browser opens `GET /v1/agent/sessions/:id/events?after=<snapshot_seq>` (passing `Last-Event-ID: <lastSeenSeq>` on subsequent reconnects).
  3. When `hasCursor == true`, server replays all buffered events with `ev.seq > afterSeq`.
  4. If `hasCursor == true` and (`(ringOldestSeq > 1 && afterSeq < ringOldestSeq - 1)` OR `afterSeq > headSeq`) (ring overflow or daemon restart), server immediately emits `sync.required` (`reason: "ring_overflow" | "daemon_restarted"`); client re-fetches `GET /v1/agent/sessions/:id`.
* **Backpressure & disconnect isolation:** Each SSE subscriber gets a dedicated buffered channel (capacity `128`). On channel full, server closes that slow subscriber (never blocks the turn goroutine or holds locks across writes). Closing an SSE connection unsubscribes the client and **never** cancels the active turn or shell. Emit `: keepalive\n\n` every `15 s`.
* **Frame structure:** Every frame carries `id: <seq>\nevent: <type>\ndata: <json>\n\n`, and every JSON payload includes base fields `{ "seq": uint64, "session_id": string, "ts": rfc3339_ms }`.

| SSE `event:` Name | Additional JSON Data Fields |
| :--- | :--- |
| `session.status` | `status`, `pause_reason`, `step_count`, `max_steps`, `last_prompt_tokens`, `context_budget` |
| `turn.started` | `turn_id`, `user_message_seq`, `step` |
| `assistant.delta` | `turn_id`, `channel` (`"reasoning"\|"content"`), `delta` |
| `assistant.message` | `turn_id`, `message` (`MessageDTO`) |
| `tool.started` | `turn_id`, `tool_run` (`ToolRunDTO`) |
| `tool.output` | `turn_id`, `tool_run_id`, `stream` (`"stdout"\|"stderr"`), `chunk` (`<= 4 KiB`, throttled `<= 20 Hz`), `truncated` |
| `tool.completed` | `turn_id`, `tool_run` (`ToolRunDTO`) |
| `session.context` | `git_branch`, `git_worktree`, `workspace_root` — emitted when a `run_shell` `cwd` moves the session's active linked worktree (set/clear), so the WebUI context pill updates live |
| `tool.undone` | `tool_run_id`, `rel_path`, `edit_action`, `undone_at`, `forced` |
| `approval.requested` | `turn_id`, `approval` (`ApprovalDTO`) |
| `approval.resolved` | `approval_id`, `tool_run_id`, `decision` (`"approved_once"\|"approved_session"\|"denied"\|"expired"`), `resolved_at` |
| `compaction.started` | `prompt_tokens`, `context_budget`, `trigger` (`"auto_75pct"\|"manual"\|"context_overflow"`) |
| `compaction.completed` | `compaction` (`CompactionDTO`), `prompt_tokens_before`, `prompt_tokens_after`, `fallback_used`, `archived_count` |
| `turn.completed` | `turn_id`, `finish_reason` (`"stop"\|"max_steps"\|"repeated_tool_errors"\|"stopped"\|"error"`), `step_count`, `usage` |
| `turn.stopped` | `turn_id`, `reason` (`"user_stop"\|"timeout"\|"shutdown"`) |
| `warning` | `code` (`"SIDECAR_DEGRADED"\|"INJECTION_SCREENED"\|"EPISODIC_CAP_REACHED"\|"VAULT_UNAUTHORIZED"`), `message`, `details` |
| `error` | `turn_id`, `code`, `message`, `retryable` |
| `sync.required` | `reason` (`"ring_overflow"\|"daemon_restarted"`), `current_seq` |

---

## 2. Supervised IPC & Loopback Proxy Contract

### 2.1 Process Launch, `flock`, UDS & Stdin Handshake

* **Kill switch (`QWServer`):** `--no-agent` flag or `QWG_DISABLE_AGENT=1` disables `QWAgentSupervisor`. Requests to `/v1/agent/*` return `503 AGENT_DISABLED` so `/ui` renders `plain-chat-offline`.
* **Lazy single-flight spawn:** `QWAgentSupervisor` (Swift `actor`, `0 B` idle RAM at `qwg serve` boot) launches `qwg-agent` on the first authorized loopback request to `/v1/agent/*` or `/ui/agent/*`. Concurrent callers await one single-flight boot task (`5 s` readiness timeout; returns `503 AGENT_STARTING` + `Retry-After: 1` on timeout).
* **Binary resolution:** (1) Sibling `Qwegn.app/Contents/MacOS/qwg-agent` via `realpath(argv[0])`; (2) `QWG_AGENT_BIN` env override (verified user-owned regular executable, not group/world-writable, not in `/tmp`); (3) Sibling binary next to `qwg` CLI. Missing binary returns `503 AGENT_UNAVAILABLE`.
* **Supervised CLI invocation:**
  ```text
  qwg-agent serve --socket ~/.qwg/agent/agent.sock --parent-pid <QWServer_PID> --handshake-stdin --data-dir ~/.qwg/agent
  ```
* **Standalone CLI invocation (`--listen` mutually exclusive with `--socket`):**
  ```text
  qwg-agent serve --listen 127.0.0.1:8081 --data-dir ~/.qwg/agent --engine-url http://127.0.0.1:8080 [--workspace /path] [--auth-token-file /path]
  ```
  Standalone mode enforces loopback-only `--listen` (`127.0.0.1` or `[::1]`; refuses `0.0.0.0` unconditionally). Token resolution order: (1) `--auth-token-file PATH` (`0o600` verified); (2) `QWG_AGENT_TOKEN` env var; (3) auto-generated 256-bit `crypto/rand` token written atomically to `~/.qwg/agent/standalone.token` (`0o600`, never printed to stdout or logs). Reads optional `QWG_API_KEY` env var for upstream `QWServer` calls.
* **Single-daemon `flock`:** Before unlinking any socket or opening SQLite, `qwg-agent` calls `unix.Umask(0o077)` once at `cmd/qwg-agent` process startup (before spawning goroutines so tests stay race-free), creates `~/.qwg/agent/` (`0o700`), opens `~/.qwg/agent/agent.lock` (`0o600`), and acquires `unix.Flock(fd, LOCK_EX | LOCK_NB)`. On `EWOULDBLOCK`, exit with code `3` (`already running`) without touching `agent.sock` or `state.db`.
* **Safe UDS bind (`0o600`):** After holding `agent.lock`, check `os.Lstat(sockPath)`: unlink ONLY if `ModeSocket` (never follow symlinks or delete regular files). Call `net.Listen("unix", sockPath)` under `umask 0077` and enforce `os.Chmod(sockPath, 0o600)`.
* **Stdin-piped bootstrap handshake (`<= 4 KiB`, `5 s` read deadline):**
  `QWAgentSupervisor` keeps the child `stdin` pipe write-end open for the entire child lifetime and writes one newline-terminated JSON line immediately after spawn (zero tokens in argv, env, or disk files):
  ```json
  {"protocol_version":1,"agent_token":"<64-hex-256bit-csprng>","engine_url":"http://127.0.0.1:8080","engine_port":8080,"engine_api_key":""}
  ```
  * Go reads the handshake line byte-by-byte up to `\n` (`<= 4,096` bytes, `5 s` deadline) — never wrapping `os.Stdin` in a private `*bufio.Reader` that would over-read past `\n` ahead of `WatchParent` (or passes one shared reader to `WatchParent`). Validates `protocol_version == 1`, `len(agent_token) == 64` hex, `engine_url` loopback host (`127.0.0.1`, `localhost`, `[::1]`) matching `engine_port`, and copies secrets into memory before zeroing the read buffer.
  * Every UDS HTTP request MUST carry `Authorization: Bearer <agent_token>`, verified with `crypto/subtle.ConstantTimeCompare` (defense-in-depth over `0o600` UDS).
* **Dual parent-death watchdog (zero orphans on `SIGKILL`):**
  1. **Primary (`< 1 ms`):** `WatchParent` reads from `os.Stdin` after the handshake line. When `QWServer` exits or is `SIGKILL`ed, the kernel closes the pipe write-end and `Read` returns `io.EOF` -> cancels root context -> shuts down cleanly (`SIGTERM` active shell pgids -> `3 s` grace -> `SIGKILL` -> SQLite `WAL_CHECKPOINT(TRUNCATE)` -> remove `agent.sock` -> exit `0`). In unit tests (`goleak`), closing the mock control pipe or cancelling `ctx` exits `WatchParent` cleanly with zero leaked goroutines.
  2. **Secondary (`2 s` ticker):** Polls `unix.Kill(parentPID, 0) == unix.ESRCH` or `os.Getppid() != parentPID` -> triggers the same graceful shutdown.
* **Readiness probe & log piping:**
  * `QWAgentSupervisor` polls `GET /v1/agent/health` over UDS (`Authorization: Bearer <agent_token>`) every `25 ms` up to `5 s`.
  * `qwg-agent` writes redacted single-line `slog` logs to `stderr` (never logs `agent_token`, `engine_api_key`, `Authorization`, `X-API-Key`, or `data_base64`). `QWAgentSupervisor` reads `stderr` lines (`<= 8 KiB`/line) and calls `logger.log(.info, "[qwg-agent] \(line)")` directly (avoiding `QWServerLogger.logChildOutputLine`, which hardcodes `[qwg] ` on untimestamped lines and skips the persistent file sink on timestamped lines — direct `logger.log` persists once to the log file and broadcasts to `/ui` `Live Logs`).
* **Synchronous shutdown & update install guard:** Live `QwgReplAndServe.swift:767-773` calls `server.stop()` immediately before `Darwin.exit(0)`. Therefore `QWAgentSupervisor` MUST expose a synchronous lock-protected `stopSynchronously(timeoutSeconds: 3.0)` called directly from `QWHttpServer.stop()` (and before atomic `.app` swap on forced update) — closing the stdin pipe, sending `SIGTERM`, waiting up to `3 s`, then `SIGKILL`, never relying on a detached `Task`. Before `POST /v1/update/install` runs (when `force != true`), `QWHttpServer+Updates.swift` passes `agentActive` (probing `GET /v1/agent/health` over UDS, `1 s` timeout) into `QWServerUpdateService.installVerifiedPackage` and returns `409 ACTIVE_RUN_CONFLICT` if `active_runs > 0`.

### 2.2 Exact-Port `same-origin` Proxy Rules (`QWHttpServer+AgentProxy.swift`)

In `QWHttpServer.dispatchRoute`, compute `cleanPath` **before** line 416 (`OPTIONS`) and intercept `cleanPath == "/v1/agent" || cleanPath.hasPrefix("/v1/agent/") || cleanPath == "/ui/agent" || cleanPath.hasPrefix("/ui/agent/")` directly into `QWHttpServer+AgentProxy` **before** generic `OPTIONS` (L416), `apiKey` (L443), and `validateMutationRequest` (L463).

* **Dedicated zero-CORS Law-30 sender (`sendAgentRawData`):** Live `QWHttpServer.sendRawData` (`QWHttpServer+Routes.swift:244`) unconditionally appends `corsHeaderLines(for: connection)` on every response (`sendJsonResponse`, `sendSimpleResponse`, `401`, `403`, `415`). `QWHttpServer+AgentProxy` MUST NEVER call `sendRawData`, `sendJsonResponse`, or `sendSimpleResponse`; every agent response (including `204`, `401`, `403`, `415`, `429`, `503`) uses `sendAgentRawData` which omits all `Access-Control-Allow-*` headers, sets `Vary: Origin, Sec-Fetch-Site` and `X-Content-Type-Options: nosniff`, and closes per Law 30 (`.finalMessage`, `isComplete: true`, synchronous `cleanupConnectionState`).
* **Pre-gate `apiKey` check:** Inside `QWHttpServer+AgentProxy`, if `self.apiKey != nil`, verify `Authorization: Bearer` or `x-api-key` via `QWHttpSecurity.constantTimeEquals` first (returning `401 UNAUTHORIZED` via `sendAgentRawData` on mismatch).

All **5 gates** MUST then pass in order (any failure returns JSON `{"error":...}` via `sendAgentRawData` with **zero** `Access-Control-Allow-*` headers):

| Gate | Rule | Failure Response |
| :---: | :--- | :--- |
| **1. Loopback Peer IP** | TCP peer IP must be `127.0.0.0/8`, `::1`, or `::ffff:127.0.0.0/104`. | `403 REMOTE_FORBIDDEN` |
| **2. Exact Loopback `Host`** | `Host` header MUST be present and equal `<loopback>:<activePort>` where `<loopback> ∈ {"127.0.0.1","localhost","[::1]"}` and port equals the live `NWListener` port (omitted port allowed only if `activePort == 80`). | `403 ORIGIN_FORBIDDEN` |
| **3. Exact-Port `Origin`** | If `Origin` is present, it MUST exactly equal `http://<Host>` (scheme `http`, matching host and exact port, no userinfo/path/query/trailing `/`; rejects `null`, `localhost:3000`, `127.0.0.1:8081`). On `POST`/`PATCH`/`DELETE`, if `Sec-Fetch-Site` is present (browser), `Origin` MUST also be present. | `403 ORIGIN_FORBIDDEN` |
| **4. `Sec-Fetch-Site`** | If `Sec-Fetch-Site` is present: `GET`/`HEAD` MUST be in `{"same-origin","none"}`; `POST`/`PATCH`/`DELETE`/`OPTIONS` MUST be `"same-origin"`. Reject `"same-site"`, `"cross-site"`, or unknown. If absent and `Referer` is present, `Referer` origin MUST equal `http://<Host>`. | `403 ORIGIN_FORBIDDEN` |
| **5. Zero CORS + `OPTIONS`/`PATCH` + Media Type** | Emit **zero** `Access-Control-Allow-*` headers on every `/v1/agent/*` and `/ui/agent/*` response. On `OPTIONS /v1/agent/*`, after Gates 1–4, return `204 No Content` via `sendAgentRawData` with `Allow: GET, POST, PATCH, DELETE, OPTIONS` and zero CORS headers. Update non-agent `OPTIONS` (`QWHttpServer.swift:419`) to include `PATCH`. On `POST`/`PATCH`/`DELETE` with non-empty body or `Content-Type` present, require `application/json`. | `415 UNSUPPORTED_MEDIA_TYPE` |

* **8-Stream SSE Sub-Quota:** `QWHttpServer` caps total connections at `64` (`QWHttpServer.swift:56`). `QWHttpServer+AgentProxy` enforces a dedicated lock-protected/atomic counter `maxAgentSSEStreams = 8` on `GET /v1/agent/sessions/:id/events`. When `activeAgentSSEStreams >= 8`, reject immediately via `sendAgentRawData` with `429 SSE_QUOTA_EXCEEDED` and `Retry-After: 2`. Always decrement inside `registerCancellationHandler` teardown so closed browser tabs never leak slots and Go's own loopback callbacks to `:8080` can never starve.
* **Header forwarding & UDS transport limits:** Strip hop-by-hop headers (`Connection`, `Keep-Alive`, `Proxy-*`, `TE`, `Trailer`, `Transfer-Encoding`, `Upgrade`) and client `Authorization`/`X-API-Key`. Forward `Accept`, `Content-Type`, `Last-Event-ID`, `X-Request-ID`, `X-Session-ID`, and inject `Authorization: Bearer <agent_token>` over UDS with explicit `Content-Length` (never chunked). Enforce `2 s` UDS connect timeout, `30 s` non-SSE read timeout, `<= 32 MiB` non-SSE response cap, and `45 s` SSE idle read timeout (3x the `15 s` Go keepalive).
* **HTTP/1.1 chunked decoding for SSE pass-through:** Because Go `net/http` emits `Transfer-Encoding: chunked` when streaming `Content-Type: text/event-stream` over UDS, `QWHttpServer+AgentProxy` MUST parse HTTP/1.1 response headers and **decode chunked transfer framing** (`<hex-size>\r\n<payload>\r\n` until `0\r\n\r\n`) BEFORE writing raw decoded SSE bytes to `QWSSEWriter.sendRaw` (never leak hex chunk headers into browser streams). Closing the browser connection cancels the UDS stream only.

---

## 3. Repaired 8-Table Zero-CGO SQLite Storage Contract

### 3.1 Driver, Permissions & Transaction Hygiene

* **Driver:** `modernc.org/sqlite` (`CGO_ENABLED=0`), standard `database/sql` only (no ORM, no SQLite triggers/views/stored procedures).
* **File permissions:** Call `unix.Umask(0o077)` once at `cmd/qwg-agent` startup before spawning goroutines, creating `~/.qwg/agent/` (`0o700`), or opening `state.db` (`0o600`), protecting `state.db-wal` and `state.db-shm` at creation time. Enforce `os.Chmod(dbPath, 0o600)` in `store.Open`.
* **DSN (`_pragma=` applied on every opened connection, URI-escaped via `url.URL`):**
  Construct with `(&url.URL{Scheme: "file", Path: filepath.Join(dataDir, "state.db"), RawQuery: rawPragmas}).String()` so spaces, `?`, and `#` in `dataDir` are percent-encoded cleanly:
  ```text
  file:<url-escaped-data-dir>/state.db?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=temp_store(MEMORY)&_pragma=cache_size(-16384)
  ```
* **Pool settings:** Single-writer pool `db.SetMaxOpenConns(1)`, `db.SetMaxIdleConns(1)`, `db.SetConnMaxLifetime(0)`, `db.SetConnMaxIdleTime(0)` eliminates intra-process `SQLITE_BUSY`.
* **Query discipline:** Every query uses `*Context` variants (`QueryContext`, `ExecContext`, `BeginTx`), parameterized `?` placeholders, `defer rows.Close()`, `rows.Err()` check, and explicit `errors.Is(err, sql.ErrNoRows)` handling. Multi-statement writes use `BEGIN IMMEDIATE`. Never write per-token deltas to SQLite.

### 3.2 Schema Versioning & Downgrade Guard (`PRAGMA user_version`)

* `const CurrentSchemaVersion = 15`. Schema revisions after v1 add columns/tables or rebuild `CHECK` constraints in place (e.g. v6 `sessions.origin`, v9 `sessions.archived_at`, v10 `agent_runs.role` adding `'challenger'`, v15 `agent_runs` Execution Graphs rebuild); §3.3 shows the v1 baseline DDL only — see `internal/store/migrations.go`, `migrations_v10.go`, and `migrations_v15.go`.
* On `store.Open(ctx, dataDir)`:
  1. Read `PRAGMA user_version`.
  2. If `version > CurrentSchemaVersion`: **fail closed** with `ErrSchemaNewerThanBinary` (`"state.db schema version %d exceeds supported version %d"`). Do not modify the database.
  3. If `version > 0 && version < CurrentSchemaVersion`: run `PRAGMA wal_checkpoint(TRUNCATE)`, write atomic backup copy `state.db.v<version>.bak` (`0o600`, `fsync` file + parent dir), then execute sequential transactional migrations up to `CurrentSchemaVersion`.
  4. If `version == 0`: apply v1 DDL in one `BEGIN IMMEDIATE` transaction and run `PRAGMA user_version = 1`.

### 3.3 Final Repaired 8-Table DDL (`PRAGMA user_version = 1`)

```sql
CREATE TABLE sessions (
  id                     TEXT PRIMARY KEY,
  parent_session_id      TEXT REFERENCES sessions(id) ON DELETE SET NULL,
  fork_from_seq          INTEGER,
  title                  TEXT NOT NULL,
  workspace_path         TEXT NOT NULL DEFAULT '',
  approval_mode          TEXT NOT NULL CHECK (approval_mode IN ('read-only','ask','sandbox-auto','auto')),
  model_id               TEXT,
  system_prompt          TEXT NOT NULL DEFAULT '',
  params_json            TEXT NOT NULL DEFAULT '{}',
  cache_salt             TEXT NOT NULL,
  qwg_session_id         TEXT NOT NULL,
  qwg_node_id            TEXT,
  import_source_id       TEXT,
  enabled_mcps_json      TEXT NOT NULL DEFAULT '["qwegn"]',
  tokens_input           INTEGER NOT NULL DEFAULT 0 CHECK (tokens_input >= 0),
  tokens_output          INTEGER NOT NULL DEFAULT 0 CHECK (tokens_output >= 0),
  tokens_cache_read      INTEGER NOT NULL DEFAULT 0 CHECK (tokens_cache_read >= 0),
  last_prompt_tokens     INTEGER NOT NULL DEFAULT 0 CHECK (last_prompt_tokens >= 0),
  summary_files          INTEGER NOT NULL DEFAULT 0 CHECK (summary_files >= 0),
  status                 TEXT NOT NULL CHECK (status IN ('idle','running','awaiting_approval','paused','error','archived')),
  pause_reason           TEXT CHECK (pause_reason IS NULL OR pause_reason IN ('max_steps','repeated_tool_errors')),
  interrupted_on_restart INTEGER NOT NULL DEFAULT 0 CHECK (interrupted_on_restart IN (0, 1)),
  created_at             INTEGER NOT NULL,
  updated_at             INTEGER NOT NULL
);

CREATE TABLE blobs (
  sha256     TEXT PRIMARY KEY CHECK (length(sha256) = 64),
  purpose    TEXT NOT NULL CHECK (purpose IN ('media','edit_before','edit_after','tool_output')),
  mime       TEXT NOT NULL,
  bytes      INTEGER NOT NULL CHECK (bytes >= 0),
  name       TEXT,
  created_at INTEGER NOT NULL
);

CREATE TABLE messages (
  id               TEXT PRIMARY KEY,
  session_id       TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  seq              INTEGER NOT NULL CHECK (seq >= 1),
  role             TEXT NOT NULL CHECK (role IN ('system','user','assistant','tool')),
  qwg_node_id      TEXT,
  qwg_response_id  TEXT,
  compaction_state TEXT NOT NULL DEFAULT 'active' CHECK (compaction_state IN ('active','summarized','dropped')),
  usage_json       TEXT,
  created_at       INTEGER NOT NULL,
  UNIQUE(session_id, seq)
);

CREATE TABLE message_parts (
  id           TEXT PRIMARY KEY,
  message_id   TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
  seq          INTEGER NOT NULL CHECK (seq >= 1),
  kind         TEXT NOT NULL CHECK (kind IN ('text','reasoning','tool_call','tool_result','blob','error')),
  text_body    TEXT,
  payload_json TEXT,
  blob_id      TEXT REFERENCES blobs(sha256) ON DELETE SET NULL,
  UNIQUE(message_id, seq)
);

CREATE TABLE tool_runs (
  id               TEXT PRIMARY KEY,
  tool_call_id     TEXT NOT NULL,
  session_id       TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  message_id       TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
  source           TEXT NOT NULL CHECK (source IN ('builtin','mcp')),
  server_name      TEXT NOT NULL DEFAULT 'builtin',
  tool_name        TEXT NOT NULL,
  args_json        TEXT NOT NULL,
  guard_verdict    TEXT NOT NULL CHECK (guard_verdict IN ('allow','confirm','deny','skipped')),
  guard_confidence REAL,
  guard_reason     TEXT,
  guard_red_line   INTEGER NOT NULL DEFAULT 0 CHECK (guard_red_line IN (0, 1)),
  guard_degraded   INTEGER NOT NULL DEFAULT 0 CHECK (guard_degraded IN (0, 1)),
  status           TEXT NOT NULL CHECK (status IN ('pending_approval','running','succeeded','failed','denied','cancelled','timed_out')),
  exit_code        INTEGER,
  error_code       TEXT,
  output_inline    TEXT CHECK (output_inline IS NULL OR length(CAST(output_inline AS BLOB)) <= 65536),
  output_blob_id   TEXT REFERENCES blobs(sha256) ON DELETE SET NULL,
  output_bytes     INTEGER NOT NULL DEFAULT 0 CHECK (output_bytes >= 0),
  edited_path      TEXT,
  edit_action      TEXT CHECK (edit_action IS NULL OR edit_action IN ('create','modify','delete')),
  diff_unified     TEXT CHECK (diff_unified IS NULL OR length(CAST(diff_unified AS BLOB)) <= 65536),
  before_blob_id   TEXT REFERENCES blobs(sha256) ON DELETE SET NULL,
  after_blob_id    TEXT REFERENCES blobs(sha256) ON DELETE SET NULL,
  undone_at        INTEGER,
  created_at       INTEGER NOT NULL,
  started_at       INTEGER,
  finished_at      INTEGER
);

CREATE TABLE approvals (
  id           TEXT PRIMARY KEY,
  session_id   TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  tool_run_id  TEXT NOT NULL UNIQUE REFERENCES tool_runs(id) ON DELETE CASCADE,
  decision     TEXT NOT NULL CHECK (decision IN ('pending','approved_once','approved_session','denied','expired')),
  risk_summary TEXT NOT NULL,
  created_at   INTEGER NOT NULL,
  decided_at   INTEGER,
  expires_at   INTEGER NOT NULL
);

CREATE TABLE session_allow_rules (
  id         TEXT PRIMARY KEY,
  session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  tool_name  TEXT NOT NULL,
  pattern    TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  UNIQUE(session_id, tool_name, pattern)
);

CREATE TABLE compactions (
  id                 TEXT PRIMARY KEY,
  session_id         TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  covers_through_seq INTEGER NOT NULL CHECK (covers_through_seq >= 1),
  summary_text       TEXT NOT NULL,
  fallback_used      INTEGER NOT NULL DEFAULT 0 CHECK (fallback_used IN (0, 1)),
  archived_count     INTEGER NOT NULL DEFAULT 0 CHECK (archived_count >= 0),
  tokens_before      INTEGER NOT NULL DEFAULT 0 CHECK (tokens_before >= 0),
  tokens_after       INTEGER NOT NULL DEFAULT 0 CHECK (tokens_after >= 0),
  created_at         INTEGER NOT NULL
);

CREATE INDEX idx_sessions_updated        ON sessions(updated_at DESC, id DESC);
CREATE UNIQUE INDEX idx_sessions_import  ON sessions(import_source_id) WHERE import_source_id IS NOT NULL;
CREATE INDEX idx_messages_active         ON messages(session_id, compaction_state, seq);
CREATE INDEX idx_parts_message_seq       ON message_parts(message_id, seq);
CREATE INDEX idx_parts_blob              ON message_parts(blob_id) WHERE blob_id IS NOT NULL;
CREATE INDEX idx_tool_runs_session       ON tool_runs(session_id, created_at);
CREATE INDEX idx_tool_runs_call_id       ON tool_runs(session_id, tool_call_id);
CREATE INDEX idx_tool_runs_output_blob   ON tool_runs(output_blob_id) WHERE output_blob_id IS NOT NULL;
CREATE INDEX idx_tool_runs_before_blob   ON tool_runs(before_blob_id) WHERE before_blob_id IS NOT NULL;
CREATE INDEX idx_tool_runs_after_blob    ON tool_runs(after_blob_id) WHERE after_blob_id IS NOT NULL;
CREATE INDEX idx_approvals_pending       ON approvals(session_id, decision) WHERE decision = 'pending';
CREATE INDEX idx_compactions_session_seq ON compactions(session_id, covers_through_seq DESC);
```

### 3.4 Boot Crash Recovery SQL

Executed once on daemon startup inside a single `BEGIN IMMEDIATE` transaction (`?1` = current Unix ms). Preserves `'archived'`, `'paused'`, and `'error'` sessions intact:

```sql
UPDATE tool_runs
SET status = 'cancelled',
    error_code = COALESCE(error_code, 'DAEMON_RESTARTED'),
    finished_at = COALESCE(finished_at, ?1)
WHERE status IN ('running', 'pending_approval');

UPDATE approvals
SET decision = 'expired',
    decided_at = COALESCE(decided_at, ?1)
WHERE decision = 'pending';

UPDATE sessions
SET status = 'idle',
    interrupted_on_restart = 1,
    updated_at = ?1
WHERE status IN ('running', 'awaiting_approval');
```

### 3.5 Content-Addressed Blobs, Mark-and-Sweep GC & Scratch TTL

* **On-disk path & race-safe upsert:** `~/.qwg/agent/blobs/<sha256[0:2]>/<sha256>` (`0o600`, shard dir `0o700`). Write atomically via temp file + `fsync` + `rename` BEFORE upserting into `blobs` with `INSERT INTO blobs(sha256, purpose, mime, bytes, name, created_at) VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(sha256) DO UPDATE SET created_at = excluded.created_at` (refreshing `created_at` prevents a concurrent GC sweep from deleting a re-inserted previously unreferenced blob before `tool_runs`/`message_parts` commits its FK). Never delete a blob on session delete directly.
* **Mark-and-sweep GC SQL** (executed inside `BEGIN IMMEDIATE` at startup after crash recovery, after `DELETE /v1/agent/sessions/:id`, and hourly; `?1` = `now_ms - 60000` 60 s grace window to protect concurrent in-flight writes):
  ```sql
  DELETE FROM blobs
  WHERE created_at < ?1
    AND NOT EXISTS (SELECT 1 FROM message_parts WHERE blob_id = blobs.sha256)
    AND NOT EXISTS (SELECT 1 FROM tool_runs WHERE output_blob_id = blobs.sha256)
    AND NOT EXISTS (SELECT 1 FROM tool_runs WHERE before_blob_id = blobs.sha256)
    AND NOT EXISTS (SELECT 1 FROM tool_runs WHERE after_blob_id = blobs.sha256)
    AND NOT EXISTS (SELECT 1 FROM automation_steps WHERE output_blob_sha256 = blobs.sha256)
    AND NOT EXISTS (SELECT 1 FROM session_artifacts WHERE blob_id = blobs.sha256 OR prev_blob_id = blobs.sha256)
    AND NOT EXISTS (SELECT 1 FROM agent_runs WHERE output_blob_id = blobs.sha256)
    AND NOT EXISTS (SELECT 1 FROM agent_runs, json_each(agent_runs.attempts_json) WHERE json_extract(value, '$.output_blob_id') = blobs.sha256)
  RETURNING sha256;
  ```
  Delete returned `sha256` files via `os.OpenRoot(blobsDir)` (`root.Remove(sha[:2] + "/" + sha)`), ignoring `os.ErrNotExist`. Also sweep orphan files in `blobs/` older than `1 h` that have no row in `blobs`.
* **Scratch TTL cleanup:** Delete `~/.qwg/agent/scratch/<session_id>/` on session delete, and sweep idle scratch directories whose `sessions.updated_at` (or directory mtime if orphaned) is older than `settings.ergonomic.scratch_ttl_days` (default `7` days).

---

## 4. Exact Qwegn Engine & MCP Protocols

All Go -> `QWServer` loopback HTTP calls send `X-Qwegn-Client: qwg-agent`, `X-Request-ID`, `X-Session-ID`, `Content-Type: application/json` (for POST), zero `Origin` header, and `Authorization: Bearer <engine_api_key>` when `engine_api_key != ""`.

* **Mandatory `Content-Length` (no chunked request bodies):** Live `QWHttpIncrementalParser.swift:165-167` returns **`501 Not Implemented`** on ANY `Transfer-Encoding` request header. Both `internal/engine` and `internal/mcp` MUST marshal every JSON request body to `[]byte` and pass `bytes.NewReader(body)` (setting `req.ContentLength = int64(len(body))`) so Go `net/http` always sends `Content-Length` and never `Transfer-Encoding: chunked`.

### 4.1 Engine Discovery & Primary LLM Streaming

* **Engine info (`GET /v1/engine/info`):** Live Swift schema uses **camelCase** (`QWServerSchema+EngineInfo.swift`). Go reads `parameters.contextBudget` (authoritative compaction window; fallback `32768`), `parameters.modelName`, `parameters.isLoaded`, `capabilities`, and `mountedMemoryPack`.
* **Sidecar status (`GET /v1/decisions/status`):** Live Swift schema uses **snake_case** (`QWEngineLifecycleActor+Decisions.swift`): `loaded`, `status`, `model_name`, `backend_kind`, `mean_latency_ms`, `failure_detail`.
* **Chat completions (`POST /v1/chat/completions`):** Verified against `QWServerSchema.swift` and `QWHttpServer+ChatCompletions.swift`:
  ```json
  {
    "model": "Qwen3-32B-Q4",
    "messages": [ ... ],
    "tools": [ ...8 frozen tools in canonical byte order... ],
    "stream": true,
    "cache_prompt": true,
    "cache_salt": "cs_9f8a...",
    "session_id": "019b2e8a-...",
    "parallel_tool_calls": true
  }
  ```
  * **Optional generation params:** Include `temperature` and `max_tokens` only when non-nil; include `reasoning_effort` only when non-empty and **not** `"inherit"` (omitting `"inherit"` on the wire matches live `chat-presets.js:672`). Built-in system presets leave `Temperature` unset (`nil`) so `default_temperature: null` genuinely inherits the active model/engine calibrated default rather than overriding thinking models to low-entropy temperatures.
  * **Frozen 8-tool prefix (`0%` Radix KV drift):** Always send the exact same 8 tool definitions in fixed order: `read_file`, `search_files`, `edit_file`, `run_shell`, `qwg_vault_query`, `qwg_vault_status`, `qwg_vault_mount`, `qwg_episodic_recover`. Never swap `tools[]` mid-session; enforce `read-only` / workspace checks in Go policy.
  * **Scoped `AGENTS.md` instructions (`<agent_instructions>`):** Load only 4 paths in broadest -> most-specific precedence order: `~/.agents/AGENTS.md` (`global`), `<agentDataDir>/AGENTS.md` (defaulting to `~/.qwg/AGENTS.md`, `qwg-global`), `<workspace>/AGENTS.md` (`project`), and `<workspace>/.qwg/AGENTS.md` (`qwg-project`). Never load other-agent-specific files (`CLAUDE.md`, `.cursorrules`, `.cursor/rules/*`, `GEMINI.md`, `.github/copilot-instructions.md`) or walk subdirectories. Open workspace files strictly through `os.OpenRoot`, skip non-regular/empty/NUL-containing files, deduplicate by canonical realpath and SHA-256 content hash, cap each file at `16 KiB` and combined output at `24 KiB` (UTF-8-safe truncation, preserving project rules over global rules), and latch the formatted block per `(sessionID, workspacePath, compactionID)` so mid-session edits never invalidate Radix KV prefixes (`DropSession` or compaction reloads it).
  * **SSE parsing:** Consume `choices[0].delta.reasoning_content`, `choices[0].delta.content`, `choices[0].delta.tool_calls` (support both single-chunk full arguments emitted by `QWHttpServer+ChatCompletions.swift:214` and incremental fragments), final `usage.{prompt_tokens,completion_tokens,total_tokens,cached_tokens,reasoning_tokens}`, `finish_reason`, and `[DONE]`. Capture `x-request-id` and `x-qwegn-decision-route` headers.
  * **Streaming repetition-loop & length-truncation resilience:** Monitor streamed `reasoning_content` and `content` deltas for sustained exact periodic tails or paraphrastic clause/3-gram novelty collapse. When detected, cancel the in-flight engine request immediately without persisting the looping message, emit SSE `warning` (`code: "STEP_REPETITION_LOOP_ABORTED"`), and retry up to `2×` with an ephemeral anti-loop nudge and step-local sampling boost (`repetition_penalty >= 1.12`, `temperature >= 0.6` when overridden lower), pausing cleanly (`pause_reason: "repeated_tool_errors"`) if loops persist. When a step completes with `finish_reason` `"length"`/`"max_tokens"` and zero tool calls, emit `STEP_TRUNCATED_LENGTH` and continue via an ephemeral nudge (up to `2×`) instead of stopping silently as `idle`. Historically persisted degenerate `PartReasoning` blocks are deterministically sanitized to their clean leading prefix + `[Repetitive reasoning truncated]` on prompt replay and compaction preview so prior loops never re-infect future turns while preserving non-empty `reasoning_content` for Qwen3.8/Qwen4 `<think>` boundaries and 100% Radix KV stability on clean turns.
  * **Overflow recovery:** On HTTP `400` with `error.code == "context_length_exceeded"`, run immediate compaction (`trigger: "context_overflow"`) and retry once.

### 4.2 Stateless Qwegn MCP Client (`POST /mcp`, `405`-Safe)

Verified against `QWHttpServer.swift:696-703`, `QWHttpServer+MCP.swift`, and `QWMCPTools+CognitiveAndVault.swift`:

* **Transport rule:** `QWServer` returns `405 Method Not Allowed` (`Allow: POST, OPTIONS`) on `GET /mcp` and `DELETE /mcp`. The Go MCP client uses stateless `POST /mcp` JSON-RPC 2.0 exclusively — never opens `GET /mcp` SSE streams and never sends `DELETE /mcp` (treats any `405` on `GET`/`DELETE` as stateless-only).
* **Initialization sequence:**
  1. `POST /mcp`: `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"qwg-agent","version":"0.1.0"}}}` -> expects `200`.
  2. `POST /mcp`: `{"jsonrpc":"2.0","method":"notifications/initialized"}` (no `id`) -> expects `202 Accepted` with empty body.
  3. `POST /mcp`: `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}` -> filter returned catalog to the **4 curated tools only** (drop the other 11 Qwegn MCP tools so Go middleware owns guard/compaction/rerank/routing).
* **Curated tool rules & Go guardrails:**

| Curated MCP Tool | Policy Class | Go Argument Injection / Pinning |
| :--- | :--- | :--- |
| `qwg_vault_query` | Read-only (`allow` all modes) | Default `workspace_path = session.workspace_root`, `screen = true`, `format = "markdown"`, `max_tokens = 3000`. |
| `qwg_vault_status` | Read-only (`allow` all modes) | Default `workspace_path = session.workspace_root`. |
| `qwg_vault_mount` | Mutating (`deny` in `read-only`, `ask` in `ask`, `allow` only for active `workspace_root` in `sandbox-auto`/`auto`) | Default `workspace_path = session.workspace_root`. |
| `qwg_episodic_recover` | Read-only (`allow` all modes) | **Ignore LLM-supplied `session_id`:** fan out across all session-owned episodic shards (`<id>`, and `<id>_e2`..`<id>_eN` up to current `session.qwg_session_id` suffix) and merge top-K hits by `(score DESC, index DESC)` so rotation never hides earlier turns and the LLM cannot query other sessions' archives. |

* If `tools/call` returns `isError: true` with `code: 403` (`QWMemoryWorkspaceAccessError`), emit SSE `warning` (`code: "VAULT_UNAUTHORIZED"`) so UI renders the 1-click Vault authorization banner.

### 4.3 Pre-Exec Guard (`POST /v1/cognitive/guard`)

Verified against `QWHttpServer+Cognitive.swift:9-19,150-159` and `QWCognitiveRails.swift:6-42`:

* **Request (unambiguous expanded paths — no bare `"sudo"` substring that would false-positive `echo pseudo code` or `cat sudoku.go`):**
  ```json
  {
    "command": "git status",
    "acting_rail": 0.70,
    "extra_red_lines": [
      "/Users/<user>/.ssh", "~/.ssh",
      "/Users/<user>/.aws", "~/.aws",
      "/Users/<user>/.gnupg", "~/.gnupg",
      "/Users/<user>/.kube", "~/.kube",
      "/Users/<user>/.config/gcloud", "~/.config/gcloud",
      "/Users/<user>/.qwg", "~/.qwg",
      "library/keychains", "/usr/bin/sudo", "security find-"
    ]
  }
  ```
  *(Exact command-name blocking for `sudo`, `su`, `osascript`, `security`, and `open` — including wrappers like `env`/`command`/`nohup`/`nice`/`exec`/`time`/`xargs` — is enforced deterministically in Go's AST walk in §5.3 rather than substring matching in `extra_red_lines`.)*
* **Live wire response (`QWGuardResult`):**
  ```json
  {
    "decision": "confirm",
    "confidence": 0.0,
    "reason": "decision sidecar unavailable; fail-closed confirm",
    "red_line_triggered": false,
    "model_decision": null,
    "latency_ms": 0.12
  }
  ```
* **`fallback_used` nuance (verified in live Swift):** `QWGuardResult` does **not** emit a `fallback_used` JSON key on the wire. Go tolerates an optional future `fallback_used?: bool` AND detects degraded fallback deterministically:
  ```text
  guard_degraded = (fallback_used == true) || (!red_line_triggered && (model_decision == null || confidence == 0.0))
  ```
* On `guard_degraded == true` or HTTP timeout (`5 s` timeout): fail closed to `confirm` (unless local red-line matcher already returned `deny`), drop `sandbox-auto` to `ask`, and emit SSE `warning` (`code: "SIDECAR_DEGRADED"`).

### 4.4 Two-Tier Tool Output Caps (`<= 8 KiB` LLM Excerpt / `<= 64 KiB` SQLite)

| Tool / Tier | Storage Cap | LLM Prompt Excerpt Cap | Overflow Behavior |
| :--- | :--- | :--- | :--- |
| `read_file` | `<= 400` lines / `32 KiB` per call (`output_inline`) | `<= 8,192` bytes (`8 KiB`) | Binary NUL check in first `8 KiB` rejects binary dumps. If read exceeds `8 KiB`, return head+tail + next `offset_line`. Supports `blob_id` mode for session-owned spills. |
| `search_files` | `<= 100` matches / `32 KiB` (`output_inline`) | `<= 8,192` bytes (`8 KiB`) | Honors `.gitignore` + skips `.git/` and binary files. Truncated footer reports total match count. |
| `run_shell` & MCP | `<= 65,536` bytes inline; `> 64 KiB` spills full output (`<= 16 MiB` capture cap) to `blobs` (`purpose = 'tool_output'`) | `<= 8,192` bytes (`8 KiB`) | UTF-8-safe `4,096 B` head + `\n... [truncated N bytes / L lines; blob=<sha256>; use read_file(blob_id=...)] ...\n` + `<= 3,584 B` tail (strict total `<= 8,192` bytes). |

### 4.5 Atomic `(assistant + tool)` 75% Compaction & `16 MiB` Episodic Handling

Verified against `QWHttpServer+Cognitive.swift:36-62,172-196,250-254`, `QWCognitiveRails+Policies.swift:177-263`, and `QWEpisodicTranscriptStore.swift:55,112-115`:

1. **Trigger:** After each step, if `session.last_prompt_tokens >= floor(contextBudget * settings.ergonomic.compaction_threshold_ratio)` (default `0.75`), or on manual `POST .../compact`, or on `400 context_length_exceeded`.
2. **Atomic grouping:** Partition active messages (`compaction_state = 'active'`, `seq ASC`) into atomic groups so an assistant `tool_calls` message is **never** separated from its matching `role = 'tool'` results:
   * `[user]` | `[assistant without tool_calls]` | `[assistant with tool_calls, tool_1, ..., tool_k]`.
   * Pin `system` messages and the trailing `keep_tail_count` groups (default `6`, minimum `2`).
3. **Call `POST /v1/cognitive/compact`:** Send one `QWCompactionTurnInput` per atomic group (`index = group.firstMessageSeq`, `role = group.primaryRole`, `text = bounded group preview <= 4 KiB`, `pinned`), `keep_tail_count`, `drop_confidence_rail: 0.70`, `archive_session_id: session.qwg_session_id`. Group previews are **tool-output-compressed**: tool result bodies > 512 B are replaced with compact blob-pointer stubs (full outputs stay retrievable from the blob store), and total turn text is capped at 256 KiB with a 256 B per-turn floor once the budget is exhausted (oldest turns keep full preview budget). Assistant `tool_calls` parts render as compact `[tool_call: name(args…)]` stubs (arguments truncated to 160 B) so raw serialized payloads never enter the Decision Model transcript or the summarizer briefing. The agent→engine leg uses a dedicated 180 s timeout (Decision Model prefill scales with transcript size and can exceed the generic 30 s budget). On sidecar failure or degradation the agent logs it and emits SSE `warning` (`code: "SIDECAR_COMPACT_FAILED"`) before continuing with the deterministic fallback.
4. **`16 MiB` episodic `400` recovery:** If `QWServer` returns HTTP `400` matching `"episodic archive exceeds"`:
   * Rotate `session.qwg_session_id` (`<id>_e2` .. `<id>_e8`, persisting to `sessions.qwg_session_id`) and retry `POST /v1/cognitive/compact` once.
   * If still `400`, retry once with `archive_session_id: null` and emit SSE `warning` (`code: "EPISODIC_CAP_REACHED"`). Never abort compaction.
5. **Apply decisions or deterministic no-sidecar fallback:**
   * Response contains `decisions[]`, `fallback_used: bool`, `archived_count: int`, `latency_ms: float` (zero summary prose).
   * **Sidecar active (`fallback_used == false` and `>= 1` non-tail group is `summarize`/`drop`):** Expand each group's action to all member messages. Mark `drop` messages `'dropped'`; mark `summarize` messages `'summarized'` and run one primary-LLM call (`POST /v1/chat/completions`, `tools: nil`, `cache_prompt: false`, `max_tokens` scales with the transcript size (floor `1024`, ceiling `16384`) and the call is retried once with double the budget when the response hits the token ceiling (finish reason `length`/`max_tokens`), so a truncated briefing never replaces a complete one) to merge prior `compactions.summary_text` + newly summarized groups. Summarizer output containing raw tool-call markup (`<function=`, `<parameter=`, or `</function>`) is rejected and falls back to the deterministic extractive summary.
   * **Sidecar absent / fallback (`fallback_used == true` or all groups stayed `keep` above threshold):**
     * *Tier 1 (zero LLM call):* Replace `> 512 B` tool results in oldest non-tail groups with compact blob pointer stubs `[compacted tool_output: tool=... blob=... bytes=...]`. Stop if estimated prompt drops below `65%` of `contextBudget`.
     * *Tier 2 (prefix summary):* Mark oldest 50% of unpinned atomic groups (at least 1 group) `'summarized'` and summarize via primary LLM (falling back to a deterministic extractive summary of user prompts, edited paths, and exit codes if primary LLM fails).
6. **Minimum-savings guard:** If the replacement material (tier-1 stubs / new summary bytes beyond the prior `summary_text`) is not smaller than the folded content bytes (`summarized` + `dropped` message text), the compaction is skipped: no `compactions` row is persisted, messages stay `active`, and the caller receives a `noop` result so the token meter never increases.
7. **Non-destructive persistence:** Update `messages.compaction_state` and insert one `compactions` row in a single transaction. Never `DELETE` messages. Subsequent LLM prompts prepend the latest `compactions.summary_text` followed by `compaction_state = 'active'` messages. Manual `CompactNow` compaction runs detached from the HTTP request context (manager lifecycle context, cancelled on `Shutdown`), so an HTTP client disconnect mid-compaction (e.g. the qwegine proxy's 30 s read timeout) can never abort or silently discard the commit; the result still reaches the UI via the `compaction.completed` SSE event and session hydration.

### 4.6 Prompt-Injection Screening (`POST /v1/cognitive/rerank-screen`)

Verified against `QWHttpServer+Cognitive.swift:21-34,160-171` and `QWCognitiveRails+Policies.swift:45-174`:

* Go screens untrusted external/MCP passages (any non-pre-screened MCP output, `qwg_vault_query` if `screen: false`, and all v1.1 external MCP outputs) in `<= 12,000`-char chunks:
  ```json
  {
    "query": "<active user goal>",
    "passages": [{ "id": "chunk_0", "text": "<untrusted output>", "metadata": { "tool": "..." } }],
    "relevance_threshold": 0.0,
    "injection_threshold": 0.50,
    "top_k": 8
  }
  ```
* `relevance_threshold: 0.0` ensures code/log outputs are dropped **only** on prompt-injection detection (`local_injection_pattern` or `model_injection_gate`), never on lexical mismatch.
* Replace any dropped chunk with `[QUARANTINED: prompt injection filtered by qwg rerank-screen]` and emit SSE `warning` (`code: "INJECTION_SCREENED"`).

---

## 5. Concrete Security Contract

### 5.1 Workspace Denylist & Go 1.27 `os.OpenRoot`

* **Workspace validation (before creating/updating a session or opening a root):**
  * Canonicalize once via `filepath.EvalSymlinks` + `filepath.Clean` on the root directory.
  * Require existing directory owned by current UID (`st.Uid == uint32(os.Getuid())`), zero NUL bytes.
  * **Block exact broad roots:** `/`, `/Users`, `/Volumes`, real `$HOME`, `/tmp`, `/private/tmp`, `/var`, `/private/var`.
  * **Block `.app` bundles:** Any path containing a `*.app` component (case-insensitive).
  * **Block system prefixes (exact or descendants):** `/etc`, `/private/etc`, `/System`, `/Library`, `/Applications`, `/usr`, `/bin`, `/sbin`, `/dev`, `/private/var/root`.
  * **Block credential & agent-state trees under real `$HOME` (exact or descendants):** `~/.ssh`, `~/.aws`, `~/.gnupg`, `~/.kube`, `~/.config/gcloud`, `~/.qwg`, `~/Library/Keychains`, `~/Library/Cookies`, `~/Library/Application Support/Keychain`, `~/Library/Mail`, `~/Library/Messages`.
  * If `settings.locked.allowed_workspace_roots` is non-empty, require canonical containment inside at least one entry.
* **Kernel-enforced file tools (`os.OpenRoot`):**
  * `read_file`, `search_files`, `edit_file`, and Undo open `root, err := os.OpenRoot(session.WorkspacePath)` (`defer root.Close()`). Every operation uses `root.*` methods (`openat` + `O_NOFOLLOW` per component), eliminating symlink TOCTOU races.
  * `edit_file` walks **every** path component from workspace root down to the target with `root.Lstat` and rejects any symlink component (`ModeSymlink`) on parent directories or target BEFORE evaluating sensitive-file policy patterns (`.git/hooks/*`, `.git/config`, `.env`, `.env.*`, `.mcp.json`), preventing relative symlink directories (`dir -> .git/hooks`) from bypassing the `ask` gate. Writes go to a sibling temp file inside `root` (`O_WRONLY|O_CREATE|O_EXCL`), `Sync()` + `Close()`, and atomically replace via `root.Rename`. `edit_action == "create"` stores `before_blob_id = NULL`; `edit_action == "delete"` stores `after_blob_id = NULL`.
  * Reading spilled `tool_output` blobs via `read_file(blob_id=...)` verifies in SQLite that `blob_id` belongs to the active `session_id` before opening via a separate read-only `os.OpenRoot(blobsDir)`.

### 5.2 Inline `-p` macOS 26 Seatbelt Profile & Scrubbed Shell Environment

* **Execution invocation (`internal/sandbox`):**
  ```text
  /usr/bin/sandbox-exec -p <inline_sbpl> \
    -D WORKSPACE=<canonical_workspace> \
    -D SCRATCH_ENV=<canonical_scratch_env> \
    -D AGENT_DATA_DIR=<canonical_qwg_root> \
    -D REAL_HOME_SSH=<home>/.ssh \
    -D REAL_HOME_AWS=<home>/.aws \
    -D REAL_HOME_GNUPG=<home>/.gnupg \
    -D REAL_HOME_KUBE=<home>/.kube \
    -D REAL_HOME_GCLOUD=<home>/.config/gcloud \
    -D REAL_HOME_KEYCHAINS=<home>/Library/Keychains \
    -D REAL_HOME_COOKIES=<home>/Library/Cookies \
    -D REAL_HOME_APP_KEYCHAIN=<home>/Library/Application Support/Keychain \
    -D REAL_HOME_MAIL=<home>/Library/Mail \
    -D REAL_HOME_MESSAGES=<home>/Library/Messages \
    [-D EXTRA_READ_0=<validated_readonly_cache> ...] \
    /bin/sh -c -- <command>
  ```
  * **POSIX `/bin/sh` parity:** Executing `/bin/sh -c -- <command>` matches `mvdan.cc/sh/v3/syntax` `LangPOSIX` 1:1, eliminating zsh glob-qualifier RCE (`*(e:...)`), `=cmd` expansion, and `~/.zshenv`/`~/.zshrc` rc loading.
  * **Parameter validation:** Inline `-p` ensures the profile never lives in writable `scratch/`. Validate `SCRATCH_ENV == <canonical_qwg_root>/agent/scratch/<uuidv7>/env` (strict UUIDv7 segment, zero symlinks). Validate every `sandbox_extra_read_paths` entry against §5.1's credential/agent-data denylist (rejecting anything inside `~/.qwg` or sensitive `$HOME` trees). Pre-validate all `-D` values to reject NUL, CR, LF, `"`, and `)`.
  * **Process-group reaping:** `SysProcAttr{ Setpgid: true }`; on timeout (`settings.ergonomic.tool_timeout_seconds`, default `60 s`), `POST .../stop`, or shutdown: `unix.Kill(-pgid, unix.SIGTERM)` -> `3 s` -> `unix.Kill(-pgid, unix.SIGKILL)` -> `Wait()`.
* **Scrubbed environment (`cmd.Env` replaces host env completely):**
  * Fixed keys: `PATH=/opt/homebrew/bin:/opt/homebrew/sbin:/usr/local/bin:/Library/Developer/CommandLineTools/usr/bin:/Applications/Xcode.app/Contents/Developer/usr/bin:/usr/bin:/bin:/usr/sbin:/sbin` *(placing CommandLineTools/Xcode `usr/bin` ahead of `/usr/bin` invokes real `git`/`clang`/`swift` directly, avoiding macOS `xcrun` shim writes to `/var/folders/*/T/xcrun_db-*`)*, `DEVELOPER_DIR=/Library/Developer/CommandLineTools` (when present, else `/Applications/Xcode.app/Contents/Developer`), `SDKROOT=/Library/Developer/CommandLineTools/SDKs/MacOSX.sdk` (when present, so direct CLT `clang`/`swift` builds link `libSystem` cleanly inside Seatbelt), `HOME=<SCRATCH_ENV>`, `TMPDIR=<SCRATCH_ENV>/tmp`, `GOCACHE=<SCRATCH_ENV>/gocache`, `GOPATH=<SCRATCH_ENV>/gopath`, `GOMODCACHE=<SCRATCH_ENV>/gomodcache` (or configured read-only `~/go/pkg/mod` + `GOFLAGS=-mod=readonly`), `XDG_CACHE_HOME=<SCRATCH_ENV>/cache`, `XDG_CONFIG_HOME=<SCRATCH_ENV>/config`, `GIT_CONFIG_GLOBAL=/dev/null`, `GIT_CONFIG_NOSYSTEM=1`, `GIT_TERMINAL_PROMPT=0`, `PYTHONDONTWRITEBYTECODE=1`, `NO_COLOR=1`, `TERM=dumb`, `LC_ALL=en_US.UTF-8`, `LANG=en_US.UTF-8`.
  * Optional passthrough from `settings.locked.shell_env_allowlist` ONLY if key matches `^[A-Z0-9_]+$` and is NOT in the hard-blocked set (`QWG_API_KEY`, `QWG_AGENT_TOKEN`, `DYLD_*`, `LD_*`, `BASH_ENV`, `ENV`, `ZDOTDIR`, `IFS`).
* **Exact baseline SBPL profile (live-verified on macOS 26/27; last-match-wins: `AGENT_DATA_DIR` deny runs BEFORE `SCRATCH_ENV` carve-out, and terminal credential/network/exec denies run LAST):**

```scheme
(version 1)
(deny default)

;; Process lifecycle & minimal BSD/Mach services (no SecurityServer/Keychain or CoreServices IPC, no global POSIX shm)
(allow process-exec*)
(allow process-fork)
(allow signal (target same-sandbox))
(allow sysctl-read)
(allow mach-lookup
  (global-name "com.apple.system.logger")
  (global-name "com.apple.bsd.dirhelper"))
(allow file-ioctl (literal "/dev/null") (literal "/dev/tty") (literal "/dev/dtracehelper"))

;; Metadata traversal (stat parent dirs without reading real $HOME directory listings)
(allow file-read-metadata)

;; Read-only OS & Apple Silicon developer toolchains
(allow file-read*
  (literal "/")
  (subpath "/System")
  (subpath "/usr/lib")
  (subpath "/usr/share")
  (subpath "/usr/bin")
  (subpath "/usr/sbin")
  (subpath "/usr/libexec")
  (subpath "/usr/include")
  (subpath "/bin")
  (subpath "/sbin")
  (subpath "/opt/homebrew")
  (subpath "/usr/local")
  (subpath "/Library/Developer")
  (subpath "/Applications/Xcode.app")
  (subpath "/Library/Frameworks")
  (subpath "/Library/Preferences")
  (literal "/dev/null")
  (literal "/dev/zero")
  (literal "/dev/random")
  (literal "/dev/urandom")
  (literal "/dev/fd")
  (subpath "/dev/fd")
  (literal "/private/etc/localtime")
  (literal "/private/etc/passwd")
  (literal "/private/etc/group")
  (literal "/private/etc/protocols")
  (literal "/private/etc/services")
  (subpath "/private/etc/ssl")
  (subpath "/private/var/db/timezone")
  (subpath "/private/var/select"))

;; Optional disk-configured read-only caches (validated outside ~/.qwg & credential trees); emitted per EXTRA_READ_i
;; (allow file-read* (subpath (param "EXTRA_READ_0")))

;; Deny entire ~/.qwg data dir BEFORE carving out only validated SCRATCH_ENV (~/.qwg/agent/scratch/<uuidv7>/env)
(deny file-read* file-write*
  (subpath (param "AGENT_DATA_DIR")))

;; Read-write jail: active workspace + validated scratch/<session_id>/env/ only
(allow file-read* file-write*
  (subpath (param "WORKSPACE"))
  (subpath (param "SCRATCH_ENV")))
(allow file-write*
  (literal "/dev/null")
  (literal "/dev/zero"))

;; Terminal hard denies (last-match-wins: blocks network incl. localhost:8080, privileged tools, all 10 credential trees)
(deny network*)
(deny process-exec
  (literal "/usr/bin/sudo")
  (literal "/usr/bin/su")
  (literal "/usr/bin/osascript")
  (literal "/usr/bin/security")
  (literal "/usr/bin/open"))
(deny file-read* file-write*
  (subpath (param "REAL_HOME_SSH"))
  (subpath (param "REAL_HOME_AWS"))
  (subpath (param "REAL_HOME_GNUPG"))
  (subpath (param "REAL_HOME_KUBE"))
  (subpath (param "REAL_HOME_GCLOUD"))
  (subpath (param "REAL_HOME_KEYCHAINS"))
  (subpath (param "REAL_HOME_COOKIES"))
  (subpath (param "REAL_HOME_APP_KEYCHAIN"))
  (subpath (param "REAL_HOME_MAIL"))
  (subpath (param "REAL_HOME_MESSAGES")))
```

* Structured failure tagging: when a sandboxed shell exits non-zero and stderr/errno matches Seatbelt denial (`Operation not permitted` on blocked paths/sockets), tag `tool_runs.error_code = "SEATBELT_DENIED"`.

### 5.3 `mvdan.cc/sh/v3/syntax` AST Shell Policy & `Deny -> Ask -> Allow`

* **Precedence (all modes):** `Hard Red Lines / Explicit Deny` -> `Explicit Ask` -> `Mode & Allow Rules`.
* **AST parsing (`internal/policy`):**
  1. Parse `command` with `syntax.NewParser(syntax.Variant(syntax.LangPOSIX))` (matching `/bin/sh`; fallback `syntax.LangBash` only for deny-walk). If parsing fails, mark `astSimple = false` (never matches any `allow` glob; falls back to `ask` or `deny`).
  2. **Recursive `deny` / `ask` walk:** Inspect every `*syntax.CallExpr`, redirect target, and literal across the entire AST (including `&&`, `||`, `|`, `;`, subshells, `$(...)`). Unwrap wrapper commands (`env`, `command`, `nohup`, `nice`, `exec`, `time`, `xargs`, stripping flags and `KEY=VAL` assigns) to resolve the true invoked binary basename, and hard-deny exact commands `sudo`, `su`, `osascript`, `security`, and `open` (zero false positives on words like `pseudo` or `sudoku`). Also match destructive red-line patterns (`rm -rf /|~|*`, `mkfs`, `dd if=`, fork bomb, `chmod -R 777 /`, `curl|sh`, `wget|sh`, `> /dev/disk*`, `shutdown|reboot|halt`, `kill -9 1`, and any reference to `~/.ssh`, `~/.aws`, `~/.gnupg`, `~/.kube`, `~/.config/gcloud`, `~/.qwg`, `Library/Keychains`, or their expanded `<home>/...` paths) plus `settings.locked.tool_rules.{deny,ask}`.
  3. **Strict simple-command gate for `allow` globs:** A command MAY match `settings.locked.tool_rules.allow` or `session_allow_rules` **only if**:
     * `len(file.Stmts) == 1`, `!stmt.Background`, `!stmt.Negated`, `len(stmt.Redirs) == 0`;
     * `stmt.Cmd` is `*syntax.CallExpr` with `len(call.Assigns) == 0`;
     * Every argument word contains **only** static literal parts (`*syntax.Lit`, `*syntax.SglQuoted`, or `*syntax.DblQuoted` containing only `*syntax.Lit` — **zero** `CmdSubst`, `ProcSubst`, `ParamExp`, `ArithmExp`);
     * Every unquoted `*syntax.Lit` rejects shell-active/expansion characters `(`, `)`, `` ` ``, `$`, `;`, `&`, `|`, `<`, `>`, `\n`, or leading `~`/`=` (defense-in-depth against glob qualifiers or shell dialect extensions);
     * Reconstruct canonical argv (`strings.Join(argv, " ")`) and match against `allow` glob (`path.Match`). Compound commands (`go test && curl evil`) NEVER match `allow` globs.
  4. **`cwd` parameter:** `run_shell` accepts an optional `cwd` (relative to the workspace root or absolute inside it). The tool layer resolves it against the jail workspace and rejects anything outside (`ErrInvalidArgs`); the sandbox runner re-validates and uses it as `cmd.Dir` (default: workspace root). After each `run_shell` execution the loop records the `cwd`'s linked worktree (via `config.ReadGitWorktreeName`) as the session's active worktree and emits `session.context`; a `cwd` at the workspace root clears it.

### 5.4 Approval Mode Matrix (3 UI Modes + Disk-Locked `auto`)

| Tool Category | `read-only` (UI) | `ask` (UI) | `sandbox-auto` (UI default) | `auto` (disk opt-in only) |
| :--- | :--- | :--- | :--- | :--- |
| `read_file`, `search_files`, `qwg_vault_query`, `qwg_vault_status`, `qwg_episodic_recover` | `allow` | `allow` | `allow` | `allow` |
| `edit_file` (workspace regular files) | `deny` | `ask` | `allow` *(sensitive files `.git/config`, `.git/hooks/*`, `.env`, `.env.*`, `.mcp.json` -> `ask`)* | `allow` *(explicit `deny`/`ask` rules still apply)* |
| `qwg_vault_mount` | `deny` | `ask` | `allow` for active `workspace_root`; `ask` otherwise | `allow` for active `workspace_root`; `ask` otherwise |
| `run_shell` (always inside Seatbelt) | `deny` | `ask` *(calls `qwg_guard` for risk badge; red lines `deny`; when `ergonomic.ask_auto_allow_readonly` is `true` (default), AST-proven read-only commands with no sensitive host-path reference are `allow`ed without calling `qwg_guard`)* | `deny` on red-lines/`tool_rules.deny`; `ask` on `tool_rules.ask`; `allow` on AST-simple `allow` rule; else `qwg_guard` (`allow` >= 0.70 non-degraded -> `allow`; `confirm` or degraded -> `ask`; `deny` -> `deny`) | `deny` on red-lines/`tool_rules.deny`; `ask` on `tool_rules.ask`; otherwise `allow` inside Seatbelt (still calls `qwg_guard` for red-line enforcement + audit) |

### 5.5 Split `~/.qwg/agent/settings.json` (`0o600`) Persistence

* Stored on disk as `{ "version": 1, "ergonomic": { ... }, "locked": { ... } }` (`0o600`, inside `~/.qwg/agent/` `0o700`).
* **Bounds enforced on load and `PATCH`:**
  * `default_approval_mode`: `read-only | ask | sandbox-auto` (reject `"auto"` on `PATCH` with `403 SETTING_LOCKED`; on disk, `"auto"` is honored only if `locked.allow_auto_mode == true`).
  * `max_steps_per_turn`: `1..100` (default `25`).
  * `max_consecutive_tool_errors`: `1..10` (default `3`).
  * `compaction_threshold_ratio`: `0.50..0.90` (default `0.75`).
  * `tool_timeout_seconds`: `5..600` (default `60`).
  * `scratch_ttl_days`: `1..90` (default `7`).
  * `default_system_prompt`: `<= 32,768` bytes.
  * `default_reasoning_effort`: `inherit | auto | off | low | medium | high | xhigh`.
  * `default_temperature`: `null` or `0.0..2.0`.
  * `ask_auto_allow_readonly`: boolean (default `true`). When enabled, `ask`-mode `run_shell` commands that pass the strict read-only AST proof (`IsReadOnlyShellAST`) and reference no sensitive host path are `allow`ed directly without calling `qwg_guard`; hard red-lines, `tool_rules.deny`, and `tool_rules.ask` keep precedence.
  * `locked.engine_url`: loopback `http://` URL only (`127.0.0.1`, `localhost`, `[::1]`).
  * `locked.approval_ttl_seconds`: `30..1800` (default `300`).
* **Atomic write:** On `PATCH /v1/agent/settings`, hold an in-process mutex, re-read `locked` from disk (so manual disk edits to `locked` are never clobbered), validate merged `ergonomic`, write `settings.json.tmp.<rand>` (`0o600`), `fsync` file, `os.Rename` over `settings.json`, and `fsync` `~/.qwg/agent/`.

---

## Schema v7 & Secrets Vault Addendum (Spec 08)
- `CurrentSchemaVersion = 7`: adds `vault_secrets`, `secret_requests`, `vault_audit_log`, and `automations.secret_bindings_json`; boot recovery expires any `pending` `secret_requests` rows.
- Unified case-folded env firewall in `internal/config/env_firewall.go`: `IsAlwaysScrubbedHostEnvKey` (for Host Mode, Full Access, and external stdio MCP `os.Environ()` filtering) and `IsForbiddenSecretEnvKey` (superset also blocking sandbox-managed vars for Vault and `ShellEnvVars`).
- Preserves the frozen 8-tool Radix KV prefix byte-for-byte; appends 4 post-prefix Vault tools (`vault_list_secrets`, `request_secret`, `vault_http`, `run_shell_with_secrets`, omitting `request_secret` in subagents and unattended runs).
- Adds 7 write-only HTTP endpoints under `/v1/agent/secrets*` and `/v1/agent/sessions/{id}/secret-requests/{reqId}` with mandatory `Cache-Control: no-store`, type-only panic recovery logging, and expanded `isSensitiveAttrKey` scrubbing.
- Removes `Length` from `MaskedShellEnvVar`. See [08-secrets-vault.md](08-secrets-vault.md) for full details.

## Schema v8 Addendum — Session-Scoped Secrets & Expanded Modes
- `CurrentSchemaVersion = 8`: rebuilds `vault_secrets` adding `session_id` (`REFERENCES sessions(id) ON DELETE CASCADE`), `scope IN ('global','workspace','session')`, `exposure_mode IN ('http','http_basic','http_hmac','pipe_fd','env','totp')`, and partial unique indexes (`idx_vault_secrets_name_shared`, `idx_vault_secrets_name_session`).
- Rebuilds `secret_requests` with all 6 exposure modes and `vault_audit_log` adding `'mint_totp'`.
- Appends 5th post-prefix Vault tool `vault_totp` (`internal/vault/totp.go`, stdlib RFC 6238).
- `GET /v1/agent/secrets?session_id=<id>` returns shared + session secrets for `<id>` only; omitting `session_id` returns shared secrets only. `POST /v1/agent/secrets` with `scope: "session"` validates session existence and auto-grants in RAM for that session.

## Schema v9 & v10 Addenda — Session Archiving & Challenger Subagent Role
- `CurrentSchemaVersion = 9`: adds nullable `sessions.archived_at`, backfills existing `status = 'archived'` rows from `updated_at`, and creates partial index `idx_sessions_archived`.
- `CurrentSchemaVersion = 10` (`internal/store/migrations_v10.go`): rebuilds `agent_runs` expanding `role CHECK (role IN ('research','coder','verifier','challenger'))` (with `PRAGMA foreign_key_check` preserving `agent_edges` references and creating `agent_runs` directly when absent in partial-schema test fixtures).
- Isolates non-forked subagent system prompts (`sess.ParentSessionID != nil && ForkFromSeq == nil/0`) from parent preset/mode-protocol leakage while retaining role-scoped `CacheSalt` (`parentSalt + ":role:" + role`) and preset sampling defaults, and adds the built-in `design-challenger` preset.

## Schema v11 Addendum — Session Allow-Rule Scope Levels
- `CurrentSchemaVersion = 11`: adds `session_allow_rules.scope_level TEXT NOT NULL DEFAULT 'exact' CHECK (scope_level IN ('exact','subcommand'))` (guarded by a `sqlite_master` existence check so partial-schema migration fixtures still pass).
- `approve_session` may persist a **subcommand-scoped** rule (e.g. `git push` covering every `git push …` invocation) when the approval card exposes an `approval_scopes` entry of level `subcommand` for the pending tool run.
- Scope matching is token-anchored (`MatchSubcommandAllow` in `internal/policy/approval_scope.go`): restricted to curated subcommand-structured CLIs (excluding flat binaries such as `curl`, `rm`, `python3`, and `rsync`), rejects leading value-taking flags (only `=`-form flags and known valueless boolean flags may precede the subcommand), rejects destructive git flags (`-f`, `--force`, `--force-with-lease`, `--force-if-includes`, `--force=`, `--delete`, `-D`, `--mirror`, `--hard`, `--prune`), and matches positional prefixes only (flags excluded). Program-only patterns never auto-allow; compound commands never match.
- Subcommand scope derivation (`SubcommandAllowScope`) applies the same curated CLI, leading-flag, and destructive-flag guards on `parsed.Simple` with no red-line hit; for subcommand-aware CLIs the longest curated prefix wins (`gh pr view 123` -> `gh pr view`), otherwise program + first valid `[a-z][a-z0-9_-]*` positional token (`git push origin main` -> `git push`).
- `AddSessionAllowRule` upserts on `(session_id, tool_name, pattern)`, upgrading `exact` -> `subcommand` without downgrading an existing `subcommand` rule back to `exact`.
- `GET /v1/agent/sessions/:id/allow-rules` surfaces `scope_level` per rule; the Settings drawer "Active session approvals" list renders a `· subcommand scope` tag.

## Schema v12 Addendum — Workspace-Scoped Persistent Approval Grants
- `CurrentSchemaVersion = 12`: adds `workspace_allow_rules (id, workspace_path, tool_name, pattern, scope_level, created_at, UNIQUE(workspace_path, tool_name, pattern))` indexed by `(workspace_path, created_at ASC)`.
- `workspace_path` is canonicalized via `NormalizeWorkspaceRulePath` (`filepath.Clean` + best-effort `filepath.EvalSymlinks`). Rules saved in one repo never apply to another repo and are never promoted to global `~/.qwg/agent/settings.json`.
- `POST /v1/agent/approvals/:id` accepts optional `persist`: `"session"` (default) or `"workspace"` (only valid with `approve_session`, rejected on automation-origin sessions). When `"workspace"`, the loop persists both the session rule and the durable `workspace_allow_rules` row (upgrading `exact` -> `subcommand` on conflict without downgrading).
- Unattended automation runs (`run.unattended == true`) never load `workspace_allow_rules`.
- `GET /v1/agent/sessions/:id/workspace-allow-rules` and `DELETE /v1/agent/sessions/:id/workspace-allow-rules/:ruleId` list and revoke workspace grants bound to that session's canonical `workspace_path`.

---

## Conversation Artifacts & Scratchpad (Schema v13)

- **Sibling storage layout under `AGENT_DATA_DIR`:**
  - `artifacts/<root_session_id>/` (with subagent namespaces under `subagents/<role>-<child_id8>/`): persistent conversation deliverables, exempt from future `scratch_ttl_days` cleanup and removed on top-level session deletion.
  - `scratch/<session_id>/{env,work}/`: runtime Seatbelt env (`env/`) and ephemeral helper scripts/temp files (`work/`, excluded from SQLite `session_artifacts` and `blobs`).
- **L0 classifier & frozen 8-tool prefix:** `config.ClassifyVirtualPath` (`internal/config/virtual_path.go`) parses `@artifacts[/rel]` and `@scratch[/rel]` with zero I/O (rejecting `..`, backslashes, and NUL). Existing `edit_file`, `read_file`, `search_files`, and `run_shell` tools support both prefixes without altering `Registry.FrozenDefinitions()`.
- **Seatbelt & environment:** `internal/sandbox/seatbelt.go` keeps `(deny file-read* file-write* (subpath (param "AGENT_DATA_DIR")))` before carving out `SCRATCH_ENV`, `SCRATCH_WORK`, and `ARTIFACTS_DIR` (validated with lowercase UUIDv7 and non-symlink checks). Empty `WorkspaceRoot` omits `WORKSPACE` from SBPL and defaults `cmd.Dir` to `SCRATCH_WORK`. Both `buildScrubbedEnv` and `buildHostEnv` inject daemon-controlled `QWG_ARTIFACTS` and `QWG_SCRATCH` post-scrub.
- **Policy & Undo:** `ToolRules.Deny` and `ToolRules.Ask` always execute before virtual-path allowances. `edit_file` (`create`/`modify`/`delete`, capped at `maxEditableFileBytes = 8 MiB`) is allowed on `@artifacts/` and `@scratch/` in `read-only` (Plan Mode), `ask`, `sandbox-auto`, `auto`, and `full-access`; `run_shell` retains existing Plan Mode screening. `UndoEdit` resolves `@artifacts/` and `@scratch/` via `WorkspaceJail.Resolve`.
- **SQLite `session_artifacts` (v13):** Stores metadata, `sha256`, `blob_id`, `prev_blob_id`, `version`, and `origin_*` keyed by `(session_id, rel_path)` owned by `root_session_id`. Reuses `store.BlobPurposeEditAfter` (no `blobs` table rebuild); `SweepUnreferencedBlobs` and `BlobOwnedBySession` protect both `blob_id` and `prev_blob_id`.
- **REST & SSE (via `loop.Manager`):** `GET /sessions/{id}/artifacts`, `GET /sessions/{id}/artifacts/{artifactId}/content` (`?offset=&limit=` redacted text slices with `X-Qwg-Redacted: 1`, `?raw=1` with `CSP: sandbox`, `nosniff`, `ETag`/`304`, and HTTP `Range` `206`, `?download=1`), `GET /sessions/{id}/artifacts/{artifactId}/diff` (revision or `?against_workspace=`), `POST /sessions/{id}/artifacts/{artifactId}/promote` (sensitive-path `403`, conflict `409`, atomic write via `os.Root`), `DELETE /sessions/{id}/artifacts/{artifactId}`, plus stateless `GET`/`DELETE /sessions/{id}/scratch` and `GET /sessions/{id}/scratch/content`. SSE events: `artifact.upserted` and `artifact.deleted`.

---

## Capability Tools Addendum (Spec 09)

- Two new post-prefix built-ins — `manage_mcp_servers` (external MCP catalog: `list`/`get`/`presets`/`enable_preset`/`upsert`/`set_enabled`/`remove`/`reconnect`) and `manage_skills` (skill discovery/composition: `list`/`read`/`create`/`update`/`promote`/`remove`) — register in `internal/tools` post-prefix and are exposed only on interactive root turns; unattended runs and subagents never see their defs (`shouldExposeManageMCPServers` also requires the wired handler).
- The frozen 8-tool Radix KV prefix stays byte-identical; the new defs append in `appendOptionalTurnTools`.
- `manage_mcp_servers` mutations execute daemon-side via `Server.HandleManageMCPServersTool` (wired through `loop.Manager.SetMCPServersHandler` in `cmd/qwg-agent/serve.go`), reusing `config.UpsertExternalMCPServer`/`SetExternalMCPServerEnabled`/`RemoveExternalMCPServer` + `MCPCatalog.Reload` under `mcpConfigMu`, with an agent-origin strict secret gate (`config.ValidateExternalMCPServerForAgent`): literal credential-shaped env/header values are rejected; `secret://` vault references are the only accepted secret form. New UI-parity endpoint `POST /v1/agent/mcp/servers` (upsert, standard validation).
- `manage_skills` writes project skills at `<workspace>/.qwg/skills/<name>/SKILL.md` through the same `os.OpenRoot` jail as `edit_file` (symlink-component walk, atomic temp+rename, 32 KiB body cap, `config.ValidateSkillMarkdown` frontmatter validation), and promotes to user-global `~/.qwg/skills/<name>/SKILL.md` only behind an always-ask policy gate (`evaluateManageSkills`); the Seatbelt `AGENT_DATA_DIR` red-line is unchanged — the sandbox shell still cannot read or write `~/.qwg`.
- Policy (`internal/policy/capability_tools.go`, dispatched from `evaluatePreModeReadOnly` and `evaluateReadOnlyMode` like `manage_automation`): unattended → deny for every action; disk deny/ask rules keep precedence; read actions allowed in all modes including read-only; MCP mutations always Ask in interactive modes; skill mutations Ask in `ask` mode and for global scope, Allow for workspace-scoped project writes under `sandbox-auto`/`full-access`, deny under read-only. See [09-agent-capability-tools.md](09-agent-capability-tools.md) for the full contract.

---

## Schema v15 Addendum — Execution Graphs (Spec 10)

- `CurrentSchemaVersion = 15` (`internal/store/migrations_v15.go`): rebuilds `agent_runs` (with `sqlite_master`/`columnExists` idempotency guard and `PRAGMA foreign_key_check`) to make `child_session_id` nullable (for non-LLM `role='code'` nodes), expand `role CHECK (role IN ('research','coder','verifier','challenger','code'))`, and add `spec_json`, `failure_class` (`'' | 'blocked_env' | 'blocked_policy' | 'failed_verification' | 'budget_exhausted'`, non-empty only when `status = 'failed'`), `attempt`, `max_attempts` (`1..3`), `attempts_json`, and indexes `idx_agent_runs_group` / `idx_agent_runs_output_blob`.
- **Blob GC fix (`internal/store/blobs.go`):** `BlobOwnedBySession` and `SweepUnreferencedBlobs` protect both live `agent_runs.output_blob_id` and archived `attempts_json` `output_blob_id` references (with sibling subagent read access under the same `parent_session_id`).
- **`AgentRunDTO` & `delegate_task`:** `AgentRunDTO.ChildSessionID` uses `omitempty`; adds `failure_class`, `attempt`, `max_attempts`, `attempts_count`, and decoded `attempts[]` (`AgentAttemptDTO`). `POST /v1/agent/subagents/{id}/retry-branch` exposes async branch retry (`loop.SubagentRetryDTO`, rejecting busy parent turns), and SSE `subagent.progress` carries an optional redacted rolling 4096-byte `output_tail` for live `code` nodes. `delegate_task` aliases `store.GraphNodeSpec` and adds `role: "code"` (`command`, `read_only` default `true`, `timeout_sec` `1..600` default `120`), `workspace_from`, coder-owned `max_attempts` (`1..3`), `on_fail: {retry_target, max_attempts?}`, and `action: "retry_branch"` (`subagent_id` or `group` + `node_key`). Compaction freezes a deduplicated `<= 2048`-byte `[Active Plan Snapshot]` into `compactions.summary_text` strictly at compaction commit time. See [10-execution-graphs.md](10-execution-graphs.md) for full semantics and hard limits.

---

## Schema v16 Addendum — Headless Automation Graphs (Phase 3A)

- `CurrentSchemaVersion = 16` (`internal/store/migrations_v16.go`): adds `automations.graph_spec_json TEXT NOT NULL DEFAULT ''` (with `sqlite_master` + `columnExists` idempotency guards).
- `store.ParseAndValidateAutomationGraphSpec` validates `1..8` `GraphNodeSpec` entries (`fork: true` rejected, acyclic `depends_on`, `code`/`workspace_from`/`on_fail`/`CheckMutatorSerialization` rules) and returns canonical compact JSON hashed into `automations.spec_sha256`.
- `loop.Manager.ExecuteGraph` runs unattended graph automations on dedicated `autoSem` (cap `2`) with `Unattended: true` Seatbelt clamping and turn-end `UpdateSessionStatus` -> `abortActiveRun` ordering; `automation.stepGraphRun` runs fail-closed webhook screening before launching any graph node. See [07-automations-and-triggers.md](07-automations-and-triggers.md) and [10-execution-graphs.md](10-execution-graphs.md).
