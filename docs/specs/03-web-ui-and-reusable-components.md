# 03 — Web UI Architecture & Reusable Components Specification

* **Spec ID:** `03-web-ui-and-reusable-components`
* **Status:** Revised v1.1 (aligned 1:1 with `ADR-001`–`ADR-006`, `ADR-014`, `ADR-026`, `01-project-structure-and-packages.md`, and `02-protocols-storage-and-security.md`)
* **Target Runtime:** macOS 26+ Safari/WebKit, Chrome, Firefox (100% offline, zero build step, zero framework, zero CDN)
* **Delivery Surface:** Embedded in `qwg-agent` via Go `embed.FS` (`/ui/agent/*`) and mounted inside `qwegine`'s renamed `Agent` tab (`#view-chat`)

---

## 1. Non-Negotiable Constraints & Parity Gates

| Constraint | Requirement | Verification Gate |
| :--- | :--- | :--- |
| **Offline & Zero-CDN** | Zero external `https://` or `http://` asset links, zero npm packages, zero build step. Static XML namespace constants (`http://www.w3.org/2000/svg`, `http://www.w3.org/1999/xhtml`) are explicitly exempted in `scripts/lint_webui.py`. | `QWModernWebPlatformParityTests` + `qwegn-agent` `scripts/lint_webui.py` |
| **File Size Cap** | Every HTML, CSS, and JS file in `qwegine` and `qwegn-agent` stays `<= 800` lines (target `<= 500` lines per Agent module). | `QWModernWebPlatformParityTests`, `QWChatStreamingUXTests`, `scripts/lint_webui.py` |
| **Zero New Tabs** | Rename `#nav-tab-chat` label from `Chat` to `Agent`. Keep `id="nav-tab-chat"`, `id="view-chat"`, and `?tab=chat` alias (`?tab=agent` resolves to `"chat"`). | `DashboardRendererParityTests`, `QWModernWebPlatformParityTests` |
| **DOM Invariants** | Keep `#chat-layout` and every `#chat-*` element intact inside `#view-chat` for `localStorage` fallback. Never set `.card-panel { container-type: inline-size; }`. | `DashboardRendererParityTests`, `QWModernWebPlatformParityTests` |
| **Dead-Code Strictness** | Every JS function and CSS selector in `qwegine/Sources/Apps/QWServer/Resources/` has an active reference in `qwegine`. | `Scripts/lint_dead_code.py --check-webui --strict` |
| **Zero Inline Handlers** | Embedded Agent UI HTML contains zero `on*=` attributes (`onclick`, `onchange`, etc.). Bind events via `addEventListener` and `command`/`commandfor`. | `scripts/lint_webui.py` + strict CSP readiness |
| **Same-Origin Isolation** | All `/v1/agent/*` and `/ui/agent/*` calls use same-origin relative URLs with `Content-Type: application/json` on mutations. Store zero auth tokens in `localStorage`, `sessionStorage`, or query strings. | `QWHttpServer+AgentProxy` CSRF tests (`403 ORIGIN_FORBIDDEN`, `415 UNSUPPORTED_MEDIA_TYPE`) |

---

## 2. File & Asset Architecture

### 2.1 Embedded Go Asset Tree (`qwegn-agent/internal/ui/`)

`internal/ui` (L0 package in `01-project-structure-and-packages.md`) exports `Assets() fs.FS` and `Handler() http.Handler` via Go `//go:embed assets/*`, serving `/ui/agent/*`. `QWServer` proxies `/ui/agent/*` over `~/.qwg/agent/agent.sock` via `sendAgentRawData` with all 5 same-origin loopback gates (`02` §2.2) and zero CORS headers.

```text
internal/ui/
├── embed.go                         # package ui: //go:embed assets/* ; Assets() fs.FS ; Handler() http.Handler
└── assets/
    ├── manifest.json                # Asset manifest: { "version": 1, "entry": "/ui/agent/agent.js", "styles": [...] }
    ├── agent.js                     # <= 360 lines: ES module entry exporting mountAgentApp(rootEl, bridge), unmountAgentApp()
    ├── agent.css                    # <= 500 lines: scoped tokens, grid, @container, status/sidebar/workspace/context/composer
    ├── css/
    │   └── agent-cards.css          # <= 500 lines: tool cards, diffs, approvals, modals, drawer, forced-colors, motion
    └── js/
        ├── store.js                 # <= 320 lines: reactive store, snapshot_seq watermarks, optimistic reconciliation
        ├── api.js                   # <= 380 lines: /v1/agent/* REST client + fetch/ReadableStream SSE client & replay
        ├── platform.js              # <= 300 lines: ADR-014 offline fallbacks, safeSetRenderedHtml, dialog-aware announcer
        ├── dom.js                   # <= 200 lines: h() DOM factory, safe SVG icons, text escaping, byte/time formatters
        └── components/
            ├── status-bar.js        # <= 250 lines: connection/mode toolbar + degraded-sidecar toggletip + disconnect UI
            ├── sidebar.js           # <= 360 lines: session list, <search> filter, batched 1-click localStorage importer
            ├── workspace-bar.js     # <= 290 lines: workspace picker, validate API, 1-click "Authorize for Engine Vault"
            ├── transcript.js        # <= 480 lines: 6 message_parts kinds, rAF patcher, scroll latch, IME-safe composer
            ├── tool-card.js         # <= 480 lines: <details> tool card, DOM diff builder, streaming blob modal, Undo
            ├── approval-card.js     # <= 340 lines: inline approval gate, qwg_guard badge, countdown & expiry handling
            ├── context-meter.js     # <= 280 lines: <meter> 75% indicator, 0-budget guard, compactions + paused banner
            └── settings-drawer.js   # <= 460 lines: <dialog> slide-over settings, dirty cancel guard, locked policy view
```

#### `manifest.json` Schema

```json
{
  "version": 1,
  "entry": "/ui/agent/agent.js",
  "styles": [
    "/ui/agent/agent.css",
    "/ui/agent/css/agent-cards.css"
  ]
}
```

`agent-mount.js` validates every path in `manifest.json` before injection: it MUST start with `/ui/agent/`, contain zero `..`, `\`, or `://`, and end in `.css` (for `styles`) or `.js` (for `entry`).

#### Embedded HTTP Response Headers (`/ui/agent/*`)

| Header | Value | Purpose |
| :--- | :--- | :--- |
| `Content-Type` | `application/javascript; charset=utf-8` (`.js`), `text/css; charset=utf-8` (`.css`), `application/json; charset=utf-8` (`.json`) | Strict MIME enforcement under `nosniff` |
| `Cache-Control` | `no-cache` | Matches `QWHttpServer+Streams.swift`; prevents stale UI after bundle updates |
| `X-Content-Type-Options` | `nosniff` | Blocks MIME sniffing |
| `Cross-Origin-Resource-Policy` | `same-origin` | Blocks cross-origin script/style reads |
| `Referrer-Policy` | `no-referrer` | Prevents leaking local query/tab state |
| `Vary` | `Origin, Sec-Fetch-Site` | Prevents cache poisoning across origins (`02` §1.1) |
| `Access-Control-Allow-*` | *(omitted — zero headers)* | Prevents cross-port loopback reads |

Requests with methods outside `{GET, HEAD}` return `405 Method Not Allowed`. Directory paths, missing files, or paths containing `..`, `\`, or NUL return `404 Not Found` (no directory listing).

### 2.2 Thin `qwegine` Host Mount & Offline Fallback (`ADR-026`)

`qwegine` keeps its existing `localStorage` plain-chat implementation intact and adds only a thin lazy loader (`<= 165` lines total across 6 WebUI files, `0` new SwiftPM targets, `0` `Package.swift` edits because `Resources/js` is copied wholesale):

| `qwegine` File | Exact Change | Resulting Line Count |
| :--- | :--- | :--- |
| `Resources/controlbar.html` | 1) Change `#nav-tab-chat` visible text `Chat` -> `Agent` (keep `id="nav-tab-chat"`, `aria-controls="view-chat"`, `onclick="switchTab('chat')"`). 2) Insert `<div id="agent-mount-bar" class="agent-mount-bar" hidden></div>` and `<div id="agent-root" hidden></div>` at top of `#view-chat` above `#chat-layout`. 3) Add `<script src="/ui/js/agent-mount.js" defer></script>`. | `786 / 800` |
| `Resources/js/state.js` | In `switchTab(tabId, updateUrl)`: 1) normalize `const resolvedTab = tabId === "agent" ? "chat" : tabId;` before `validTabs.includes(...)` (keep `"chat"` in `validTabs`). 2) When `resolved === "chat"`: call `if (typeof onAgentTabActivated === "function") onAgentTabActivated();` and call `onChatTabActivated()` ONLY when `!(typeof isAgentTabMounted === "function" && isAgentTabMounted())` so `chat.js:87`'s 40 ms focus timer never steals focus from `#agent-root`. 3) In `else` (`resolved !== "chat"`): call `if (typeof onAgentTabDeactivated === "function") onAgentTabDeactivated();` to pause Agent SSE and 15 s health polling. | `635 / 800` |
| `Resources/js/dashboard.js` | In `renderDashboard` and `renderDisconnected`: call `if (typeof notifyAgentDashboardUpdate === "function") notifyAgentDashboardUpdate(publishedModel, isConnected);`. | `785 / 800` |
| `Resources/js/chat-presets.js` | In `openSmokeProbeInChat()` (line 738, right before `switchTab("chat")`): call `if (typeof onSmokeProbeOpenedInChat === "function") onSmokeProbeOpenedInChat(promptText, probeRaw);`. | `786 / 800` |
| `Resources/css/base.css` | Append `.agent-mount-bar` and `.agent-mount-bar-actions` (`~14` lines) for the thin pre-mount/offline strip. | `773 / 800` |
| `Resources/js/agent-mount.js` | New file (`~145` lines): lazy `/v1/agent/health` probe, `manifest.json` + stylesheet + ES module dynamic import, `QwegnHostBridge`, `onAgentTabActivated()`, `onAgentTabDeactivated()`, `isAgentTabMounted()`, `notifyAgentDashboardUpdate()`, `onSmokeProbeOpenedInChat()`, and fallback toggling. Guarded with `typeof document !== "undefined"` for `JSContext` tests. | `~145 / 800` |

#### Tab Lifecycle, Smoke Probe Handoff & Post-Mount Disconnect Rules

1. **Lazy Boot (`0 B` Idle on Monitor):** `agent-mount.js` NEVER probes `/v1/agent/health` until `onAgentTabActivated()` runs.
2. **Tab Deactivation (`onAgentTabDeactivated()`):** Leaving the `Agent` tab immediately aborts the active SSE `fetch` stream (`AbortController.abort()` — NEVER calling `POST .../stop`) and clears the 15 s health timer. Returning to the `Agent` tab resumes health polling and re-hydrates the active session via `GET /v1/agent/sessions/:id` + fresh SSE stream.
3. **Smoke Probe Handoff (`onSmokeProbeOpenedInChat(promptText, probeRaw)`):** When Monitor's `Open in Chat →` runs while Agent UI is mounted (`isAgentTabMounted() === true`), `agent-mount.js` forwards `{ promptText, probeRaw }` to `agent.js`'s `openSmokeProbeHandoff(...)`, which opens a new Agent session (or prefills `#agent-composer-input` with `promptText` and an optional quoted probe summary) and focuses `#agent-composer-input`. When Agent is offline or in Plain Chat mode, `onSmokeProbeOpenedInChat` is a no-op so `#chat-layout` displays `chat-presets.js`'s session directly.
4. **Single Status Bar Rule (Post-Mount Disconnect):** Once `#agent-root` is mounted (`agent-online`), `#agent-mount-bar` remains `hidden` permanently until the user explicitly switches to Plain Chat or `unmountAgentApp()` runs. Post-mount daemon crashes, `503`, or network drops render inline inside `status-bar.js` (`"Reconnecting…"` / `"Agent Disconnected"` with `Retry` and `Plain Chat` buttons) so two status bars NEVER double-render.

#### Pre-Mount State Machine (`agent-mount.js`)

| Trigger / Probe Outcome | Mount State | `#agent-root` | `#chat-layout` | `#agent-mount-bar` |
| :--- | :--- | :--- | :--- | :--- |
| User activates `Agent` tab (probe in flight or `503 AGENT_STARTING`) | `starting` | `hidden` | Visible (usable) | Visible: amber dot + `"Starting local agent…"` + `Use Plain Chat` button. Retries 3× (`500 ms`, `1 s`, `1.5 s`, honoring `Retry-After`). |
| `GET /v1/agent/health` -> `200 OK` (and user did not force Plain Chat) | `agent-online` | Visible (mounted) | `hidden` | `hidden` (embedded Status Bar renders inside `#agent-root`). Fetches `/ui/agent/manifest.json`, injects validated `<link rel="stylesheet">` tags once, runs `await import(manifest.entry)`, and calls `mountAgentApp(rootEl, bridge)`. |
| `GET /v1/agent/health` -> `403 REMOTE_FORBIDDEN` or `403 ORIGIN_FORBIDDEN` | `403-remote` | `hidden` | Visible (`localStorage`) | Visible: lock icon + `"Agent: Localhost Only (403)"` + explanation. Stops retrying. |
| `401 UNAUTHORIZED` / `404` / `503 AGENT_DISABLED` / `503 AGENT_UNAVAILABLE` / retries exhausted / JS import error | `plain-chat-offline` | `hidden` | Visible (`localStorage`) | Visible: muted dot + `"Plain Chat · Agent Offline"` (+ reason such as `--no-agent` or `Auth required`) + `Retry Agent` button. |
| User clicks `Plain Chat` while `agent-online` | `plain-chat-user` | `hidden` (`unmountAgentApp()`) | Visible (`localStorage`) | Visible: green dot + `"Plain Chat Mode"` + `Return to Agent` button. |

#### Read-Only Host Bridge (`QwegnHostBridge`)

`agent-mount.js` passes one frozen bridge object into `mountAgentApp(rootEl, bridge)` so `qwegn-agent` reuses Qwegn's offline utilities without duplicating Markdown, syntax highlighting, or Mermaid code:

| Bridge Method | Backed by `qwegine` Symbol | Purpose |
| :--- | :--- | :--- |
| `getApiBase()` | `API_BASE` | Same-origin base URL (`window.location.origin`). |
| `getDashboardSnapshot()` | `{ model: publishedModel, connected: isConnected }` | Resident primary model, vision capability, decision sidecar facts, mounted MemPack facts. |
| `subscribeDashboard(fn)` | Listener set driven by `notifyAgentDashboardUpdate` | Live 1 Hz updates without duplicate EventSource streams. Returns unsubscribe function. |
| `renderMarkdown(md, opts)` | `renderSmokeProbeMarkdown(md, opts)` | Reuses Qwegn offline Markdown + `QWGHighlight` + `QWGMermaid` (zero `<foreignObject>`). |
| `formatTokenCount(n)` | `formatTokenCount(n)` | Consistent tabular token formatting. |
| `showToast(msg, isError)` | `showToast(msg, isError)` | Reuses `#toast-region`. |
| `openSwitchModelModal(role)` | `openSwitchModelModal(role)` | Opens Qwegn's `#modal-switch-model` (`"primary"` or `"decision"`). |
| `openMemoryPackModal(path)` | `inspectMemoryPackAndMount(path, { forceModal: true })` | Opens Qwegn's `#modal-memory-pack` for `.qwcache` indexing/mounting. |
| `openDecisionsWithPrefill(text, imgs)` | `openDecisionsWithPrefill(text, imgs)` | One-click `Decisions →` context handoff from assistant turns. |
| `readLocalChatSessions()` | `localStorage.getItem("qwg.webui.chats.v1")` (read-only) | Feeds 1-Click Browser Chat Importer without mutating or deleting `localStorage`. |
| `fetchFreshEngineSettings()` / `saveEngineSettings(obj)` | Fresh `GET /v1/settings` + `POST /v1/settings` + dirty-safe `loadedSettingsObj` sync | Powers 1-Click "Authorize for Engine Vault" (`allowedWorkspaceRoots`). Skips re-rendering `#settings-form-host` if `#settings-dirty-badge` is visible (not `hidden`) so unsaved Qwegn Settings edits are never overwritten. |
| `switchToPlainChat(reason)` | `agent-mount.js` state switcher | Cleanly unmounts Agent SSE and reveals `#chat-layout`. |

---

## 3. Modern Web Platform Primitives & Design System Catalog

### 3.1 Browser Support & Offline Fallback Policy

Target baseline: **macOS 26+ Safari/WebKit, Chrome, Firefox** under strict offline operation.
- Use **Baseline Widely Available** features directly (`<dialog>`, `<details>`, `<meter>`, `<progress>`, `<search>`, `@container`, CSS nesting, `:has()`, `:focus-visible`, `inert`, Async Clipboard).
- Adopt **Newly Available** and **Limited Availability** primitives (`closedby`, `command`/`commandfor`, `popover="hint"`, `interestfor`, CSS Anchor Positioning, `::details-content`, `setHTML`) ONLY when paired with feature-detected, local, zero-dependency inline fallbacks (`<= 25` lines each in `platform.js`) matching Qwegn `ADR-014`. Never import external CDN polyfills.

### 3.2 Native Primitives Catalog

| Primitive | Usage in Agent UI | Required Semantics & Rules | Safari 26 / WebKit Offline Fallback & Host Deduplication (`platform.js`) |
| :--- | :--- | :--- | :--- |
| **`<dialog>` Modal (`showModal()`)** | Full Blob Viewer (`closedby="any"`), Undo Drift Confirm (`closedby="closerequest"`). | Omit redundant `role="dialog"`, `aria-modal`, and manual focus traps. Name via `aria-labelledby` pointing to modal `<h1>`. Put `autofocus` on safe control (`Close` or `Cancel`). Read `dialog.returnValue` in `close` listener and reset `dialog.returnValue = ""`. Scope layout styles to `dialog[open]`. Apply `dialog:modal { overscroll-behavior: contain; }` and `dialog::backdrop { overflow: hidden; overscroll-behavior: contain; }`. Never lock `body` with `position: fixed`. | Gate on `!("closedBy" in HTMLDialogElement.prototype)`: for `dialog[closedby="any"]` inside `#agent-root`, attach `pointerdown` + `pointerup` checking bounding-box coordinates (`clientX/Y` outside `getBoundingClientRect()` on BOTH press and release so text-selection drags never dismiss). |
| **Slide-Over Settings `<dialog>`** | Independent Agent Settings Drawer (`#agent-settings-dialog`, `closedby="none"`). | Modal `<dialog>` styled via **`dialog.agent-drawer-dialog:modal`** (specificity `(0,2,1)` > Qwegn `base.css:740` `dialog:modal` `(0,1,1)`) resetting `inset-block: 0; inset-inline-start: auto; inset-inline-end: 0; margin: 0; padding: 0; inline-size: min(460px, 94vw); max-inline-size: none; block-size: 100dvh; max-block-size: 100dvh; border-radius: 0; border-inline-start: 1px solid var(--border-strong); border-block: 0; border-inline-end: 0; overscroll-behavior: contain;`. Chosen over horizontal scroll-snap drawer to avoid macOS Safari trackpad swipe-back conflicts. Animate entry/exit via `@starting-style` + `transition-behavior: allow-discrete` inside `@media (prefers-reduced-motion: no-preference)`. | Always intercept `cancel` event when dirty (Safari ignores `closedby="none"` and fires `cancel` on `Esc`): check `if (event.cancelable) event.preventDefault();`, remove `inert` and reveal the space-reserved (`visibility`) dirty confirmation strip, and move focus to safe `#agent-settings-keep-btn` (`aria-describedby="agent-settings-dirty-msg"`). |
| **Popover API + `interestfor` + Anchor Positioning** | Degraded-sidecar warning toggletip, disk-locked setting explanations, mode policy hints. | **Toggletips** (icon/warning buttons): `interestfor="<id>"` + `popovertarget="<id>"` + `popovertargetaction="show"` on `<button type="button">`, `<div id="<id>" popover="hint" role="tooltip">` immediately after trigger. **Action tooltips**: `interestfor` + `aria-describedby` (never `aria-expanded`). Never combine `popovertarget` and `commandfor` on the same button. Never move focus on interest (WCAG 3.2.1). **Explicit per-pair anchor binding:** Set `anchor-name: --agent-tip-<key>` on every trigger and `position-anchor: --agent-tip-<key>` on its tooltip inside `@supports (position-area: block-start)` alongside `inset: auto; margin: 0; position-area: block-start; position-try-fallbacks: flip-block, flip-inline;` (matching `panels.css:761,772`). | 1) **Safari 26 `(0,0)` prevention:** Safari 26 supports `@supports (position-area: block-start)` but lacks `interestfor`; calling bare `tip.showPopover()` without an anchor leaves tooltips at `(0,0)`. Always combine per-pair `anchor-name`/`position-anchor` CSS with `try { tip.showPopover({ source: trig }); } catch (_) { tip.showPopover(); }`, and apply fixed `getBoundingClientRect()` viewport-clamped placement when `!CSS.supports("position-area", "block-start")`. 2) **Host deduplication:** `qwegine` `actions.js:541,560` already installs document-level capturing `beforetoggle` (`hint`->`auto`) and `toggle` (`aria-expanded`) handlers; `platform.js` ONLY wires `interestfor` hover/focus 120 ms bridges on `#agent-root [interestfor]` triggers (stamped with `data-agent-interest-bound="1"` so re-renders never double-bind) and runs an idempotent `toggle` fallback ONLY when `typeof initInterestTooltips !== "function"` (standalone mode). |
| **Invoker Commands (`command` / `commandfor`)** | Modal triggers (`show-modal`, `close`, `request-close`), custom `--copy`, `--toggle-all`. | Always set `type="button"` on command buttons inside forms. Never mix `command="close"` with `<form method="dialog">` in the same dialog. Prefix custom commands with `--`. Listen with `{ capture: true }` on `#agent-root` (`command` does not bubble). Sync `aria-expanded`/`aria-pressed` explicitly. | Gate on `!("commandForElement" in HTMLButtonElement.prototype)`: shim `CommandEvent` and attach ONE delegated `click` listener on `#agent-root`. Call `event.stopPropagation()` before executing so `qwegine`'s `actions.js:524-533` document listener NEVER double-invokes `showModal()` (`InvalidStateError`). Guard `!target.open` before `showModal()`, `target.open` before `close()`, and for `request-close` call `typeof target.requestClose === "function" ? target.requestClose() : dispatchCancelThenClose(target)`. |
| **Native Disclosures (`<details>` / `<summary>`)** | Tool Execution Card body, Compactions history, Reasoning trace. | Place `<summary>` first. Never nest headings (`<h2>`–`<h4>`) or interactive `<button>` elements inside `<summary>` (place action buttons in a sibling header bar). Custom rotating chevron via `summary { list-style: none; }` + `::before`. Set **`interpolate-size: allow-keywords;`** on `details` (NOT on `::details-content`) and gate `block-size` transitions on `details::details-content` inside `@supports (interpolate-size: allow-keywords)` + `@media (prefers-reduced-motion: no-preference)`. | Zero JS required; degrades cleanly to instant open/close where `interpolate-size` is absent. |
| **Native `<meter>`, `<progress>`, `<search>`, `<datalist>`** | Context fill meter (`high="75"`), tool/compaction progress, Session Sidebar search landmark, Workspace Picker suggestions. | `<meter min="0" max="100" low="0" high="75" optimum="40">` paired with visible numeric label and `aria-valuetext`. `<search>` wraps sidebar filter form without redundant `role="search"`. | Baseline Widely Available; zero fallback required. |
| **CSS `@container`, Nesting & Logical Properties** | Responsive Agent shell, narrow tool cards, stacked approval buttons. | Define named containers ONLY on Agent-owned elements (`#agent-root` -> `agent-shell`, `.agent-main` -> `agent-main`, `.agent-tool-card` -> `agent-card`). Never touch `.card-panel`. Use native CSS nesting and logical properties (`inline-size`, `padding-inline`, `border-block-end`). | Baseline Widely Available on macOS 26+; default stacked layout remains usable even without container query matching. |
| **Component Authoring Pattern** | All 8 components under `assets/js/components/`. | **Lightweight Light-DOM Vanilla ES Factory Modules** (`createX(container, store, api, bridge)` returning `{ update, destroy }`). Shadow DOM custom elements are avoided so components inherit Qwegn `:root` CSS tokens, `markdown.js`/`highlight.js`/`mermaid.css` classes, shared `dialog:modal` rules, and same-tree `id` ARIA/invoker references (`commandfor`, `interestfor`, `aria-labelledby`, `<label for>`) without cross-shadow reference breakage. | Native ES modules; zero polyfills. |

### 3.3 Design Tokens, Contrast, Forced Colors, Reduced Motion & Live Regions

`agent.css` inherits Qwegn's `:root` tokens from `/ui/css/base.css` and scopes Agent-specific tokens strictly under `#agent-root` and `.agent-dialog` (zero global `*` resets):

| Token | Value | WCAG / Role |
| :--- | :--- | :--- |
| `--agent-ink-muted` | `#8b94a5` | `>= 5.8:1` on `--bg-card` (`#14171d`) and `--bg-elevated` (`#0e1014`) — upgrades Qwegn's `#6e7787` so all normal text exceeds WCAG 2.1 AA (`>= 4.5:1`). |
| `--agent-border-control` | `var(--border-control, rgba(255, 255, 255, 0.36))` | `3.36:1` on `--bg-card` (`#14171d`) and `3.32:1` on `--bg-elevated` (`#0e1014`) for input, select, button, and switch boundaries (WCAG 1.4.11). |
| `--agent-diff-add-bg` / `--agent-diff-add-ink` | `rgba(52, 211, 153, 0.14)` / `#6ee7b7` | Diff additions (`+` prefix always rendered in text). |
| `--agent-diff-del-bg` / `--agent-diff-del-ink` | `rgba(248, 113, 113, 0.15)` / `#fca5a5` | Diff deletions (`-` prefix always rendered in text). |
| `--agent-warn-bg` / `--agent-warn-ink` | `var(--prefill-soft)` / `#fbbf24` | `>= 8.4:1` amber warning text (paired with monochrome icon + text). |
| `--agent-target-min` | `28px` (`44px` under `@media (pointer: coarse)`) | WCAG 2.5.8 / mobile touch minimum target size via `min-block-size` / `min-inline-size` (with `16px` mobile form controls preventing iOS auto-zoom). |

#### Accessibility & Preference Invariants
- **Color Independence (WCAG 1.4.1):** Every status pill, `qwg_guard` badge, diff line, and 75% meter state pairs a distinct glyph (`●`/`✓`/`⚠`/`✕`/`🔒`/`⏱`/`+`/`-`), explicit text label, and color.
- **Forced Colors (`@media (forced-colors: active)`):**
  - Never set `forced-color-adjust: none` on text or controls.
  - Replace translucent surface differentiation with solid `border: 1px solid CanvasText` (`2px solid Highlight` on active session, selected radio, approval card, and `:focus-visible` via `outline: 2px solid Highlight; outline-offset: 2px;`).
  - Style `<meter>` track/fill and diff hunk borders with solid `CanvasText` / `Highlight` rules so indicators survive stripped backgrounds.
- **Reduced Motion:** Default to static state and opt in to animations/transitions strictly inside `@media (prefers-reduced-motion: no-preference)`. Never emit global `animation-duration: 0.01ms !important` in Agent CSS.
- **Dialog-Aware Live Regions (`platform.js`):**
  - Mount page-level `#agent-live-polite` (`aria-live="polite" aria-atomic="true" class="sr-only"`) and `#agent-live-assertive` (`role="alert" aria-atomic="true" class="sr-only"`) inside `#agent-root` (for non-modal updates).
  - Because `showModal()` makes all outside DOM `inert` (causing VoiceOver to drop external live-region updates — MWG `accessibility` §8 & §12), mount a dedicated internal `<p class="sr-only agent-dialog-live" role="status" aria-live="polite" aria-atomic="true"></p>` inside EVERY modal `<dialog>` (`#agent-settings-dialog`, `#agent-blob-dialog`, `#agent-undo-drift-dialog`).
  - `announce(message, urgency = "polite")` checks `document.querySelector("dialog:modal")`: while a modal dialog is open, writes to that dialog's `.agent-dialog-live` element; after `dialog.close()`, writes to `#agent-live-polite` / `#agent-live-assertive`. Always append `\u00A0` when repeating an identical message so VoiceOver announces consecutive repeats.

### 3.4 XSS Escaping & Namespaced Sanitizer Contract

| Data Source | Rendering Sink | Rule |
| :--- | :--- | :--- |
| Session titles, workspace paths, tool names, JSON args, `qwg_guard` reasons, `risk_summary`, error messages, `settings.json` values | `el.textContent = value` via `dom.js` `h()` | Zero `innerHTML`. Structurally XSS-proof. |
| Unified diffs (`diff_unified`), tool stdout/stderr (`output_inline`, `tool.output` SSE chunks), MCP raw outputs, full blob viewer modal | Line-by-line `document.createElement("span")` + `textContent` | Never pass raw tool output, diffs, or MCP responses through Markdown or `innerHTML`. |
| Assistant Markdown prose + `QWGMermaid` diagrams | `safeSetRenderedHtml(el, bridge.renderMarkdown(text, opts))` | Two-stage offline sanitization (detailed below). Zero raw `style` attribute permitted. |
| User media attachments | `<img src>` / `<video src>` | Allow ONLY same-origin `/v1/agent/blobs/<64-hex-sha256>` (validated `/^[0-9a-f]{64}$/`) or validated `data:image/(png\|jpeg\|webp\|gif);base64,` / `data:video/(mp4\|webm);base64,` (`02` §1.4 allowlist). Reject `image/svg+xml` and `text/html`. |

#### `safeSetRenderedHtml(el, rawHtml)` Exact Specification (`platform.js`)

1. **Pre-Sanitization Table-Alignment Rewrite (Zero Raw `style`):** Before sanitizing, rewrite ONLY exact `markdown.js` table cell alignment attributes (`<(th|td) style="text-align:(left|center|right);?">`) into `<$1 data-align="$2">` (styled via `agent-cards.css`: `th[data-align="center"], td[data-align="center"] { text-align: center; }`, etc.). Raw `style` is NEVER included in `AGENT_MD_SANITIZER`, eliminating CSS injection completely.
2. **Explicit Namespaced `AGENT_MD_SANITIZER` Config (W3C Sanitizer API):**
   - **HTML namespace (`HTML_NS = "http://www.w3.org/1999/xhtml"`):**
     - Elements: `a`, `blockquote`, `br`, `button`, `code`, `del`, `details`, `div`, `em`, `h1`, `h2`, `h3`, `h4`, `h5`, `h6`, `hr`, `input`, `li`, `ol`, `p`, `pre`, `span`, `strong`, `summary`, `table`, `tbody`, `td`, `th`, `thead`, `tr`, `ul`.
     - Per-element / allowed attributes: `class`, `hidden`, `aria-label`, `role`; `a`: `href`, `target`, `rel`; `ol`: `start`; `button`: `type`, `data-mermaid-action`; `div`: `data-mermaid-idx`, `data-mermaid-kind`, `data-zoom`, `data-base-width`; `th`/`td`: `data-align`; `input`: `type`, `disabled`, `checked`.
   - **SVG namespace (explicit `{ name, namespace: SVG_NS }` where `SVG_NS = "http://www.w3.org/2000/svg"`, required so `setHTML` does not strip `QWGMermaid` SVG elements into the HTML namespace):**
     - Elements: `svg`, `g`, `defs`, `marker`, `title`, `path`, `rect`, `circle`, `ellipse`, `line`, `polyline`, `polygon`, `text`, `tspan`.
     - Attributes: `viewBox`, `width`, `height`, `class`, `role`, `aria-label`, `id`, `x`, `y`, `x1`, `y1`, `x2`, `y2`, `cx`, `cy`, `r`, `rx`, `ry`, `dx`, `dy`, `d`, `points`, `transform`, `fill`, `fill-opacity`, `stroke`, `stroke-width`, `stroke-dasharray`, `stroke-linecap`, `stroke-linejoin`, `stroke-opacity`, `font-family`, `font-size`, `font-weight`, `text-anchor`, `markerWidth`, `markerHeight`, `refX`, `refY`, `orient`, `marker-start`, `marker-end`.
   - **Unconditionally dropped:** `<script>`, `<iframe>`, `<object>`, `<embed>`, `<foreignObject>`, `<use>`, `<animate*>`, `<set>`, `<style>`, all `on*` handlers, raw `style` attribute.
3. **Insertion & Safari Offline Fallback:**
   - If `'setHTML' in Element.prototype`: call `el.setHTML(rewrittenHtml, { sanitizer: AGENT_MD_SANITIZER })`.
   - Otherwise (Safari / WebKit): parse via `new DOMParser().parseFromString(rewrittenHtml, "text/html")`, recursively clone ONLY nodes matching the exact same HTML + SVG namespace/tag/attribute tables into a `DocumentFragment`, and call `el.replaceChildren(frag)`.
4. **Mandatory Post-Walk Validation (Runs on BOTH Native `setHTML` and Fallback Paths):**
   - For every `<a>`: validate `href` against `/^(https?:\/\/|mailto:|\/(?![\/\\])|#)/i` with zero ASCII control chars (`<= 0x1F` / `0x7F`); strip invalid `href`. When `target === "_blank"`, enforce `rel="noopener noreferrer"`; strip any other `target`.
   - For every `<input>`: keep ONLY if `type === "checkbox"` AND `hasAttribute("disabled")`, else `node.remove()`.
   - For every `<button>`: enforce `type="button"`.
   - For every SVG element with `marker-start` or `marker-end`: allow ONLY `/^url\(#[-A-Za-z0-9_:]+\)$/`, else `removeAttribute(...)`.

---

## 4. Reusable Component Specifications

### 4.1 Connection & Mode Status Bar (`components/status-bar.js`)

| Dimension | Specification |
| :--- | :--- |
| **Props / State** | Inputs from `store`: `connectionState` (`"starting"` \| `"agent-online"` \| `"reconnecting"` \| `"disconnected"` \| `"plain-chat-offline"` \| `"403-remote"`), `health` (`version`, `active_runs`, `engine.{reachable,model_loaded,model_name}`, `sidecar.{loaded,degraded,model_name,reason}`), `session.approval_mode` (`"read-only"` \| `"ask"` \| `"sandbox-auto"` \| `"auto"`), `modeUpdating` (bool). |
| **Modes & Disk `"auto"` Sentinel** | `<select id="agent-mode-select">` contains 3 user-selectable `<option>` values (`read-only`, `ask`, `sandbox-auto`) PLUS one disabled hidden sentinel `<option value="auto" disabled hidden>Auto (Disk)</option>`. When `session.approval_mode === "auto"`, setting `select.value = "auto"` truthfully displays `"Auto (Disk)"` alongside the `🔒 auto (disk)` pill, and picking `"read-only"`, `"ask"`, or `"sandbox-auto"` genuinely fires `change` to downgrade via `PATCH /v1/agent/sessions/:id`. During `PATCH`, locks select (`disabled` or `aria-disabled="true"`) and reverts `select.value = previousMode` on any `4xx`/`5xx` error. |
| **Degraded-Sidecar Pill** | Visible when `connectionState === "agent-online"` AND (`health.sidecar.degraded === true` OR `health.sidecar.loaded === false` OR live SSE `warning` `code: "SIDECAR_DEGRADED"` arrived). Uses explicit `anchor-name: --agent-tip-sidecar` on `#agent-sidecar-warn-btn` and `position-anchor: --agent-tip-sidecar` on `#agent-sidecar-warn-tip` (`popover="hint" role="tooltip"`), rendering `health.sidecar.reason` via `textContent`, plus `Load Decision…` button calling `bridge.openSwitchModelModal("decision")` (hidden when that host-bridge callback is absent, e.g., standalone mode). |
| **Bridge-Gated Actions** | Optional host-bridge buttons (`Plain Chat` via `bridge.switchToPlainChat`, `Load Decision…` via `bridge.openSwitchModelModal`) remain `hidden` whenever their host-bridge callback is unavailable so standalone mode renders zero dead controls. |
| **Post-Mount Disconnect UI** | If health poll or SSE fails after mount, updates `#agent-conn-pill` in place to `"Reconnecting…"` / `"Agent Disconnected"` and reveals inline `Retry` button inside the toolbar (keeping `#agent-mount-bar` hidden to prevent duplicate bars). |
| **ARIA & Keyboard** | Uses `<div class="agent-status-bar" role="toolbar" aria-label="Agent connection and policy controls">` (NOT `<header aria-label>` inside `<section>`). State transitions announce via `announce(...)`; toggletip closes on `Escape`. |
| **XSS Escaping** | `health.version`, `health.sidecar.reason`, and mode labels assigned strictly via `.textContent`. |

```html
<div class="agent-status-bar" role="toolbar" aria-label="Agent connection and policy controls">
  <div class="agent-status-group">
    <span id="agent-conn-pill" class="status-pill agent-conn-pill" data-state="agent-online">
      <span class="dot dot-active" aria-hidden="true"></span>
      <span class="agent-conn-glyph" aria-hidden="true">●</span>
      <span id="agent-conn-label">Agent Online</span>
    </span>
    <button id="agent-reconnect-btn" type="button" class="btn btn-sm" hidden>Retry</button>
    <span id="agent-sidecar-warn-wrap" class="agent-toggletip-wrap" hidden>
      <button id="agent-sidecar-warn-btn" type="button" class="agent-warn-pill"
              interestfor="agent-sidecar-warn-tip" popovertarget="agent-sidecar-warn-tip"
              popovertargetaction="show" aria-expanded="false">
        <span aria-hidden="true">⚠</span> Sidecar Off · Ask Fallback
      </button>
      <div id="agent-sidecar-warn-tip" popover="hint" role="tooltip" class="agent-tooltip">
        Decision sidecar not loaded; sandbox-auto falls back to ask for shell commands.
      </div>
      <button id="agent-load-sidecar-btn" type="button" class="btn btn-sm">Load Decision…</button>
    </span>
  </div>
  <div class="agent-status-controls">
    <label for="agent-mode-select" class="agent-field-label">Mode</label>
    <select id="agent-mode-select" name="approval_mode" class="select select-sm">
      <option value="auto" disabled hidden>Auto (Disk)</option>
      <option value="read-only">Read-Only</option>
      <option value="ask">Ask Every Action</option>
      <option value="sandbox-auto">Sandbox Auto</option>
    </select>
    <span id="agent-auto-disk-badge" class="knob-pill mono" hidden>
      <span aria-hidden="true">🔒</span> auto (disk)
    </span>
    <button id="agent-open-settings-btn" type="button" class="btn btn-sm"
            command="show-modal" commandfor="agent-settings-dialog">Agent Settings</button>
    <button id="agent-switch-plain-btn" type="button" class="btn btn-sm">Plain Chat</button>
  </div>
</div>
```

### 4.2 Session Sidebar & 1-Click Browser Chat Importer (`components/sidebar.js`)

| Dimension | Specification |
| :--- | :--- |
| **Props / State** | Inputs: `sessions[]` (ordered by `updated_at DESC`), `nextCursor`, `activeSessionId`, `filterQuery`, `archivedView` (bool; archived-panel mode), `collapsed`, `localImportCandidates[]` (read-only parse of `localStorage["qwg.webui.chats.v1"]` via `bridge.readLocalChatSessions()`), `importState` (`"idle"` \| `"importing"` \| `"done"` \| `"error"`). |
| **Session Grouping & Compact Rows** | Sessions render inside a unified flush split-pane (`gap: 0`, fluid `clamp(232px, 18cqw, 300px)` sidebar column with `1px` hairline divider against the conversation pane; the conversation pane always takes all remaining shell width) as collapsible rows inside `<ul id="agent-session-list">`: a default **Chats** group (sessions without a `project_id`) is always rendered **first** with a chat-bubble icon and a "New Chat" action, followed by one row per project (chevron + name + git-branch pill; workspace path as `title` tooltip). Each conversation renders as a compact single-line row (status glyph + truncated title + compact age like `now`/`5m`/`3h`/`2d`), swapping the age for hover/focus actions (`Open in new tab` `<a href="?session=<id>" target="_blank" rel="noopener noreferrer">`, an `Archive`/`Unarchive` icon button from `components/session-item.js`, and `×` delete). Group collapse state persists per group id (`userToggledProjects`); a group containing the active session starts expanded. The Chats group's `+` action always creates a project-less session; the header `+ New` creates a session in the active session's project, or in the active project when no session is selected. |
| **Per-Project Pagination** | Each project group lazily loads its own keyset-paged session list via `GET /v1/agent/sessions?project_id=<id>&limit=50` when expanded (`components/project-pages.js`), independent of the global flat list, with a per-group `Load more` button while `next_cursor` is non-null. Pages are cached per (project, Runs-filter signature) and kept in sync with the flat list (create/delete/move/status updates) so groups never go stale; title/`workspace_root` search filtering stays client-side over the loaded page. The Chats group continues to render from the global flat list. |
| **Archived Panel & Undo Toast** | The `Archived` toggle chip (`#agent-sidebar-archived-chip`, `aria-pressed`, beside the `Runs` chip) flips the sidebar into archived mode: the list fetches `GET /v1/agent/sessions?only_archived=true` (+ debounced `q`), renders flat rows (no project grouping) with an `Unarchive` action, and the panel title switches to `Archived`. Archiving from the active view issues `PATCH {archived:true}`, optimistically removes the row, and shows a 6-second undo toast (`components/archive-ui.js`) whose `Undo` button re-issues `PATCH {archived:false}`; unarchiving refetches the current view. Archived rows never render in the active list. |
| **Archived Session Banner** | While `activeSession.status === "archived"`, `createArchivedBanner` (mounted above the transcript in the main panel) shows a read-only banner — "This conversation was archived <relative time> — unarchive to continue" — with an `Unarchive` button (`PATCH {archived:false}`); composer `Send` is disabled and `submitComposerOrQueue` is guarded, with `409 SESSION_ARCHIVED` as the server backstop. |
| **Deep-Linking (`?session=<id>`)** | Loading the UI with `?session=<id>` hydrates that exact session instead of the latest (falling back to latest with a non-blocking toast on `404`). Selecting or creating a session syncs `?session=<id>` via `history.replaceState` while preserving pathname and hash (e.g. `/ui/?session=<id>#agent`). Both sidebar hover pop-out links and the conversation header `New Tab` link open any conversation in a separate browser tab using standard `<a target="_blank" rel="noopener noreferrer">` semantics (native middle-click/right-click support). |
| **Sidebar Behavior & Focus Transfer** | Collapsible `<aside id="agent-sidebar">` (`@container agent-shell (max-width: 820px)` stacks sidebar into compact top region). When `#agent-collapse-sidebar-btn` collapses `#agent-sidebar` (`hidden = true`), `#agent-expand-sidebar-btn` (mounted in `.agent-main` header bar with `aria-expanded="false" aria-controls="agent-sidebar"`) becomes visible and immediately receives `.focus()`. Clicking `#agent-expand-sidebar-btn` reveals `#agent-sidebar`, hides the expand button, and transfers focus back to `#agent-collapse-sidebar-btn`. `<search>` wraps `<input type="search">` filtering sessions by title or `workspace_root` (queries `GET /v1/agent/sessions?q=` when `nextCursor != null`). Delete uses 2-step arm confirm and calls `DELETE /v1/agent/sessions/:id`. Both sidebar toggles render as `.agent-icon-btn` icon buttons carrying the CSP-safe `panel-left-close`/`panel-left-open` SVG glyphs (`iconSvg` in `js/dom.js`) instead of text glyphs, keeping the collapse/expand icons vertically aligned with adjacent controls. Below a 280px sidebar width, the head controls (`+ New`, `+ Project`, `All`) render icon-only via the `agent-sidebar` container query (`.agent-btn-icon` shown / `.agent-btn-label` hidden), and a hover-revealed divider grip (`.agent-collapse-grip`, chevron-left SVG at the sidebar column edge) toggles collapse with the same focus transfer. |
| **Unified Dock Count Pills (Automations & MCP Servers)** | The sidebar bottom docks (Automations dock header and MCP Servers panel header) render count pills on one shared soft-neutral baseline (999px pill, `1px rgba(255,255,255,0.1)` border, `rgba(255,255,255,0.05)` background, 10.5px, `#cdd4e0`): the MCP Servers pill reads `ready/active ready`; the Automations dock badge adopts the same neutral rest look through the scoped `.agent-auto-dock-title > .agent-auto-badge` override and tints with the `data-tone` StatePill pair only when state is meaningful (`running` accent, `ok`, `warn` paused, `error`), while transcript automation cards keep their fully tinted StatePill pairs. The Automations badge `title` tooltip carries the full sentence (e.g. `3 of 5 automations enabled · 1 running`); forced-colors mode keeps the `1px CanvasText` border. Below a 280px sidebar width the MCP pill hides its ` ready` unit word (`.agent-mcp-ready-word`), and both dock header rows wrap instead of clipping. |
| **1-Click Browser Importer (Projected & Batched)** | Detects non-empty sessions in `qwg.webui.chats.v1` whose `id` is not yet in `qwg.agent.imported_chat_ids.v1`. Before sending `POST /v1/agent/sessions/import`, **strictly projects** every session onto the canonical `02` §1.4 import DTO (`id`, `title`, `systemPrompt`, `workspacePath`, `params: { temperature, reasoningEffort }`, `messages: [{ id, role, content, reasoning, toolCalls, toolCallId, toolName, images: [{ name, dataUrl }], videos: [{ name, dataUrl }], createdAt }]`, `createdAt`, `updatedAt`), stripping all UI-only keys (`presetId`, `harnessEnabled`, `useMemoryPackHarness`, `isStreaming`, `isRaw`, `usage`, `elapsedMs`, `requestId`, `decisionRoute`, `error`, extra `params.*`). Packs projected sessions into sequential **`<= 24 MiB`** JSON POST batches (safely below `02`'s `32 MiB` limit; if a single session exceeds `24 MiB`, drops oversized `images`/`videos` on that session with a visible warning). Records ONLY `imported[].source_id` and `skipped[].source_id` into `qwg.agent.imported_chat_ids.v1`. NEVER mutates or deletes `qwg.webui.chats.v1`. |
| **ARIA & Keyboard** | `<aside aria-label="Agent sessions">`, `<search aria-label="Filter agent sessions">`, `<ul role="list">` (restores Safari list semantics under `list-style: none`), active item button carries `aria-current="page"`. Delete button uses disambiguated `aria-label="Delete session <title>"`. Import completion announces totals via `announce(...)`. |
| **XSS Escaping** | Session titles, `workspace_root`, import warnings, and counts inserted strictly via `.textContent`. |

```html
<aside id="agent-sidebar" class="card-panel agent-sidebar" aria-label="Agent sessions">
  <div class="agent-sidebar-head">
    <h2 class="panel-title">Sessions</h2>
    <div class="agent-sidebar-actions">
      <button id="agent-new-session-btn" type="button" class="btn btn-primary btn-sm">+ New</button>
      <button id="agent-collapse-sidebar-btn" type="button" class="agent-icon-btn"
              aria-label="Collapse sessions sidebar" aria-expanded="true" aria-controls="agent-sidebar"
              title="Collapse sessions sidebar"><svg viewBox="0 0 24 24" width="14" height="14" fill="none" stroke="currentColor" stroke-width="1.8" aria-hidden="true"><rect x="3" y="3" width="18" height="18" rx="2"/><path d="M9 3v18"/><path d="m14 9-3 3 3 3"/></svg></button>
    </div>
  </div>
  <search aria-label="Filter agent sessions">
    <label for="agent-session-filter" class="sr-only">Filter sessions</label>
    <input id="agent-session-filter" name="q" type="search" class="input select-sm"
           placeholder="Filter sessions…" autocorrect="off" autocapitalize="none" spellcheck="false" />
  </search>
  <ul id="agent-session-list" class="agent-session-list" role="list"></ul>
  <div id="agent-import-card" class="agent-import-card" hidden>
    <p id="agent-import-summary" class="agent-import-summary"></p>
    <div class="agent-import-actions">
      <button id="agent-import-btn" type="button" class="btn btn-primary btn-sm">Import Browser Chats</button>
      <button id="agent-import-dismiss-btn" type="button" class="btn btn-sm">Dismiss</button>
    </div>
  </div>
</aside>
```

### 4.3 Workspace Picker & 1-Click "Authorize for Engine Vault" Banner (`components/workspace-bar.js`)

| Dimension | Specification |
| :--- | :--- |
| **Props / State** | Inputs: `session.workspace_root`, `session.vault_authorized`, `session.status`, `recentWorkspaces[]`, `settings.locked.allowed_workspace_roots[]`, `validationResult`, `authorizing` (bool). |
| **Workspace Picker & Busy Guard** | `<form id="agent-workspace-form">` with `<input type="text" list="agent-workspace-datalist" autocorrect="off" autocapitalize="none" spellcheck="false">`, contextual `Apply` submit button (`#agent-workspace-apply-btn`, `hidden` whenever `wsInput.value.trim() === lastSyncedWorkspace`, shown only while the user has unsaved typed edits; `Escape` reverts and re-hides `Apply`, `Enter` submits with `createIfMissing: true`), `Change…` (`#agent-workspace-browse-btn` — OS folder picker with native New Folder, replaces primary `workspace_root`), and `+ Add Folder…` (`#agent-attach-folder-btn` — attaches a secondary `additional_roots` folder alongside the workspace inside Seatbelt). When `session.status` is `running` or `awaiting_approval`, sets `aria-disabled="true"` + `aria-describedby="agent-ws-busy-hint"` on `#agent-workspace-apply-btn` AND short-circuits the `submit` handler in JS (`if (btn.getAttribute("aria-disabled") === "true") { e.preventDefault(); return; }`). On valid submit: calls `POST /v1/agent/workspaces/validate` (`{ path }`), auto-creating missing directories via `POST /v1/agent/workspaces/create` when typed; on `!agent_allowed || !exists || !is_dir`, sets `aria-invalid="true"` + `deny_reason` in `#agent-ws-error` (`role="alert"`); otherwise calls `PATCH /v1/agent/sessions/:id` (`{ workspace_root: canonical_path }`). Includes `Mount Vault…` button calling `bridge.openMemoryPackModal(workspaceRoot)` when that bridge callback exists and `vault_authorized === true`. |
| **"Authorize for Engine Vault" Banner** | Visible when the Engine settings bridge (`bridge.fetchFreshEngineSettings` + `bridge.saveEngineSettings`) is available AND `session.workspace_root != ""` AND `session.vault_authorized === false` (also triggered dynamically by SSE `warning` `code: "VAULT_UNAUTHORIZED"`). Clicking `Authorize for Engine Vault`: (1) fetches a **fresh** `GET /v1/settings` via `bridge.fetchFreshEngineSettings()` (never posting stale cache), (2) appends canonical `session.workspace_root` into `allowedWorkspaceRoots` (deduped, enforcing Qwegn's 32-entry cap), (3) sends `POST /v1/settings` via `bridge.saveEngineSettings(updated)` (skipping `#settings-form-host` re-render if `#settings-dirty-badge` is visible so unsaved Qwegn Settings edits survive), (4) re-calls `POST /v1/agent/workspaces/validate` to verify `vault_authorized === true`, hides banner, and announces `"Workspace authorized for Engine Vault"`. |
| **ARIA & Keyboard** | Explicit `<label for="agent-workspace-input">Workspace</label>`; error linked via `aria-describedby="agent-ws-error"`. Banner uses `<div role="region" aria-label="Engine Vault authorization">`. |
| **XSS Escaping** | `canonical_path`, `deny_reason`, and `<option>` values set exclusively via `.textContent` / `.value`. |

```html
<div class="agent-workspace-bar">
  <div class="agent-main-head">
    <button id="agent-expand-sidebar-btn" type="button" class="agent-icon-btn"
            aria-label="Expand sessions sidebar" aria-expanded="false" aria-controls="agent-sidebar"
            title="Expand sessions sidebar" hidden><svg viewBox="0 0 24 24" width="14" height="14" fill="none" stroke="currentColor" stroke-width="1.8" aria-hidden="true"><rect x="3" y="3" width="18" height="18" rx="2"/><path d="M9 3v18"/><path d="m14 9 3 3-3 3"/></svg></button>
    <h2 id="agent-main-heading" class="sr-only">Agent Conversation</h2>
  </div>
  <form id="agent-workspace-form" class="agent-workspace-form" aria-label="Workspace selection">
    <label for="agent-workspace-input" class="agent-field-label">Workspace</label>
    <input id="agent-workspace-input" name="workspace_root" type="text"
           list="agent-workspace-datalist" class="input mono select-sm agent-ws-input"
           placeholder="/Users/you/Developer/project"
           autocorrect="off" autocapitalize="none" spellcheck="false" />
    <datalist id="agent-workspace-datalist"></datalist>
    <div class="agent-workspace-picker-btns">
      <button id="agent-workspace-apply-btn" type="submit" class="btn btn-primary btn-sm" hidden>Apply</button>
      <button id="agent-workspace-browse-btn" type="button" class="btn btn-sm">Change…</button>
      <button id="agent-attach-folder-btn" type="button" class="btn btn-sm">+ Add Folder…</button>
      <button id="agent-vault-mount-btn" type="button" class="btn btn-sm" hidden>Mount Vault…</button>
    </div>
  </form>
  <span id="agent-ws-busy-hint" class="sr-only">Stop the active turn before changing workspace.</span>
  <p id="agent-ws-error" class="agent-field-error" role="alert" hidden></p>
  <div id="agent-vault-auth-banner" class="agent-vault-auth-banner" role="region" aria-label="Engine Vault authorization" hidden>
    <span class="agent-banner-text"><span aria-hidden="true">⚠</span> Workspace not authorized in Qwegn Engine for Vault v2 / .qwcache.</span>
    <button id="agent-vault-auth-btn" type="button" class="btn btn-primary btn-sm">Authorize for Engine Vault</button>
  </div>
</div>
```

### 4.4 Tool Execution Card, Streaming Blob Viewer & Hash-Checked Undo (`components/tool-card.js`)

| Dimension | Specification |
| :--- | :--- |
| **Props / State** | Inputs from `ToolRunDTO` (`02` §1.4): `id` (UUIDv7), `tool_call_id`, `message_id`, `source` (`"builtin"` \| `"mcp"`), `server_name`, `tool_name`, `args`, `guard_verdict` (`"allow"` \| `"confirm"` \| `"deny"` \| `"skipped"`), `guard_confidence`, `guard_reason`, `guard_red_line`, `guard_degraded`, `status` (`"pending_approval"` \| `"running"` \| `"succeeded"` \| `"failed"` \| `"denied"` \| `"cancelled"` \| `"timed_out"`), `exit_code`, `error_code`, `output_inline` (`<= 64 KiB`), `output_blob_id` (sha256 \| null), `output_bytes`, `edited_path`, `edit_action` (`"create"` \| `"modify"` \| `"delete"`), `diff_unified`, `before_blob_id`, `after_blob_id`, `undoable` (bool), `undone_at`, `started_at`, `finished_at`, plus `sessionStatus`. |
| **Layout & Disclosure** | `<article class="agent-tool-card">` with two sibling rows: (1) `.agent-tool-head` containing status glyph + text badge (`Running`, `Succeeded`, `Failed`, `Denied`, `Cancelled`, `Timed Out`, `Awaiting Approval`), monospace `tool_name`, target summary, duration, `error_code` pill if present, and action buttons (`View Full Output`, `Undo Edit`, `Stop` while the run is `running`) OUTSIDE `<summary>`; (2) `<details class="agent-tool-details">` with `<summary>Diff &amp; Output</summary>`. Never nest headings or buttons inside `<summary>`. |
| **Unified Diff Renderer** | For `edit_file` when `diff_unified != null`: renders line-by-line via `createElement("div")` + `textContent` inside `<div class="agent-diff-scroll" role="region" tabindex="0" aria-label="Unified diff for <edited_path>">`. Every row renders explicit prefix glyph (`+`, `-`, ` `, `@@`) + tabular line numbers + line text so diff meaning survives Forced Colors. |
| **`<= 8 KiB` Preview & Full Blob Modal** | Inline `<details>` preview caps `output_inline` (or live `tool.output` buffer) at **`<= 8,192` bytes** (4 KiB head + truncation marker + 3.5 KiB tail). When `output_blob_id != null` OR `output_bytes > 8192`, shows `View Full Output` opening shared `<dialog id="agent-blob-dialog" closedby="any" aria-labelledby="agent-blob-title">` (with internal `.agent-dialog-live` region). **Blob-backed path (`output_blob_id != null`):** validates `/^[0-9a-f]{64}$/` before calling `GET /v1/agent/blobs/:sha256?offset=0&limit=1048576` with `AbortController`; reads `X-Blob-Total-Bytes` and `X-Blob-Has-More` response headers; decodes sequential `ArrayBuffer` slices using ONE persistent streaming `new TextDecoder("utf-8")` with `{ stream: hasMore }` so multi-byte UTF-8 characters spanning `1 MiB` slice boundaries never corrupt; exposes `Load Next 1 MiB` button when `hasMore === true` and `<a href="/v1/agent/blobs/<sha256>?download=1" download>` for full download (`<= 16 MiB`). **Inline-only path (`output_blob_id == null && output_bytes > 8192`):** displays `output_inline` via `codeEl.textContent` and binds `Download` to a client-side `URL.createObjectURL(new Blob([output_inline], { type: "text/plain;charset=utf-8" }))` revoked in the dialog `close` listener. Includes wrap toggle (`aria-pressed`) and `Copy` (`command="--copy" commandfor="agent-blob-code"`). |
| **Hash-Checked Undo, Busy Guard & `409` Drift Confirm** | Shows `Undo Edit` ONLY when `tool_name === "edit_file" && undoable === true && undone_at === null`. While `sessionStatus` is `running` or `awaiting_approval`, sets `aria-disabled="true"` + `aria-describedby="agent-undo-busy-hint"` and short-circuits clicks in JS (`if (btn.getAttribute("aria-disabled") === "true") return;`). For `run_shell`, renders static text `"Shell filesystem changes cannot be undone automatically."` While a tool run has `status === "running"`, the card also renders a `Stop` button (`btn btn-sm btn-danger`, title "Stop this command and the agent turn") that calls `POST /v1/agent/sessions/:id/stop` — killing the running command's process group and cancelling the turn, the immediate interrupt for a stalled shell command. Clicking `Undo Edit` sends `POST /v1/agent/tool-runs/:id/undo` (`{ "force": false }`). On `200 OK`: marks `✓ Undone` and announces `"Restored <rel_path>"`. On `409 SESSION_BUSY`: announces `"Stop the active turn before undoing edits."` On `409 UNDO_DRIFT_CONFLICT` (`error.details: { rel_path, expected_sha256, actual_sha256 }`, where `actual_sha256` may be `null` if deleted externally): opens `<dialog id="agent-undo-drift-dialog" closedby="closerequest" aria-labelledby="agent-undo-drift-title">` (with internal `.agent-dialog-live`) showing `rel_path` and truncated expected vs actual SHA-256 (or `"<deleted>"` when `actual_sha256 === null`), plus `<form method="dialog">` buttons `<button value="cancel" autofocus>Cancel</button>` and `<button value="force" class="btn-danger">Force Restore</button>`. On `close`, checks `dialog.returnValue === "force"`, resets `dialog.returnValue = ""`, and calls `POST .../undo` with `{ "force": true }`. |
| **ARIA & Keyboard** | Scrollable diff and `<pre>` output blocks carry `tabindex="0"` + `role="region"` + `aria-label`. Running state renders `<progress class="agent-inline-progress" aria-label="Running <tool_name>"></progress>`. |
| **XSS Escaping** | `args`, `diff_unified`, `output_inline`, SSE `tool.output` chunks, blob slices, `edited_path`, and MCP JSON render strictly via `.textContent`. Zero `innerHTML`. |

```html
<article class="agent-tool-card" data-tool-run-id="..." data-status="succeeded">
  <div class="agent-tool-head">
    <div class="agent-tool-meta">
      <span class="agent-status-badge is-succeeded"><span aria-hidden="true">✓</span> Succeeded</span>
      <code class="agent-tool-name mono">edit_file</code>
      <span class="agent-tool-target mono">internal/store/db.go</span>
      <span class="agent-tool-duration mono">12 ms</span>
    </div>
    <div class="agent-tool-actions">
      <button type="button" class="btn btn-sm" data-tool-action="view-blob" data-run-id="...">View Full (24 KiB)</button>
      <button type="button" class="btn btn-sm" data-tool-action="undo-edit" data-run-id="...">Undo Edit</button>
    </div>
  </div>
  <details class="agent-tool-details">
    <summary class="agent-tool-summary">Unified diff (modify) &amp; output preview</summary>
    <div class="agent-tool-body">
      <div class="agent-diff-scroll" role="region" tabindex="0" aria-label="Unified diff for internal/store/db.go"></div>
      <pre class="agent-tool-output mono" role="region" tabindex="0" aria-label="Tool output preview"><code></code></pre>
    </div>
  </details>
</article>
```

### 4.5 Inline Approval Gate Card (`components/approval-card.js`)

| Dimension | Specification |
| :--- | :--- |
| **Props / State** | Inputs from `ApprovalDTO` (`02` §1.4): `id`, `session_id`, `tool_run_id`, `tool_name`, `args_preview`, `decision` (`"pending"` \| `"approved_once"` \| `"approved_session"` \| `"denied"` \| `"expired"`), `can_approve_session` (bool — server-computed: true ONLY when `!guard_red_line` and tool is `edit_file`, MCP, AST-simple `run_shell`, or strictly literal `CompoundSimple` `&&`/`;` chain), `approval_scopes` (array of `{ level: "exact" | "subcommand", pattern }` — selectable session scopes, present when `can_approve_session === true`), `prior_approvals` (optional integer — count of prior `approved_once` decisions for the same target in this session), `risk_summary`, `guard_verdict` (`"allow"` \| `"confirm"` \| `"deny"` \| `"skipped"`), `guard_confidence` (number \| null), `guard_reason` (string \| null), `guard_red_line` (bool), `guard_degraded` (bool), `created_at`, `decided_at`, `expires_at`. Local state: `submitting` (bool), `remainingSec` (1 s countdown interval cleared on resolve/unmount). |
| **Visual & Policy Surface** | Renders inline beneath the awaiting turn. Displays: (1) Warning heading `<h3 class="agent-approval-title">` (`h2` is `.agent-main`'s heading -> valid non-skipping hierarchy) + `tool_name` + countdown (`Expires in 04:55`), (2) `risk_summary` + `qwg_guard` verdict badge (`guard_verdict` + `guard_confidence` to 2 decimals or `—`; explicit `⚠ Sidecar Degraded` badge when `guard_degraded === true`; `✕ Red-Line` badge when `guard_red_line === true`) + `guard_reason`, (3) `args_preview` in `<pre role="region" tabindex="0"><code>` via `textContent`, (4) Optional repeat-approval promotion nudge (`.agent-approval-nudge`) when `can_approve_session === true && prior_approvals >= 2`, (5) Optional unchecked-by-default `"Save for this repo"` checkbox (`.agent-approval-persist`) when `can_approve_session === true && origin !== "automation"`, sending `persist: "workspace"` with `approve_session`, (6) Buttons: `Approve Once` (`approve_once`), when a `subcommand` scope is present: `Approve Exact` (`approve_session`, with `title` naming the exact pattern) + `Allow “<pattern>” (Session)` (`approve_session`, `scope: "subcommand"` + `data-approval-scope="subcommand"`), otherwise `Approve Session` (`approve_session`), and `Deny` (`deny`, `btn-danger`). When `prior_approvals >= 2`, the recommended session button carries `.is-promoted`. |
| **Submission & Expiry Races** | On click: short-circuits in JS if `btn.getAttribute("aria-disabled") === "true"` or `submitting === true`; sets `submitting = true`, applies `aria-disabled="true"` + `aria-describedby="approval-submitting-<id>"` (NOT `disabled`, preserving focus), and calls `POST /v1/agent/approvals/:id` with `{ decision, scope? }` (`scope` sent only by the subcommand button). When countdown reaches `0`, OR server returns `409 APPROVAL_EXPIRED` / `409 APPROVAL_ALREADY_RESOLVED`, OR SSE emits `approval.resolved`, switches card to read-only resolved badge (`✓ Approved Once`, `✓ Approved Session`, `✕ Denied`, `⏱ Expired`), clears timer, and announces via `announce(...)`. |
| **ARIA & Keyboard** | Uses `<section class="agent-approval-card" aria-labelledby="approval-title-<id>">` (NO redundant `role="region"`). NEVER steals focus mid-typing (WCAG 3.2.1); announces `"Approval required for <tool_name>: <risk_summary>"` via `#agent-live-assertive` and renders a sticky `"Jump to pending approval"` button above the composer when scrolled out of view (clicking scrolls card into view and focuses its `tabindex="-1"` `<h3>`). |
| **XSS Escaping** | `tool_name`, `args_preview`, `risk_summary`, and `guard_reason` rendered strictly via `.textContent`. |

```html
<section class="agent-approval-card" aria-labelledby="approval-title-019b2e8c">
  <div class="agent-approval-head">
    <h3 id="approval-title-019b2e8c" class="agent-approval-title" tabindex="-1">
      <span aria-hidden="true">⚠</span> Approval Required · <code class="mono">run_shell</code>
    </h3>
    <span class="agent-approval-timer mono" data-expires-at="2026-12-16T22:56:11.000Z">Expires in 04:55</span>
  </div>
  <div class="agent-guard-row">
    <span class="agent-guard-badge is-confirm"><span aria-hidden="true">⚠</span> Guard: confirm · 0.88</span>
    <span class="agent-guard-reason">Mutates git repository history</span>
  </div>
  <pre class="agent-approval-payload mono" role="region" tabindex="0" aria-label="Proposed tool arguments"><code></code></pre>
  <div class="agent-approval-actions">
    <button type="button" class="btn btn-primary btn-sm" data-approval-decision="approve_once">Approve Once</button>
    <button type="button" class="btn btn-sm" data-approval-decision="approve_session" title='Allow "git push origin main" for this session'>Approve Exact</button>
    <button type="button" class="btn btn-sm" data-approval-decision="approve_session" data-approval-scope="subcommand">Allow “git push” · Session</button>
    <button type="button" class="btn btn-danger btn-sm" data-approval-decision="deny">Deny</button>
  </div>
  <span id="approval-submitting-019b2e8c" class="sr-only">Submitting decision…</span>
</section>
```

### 4.6 Context Meter, Compactions Disclosure & Paused Rail Banner (`components/context-meter.js`)

| Dimension | Specification |
| :--- | :--- |
| **Props / State** | Inputs from `SessionDTO` + `compactions[]`: `session.last_prompt_tokens`, `session.context_budget`, `session.compaction_threshold_ratio` (default `0.75`), `session.status`, `session.pause_reason` (`"max_steps"` \| `"repeated_tool_errors"` \| null), `session.step_count`, `session.max_steps`, `session.interrupted_on_restart` (bool), `compacting` (bool), `compactions[]` (`id`, `covers_through_seq`, `summary_text`, `fallback_used`, `archived_count`, `tokens_before`, `tokens_after`, `created_at`). |
| **Context Meter & `0`-Budget Guard** | Native `<meter id="agent-ctx-meter" min="0" max="100" low="0" high="75" optimum="40">` (syncing `high` to `Math.round(compaction_threshold_ratio * 100)`). **Zero-budget guard:** when `!(session.context_budget > 0)`, renders `— / —` in `#agent-ctx-readout`, sets `meter.value = 0`, sets `aria-valuetext="Context budget unavailable"`, and hides the warning badge (never renders `NaN%` or `Infinity%`). When `context_budget > 0`, computes `pct = Math.min(100, Math.round((last_prompt_tokens / context_budget) * 100))`, displays `<used> / <budget> · <pct>%`, and shows `⚠ Auto-Compact` badge at `pct >= high`. Includes `Compact Now` button (`POST /v1/agent/sessions/:id/compact`), disabled when `session.status` is `running` or `awaiting_approval` or `compacting === true`; clicking it while disabled surfaces a toast hint instead of silently no-oping, and a `noop` response (`tokens_before == tokens_after`, nothing persisted) surfaces a "Nothing to compact" toast and never marks transcript messages as summarized. |
| **Compactions Disclosure** | Native `<details id="agent-compactions-disclosure">` visible when `compactions.length > 0`. `<summary>` shows `Compactions (<N>)`. Opening renders `<ol>` listing `Through seq #<covers_through_seq> · <tokens_before> -> <tokens_after> tok · <archived_count> archived`, `Sidecar` vs `Deterministic Fallback` pill (`fallback_used`), timestamp, and `summary_text` via `textContent`. Scroll history stays non-destructive (`ADR-004`). |
| **Paused Rail Banner (25-Step / 3-Error)** | Visible when `session.status === "paused"`. Renders above composer (`role="status"`) stating exact `pause_reason`: `"Paused after reaching <step_count>/<max_steps> tool steps"` (`max_steps`) or `"Paused after consecutive identical tool errors"` (`repeated_tool_errors`). Actions: `Continue` (`POST /v1/agent/sessions/:id/continue` -> `202`) and `Edit Prompt` (focuses `#agent-composer-input`). |
| **Interrupted-on-Restart Banner** | Visible when `session.interrupted_on_restart === true`. Renders dismissible notice (`role="status"`): `"Previous run was interrupted on daemon restart; cancelled tools remain in transcript."` Cleared automatically on next `POST .../turns`. |
| **ARIA & Keyboard** | `<meter>` sets `aria-valuetext`. Compaction completion announces `"Context compacted from <before> to <after> tokens"` via `announce(...)`. |
| **XSS Escaping** | `summary_text`, token counts, and banner strings inserted strictly via `.textContent`. |

```html
<div class="agent-context-strip">
  <div class="agent-context-row">
    <label for="agent-ctx-meter" class="agent-field-label">Context</label>
    <div class="agent-meter-wrap" style="--compact-threshold: 75%;">
      <meter id="agent-ctx-meter" class="agent-ctx-meter" min="0" max="100" low="0" high="75" optimum="40" value="43"
             aria-valuetext="14,200 of 32,768 tokens (43%)"></meter>
      <span class="agent-meter-tick" aria-hidden="true"></span>
    </div>
    <span id="agent-ctx-readout" class="mono agent-ctx-readout">14,200 / 32,768 · 43%</span>
    <span id="agent-ctx-warn" class="agent-warn-badge" hidden><span aria-hidden="true">⚠</span> Auto-Compact</span>
    <button id="agent-compact-btn" type="button" class="btn btn-sm">Compact Now</button>
  </div>
  <details id="agent-compactions-disclosure" class="agent-compactions-disclosure" hidden>
    <summary class="agent-compactions-summary">Compactions (<span id="agent-compactions-count">0</span>)</summary>
    <ol id="agent-compactions-list" class="agent-compactions-list"></ol>
  </details>
  <div id="agent-restart-banner" class="agent-restart-banner" role="status" hidden>
    <span>Previous run interrupted on daemon restart; cancelled tools remain in history.</span>
    <button id="agent-restart-dismiss-btn" type="button" class="btn btn-sm">Dismiss</button>
  </div>
  <div id="agent-paused-banner" class="agent-paused-banner" role="status" hidden>
    <span id="agent-paused-text"></span>
    <div class="agent-paused-actions">
      <button id="agent-continue-btn" type="button" class="btn btn-primary btn-sm">Continue</button>
      <button id="agent-focus-composer-btn" type="button" class="btn btn-sm">Edit Prompt</button>
    </div>
  </div>
</div>
```

### 4.7 Independent Agent Settings Drawer (`components/settings-drawer.js`)

| Dimension | Specification |
| :--- | :--- |
| **Props / State** | Server snapshot from `GET /v1/agent/settings` (`{ ergonomic, locked, locked_keys, settings_path, updated_at }`), local draft state, `isDirty` (bool), `saving` (bool), `fieldErrors` map. |
| **Editable Ergonomic Keys (`PATCH /v1/agent/settings`)** | Flat JSON payload containing ONLY changed keys from `ergonomic` (`02` §1.4 & §5.5): (1) `default_approval_mode` — `<fieldset>` with 3 explicitly linked `<input type="radio" id>` + `<label for>` pairs (`read-only`, `ask`, `sandbox-auto`). When disk config has `default_approval_mode === "auto"` (under `locked.allow_auto_mode === true`), renders an explicit read-only indicator inside the `<fieldset>` (`🔒 Active from disk: auto — select a mode below to downgrade`) and omits `default_approval_mode` from `PATCH` unless the user selects one of the 3 UI radios. (2) `max_steps_per_turn` (`1..100`, default `25`). (3) `max_consecutive_tool_errors` (`1..10`, default `3`). (4) `compaction_threshold_ratio` (displayed as `50–90%`, serialized as `0.50..0.90`, default `0.75`). (5) `tool_timeout_seconds` (`5..600`, default `60`). (6) `scratch_ttl_days` (`1..90`, default `7`). (7) `default_reasoning_effort` (`inherit` \| `auto` \| `off` \| `low` \| `medium` \| `high` \| `xhigh`). (8) `default_temperature` (empty -> explicit `null`, else `0.0..2.0`). (9) `default_system_prompt` (`<textarea>`, `<= 32,768` bytes). (10) `ask_auto_allow_readonly` — "Permissions & Sandbox" switch (default on): when enabled, `ask`-mode commands proven read-only by AST analysis skip the approval prompt (red-lines, deny/ask rules, and sensitive paths still require approval). |
| **Disk-Locked Security Policy (Read-Only)** | Separate `<fieldset class="agent-locked-fieldset">` with short `<legend>Security Policy (Disk-Locked)</legend>` and a helper row below `<legend>` containing a `🔒 Read-Only` pill and `?` toggletip (`interestfor="agent-locked-tip"` + `popovertarget="agent-locked-tip"` + `anchor-name: --agent-tip-locked`). Lists every key in `locked_keys`: `engine_url`, `allow_auto_mode`, `shell_env_allowlist`, `tool_rules`, `allowed_workspace_roots`, `sandbox_extra_read_paths`, and `approval_ttl_seconds`. Includes `Copy Path` (`command="--copy" commandfor="agent-settings-path"`). UI NEVER includes any key in `locked_keys` in `PATCH`; handles `403 SETTING_LOCKED` defensively inside the dialog's internal `.agent-dialog-live` region. |
| **Full Access Toggle (`allow_full_access`)** | The "Permissions & Sandbox" section carries a "Full Access (Unsandboxed)" switch bound to the disk policy key `locked.allow_full_access`, the only locked key intentionally PATCH-able (flat `allow_full_access` key in the patch body). Turning it ON reveals an inline confirmation bar (`#agent-confirm-full-access`, Cancel autofocused, danger-styled Enable button) directly beneath the switch instead of a nested modal; Cancel reverts the switch and returns focus. Turning it OFF while the disk default mode is `full-access` downgrades the mode select to `sandbox-auto` so the save stays coherent. The server audit-logs every flip (`allow_full_access toggled via settings API`). |
| **Validation, Internal Live Region & Dirty Cancel Guard** | Validates on `blur` (if edited) and on `submit`; clears field error on `input`. Applies `:user-invalid`, `aria-invalid="true"`, and `aria-describedby`. Save/error feedback announces via the dialog's internal `<p class="sr-only agent-dialog-live" role="status" aria-live="polite">` while open (never dropped as `inert`), and announces externally only after `close()`. On `Close` (`command="request-close"`) or `Escape` (`cancel` event): if `isDirty`, runs `if (e.cancelable) e.preventDefault();`, removes `inert` from `#agent-settings-dirty-bar`, sets `data-visible="true"` (space-reserved via `visibility`, zero layout shift), and focuses safe `#agent-settings-keep-btn` (`aria-describedby="agent-settings-dirty-msg"`). While clean, `#agent-settings-dirty-bar` carries `inert` + `data-visible="false"`. |
| **ARIA & Keyboard** | `<dialog id="agent-settings-dialog" class="agent-drawer-dialog" closedby="none" aria-labelledby="agent-settings-title">` with `<h1 id="agent-settings-title">Agent Settings</h1>`. `autofocus` on `Close`; browser returns focus to `#agent-open-settings-btn` on close. |
| **XSS Escaping** | `settings_path`, locked allowlist entries, rule globs, and validation errors inserted strictly via `.textContent` or `.value`. |

```html
<dialog id="agent-settings-dialog" class="agent-drawer-dialog" closedby="none" aria-labelledby="agent-settings-title">
  <div class="agent-drawer-sheet">
    <p id="agent-settings-live" class="sr-only agent-dialog-live" role="status" aria-live="polite" aria-atomic="true"></p>
    <div class="agent-drawer-head">
      <h1 id="agent-settings-title" class="agent-drawer-title">Agent Settings</h1>
      <button id="agent-settings-close-btn" type="button" class="btn btn-sm"
              command="request-close" commandfor="agent-settings-dialog" autofocus>Close</button>
    </div>
    <p class="agent-settings-path-row">
      <code id="agent-settings-path" class="mono">~/.qwg/agent/settings.json</code>
      <span class="agent-copy-wrap">
        <button type="button" class="btn btn-sm" command="--copy" commandfor="agent-settings-path"
                aria-label="Copy Agent settings file path">Copy Path</button>
        <span class="agent-copy-tip" role="status"></span>
      </span>
    </p>
    <form id="agent-settings-form" novalidate>
      <fieldset class="agent-settings-group">
        <legend>Default Tool Mode</legend>
        <p id="agent-settings-auto-note" class="agent-locked-note mono" hidden>
          <span aria-hidden="true">🔒</span> Active from disk: auto — select a mode below to downgrade.
        </p>
        <div class="agent-radio-row">
          <input id="agent-opt-mode-readonly" type="radio" name="default_approval_mode" value="read-only" />
          <label for="agent-opt-mode-readonly">Read-Only</label>
        </div>
        <div class="agent-radio-row">
          <input id="agent-opt-mode-ask" type="radio" name="default_approval_mode" value="ask" />
          <label for="agent-opt-mode-ask">Ask Every Action</label>
        </div>
        <div class="agent-radio-row">
          <input id="agent-opt-mode-sandbox" type="radio" name="default_approval_mode" value="sandbox-auto" />
          <label for="agent-opt-mode-sandbox">Sandbox Auto (Default)</label>
        </div>
      </fieldset>
      <fieldset class="agent-settings-group">
        <legend>Loop, Compaction &amp; Defaults</legend>
        <!-- Explicitly linked <label for> + <input/select/textarea id> for:
             max_steps_per_turn, max_consecutive_tool_errors, compaction_threshold_ratio (%),
             tool_timeout_seconds, scratch_ttl_days, default_reasoning_effort,
             default_temperature, default_system_prompt -->
      </fieldset>
      <fieldset class="agent-settings-group agent-locked-fieldset">
        <legend>Security Policy (Disk-Locked)</legend>
        <div class="agent-locked-head">
          <span class="knob-pill mono"><span aria-hidden="true">🔒</span> Read-Only</span>
          <button id="agent-locked-info-btn" type="button" class="agent-info-btn"
                  interestfor="agent-locked-tip" popovertarget="agent-locked-tip"
                  popovertargetaction="show" aria-label="Why security policy keys are locked" aria-expanded="false">?</button>
          <div id="agent-locked-tip" popover="hint" role="tooltip" class="agent-tooltip">Edit ~/.qwg/agent/settings.json on disk or via CLI to change trust policy. Browser HTTP PATCH cannot escalate security keys.</div>
        </div>
        <dl id="agent-locked-policy-list" class="agent-locked-dl"></dl>
      </fieldset>
      <div id="agent-settings-dirty-bar" class="agent-dirty-confirm" data-visible="false" inert>
        <span id="agent-settings-dirty-msg">Unsaved changes will be lost.</span>
        <button id="agent-settings-discard-btn" type="button" class="btn btn-danger btn-sm"
                aria-describedby="agent-settings-dirty-msg">Discard</button>
        <button id="agent-settings-keep-btn" type="button" class="btn btn-sm"
                aria-describedby="agent-settings-dirty-msg">Keep Editing</button>
      </div>
      <div class="agent-drawer-foot">
        <button id="agent-settings-save-btn" type="submit" class="btn btn-primary btn-sm">Save Settings</button>
      </div>
    </form>
  </div>
</dialog>
```

### 4.8 Transcript Stream & IME-Safe Composer (`components/transcript.js`)

| Dimension | Specification |
| :--- | :--- |
| **Props / State** | Inputs: `session`, `messages[]`, `toolRunsById`, `pendingApprovals[]`, `liveTurn` (`{ turn_id, step, reasoning, content, active_tool_run_ids, started_at } \| null`), `pendingAttachments[]`, `autoFollowScroll` (bool), `reasoningOpenById` (map preserving user `<details>` toggle state across re-renders). |
| **All 6 `message_parts` Kinds (`02` §3.3)** | Renders every persisted part in `seq` order: (1) `text`: user messages via `.textContent` (`white-space: pre-wrap`), assistant messages via `safeSetRenderedHtml(el, bridge.renderMarkdown(text_body, { streaming }))`; (2) `reasoning`: collapsed-by-default `<details class="md-thinking">` preserving user `toggle` state in `reasoningOpenById`, body via `.textContent`; (3) `tool_call`: resolves matching `ToolRunDTO` in `toolRunsById` and mounts `tool-card.js` (plus `approval-card.js` if pending); (4) `tool_result`: linked summary badge referencing its `tool-card.js` instance (never duplicating raw 64 KiB output); (5) `blob`: validates `blob_id` (`/^[0-9a-f]{64}$/`) and renders a small thumbnail button (`.agent-media-thumb`, zoom-in cursor, `<= 96px` tall) wrapping an `<img>` (`alt` required) or `<video muted playsinline preload="metadata">` pointing to `/v1/agent/blobs/<sha256>`; clicking opens a shared lightbox `<dialog class="agent-dialog agent-media-lightbox">` (filename caption, `Close` button, Esc/backdrop dismiss) showing the full-size `<img>` or `<video controls autoplay muted playsinline>`; (6) `error`: escaped error callout box (`textContent`) with `✕` glyph. |
| **Compaction State Indicators** | Messages with `compaction_state === "summarized"` or `"dropped"` remain readable in scroll history (`ADR-004`) and carry a subtle muted badge (`Compacted · in summary` or `Compacted · archived`) so users see which historical turns are folded into `compactions`. |
| **Question Card Anchoring** | Question cards mount at the chronological position of the assistant message that requested them (question `tool_run_id` → `ToolRunDTO.message_id` via `splitQuestionsByAnchor`), so answered tiles flow up in place as later turns accumulate instead of sticking to the history tail. Anchors missing from `messages[]` (unresolved or undone) fall back to the trailing bucket after resolved approvals; first-pending announcements remain once per question id. |
| **Streaming Patcher & Scroll Latch** | Buffers `assistant.delta` chunks (`channel: "reasoning" | "content"`) and patches the active live turn in place at `<= 60 Hz` via `requestAnimationFrame` (zero full-transcript DOM rebuilds). Matches Qwegn `chat.js` scroll latching (`wheel` upward or manual `scroll` unlocks `autoFollowScroll`, revealing `#agent-scroll-bottom-btn` `↓ Latest`; scrolling within `48 px` of bottom re-latches). Shows sticky `"Jump to pending approval"` button above composer whenever a pending approval card intersects out of view. |
| **Composer, Attachments & Effort** | `<form id="agent-composer-form">` with `<textarea id="agent-composer-input">`. **IME-safe submit:** `keydown` submits on `Enter` ONLY when `!e.isComposing && e.keyCode !== 229 && !e.shiftKey && !busy`. **Attachments:** `<input type="file">` + paste/drop accepts ONLY `02` §1.4 allowlist (`image/png`, `image/jpeg`, `image/webp`, `image/gif`, `video/mp4`, `video/webm`), caps at **max `8` attachments per turn**, and enforces `<= 16 MiB` decoded cap per attachment before base64 encoding; shows non-blocking warning when `bridge.getDashboardSnapshot().model.capabilities` lacks `"vision"`. **Effort selector:** `<select id="agent-effort-select">` (`inherit` \| `auto` \| `off` \| `xhigh` \| `high` \| `medium` \| `low`) saves via `PATCH /v1/agent/sessions/:id` (`{ params: { reasoning_effort } }`), never on `POST .../turns`. **Stop button:** calls `POST /v1/agent/sessions/:id/stop` (visible when `session.status` is `running` or `awaiting_approval`). **Decisions handoff:** completed assistant turns include `Decisions →` button calling `bridge.openDecisionsWithPrefill(text, images)`. |
| **Session Context Pill** | The composer dock renders a persistent `#agent-session-context` pill above the approval dock and status strip showing the session's current git branch (`⎇ <branch>`) or linked worktree (`⎇ <branch> · wt:<name>`), sourced from the session DTO's `git_branch`/`git_worktree` (server-resolved from the workspace `.git`/HEAD, worktree-pointer aware, and overridden by the session's active `run_shell` `cwd` worktree when one is tracked); updates live via the `session.context` SSE event (`02` §1.5) when the agent moves between the workspace root and a linked worktree; hidden for non-git workspaces; the full workspace path is available via the `title` tooltip. |
| **ARIA & Keyboard** | Transcript scroll container sets `aria-live="off"` (avoids token-by-token screen reader spam); turn completion and errors announce via `announce(...)`. `<textarea>` uses explicit `<label for="agent-composer-input" class="sr-only">Message Agent</label>`. |
| **XSS Escaping** | User text, reasoning traces, errors, attachment filenames, and streaming reasoning deltas use `.textContent`; assistant Markdown passes exclusively through `safeSetRenderedHtml(...)`. |

```html
<div class="agent-transcript-wrap">
  <div id="agent-transcript" class="agent-transcript" aria-live="off"></div>
  <button id="agent-jump-approval-btn" type="button" class="btn btn-primary btn-sm agent-jump-approval-btn" hidden>
    <span aria-hidden="true">⚠</span> Jump to Pending Approval
  </button>
  <button id="agent-scroll-bottom-btn" type="button" class="btn btn-sm chat-scroll-bottom-btn"
          aria-label="Jump to latest messages" hidden>↓ Latest</button>
</div>
<form id="agent-composer-form" class="agent-composer" aria-label="Agent message composer">
  <div id="agent-attachments-strip" class="chat-attachments-strip" hidden></div>
  <label for="agent-composer-input" class="sr-only">Message Agent</label>
  <textarea id="agent-composer-input" name="content" rows="3" class="input chat-composer-input"
            placeholder="Ask the agent to inspect, edit, or run tests… (Enter to send, Shift+Enter for newline)"></textarea>
  <div class="chat-composer-bar">
    <div class="chat-composer-left">
      <input id="agent-file-input" type="file" accept="image/png,image/jpeg,image/webp,image/gif,video/mp4,video/webm" multiple hidden />
      <button id="agent-attach-btn" type="button" class="btn btn-sm">Attach Media</button>
      <span id="agent-composer-status" class="panel-sub mono">Ready</span>
    </div>
    <div class="chat-composer-right">
      <label for="agent-effort-select" class="chat-effort-label">Effort</label>
      <select id="agent-effort-select" name="reasoning_effort" class="select select-sm">
        <option value="inherit">Default</option>
        <option value="auto">Auto</option>
        <option value="off">Off</option>
        <option value="xhigh">Extra High</option>
        <option value="high">High</option>
        <option value="medium">Medium</option>
        <option value="low">Low</option>
      </select>
      <button id="agent-stop-btn" type="button" class="btn btn-danger btn-sm" hidden>Stop</button>
      <button id="agent-send-btn" type="submit" class="btn btn-primary btn-sm">Send</button>
    </div>
  </div>
</form>
```

---

## 5. REST & SSE Protocol Mapping (`/v1/agent/*`)

All routes, DTOs, error codes, and SSE event names match `docs/specs/02-protocols-storage-and-security.md` 1:1. Every `POST`/`PATCH` call sends `Content-Type: application/json`, `X-Request-ID` (`req_<rand>`, ASCII `[A-Za-z0-9._:-]`, max 48 chars), and `X-Session-ID` on session routes.

### 5.1 REST Endpoints -> UI Actions

| Endpoint | UI Trigger | Request Body / Params | Response DTO & Error Handling (`02` §1.2, §1.4) |
| :--- | :--- | :--- | :--- |
| `GET /v1/agent/health` | Lazy tab activation, reconnect, 15 s poll while Agent tab is active. | — | `200`: HealthDTO (`sidecar.{loaded,degraded,reason}`). `503 AGENT_STARTING` -> `starting` (retry 3×, honor `Retry-After`). `403 REMOTE_FORBIDDEN`/`ORIGIN_FORBIDDEN` -> `403-remote`. `503 AGENT_DISABLED`/`AGENT_UNAVAILABLE`/`401`/net err -> `plain-chat-offline`. |
| `GET /v1/agent/settings` | Open Agent Settings drawer + initial workspace hint. | — | `200`: `{ ergonomic, locked, locked_keys, settings_path, updated_at }`. |
| `PATCH /v1/agent/settings` | Settings drawer `Save Settings`. | Flat JSON with changed `ergonomic` keys only | `200`: updated SettingsDTO; clears `isDirty`; announces in `#agent-settings-live`. `400 INVALID_REQUEST` / `403 SETTING_LOCKED` -> inline error. |
| `POST /v1/agent/workspaces/validate` | Workspace Picker `Set` + post-Vault-auth re-check. | `{ path }` | `200`: `{ canonical_path, exists, is_dir, agent_allowed, vault_authorized, deny_reason }`. |
| `GET /v1/agent/sessions` | Initial mount, post-import, create/delete, sidebar search, per-project group pagination, `Archived` chip toggle. | `?include_archived=false&only_archived=false&limit=50&cursor=&q=&project_id=` | `200`: `{ sessions: SessionSummaryDTO[], next_cursor: string \| null }`. |
| `POST /v1/agent/sessions` | Sidebar `+ New` button. | `{ title?, workspace_root?, approval_mode?, system_prompt?, model_id?, params? }` | `201`: full `SessionDetail` wrapper (`{ session, messages: [], tool_runs: [], pending_approvals: [], compactions: [], live_turn: null, snapshot_seq: 0, ring_oldest_seq: 0 }`). Prepends session, hydrates directly, and opens SSE stream (`?after=0`). |
| `POST /v1/agent/sessions/import` | `Import Browser Chats` button (batched `<= 24 MiB`/POST). | `{ source: "qwg.webui.chats.v1", skip_existing: true, sessions: [projected...] }` | `200`: `{ imported[], skipped[], warnings[] }`. Persists only `imported`+`skipped` IDs; never mutates `qwg.webui.chats.v1`. |
| `GET /v1/agent/sessions/:id` | Session select, reload hydration, `sync.required` recovery. | — | `200`: `{ session, messages, tool_runs, pending_approvals, compactions, live_turn, snapshot_seq, ring_oldest_seq }`. (`snapshot_seq` captured server-side before SQLite + `live_turn` read.) |
| `PATCH /v1/agent/sessions/:id` | Rename title, change `approval_mode`, apply `workspace_root`, change `params.reasoning_effort`, archive. | `{ title?, workspace_root?, approval_mode?, system_prompt?, params?, archived?: bool }` *(never unconstrained `status`)* | `200`: `{ session: SessionDTO }`. Handles `409 SESSION_BUSY`, `403 WORKSPACE_DENIED`, `403 SETTING_LOCKED`. |
| `DELETE /v1/agent/sessions/:id` | Sidebar delete button. | — | `200`: `{ deleted: true, session_id }`. Removes from sidebar, aborts its SSE stream, selects next session. |
| `POST /v1/agent/sessions/:id/turns` | Composer `Send` (IME-safe `Enter`). | `{ content, attachments?: [{ mime, name, data_base64 }] (<= 8, <= 16 MiB each), idempotency_key? }` | `202`: `{ session_id, turn_id, user_message, status: "running", snapshot_seq }`. Reconciles optimistic bubble; rolls back on `400`/`409 SESSION_BUSY`/`409 SESSION_ARCHIVED`/`409 IDEMPOTENCY_CONFLICT`/`413`. |
| `POST /v1/agent/sessions/:id/continue` | Paused Rail Banner `Continue` button. | `{}` or `{ extra_steps }` | `202`: `{ session_id, turn_id, status: "running", snapshot_seq }`. On `409 SESSION_NOT_PAUSED`/`409 SESSION_ARCHIVED`, re-hydrates snapshot. |
| `POST /v1/agent/sessions/:id/stop` | Composer `Stop` button (explicit cancel ONLY — never on tab close). | `{}` | `200`: `{ session_id, stopped, status: "idle" }`. |
| `POST /v1/agent/sessions/:id/compact` | Context Meter `Compact Now` button. | `{}` or `{ keep_tail_count }` | `200`: `{ compaction, prompt_tokens_before, prompt_tokens_after, fallback_used, archived_count, noop }`. Handles `409 SESSION_BUSY`/`409 SESSION_ARCHIVED`. On 5xx or network interruption the button surfaces a "continues server-side" toast instead of a failure toast (the detached compaction completes via SSE `compaction.completed`). |
| `POST /v1/agent/approvals/:id` | `Approve Once`, `Approve Session`, `Approve Exact`, `Allow “<scope>” (Session)`, `Deny` (with optional `"Save for this repo"` checkbox). | `{ decision: "approve_once" \| "approve_session" \| "deny", scope?: "exact" \| "subcommand", persist?: "session" \| "workspace" }` | `200`: `{ approval: ApprovalDTO }`. `400 INVALID_REQUEST` on unknown scope/persist, automation `persist: "workspace"`, or non-derivable subcommand scope. `409 APPROVAL_EXPIRED` / `APPROVAL_ALREADY_RESOLVED` -> immutable resolved/expired card. |
| `POST /v1/agent/tool-runs/:id/undo` | `Undo Edit` button / Drift modal `Force Restore`. | `{ force: false \| true }` | `200`: `{ tool_run_id, rel_path, edit_action, restored_blob_id, undone_at, forced }`. `409 UNDO_DRIFT_CONFLICT` -> drift confirm modal. `409 SESSION_BUSY` / `UNDO_UNSUPPORTED` -> toast/announcement. |
| `GET /v1/agent/blobs/:sha256` | Full Blob Viewer modal (`?offset=&limit=`) or Download (`?download=1`) or media preview. | `?offset=0&limit=1048576` or `?download=1` | Slice returns `X-Blob-Total-Bytes` + `X-Blob-Has-More`; decoded via persistent streaming `TextDecoder("utf-8")`. Download returns `Content-Disposition: attachment` (`<= 16 MiB`). |

### 5.2 Reload Hydration & `fetch()` + `ReadableStream` SSE Replay (`api.js`)

Agent UI MUST NOT use `new EventSource(...)` because WHATWG `EventSource.onerror` hides HTTP status codes (`429`, `401`, `403`, `503`), hides `Retry-After`, and cannot send `X-Request-ID` / `X-Session-ID`. Instead, `api.js` implements a compact (`~110` lines) `fetch()` + `ReadableStream` SSE client (matching `qwegine` `chat.js:673`) with `AbortController`:

1. **Hydrate Snapshot:** Call `GET /v1/agent/sessions/:id`. Server captures `snapshot_seq` BEFORE reading SQLite + `live_turn`. Populate `session`, `messages`, `tool_runs`, `pending_approvals`, `compactions`, and `live_turn`; set `watermarkSeq = response.snapshot_seq`.
2. **Open Streaming Fetch:**
   ```text
   GET /v1/agent/sessions/<id>/events?after=<watermarkSeq>
   Headers: Accept: text/event-stream, X-Request-ID: <reqId>, X-Session-ID: <id>
   (On reconnect after receiving >= 1 event, also send Last-Event-ID: <watermarkSeq>, which takes precedence over ?after=.)
   Credentials: same-origin | Signal: abortController.signal
   ```
   Explicit `?after=0` replays `seq > 0` (never silently drops events `1..N` emitted between snapshot and stream open).
3. **Explicit HTTP Status Branching (Before Reading Body):**
   - `200 OK` (`Content-Type: text/event-stream`): parse SSE frames with one streaming `TextDecoder("utf-8")` (`id:`, `event:`, multi-line `data:`, ignore `: keepalive`, dispatch on blank line). Ignore frames with `seq <= watermarkSeq`; advance `watermarkSeq = ev.seq`. Reset retry backoff.
   - `429 SSE_QUOTA_EXCEEDED`: read `Retry-After` header (default `2 s`), pause auto-reconnect behind capped backoff, and show non-blocking banner `"Live stream paused (max 8 concurrent Agent tabs)"` + manual `Reconnect` button.
   - `401 UNAUTHORIZED`: stop reconnecting; update `status-bar.js` to `"Auth required"`.
   - `403 REMOTE_FORBIDDEN` / `403 ORIGIN_FORBIDDEN`: stop reconnecting; transition to `403-remote` fallback.
   - `404 SESSION_NOT_FOUND`: stop reconnecting; refresh session list.
   - `503` / network drop (not aborted): exponential backoff (`500 ms -> 1 s -> 2 s -> 4 s -> 8 s`, honoring `Retry-After`), reconnecting with `Last-Event-ID: <watermarkSeq>`; after 3 failures show inline `"Agent Disconnected"` + `Retry` in `status-bar.js`.
4. **Ring Overflow / Restart Recovery:** On SSE `sync.required` (`reason: "ring_overflow" | "daemon_restarted"`), abort the stream, re-run Step 1 (`GET /v1/agent/sessions/:id`), and reconnect from the fresh `snapshot_seq`.
5. **Tab Switch / Unload Hygiene:** `onAgentTabDeactivated()` and `beforeunload` call `abortController.abort()` ONLY — they NEVER call `POST .../stop`, leaving active Seatbelt shells untouched.

### 5.3 Exact 17 SSE Events -> UI Reducer Mapping (`02` §1.5)

| SSE `event:` Name | Data Fields Consumed by UI | Store Mutation & DOM Patch |
| :--- | :--- | :--- |
| `session.status` | `status`, `pause_reason`, `step_count`, `max_steps`, `last_prompt_tokens`, `context_budget` | Updates sidebar status badge, Composer `Send`/`Stop` state, Workspace/Undo busy guards, Context Meter, and Paused Rail Banner. |
| `turn.started` | `turn_id`, `user_message_seq`, `step` | Initializes `live_turn`, enables `Stop`, clears `interrupted_on_restart` banner. |
| `assistant.delta` | `turn_id`, `channel` (`"reasoning"` \| `"content"`), `delta` | Appends to `live_turn.reasoning` or `live_turn.content`; schedules `requestAnimationFrame` in-place DOM patch preserving scroll latch and `<details>` reasoning state. |
| `assistant.message` | `turn_id`, `message` (`MessageDTO`) | Commits durable assistant turn (`safeSetRenderedHtml` + closed-fence `QWGMermaid`) and clears `live_turn` buffers for that step. |
| `tool.started` | `turn_id`, `tool_run` (`ToolRunDTO`) | Appends Tool Execution Card with `<progress>` indicator and tool arguments. |
| `tool.output` | `turn_id`, `tool_run_id`, `stream` (`"stdout"` \| `"stderr"`), `chunk`, `truncated` | Appends escaped chunk via `textContent` into bounded `<= 8 KiB` live preview buffer (`rAF`-throttled). |
| `tool.completed` | `turn_id`, `tool_run` (`ToolRunDTO`) | Replaces progress with final status badge (`succeeded`/`failed`/`denied`/`cancelled`/`timed_out`), unified diff, `View Full Output`, and hash-checked `Undo Edit`. |
| `tool.undone` | `tool_run_id`, `rel_path`, `edit_action`, `undone_at`, `forced` | Updates matching Tool Execution Card to `✓ Undone` across all open tabs. |
| `approval.requested` | `turn_id`, `approval` (`ApprovalDTO`) | Mounts Inline Approval Gate Card (gating `Approve Session` on `can_approve_session`), starts `expires_at` countdown, announces via `#agent-live-assertive`, shows sticky jump pill if off-screen. |
| `approval.resolved` | `approval_id`, `tool_run_id`, `decision`, `resolved_at` | Transitions approval card to immutable resolved/expired badge and clears countdown timer. |
| `compaction.started` | `prompt_tokens`, `context_budget`, `trigger` | Sets `compacting = true`, disables `Compact Now`, displays compaction progress indicator. |
| `compaction.completed` | `compaction` (`CompactionDTO`), `prompt_tokens_before`, `prompt_tokens_after`, `fallback_used`, `archived_count` | Appends to `compactions` disclosure list, updates Context Meter, clears `compacting`, announces via `announce(...)`. |
| `turn.completed` | `turn_id`, `finish_reason`, `step_count`, `usage` | Finalizes turn metrics, clears `live_turn`, reveals Paused Rail Banner if `finish_reason` is `max_steps` or `repeated_tool_errors`. |
| `turn.stopped` | `turn_id`, `reason` (`"user_stop"` \| `"timeout"` \| `"shutdown"`) | Clears `live_turn`, disables `Stop`, announces stop reason via `announce(...)`. |
| `warning` | `code` (`"SIDECAR_DEGRADED"` \| `"INJECTION_SCREENED"` \| `"EPISODIC_CAP_REACHED"` \| `"VAULT_UNAUTHORIZED"`), `message`, `details` | Activates degraded-sidecar pill (`SIDECAR_DEGRADED`), 1-click Vault auth banner (`VAULT_UNAUTHORIZED`), or inline non-blocking warning callout (`INJECTION_SCREENED`, `EPISODIC_CAP_REACHED`). |
| `error` | `turn_id`, `code`, `message`, `retryable` | Renders escaped error callout on active turn and announces via `#agent-live-assertive`. |
| `sync.required` | `reason` (`"ring_overflow"` \| `"daemon_restarted"`), `current_seq` | Aborts SSE fetch, re-runs `GET /v1/agent/sessions/:id`, and reconnects from fresh `snapshot_seq`. |

### 5.4 Optimistic vs. Server-Authoritative State Rules

| State Domain | Optimistic Allowed? | Authoritative Source & Rollback Rule |
| :--- | :---: | :--- |
| User message bubble on `Send` | Yes (`pending` visual state) | Reconciled with server `user_message` on `202` / `turn.started`; removed and restored into composer input on `4xx`/`5xx`. |
| Session title rename | Yes | Reverted to previous title + toast on `PATCH` error. |
| Approval decision (`Approve` / `Deny`) | Button lock only (`aria-disabled="true"` + JS guard) | **Server-authoritative.** Card resolves only on `200`/`409` or SSE `approval.resolved`. |
| Tool approval mode (`read-only` / `ask` / `sandbox-auto`) | No | **Server-authoritative.** `<select>` locks during `PATCH` and reverts on error; `"auto"` displays via disabled hidden sentinel. |
| Workspace path & Vault authorization | No | **Server-authoritative.** Requires `POST /v1/agent/workspaces/validate` + `PATCH` (and fresh `GET` -> `POST /v1/settings` for Vault). |
| Undo edit (`edit_file`) | Spinner lock only (`aria-disabled="true"` when busy) | **Server-authoritative.** Requires SHA-256 `after_blob_id` match; `409 UNDO_DRIFT_CONFLICT` forces explicit drift modal. |
| Agent settings (`settings.json`) | Draft form state only | **Server-authoritative.** Snapshot updates only on `PATCH /v1/agent/settings` `200`; `locked_keys` stay read-only. |
| Context tokens, `compactions`, `status` | No | **Server-authoritative.** Driven solely by `SessionDTO` and SSE events. |

---

## 6. Verification Checklist (Phase 2 UI Done Gate)

1. **Qwegn Parity:** Run `make lint && make test` in `qwegine` (`QWModernWebPlatformParityTests`, `DashboardRendererParityTests`, `QWChatStreamingUXTests`, `QWServerSecurityHardeningTests`, `Scripts/lint_dead_code.py --check-webui --strict`) with zero failures.
2. **Offline & Cap Gate (`qwegn-agent`):** `scripts/lint_webui.py` verifies every file under `internal/ui/assets/` is `<= 800` lines, has `0` external `https://`/`http://` URLs (exempting W3C XML namespace constants), `0` inline `on*=` attributes, `0` unsafe `innerHTML` sinks, `0` raw `style` in `SanitizerConfig`, and `0` unused CSS selectors/JS exports.
3. **Browser & Safari 26 Compatibility Gate:** Verify in Safari 26 (macOS 26), Chrome, and Firefox: tooltips anchor next to triggers (never `(0,0)`), `command` buttons open modals once (zero `InvalidStateError`), `dialog.agent-drawer-dialog:modal` pins flush right at `100dvh`, `QWGMermaid` SVG diagrams render intact (`.md-mermaid-source` remains `hidden`) after `safeSetRenderedHtml`, and `<select id="agent-mode-select">` truthfully displays `Auto (Disk)` and downgrades cleanly.
4. **Keyboard, Contrast & Screen Reader Gate:** Full keyboard-only traversal (`Tab`, `Shift+Tab`, `Enter`, `Space`, `Escape`, Arrow keys on tablist) with collapse<->expand sidebar focus transfer, in-dialog live announcements (`#agent-settings-live`), non-focus-stealing approval alerts, WCAG 4.5:1 text / 3:1 non-text contrast, Forced Colors readability, and `prefers-reduced-motion: reduce` static state.
5. **Reload, Streaming & Security Gate:** Reload mid-`run_shell` and verify lossless `fetch`+`ReadableStream` SSE replay (`?after=` / `Last-Event-ID`), `429` `Retry-After` handling, multi-byte UTF-8 blob slice decoding, `<= 24 MiB` projected `qwg.webui.chats.v1` import, inert text rendering of `<script>`/`<img onerror>`/`style=` XSS payloads in Markdown/diffs/tool output/MCP, and `403 REMOTE_FORBIDDEN` fallback to `localStorage` plain chat.

---

## Secrets Vault WebUI Addendum (Spec 08)
- **Settings → Secrets Vault** (`components/settings-vault.js`, `js/api-secrets.js`, `css/agent-vault.css`): blind write-only Add/Rotate (`type="password"`, `autocomplete="new-password"`, zero reveal toggle, immediate input wipe), Edit Policy (with widening auto-disable warning), Audit Log drawer (last 50 sanitized entries), Delete confirmation, and Keychain/File/Locked status badge with Time Machine warning.
- **Plain Environment Variables (Non-Secret)** (`components/settings-subviews.js`): relabeled from `Environment Variables`, removed draft `Show`/`Hide` reveal toggle and byte-length display, synced `FORBIDDEN_ENV_KEYS`, and added callout linking to Secrets Vault.
- **Blind Secret Entry Card** (`components/secret-entry-card.js`, `components/secret-entry-mount.js`): inline chronological card for `tool.secret_request` / `pending_secret_requests` with `120s` countdown, Enter New / Use Existing tabs, and Grant Once / Grant for Session / Deny actions.
- **Composer Paste Hint** (`components/secret-entry-mount.js`): non-blocking credential-prefix warning offering one-click jump to Settings → Secrets Vault.
- **Automations Secret Bindings** (`components/automations-form.js`, `components/automations-inspector.js`): native checkbox multi-select disabling `allow_unscreened_webhook` when bound, plus `Secret · candidate` grant promotion display.
- **v2 UX Updates (Schema v8):**
  - `components/workspace-bar.js`: `Mount Vault…` renamed **`Memory Pack…`**, always visible whenever a workspace folder is set (auto-authorizing Engine Vault first inside `Qwegn.app` or guiding CLI indexing standalone).
  - `components/automations-drawer.js`: **`+ New Automation`** (guided plain-English setup + Pre-Save Review) is now primary; manual JSON form demoted to **`Manual…`**.
  - `components/vault-presets.js`, `settings-vault.js`, `secret-entry-card.js`, `secret-entry-mount.js`: support all 6 exposure modes (`http`, `http_basic`, `http_hmac`, `totp`, `pipe_fd`, `env`); secrets created inside a session (inline `Secret Required` card or proactive **`+ Add Session Secret`** paste form) are strictly `scope: "session"` and cascade-deleted with the session.

---

## Challenger Persona & Anti-Anchoring WebUI Addendum (Schema v10)
- **Design Challenger Preset & Plan-Mode Exit Coordination** (`components/composer-toolbar.js` `activateSessionPreset`, `components/transcript.js`): exposes built-in `design-challenger` (`Design Challenger`) in the composer preset picker and `/preset` palette; selecting any non-`architect-planner` preset while `plan_mode` is active atomically exits `plan_mode` (restoring `plan_return_mode`) so `resolveSystemPrompt` applies the chosen preset immediately.
- **`/challenge` Slash Command & Direct Prefix** (`components/composer-palette.js`, `components/slash-commands.js`, `components/composer-actions.js`): `/challenge` from the `/` palette activates `design-challenger`, prefills an anti-anchoring prompt, and dispatches `"input"` so `Send` enables immediately; submitting `/challenge [<prompt>]` directly switches to `design-challenger` when idle (or prefixes queued prompts cleanly while busy).
- **Subagent DAG Challenger Badge** (`css/agent-subagents.css`, `components/subagent-panel.js`): renders `.agent-subagent-role.is-challenger` (`#c084fc`) alongside `research`, `coder`, and `verifier` cards and `← depends_on` edges.

---

## Right-Hand Artifacts & Scratchpad Split Panel

- **Layout & resizing (`css/agent-artifacts.css`, `js/components/artifacts/artifact-panel.js`):** Collapsible right-hand split column (`#agent-root.is-artifacts-open .agent-body-grid`, `column-gap: 0`) with a pointer-capture + keyboard (`ArrowLeft`/`ArrowRight`, `Shift` 64px, double-click reset) `role="separator"` splitter, persisted in `localStorage` (`qwg.agent.artifactPanelWidth`) inside `try/catch`. Auto-collapses the left sidebar at `901px-1180px`, floats the file list as a dismissible overlay over the full-width preview area (auto-closing on file selection, click-away, or `Escape`, and reopening via the `Artifacts` or `Scratch` tab), and renders as a fixed off-canvas right sheet (`100svh`, `z-index: 62`, backdrop `61`, `inert` background, `Escape` dismiss, focus restore) at `@container agent-shell (max-width: 900px)`.
- **Access points:** Persistent `Artifacts` pill (`panel-right-open`/`panel-right-close` icon + live `artifact_count` badge) in `.agent-status-bar` (`.agent-status-controls`, always visible including empty chat), `Alt+Shift+A` shortcut, **Open** button on `@artifacts/`/`@scratch/` `edit_file` tool cards, and AST-safe DOM-rewritten `@artifacts/`/`@scratch/` Markdown links (`js/components/artifacts/artifact-links.js` called inside `platform.js`, skipping `<code>`/`<pre>`).
- **Offline multi-format previewers:** Markdown (`bridge.renderMarkdown` + `safeSetRenderedHtml` with preformatted fallback), sandboxed SVG `<img>` with zoom and Dark/Light/Grid canvas toggle, native `<img>`/`<video>`/`<audio>` (HTTP `206` seeking + lightbox), shared unified/split diff viewer (`diff-view.js`, extracted from `tool-card.js`), line-numbered offline tokenizer + find + 1 MiB slice loader (`viewer-code.js`), JSON/JSONL collapsible tree with search + JSONPath copy (`viewer-json.js`), `DOMParser("application/xml")` tree (`viewer-xml.js`), semantic sortable paginated CSV/TSV table (`viewer-table.js`), Source-by-default HTML with opt-in `<iframe sandbox="">`, binary metadata/download card, and `Save to Project` modal `<dialog>` (`artifact-promote-dialog.js`).
- **Asset hygiene:** Consumes host `:root` tokens via `var(--token, <fallback>)`; every asset stays `<= 500` lines, offline, zero inline `on*=`, zero `innerHTML`/`outerHTML`.
