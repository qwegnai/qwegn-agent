/**
 * REST client helpers for Conversation Artifacts and Scratchpad endpoints.
 */

export function createArtifactsApiMethods(requestJson, urlFor) {
  function listArtifacts(sessionId) {
    return requestJson(`/sessions/${encodeURIComponent(sessionId)}/artifacts`);
  }

  function listScratchFiles(sessionId) {
    return requestJson(`/sessions/${encodeURIComponent(sessionId)}/scratch`);
  }

  function artifactContentUrl(sessionId, artifactId, opts = {}) {
    const qs = new URLSearchParams();
    if (opts.raw) qs.set("raw", "1");
    if (opts.download) qs.set("download", "1");
    if (opts.version) qs.set("v", String(opts.version));
    const tail = qs.toString() ? `?${qs.toString()}` : "";
    return urlFor(`/sessions/${encodeURIComponent(sessionId)}/artifacts/${encodeURIComponent(artifactId)}/content${tail}`);
  }

  function scratchContentUrl(sessionId, relPath, opts = {}) {
    const qs = new URLSearchParams({ path: relPath });
    if (opts.raw) qs.set("raw", "1");
    if (opts.download) qs.set("download", "1");
    if (opts.version) qs.set("v", String(opts.version));
    return urlFor(`/sessions/${encodeURIComponent(sessionId)}/scratch/content?${qs.toString()}`);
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
    const qs = againstWorkspace ? `?against_workspace=${encodeURIComponent(againstWorkspace)}` : "";
    return requestJson(`/sessions/${encodeURIComponent(sessionId)}/artifacts/${encodeURIComponent(artifactId)}/diff${qs}`);
  }

  function promoteArtifact(sessionId, artifactId, destPath, overwrite = false) {
    return requestJson(`/sessions/${encodeURIComponent(sessionId)}/artifacts/${encodeURIComponent(artifactId)}/promote`, {
      method: "POST",
      body: { dest_path: destPath, overwrite: Boolean(overwrite) },
    });
  }

  function deleteArtifact(sessionId, artifactId) {
    return requestJson(`/sessions/${encodeURIComponent(sessionId)}/artifacts/${encodeURIComponent(artifactId)}`, {
      method: "DELETE",
    });
  }

  function deleteScratchFile(sessionId, relPath) {
    return requestJson(`/sessions/${encodeURIComponent(sessionId)}/scratch?path=${encodeURIComponent(relPath)}`, {
      method: "DELETE",
    });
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
