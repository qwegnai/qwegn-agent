/**
 * REST client helpers for Conversation Artifacts and Scratchpad endpoints.
 */

export function createArtifactsApiMethods(requestJson, urlFor) {
  const enc = (v) => encodeURIComponent(String(v || ""));

  function listArtifacts(sessionId) {
    return requestJson("GET", `/v1/agent/sessions/${enc(sessionId)}/artifacts`, undefined, { sessionId });
  }

  function listScratchFiles(sessionId) {
    return requestJson("GET", `/v1/agent/sessions/${enc(sessionId)}/scratch`, undefined, { sessionId });
  }

  function artifactContentUrl(sessionId, artifactId, opts = {}) {
    const qs = new URLSearchParams();
    if (opts.raw) qs.set("raw", "1");
    if (opts.download) qs.set("download", "1");
    if (opts.version) qs.set("v", String(opts.version));
    const tail = qs.toString() ? `?${qs.toString()}` : "";
    return urlFor(`/v1/agent/sessions/${enc(sessionId)}/artifacts/${enc(artifactId)}/content${tail}`);
  }

  function scratchContentUrl(sessionId, relPath, opts = {}) {
    const qs = new URLSearchParams({ path: relPath });
    if (opts.raw) qs.set("raw", "1");
    if (opts.download) qs.set("download", "1");
    if (opts.version) qs.set("v", String(opts.version));
    return urlFor(`/v1/agent/sessions/${enc(sessionId)}/scratch/content?${qs.toString()}`);
  }

  async function fetchTextSlice(fullUrl, offset = 0, limit = 1048576, signal = null) {
    const sep = fullUrl.includes("?") ? "&" : "?";
    const resp = await fetch(`${fullUrl}${sep}offset=${Math.max(0, Math.trunc(offset))}&limit=${Math.max(1, Math.min(1048576, Math.trunc(limit)))}`, {
      method: "GET",
      credentials: "same-origin",
      signal,
    });
    if (!resp.ok) {
      throw new Error(`Failed to load content (${resp.status})`);
    }
    const text = await resp.text();
    const totalBytes = Number(resp.headers.get("X-Blob-Total-Bytes") || text.length);
    const hasMore = resp.headers.get("X-Blob-Has-More") === "true";
    const nextOffset = Number(resp.headers.get("X-Blob-Next-Offset") || offset + text.length);
    const redacted = resp.headers.get("X-Qwg-Redacted") === "1";
    return { text, totalBytes, hasMore, nextOffset, redacted };
  }

  function fetchArtifactSlice(sessionId, artifactId, offset = 0, limit = 1048576, signal = null) {
    return fetchTextSlice(artifactContentUrl(sessionId, artifactId), offset, limit, signal);
  }

  function fetchScratchSlice(sessionId, relPath, offset = 0, limit = 1048576, signal = null) {
    return fetchTextSlice(scratchContentUrl(sessionId, relPath), offset, limit, signal);
  }

  function fetchArtifactDiff(sessionId, artifactId, againstWorkspace = "") {
    const qs = againstWorkspace ? `?against_workspace=${enc(againstWorkspace)}` : "";
    return requestJson("GET", `/v1/agent/sessions/${enc(sessionId)}/artifacts/${enc(artifactId)}/diff${qs}`, undefined, { sessionId });
  }

  function promoteArtifact(sessionId, artifactId, destPath, overwrite = false) {
    return requestJson(
      "POST",
      `/v1/agent/sessions/${enc(sessionId)}/artifacts/${enc(artifactId)}/promote`,
      { dest_path: destPath, overwrite: Boolean(overwrite) },
      { sessionId }
    );
  }

  function deleteArtifact(sessionId, artifactId) {
    return requestJson("DELETE", `/v1/agent/sessions/${enc(sessionId)}/artifacts/${enc(artifactId)}`, undefined, { sessionId });
  }

  function deleteScratchFile(sessionId, relPath) {
    return requestJson("DELETE", `/v1/agent/sessions/${enc(sessionId)}/scratch?path=${enc(relPath)}`, undefined, { sessionId });
  }

  return {
    listArtifacts,
    listScratchFiles,
    artifactContentUrl,
    scratchContentUrl,
    fetchArtifactSlice,
    fetchScratchSlice,
    fetchArtifactDiff,
    promoteArtifact,
    deleteArtifact,
    deleteScratchFile,
  };
}
