/**
 * Same-origin /v1/agent/* REST client and fetch() + ReadableStream SSE client.
 * Never uses EventSource so HTTP 429 + Retry-After, 401, 403, 404, 503, and
 * X-Request-ID / X-Session-ID headers are handled explicitly.
 */

import { createArtifactsApiMethods } from "./api-artifacts.js";
import { createAutomationApiMethods } from "./api-automations.js";
import { createCatalogApiMethods } from "./api-catalog.js";
import { createSecretApiMethods } from "./api-secrets.js";
import { isValidSha256, makeClientId } from "./dom.js";

const RECONNECT_DELAYS_MS = [500, 1000, 2000, 4000, 8000];

class AgentApiError extends Error {
  /**
   * @param {number} status
   * @param {string} code
   * @param {string} message
   * @param {Record<string, any> | null} [details]
   * @param {number | null} [retryAfterSec]
   */
  constructor(status, code, message, details = null, retryAfterSec = null) {
    super(message || code || `HTTP ${status}`);
    this.name = "AgentApiError";
    this.status = status;
    this.code = code || `HTTP_${status}`;
    this.details = details;
    this.retryAfterSec = retryAfterSec;
  }
}

function parseRetryAfterSeconds(headerValue) {
  if (!headerValue) return null;
  const num = Number(String(headerValue).trim());
  return Number.isFinite(num) && num >= 0 ? num : null;
}

/**
 * Creates the /v1/agent/* REST and streaming SSE client.
 * @param {{ getApiBase?: () => string } | null} [bridge]
 */
export function createAgentApi(bridge = null) {
  function baseUrl() {
    const raw = bridge && typeof bridge.getApiBase === "function" ? bridge.getApiBase() : "";
    return String(raw || "").replace(/\/+$/, "");
  }

  function urlFor(path) {
    return `${baseUrl()}${path}`;
  }

  async function requestJson(method, path, body = undefined, opts = {}) {
    const headers = {
      Accept: "application/json",
      "X-Request-ID": makeClientId("req"),
    };
    if (opts.sessionId) {
      headers["X-Session-ID"] = opts.sessionId;
    }

    const fetchOpts = {
      method,
      headers,
      credentials: "same-origin",
      signal: opts.signal,
    };

    if (body !== undefined) {
      headers["Content-Type"] = "application/json";
      fetchOpts.body = JSON.stringify(body);
    }

    const resp = await fetch(urlFor(path), fetchOpts);
    const retryAfterSec = parseRetryAfterSeconds(resp.headers.get("Retry-After"));
    let parsed = null;
    try {
      const text = await resp.text();
      if (text) parsed = JSON.parse(text);
    } catch (_) {
      parsed = null;
    }

    if (!resp.ok) {
      const errObj = parsed?.error || {};
      throw new AgentApiError(
        resp.status,
        errObj.code || `HTTP_${resp.status}`,
        errObj.message || resp.statusText || `Request failed (${resp.status})`,
        errObj.details || null,
        retryAfterSec
      );
    }
    return parsed;
  }

  function getHealth(signal) {
    return requestJson("GET", "/v1/agent/health", undefined, { signal });
  }

  function getSettings() {
    return requestJson("GET", "/v1/agent/settings");
  }

  function patchSettings(patch) {
    return requestJson("PATCH", "/v1/agent/settings", patch);
  }

  function validateWorkspace(path) {
    return requestJson("POST", "/v1/agent/workspaces/validate", { path });
  }

  function listSessions(params = {}) {
    const qs = new URLSearchParams();
    qs.set("include_archived", params.includeArchived ? "true" : "false");
    if (params.onlyArchived) qs.set("only_archived", "true");
    qs.set("limit", String(params.limit || 50));
    if (params.cursor) qs.set("cursor", params.cursor);
    if (params.q) qs.set("q", params.q);
    if (params.includeAutomations) qs.set("include_automations", "true");
    // Presence-sensitive: projectId === "" sends project_id= (project-less sessions only).
    if (params.projectId !== undefined) qs.set("project_id", params.projectId);
    return requestJson("GET", `/v1/agent/sessions?${qs.toString()}`);
  }

  function createSession(payload = {}) {
    return requestJson("POST", "/v1/agent/sessions", payload);
  }

  function importSessions(payload) {
    return requestJson("POST", "/v1/agent/sessions/import", payload);
  }

  function getSession(sessionId, signal) {
    return requestJson("GET", `/v1/agent/sessions/${encodeURIComponent(sessionId)}`, undefined, {
      sessionId,
      signal,
    });
  }

  function patchSession(sessionId, patch) {
    return requestJson("PATCH", `/v1/agent/sessions/${encodeURIComponent(sessionId)}`, patch, {
      sessionId,
    });
  }

  function deleteSession(sessionId, confirm = false) {
    const suffix = confirm ? "?confirm=true" : "";
    return requestJson("DELETE", `/v1/agent/sessions/${encodeURIComponent(sessionId)}${suffix}`, undefined, {
      sessionId,
    });
  }

  function submitTurn(sessionId, payload) {
    return requestJson("POST", `/v1/agent/sessions/${encodeURIComponent(sessionId)}/turns`, payload, {
      sessionId,
    });
  }

  function continueSession(sessionId, extraSteps = undefined) {
    const body = Number.isFinite(extraSteps) ? { extra_steps: extraSteps } : {};
    return requestJson(
      "POST",
      `/v1/agent/sessions/${encodeURIComponent(sessionId)}/continue`,
      body,
      { sessionId }
    );
  }

  function stopSession(sessionId) {
    return requestJson("POST", `/v1/agent/sessions/${encodeURIComponent(sessionId)}/stop`, {}, {
      sessionId,
    });
  }

  function compactSession(sessionId, keepTailCount = undefined) {
    const body = Number.isFinite(keepTailCount) ? { keep_tail_count: keepTailCount } : {};
    return requestJson(
      "POST",
      `/v1/agent/sessions/${encodeURIComponent(sessionId)}/compact`,
      body,
      { sessionId }
    );
  }

  function resolveApproval(approvalId, decision, sessionId = "", scope = "", persist = "") {
    const body = { decision };
    if (scope) body.scope = scope;
    if (persist) body.persist = persist;
    return requestJson(
      "POST",
      `/v1/agent/approvals/${encodeURIComponent(approvalId)}`,
      body,
      { sessionId }
    );
  }

  function undoToolRun(toolRunId, force = false, sessionId = "") {
    return requestJson(
      "POST",
      `/v1/agent/tool-runs/${encodeURIComponent(toolRunId)}/undo`,
      { force: Boolean(force) },
      { sessionId }
    );
  }

  function blobInlineUrl(sha256) {
    if (!isValidSha256(sha256)) throw new Error("Invalid blob SHA-256 digest");
    return urlFor(`/v1/agent/blobs/${sha256}`);
  }

  function blobDownloadUrl(sha256) {
    if (!isValidSha256(sha256)) throw new Error("Invalid blob SHA-256 digest");
    return urlFor(`/v1/agent/blobs/${sha256}?download=1`);
  }

  async function fetchBlobSlice(sha256, offset = 0, limit = 1048576, signal = undefined) {
    if (!isValidSha256(sha256)) {
      throw new AgentApiError(400, "INVALID_REQUEST", "Invalid SHA-256 blob identifier.");
    }
    const qs = new URLSearchParams({
      offset: String(Math.max(0, Math.floor(offset))),
      limit: String(Math.min(1048576, Math.max(1, Math.floor(limit)))),
    });
    const resp = await fetch(urlFor(`/v1/agent/blobs/${sha256}?${qs.toString()}`), {
      method: "GET",
      headers: { "X-Request-ID": makeClientId("req") },
      credentials: "same-origin",
      signal,
    });
    if (!resp.ok) {
      throw new AgentApiError(resp.status, `HTTP_${resp.status}`, `Blob read failed (${resp.status})`);
    }
    const buffer = await resp.arrayBuffer();
    const rawTotal = resp.headers.get("X-Blob-Total-Bytes");
    const parsedTotal = rawTotal !== null && rawTotal.trim() !== "" ? Number(rawTotal) : NaN;
    const totalBytes = Number.isFinite(parsedTotal) && parsedTotal >= 0 ? parsedTotal : buffer.byteLength;
    const hasMore = (resp.headers.get("X-Blob-Has-More") || "").toLowerCase() === "true";
    return { buffer, totalBytes, hasMore };
  }

  /**
   * Opens a streaming SSE subscription for a session using fetch() + ReadableStream.
   * Handles explicit HTTP status branching, Last-Event-ID precedence, and capped backoff.
   * @param {string} sessionId
   * @param {{
   *   getWatermarkSeq: () => number,
   *   onEvent: (eventName: string, data: any) => void,
   *   onOpen?: () => void,
   *   onStatus?: (state: string, detail: string, pausedReason?: string) => void,
   *   onTerminal?: (code: string, status: number, detail: string) => void,
   * }} handlers
   */
  function openSessionEvents(sessionId, handlers) {
    let closed = false;
    let activeAbort = null;
    let retryTimer = 0;
    let attempt = 0;
    let quotaAttempt = 0;
    let hasReceivedEvent = false;

    function abortCurrent() {
      window.clearTimeout(retryTimer);
      retryTimer = 0;
      if (activeAbort) {
        activeAbort.abort();
        activeAbort = null;
      }
    }

    async function connect() {
      if (closed) return;
      abortCurrent();

      const controller = new AbortController();
      activeAbort = controller;
      const watermark = Math.max(0, Number(handlers.getWatermarkSeq()) || 0);
      const headers = {
        Accept: "text/event-stream",
        "X-Request-ID": makeClientId("sse"),
        "X-Session-ID": sessionId,
      };
      if (hasReceivedEvent) {
        headers["Last-Event-ID"] = String(watermark);
      }

      const streamUrl = urlFor(
        `/v1/agent/sessions/${encodeURIComponent(sessionId)}/events?after=${watermark}`
      );

      try {
        const resp = await fetch(streamUrl, {
          method: "GET",
          headers,
          credentials: "same-origin",
          signal: controller.signal,
        });

        if (closed || controller.signal.aborted) return;

        if (resp.status === 429) {
          quotaAttempt += 1;
          const retrySec = parseRetryAfterSeconds(resp.headers.get("Retry-After")) ?? 2;
          const baseMs = Math.max(retrySec * 1000, 2000);
          const delayMs = Math.min(30_000, baseMs * Math.pow(2, quotaAttempt - 1));
          const displaySec = Math.ceil(delayMs / 1000);
          handlers.onStatus?.(
            "reconnecting",
            `Live stream paused (max 8 concurrent Agent tabs; retry in ${displaySec}s)`,
            "SSE_QUOTA_EXCEEDED"
          );
          scheduleReconnect(delayMs);
          return;
        }

        if (resp.status === 401) {
          handlers.onTerminal?.("UNAUTHORIZED", 401, "Auth required");
          return;
        }

        if (resp.status === 403) {
          let code = "REMOTE_FORBIDDEN";
          try {
            const payload = await resp.json();
            if (payload?.error?.code) code = payload.error.code;
          } catch (_) {
            // Keep default 403 code.
          }
          handlers.onTerminal?.(code, 403, "Agent is restricted to localhost same-origin access.");
          return;
        }

        if (resp.status === 404) {
          handlers.onTerminal?.("SESSION_NOT_FOUND", 404, "Session no longer exists.");
          return;
        }

        const contentType = (resp.headers.get("Content-Type") || "").toLowerCase();
        if (!resp.ok || !resp.body || !contentType.includes("text/event-stream")) {
          const retrySec = parseRetryAfterSeconds(resp.headers.get("Retry-After"));
          onTransientFailure(retrySec);
          return;
        }

        attempt = 0;
        quotaAttempt = 0;
        handlers.onOpen?.();

        const reader = resp.body.getReader();
        const decoder = new TextDecoder("utf-8");
        let buffer = "";
        let eventName = "message";
        let frameId = "";
        let dataLines = [];

        const dispatchFrame = () => {
          if (dataLines.length === 0) {
            eventName = "message";
            frameId = "";
            return;
          }
          const raw = dataLines.join("\n");
          const currentEvent = eventName;
          const currentId = frameId;
          eventName = "message";
          frameId = "";
          dataLines = [];
          try {
            const parsed = JSON.parse(raw);
            if (currentId && (parsed.seq === undefined || parsed.seq === null)) {
              const idNum = Number(currentId);
              if (Number.isFinite(idNum) && idNum > 0) parsed.seq = idNum;
            }
            hasReceivedEvent = true;
            handlers.onEvent(currentEvent, parsed);
          } catch (_) {
            // Ignore malformed keepalive or partial frame.
          }
        };

        while (!closed && !controller.signal.aborted) {
          const { value, done } = await reader.read();
          if (done) {
            buffer += decoder.decode();
            break;
          }
          buffer += decoder.decode(value, { stream: true });

          let lineEnd = buffer.indexOf("\n");
          while (lineEnd !== -1) {
            let line = buffer.slice(0, lineEnd);
            buffer = buffer.slice(lineEnd + 1);
            if (line.endsWith("\r")) line = line.slice(0, -1);

            if (line === "") {
              dispatchFrame();
            } else if (!line.startsWith(":")) {
              const colon = line.indexOf(":");
              const field = colon >= 0 ? line.slice(0, colon) : line;
              let val = colon >= 0 ? line.slice(colon + 1) : "";
              if (val.startsWith(" ")) val = val.slice(1);
              if (field === "event") {
                eventName = val || "message";
              } else if (field === "id") {
                frameId = val;
              } else if (field === "data") {
                dataLines.push(val);
              }
            }
            lineEnd = buffer.indexOf("\n");
          }
        }

        if (!closed && !controller.signal.aborted) {
          onTransientFailure(null);
        }
      } catch (err) {
        if (closed || controller.signal.aborted || err?.name === "AbortError") {
          return;
        }
        onTransientFailure(null);
      }
    }

    function onTransientFailure(retryAfterSec) {
      attempt += 1;
      const baseDelay = RECONNECT_DELAYS_MS[Math.min(attempt - 1, RECONNECT_DELAYS_MS.length - 1)];
      const delayMs = retryAfterSec !== null ? Math.max(baseDelay, retryAfterSec * 1000) : baseDelay;
      if (attempt >= 3) {
        handlers.onStatus?.("disconnected", "Agent Disconnected");
      } else {
        handlers.onStatus?.("reconnecting", "Reconnecting…");
      }
      scheduleReconnect(delayMs);
    }

    function scheduleReconnect(delayMs) {
      if (closed) return;
      window.clearTimeout(retryTimer);
      retryTimer = window.setTimeout(() => {
        if (!closed) connect();
      }, delayMs);
    }

    connect();

    return {
      reconnectNow() {
        if (closed) return;
        attempt = 0;
        quotaAttempt = 0;
        connect();
      },
      close() {
        closed = true;
        abortCurrent();
      },
    };
  }

  return {
    getHealth,
    getSettings,
    patchSettings,
    validateWorkspace,
    ...createCatalogApiMethods(requestJson),
    ...createAutomationApiMethods(requestJson, urlFor),
    ...createArtifactsApiMethods(requestJson, urlFor),
    ...createSecretApiMethods(requestJson),
    listSessions,
    createSession,
    importSessions,
    getSession,
    patchSession,
    deleteSession,
    submitTurn,
    continueSession,
    stopSession,
    compactSession,
    resolveApproval,
    undoToolRun,
    blobInlineUrl,
    blobDownloadUrl,
    fetchBlobSlice,
    openSessionEvents,
  };
}
