/**
 * Automation REST API helpers and global SSE stream client (/v1/agent/events).
 * Mirrors api-catalog.js to keep api.js safely under the 499-line ceiling.
 */

export function createAutomationApiMethods(requestJson, urlFor) {
  const enc = (v) => encodeURIComponent(String(v || ""));

  function listAutomations(workspacePath = "") {
    const qs = workspacePath ? `?workspace_path=${enc(workspacePath)}` : "";
    return requestJson("GET", `/v1/agent/automations${qs}`);
  }

  function validateAutomation(draft, signal) {
    return requestJson("POST", "/v1/agent/automations/validate", draft, { signal });
  }

  function createAutomation(draft) {
    return requestJson("POST", "/v1/agent/automations", draft);
  }

  function getAutomation(id) {
    return requestJson("GET", `/v1/agent/automations/${enc(id)}`);
  }

  function patchAutomation(id, patch) {
    return requestJson("PATCH", `/v1/agent/automations/${enc(id)}`, patch);
  }

  function deleteAutomation(id) {
    return requestJson("DELETE", `/v1/agent/automations/${enc(id)}`);
  }

  function enableAutomation(id, expectedSpecSHA256) {
    return requestJson("POST", `/v1/agent/automations/${enc(id)}/enable`, {
      expected_spec_sha256: expectedSpecSHA256 || "",
    });
  }

  function disableAutomation(id) {
    return requestJson("POST", `/v1/agent/automations/${enc(id)}/disable`);
  }

  function dryRunAutomation(id) {
    return requestJson("POST", `/v1/agent/automations/${enc(id)}/dry-run`);
  }

  function runAutomationNow(id) {
    return requestJson("POST", `/v1/agent/automations/${enc(id)}/run-now`);
  }

  function rotateWebhookSecret(id) {
    return requestJson("POST", `/v1/agent/automations/${enc(id)}/rotate-secret`);
  }

  function listAutomationRuns(id, limit = 25) {
    return requestJson("GET", `/v1/agent/automations/${enc(id)}/runs?limit=${limit}`);
  }

  function getAutomationRun(id, runId) {
    return requestJson("GET", `/v1/agent/automations/${enc(id)}/runs/${enc(runId)}`);
  }

  function cancelAutomationRun(id, runId) {
    return requestJson("POST", `/v1/agent/automations/${enc(id)}/runs/${enc(runId)}/cancel`);
  }

  function listAutomationGrants(id) {
    return requestJson("GET", `/v1/agent/automations/${enc(id)}/grants`);
  }

  function promoteAutomationGrant(id, grantId) {
    return requestJson("POST", `/v1/agent/automations/${enc(id)}/grants/${enc(grantId)}/promote`);
  }

  function deleteAutomationGrant(id, grantId) {
    return requestJson("DELETE", `/v1/agent/automations/${enc(id)}/grants/${enc(grantId)}`);
  }

  function openGlobalEvents(afterSeq, handlers = {}) {
    let closed = false;
    let cursor = Number.isInteger(afterSeq) && afterSeq >= 0 ? afterSeq : null;
    let controller = null;
    let retryTimer = 0;
    let attempt = 0;

    function abortCurrent() {
      window.clearTimeout(retryTimer);
      retryTimer = 0;
      if (controller) {
        controller.abort();
        controller = null;
      }
    }

    async function connect() {
      if (closed) return;
      abortCurrent();
      controller = new AbortController();
      const qs = cursor !== null ? `?after=${cursor}` : "";
      const headers = { Accept: "text/event-stream" };
      if (cursor !== null) headers["Last-Event-ID"] = String(cursor);

      try {
        const resp = await fetch(urlFor(`/v1/agent/events${qs}`), {
          method: "GET",
          headers,
          credentials: "same-origin",
          signal: controller.signal,
          cache: "no-store",
        });
        if (resp.status === 429) {
          const ra = Number(resp.headers.get("Retry-After") || "2");
          const waitMs = Math.max(1000, Math.min(30000, (Number.isFinite(ra) ? ra : 2) * 1000));
          handlers.onStatus?.("quota", waitMs);
          schedule(waitMs);
          return;
        }
        if (!resp.ok || !resp.body) {
          schedule(backoffMs(++attempt));
          return;
        }
        attempt = 0;
        const reader = resp.body.getReader();
        const decoder = new TextDecoder();
        let buffer = "";
        while (!closed) {
          const { value, done } = await reader.read();
          if (done) break;
          buffer += decoder.decode(value, { stream: true });
          let idx;
          while ((idx = buffer.indexOf("\n\n")) >= 0) {
            const frame = buffer.slice(0, idx);
            buffer = buffer.slice(idx + 2);
            dispatchFrame(frame);
          }
        }
        if (!closed) schedule(backoffMs(++attempt));
      } catch (err) {
        if (closed || err?.name === "AbortError") return;
        schedule(backoffMs(++attempt));
      }
    }

    function dispatchFrame(frame) {
      let eventType = "message";
      let idVal = null;
      const dataLines = [];
      for (const line of frame.split("\n")) {
        if (!line || line.startsWith(":")) continue;
        if (line.startsWith("event:")) eventType = line.slice(6).trim();
        else if (line.startsWith("id:")) idVal = line.slice(3).trim();
        else if (line.startsWith("data:")) dataLines.push(line.slice(5).trim());
      }
      if (dataLines.length === 0) return;
      try {
        const payload = JSON.parse(dataLines.join("\n"));
        const seq = Number(idVal ?? payload.seq);
        if (Number.isInteger(seq) && seq >= 0) cursor = seq;
        handlers.onEvent?.(eventType, payload, cursor);
      } catch (_) {
        // Ignore malformed SSE frames.
      }
    }

    function schedule(delayMs) {
      if (closed) return;
      window.clearTimeout(retryTimer);
      retryTimer = window.setTimeout(() => { if (!closed) connect(); }, delayMs);
    }

    function backoffMs(n) {
      return Math.min(15000, 1000 * Math.pow(2, Math.max(0, n - 1)));
    }

    connect();
    return {
      close() {
        closed = true;
        abortCurrent();
      },
    };
  }

  return {
    listAutomations,
    validateAutomation,
    createAutomation,
    getAutomation,
    patchAutomation,
    deleteAutomation,
    enableAutomation,
    disableAutomation,
    dryRunAutomation,
    runAutomationNow,
    rotateWebhookSecret,
    listAutomationRuns,
    getAutomationRun,
    cancelAutomationRun,
    listAutomationGrants,
    promoteAutomationGrant,
    deleteAutomationGrant,
    openGlobalEvents,
  };
}
