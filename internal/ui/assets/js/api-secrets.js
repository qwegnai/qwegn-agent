/**
 * Thin write-only REST client helpers for Secrets Vault & Blind Entry Cards (Spec 08 §7.1).
 */

export function createSecretApiMethods(requestJson) {
  function listSecrets(sessionId = "") {
    const sid = String(sessionId || "").trim();
    const path = sid ? `/v1/agent/secrets?session_id=${encodeURIComponent(sid)}` : "/v1/agent/secrets";
    return requestJson("GET", path);
  }

  function createSecret(payload) {
    return requestJson("POST", "/v1/agent/secrets", payload);
  }

  function rotateSecret(id, value) {
    return requestJson("POST", `/v1/agent/secrets/${encodeURIComponent(id)}/rotate`, { value });
  }

  function updateSecretMeta(id, patch) {
    return requestJson("PATCH", `/v1/agent/secrets/${encodeURIComponent(id)}`, patch);
  }

  function deleteSecret(id) {
    return requestJson("DELETE", `/v1/agent/secrets/${encodeURIComponent(id)}`);
  }

  function listSecretAudit(id) {
    return requestJson("GET", `/v1/agent/secrets/${encodeURIComponent(id)}/audit`);
  }

  function resolveSecretRequest(sessionId, reqId, payload) {
    return requestJson(
      "POST",
      `/v1/agent/sessions/${encodeURIComponent(sessionId)}/secret-requests/${encodeURIComponent(reqId)}`,
      payload,
      { sessionId }
    );
  }

  return {
    listSecrets,
    createSecret,
    rotateSecret,
    updateSecretMeta,
    deleteSecret,
    listSecretAudit,
    resolveSecretRequest,
  };
}
