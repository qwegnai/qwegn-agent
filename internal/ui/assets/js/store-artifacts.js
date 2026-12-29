/**
 * Store state slice and SSE handlers for Conversation Artifacts & Scratchpad.
 */

export function initArtifactsState(state) {
  state.artifactsById = new Map();
  state.artifactCount = 0;
  state.artifactsTruncated = false;
  state.scratchFiles = [];
  state.scratchTruncated = false;
  state.artifactPanelOpen = false;
  state.artifactScopeTab = "artifacts";
  state.activeArtifactKey = "";
  state.artifactJumpRef = "";
}

export function clearArtifactsState(state) {
  state.artifactsById = new Map();
  state.artifactCount = 0;
  state.artifactsTruncated = false;
  state.scratchFiles = [];
  state.scratchTruncated = false;
  state.activeArtifactKey = "";
  state.artifactJumpRef = "";
}

export function applyArtifactsHydration(state, detail) {
  const count = Number(detail?.artifact_count);
  state.artifactCount = Number.isFinite(count) && count >= 0 ? count : state.artifactsById.size;
}

export function applyArtifactSseEvent(state, eventName, data) {
  if (eventName === "artifact.upserted" && data?.artifact?.id) {
    state.artifactsById.set(data.artifact.id, data.artifact);
    state.artifactCount = state.artifactsById.size;
    return "artifacts";
  }
  if (eventName === "artifact.deleted" && data?.artifact_id) {
    state.artifactsById.delete(data.artifact_id);
    if (state.activeArtifactKey === `artifact:${data.artifact_id}`) {
      state.activeArtifactKey = "";
    }
    state.artifactCount = Math.max(0, state.artifactCount - 1);
    if (state.artifactsById.size > 0 || state.artifactCount === 0) {
      state.artifactCount = state.artifactsById.size;
    }
    return "artifacts";
  }
  return "";
}

export function createArtifactStoreSlice(state, emit) {
  initArtifactsState(state);

  return {
    setArtifactsList(artifacts, truncated = false) {
      const next = new Map();
      for (const a of Array.isArray(artifacts) ? artifacts : []) {
        if (a?.id) next.set(a.id, a);
      }
      state.artifactsById = next;
      state.artifactCount = next.size;
      state.artifactsTruncated = Boolean(truncated);
      if (state.activeArtifactKey.startsWith("artifact:")) {
        const id = state.activeArtifactKey.slice("artifact:".length);
        if (!next.has(id)) state.activeArtifactKey = "";
      }
      emit("artifacts");
    },
    setScratchFiles(files, truncated = false) {
      state.scratchFiles = Array.isArray(files) ? files.slice() : [];
      state.scratchTruncated = Boolean(truncated);
      emit("artifacts");
    },
    setArtifactPanelOpen(open) {
      const next = Boolean(open);
      if (state.artifactPanelOpen === next) return;
      state.artifactPanelOpen = next;
      emit("artifacts-panel");
    },
    setArtifactScopeTab(tab) {
      const next = tab === "scratch" ? "scratch" : "artifacts";
      if (state.artifactScopeTab === next) return;
      state.artifactScopeTab = next;
      emit("artifacts");
    },
    setActiveArtifactKey(key) {
      state.activeArtifactKey = String(key || "");
      emit("artifacts");
    },
    openArtifactRef(ref) {
      state.artifactJumpRef = String(ref || "");
      state.artifactScopeTab = state.artifactJumpRef.startsWith("@scratch/") ? "scratch" : "artifacts";
      state.artifactPanelOpen = true;
      emit("artifacts-panel");
      emit("artifacts");
    },
    clearArtifactJumpRef() {
      state.artifactJumpRef = "";
    },
  };
}
