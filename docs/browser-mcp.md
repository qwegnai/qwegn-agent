# Browser Automation via External MCP

`qwg-agent` keeps Chromium and browser drivers out of its static `CGO_ENABLED=0` binary. Instead, visual browser automation, DOM inspection, screenshots, and DevTools auditing connect as external MCP servers in `~/.qwg/agent-mcp.json`, discovered on demand via `search_mcp_tools` and invoked through `call_mcp_tool`.

Curated presets are exposed programmatically by `GET /v1/agent/mcp/servers` (under `presets`) and defined in `internal/config/mcp_presets.go`.

## 1. Quick Setup (`~/.qwg/agent-mcp.json`)

Add either or both curated presets to `~/.qwg/agent-mcp.json` (permissions `0o600`):

```json
{
  "mcpServers": {
    "playwright": {
      "command": "npx",
      "args": ["-y", "@playwright/mcp@latest", "--headless"]
    },
    "chrome-devtools": {
      "command": "npx",
      "args": ["-y", "chrome-devtools-mcp@latest"]
    }
  }
}
```

Wait for startup or click **Reconnect** in the WebUI MCP status drawer. Once connected, the agent can run `search_mcp_tools(query="navigate")` or you can reference tools directly with `/mcp` in the composer.

## 2. Testing Local Dev Servers Under Seatbelt

By default, Seatbelt `run_shell` blocks all network access (`(deny network*)`), including `localhost`.

If you want `run_shell(background: true)` to launch a local web dev server (e.g., Vite, Next.js, Go `http.ListenAndServe`) that Playwright or Chrome DevTools MCP can inspect on `localhost`:

1. Set the disk-locked setting in `~/.qwg/agent/settings.json`:
   ```json
   {
     "locked": {
       "allow_loopback_background": true
     }
   }
   ```
2. Restart `qwg-agent`.
3. With `allow_loopback_background: true`, background Seatbelt processes receive ONLY `(allow network-bind (local ip "localhost:*"))` and `(allow network-inbound (local ip "localhost:*"))`. Outbound network access remains denied so sandboxed processes still cannot probe `localhost:8080` (Qwegn) or reach the internet.
4. Manage the running server cleanly via `manage_process(action="list"|"read"|"send_input"|"kill")` or the WebUI **Background Processes** panel.

## 3. Security Model

- **Prompt-injection screening:** Every output returned by `call_mcp_tool` marks `FromExternal: true` and passes through Qwegn's `RerankScreen` before entering model context.
- **Explicit approvals:** External MCP tools with mutating side effects trigger approval gates in `ask` and `sandbox-auto` modes (or follow `locked.tool_rules`).
- **Process cleanup:** Terminating a session or shutting down `qwg-agent` cleanly reaps all session background processes (`SIGTERM -> SIGKILL` on process groups).
