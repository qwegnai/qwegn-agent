/**
 * Collapsible, width-adjustable right-hand Conversation Artifacts & Scratchpad split panel.
 */

import { formatBytes, formatCompactAge, h, iconSvg, replaceContent } from "../../dom.js";
import { announce, safeSetRenderedHtml } from "../../platform.js";
import { createPromoteDialog } from "./artifact-promote-dialog.js";
import { buildDiffViewEl } from "./diff-view.js";
import { renderCodeViewer } from "./viewer-code.js";
import { formatPrettyJson, renderJsonTreeViewer } from "./viewer-json.js";
import { renderBinaryMetaCard, renderMediaPlayer, renderSvgOrImageViewer } from "./viewer-media.js";
import { renderCsvTableViewer } from "./viewer-table.js";
import { renderXmlTreeViewer } from "./viewer-xml.js";

const WIDTH_STORAGE_KEY = "qwg.agent.artifactPanelWidth";
const DEFAULT_WIDTH_PX = 420;
const MIN_WIDTH_PX = 300;
const MIN_MAIN_PX = 320;

function splitFilenameExt(name) {
  const s = String(name || "");
  const dot = s.lastIndexOf(".");
  if (dot <= 0 || dot === s.length - 1) return [s, ""];
  return [s.slice(0, dot), s.slice(dot)];
}

function readSavedWidth() {
  try { const v = Number(window.localStorage.getItem(WIDTH_STORAGE_KEY)); if (Number.isFinite(v) && v >= MIN_WIDTH_PX) return Math.round(v); } catch (_) { /* Storage unavailable. */ }
  return DEFAULT_WIDTH_PX;
}
function saveWidth(px) { try { window.localStorage.setItem(WIDTH_STORAGE_KEY, String(Math.round(px))); } catch (_) { /* Ignore. */ } }
function defaultModeForKind(kind) { return ["markdown", "svg", "image", "media", "json", "xml", "csv", "diff"].includes(kind) ? "preview" : "source"; }

export function createArtifactPanel({ rootEl, bodyGrid, store, api, bridge }) {
  let activeWidth = readSavedWidth();
  let lastSessionId = "";
  let listFilter = "";
  let viewMode = "preview";
  let wrapped = false;
  let splitDiff = true;
  let htmlPreviewAllowed = false;
  let loadedKey = "", loadedVersion = "", loadingKey = "", loadingVersion = "";
  let loadedText = "";
  let loadedMeta = { totalBytes: 0, nextOffset: 0, hasMore: false, redacted: false };
  let activeCodeHandle = null;
  let loadAbort = null;
  let listLoading = false;
  let listOpen = false;
  let dragging = false;

  const setPanelWidth = (px) => {
    const rootW = rootEl.clientWidth || window.innerWidth || 1280;
    const maxW = Math.max(MIN_WIDTH_PX, Math.min(Math.round(rootW * 0.7), rootW - MIN_MAIN_PX));
    activeWidth = Math.max(MIN_WIDTH_PX, Math.min(maxW, Math.round(px)));
    rootEl.style.setProperty("--agent-artifact-w", `${activeWidth}px`);
    splitterEl.setAttribute("aria-valuenow", String(activeWidth));
  };

  const backdropEl = h("div", { className: "agent-artifact-backdrop", "aria-hidden": "true", on: { click: () => closePanel() } });
  const splitterEl = h("button", { type: "button", className: "agent-artifact-splitter", role: "separator", "aria-orientation": "vertical", "aria-label": "Resize artifacts panel", "aria-valuemin": String(MIN_WIDTH_PX), "aria-valuenow": String(activeWidth), tabindex: "0" });

  const artTabCount = h("span", { className: "agent-art-count", text: "0" });
  const scratchTabCount = h("span", { className: "agent-art-count", text: "0" });
  const artTabBtn = h("button", { type: "button", role: "tab", id: "agent-art-tab-artifacts", className: "agent-art-tab", "aria-selected": "true", title: "Show or hide Artifacts list", on: { click: () => switchTab("artifacts") } }, "Artifacts", artTabCount);
  const scratchTabBtn = h("button", { type: "button", role: "tab", id: "agent-art-tab-scratch", className: "agent-art-tab", "aria-selected": "false", title: "Show or hide Scratch list", on: { click: () => switchTab("scratch") } }, "Scratch", scratchTabCount);
  const tablistEl = h("div", { className: "agent-art-tablist", role: "tablist", "aria-label": "Conversation files" }, artTabBtn, scratchTabBtn);
  const refreshBtn = h("button", { type: "button", className: "agent-icon-btn", "aria-label": "Refresh artifacts list", title: "Refresh list", on: { click: () => refreshLists(true) } }, iconSvg("refresh"));
  const closeBtn = h("button", { type: "button", className: "agent-icon-btn", "aria-label": "Close artifacts panel", title: "Close (Alt+Shift+A)", on: { click: () => closePanel() } }, iconSvg("close"));

  const truncBanner = h("div", { className: "agent-art-warn-banner", hidden: true, text: "Showing first 256 files. Older or extra files were skipped during scanning." });
  const searchInput = h("input", { type: "search", className: "input select-sm", placeholder: "Filter files", "aria-label": "Filter artifacts" });
  const searchWrap = h("div", { className: "agent-art-search-wrap", hidden: true }, searchInput);
  const listEl = h("ul", { className: "agent-art-list", role: "list" });
  const listScrimEl = h("div", { className: "agent-art-list-scrim", "aria-hidden": "true", hidden: true, on: { click: () => setListOpen(false) } });
  const listColEl = h("div", { id: "agent-art-list-drawer", className: "agent-art-list-col", hidden: true }, searchWrap, listEl);

  const activeTitleEl = h("span", { className: "agent-art-active-title", text: "Artifacts" });
  const activeMetaEl = h("span", { className: "agent-art-active-meta mono", text: "" });
  const modesEl = h("div", { className: "agent-art-modes" });
  const actionsEl = h("div", { className: "agent-art-actions" });
  const stageEl = h("div", { className: "agent-art-stage" });

  const promoteDialog = createPromoteDialog({ rootEl, api, bridge, getActiveContext: () => ({ sessionId: store.getState().activeSessionId, item: getActiveItem(store.getState()) }) });

  const panelEl = h(
    "aside",
    { id: "agent-artifact-panel", className: "card-panel agent-artifact-panel", "aria-label": "Conversation artifacts" },
    h("div", { className: "agent-art-head" }, tablistEl, h("div", { className: "agent-art-head-actions" }, refreshBtn, closeBtn)),
    truncBanner,
    h("div", { className: "agent-art-body" },
      listScrimEl,
      listColEl,
      h("div", { className: "agent-art-view-col" },
        h("div", { className: "agent-art-toolbar" }, h("div", { className: "agent-art-title-wrap" }, activeTitleEl, activeMetaEl), modesEl, actionsEl),
        stageEl
      )
    )
  );
  const slotEl = h("div", { className: "agent-artifact-slot" }, panelEl);
  bodyGrid.append(splitterEl, slotEl);
  rootEl.appendChild(backdropEl);
  setPanelWidth(activeWidth);

  const syncMobileModality = (isOpen) => {
    const mobile = isOpen && (rootEl.clientWidth || window.innerWidth) <= 900;
    if (mobile) { panelEl.setAttribute("role", "dialog"); panelEl.setAttribute("aria-modal", "true"); }
    else { panelEl.removeAttribute("role"); panelEl.removeAttribute("aria-modal"); }
    const mainEl = rootEl.querySelector(".agent-main");
    const sideEl = rootEl.querySelector(".agent-sidebar-slot");
    if (mainEl) mainEl.inert = mobile;
    if (sideEl) sideEl.inert = mobile;
  };
  function syncTabListOpenAttr(tab = store.getState().artifactScopeTab) {
    if (listOpen && tab === "artifacts") artTabBtn.dataset.listOpen = "true"; else delete artTabBtn.dataset.listOpen;
    if (listOpen && tab === "scratch") scratchTabBtn.dataset.listOpen = "true"; else delete scratchTabBtn.dataset.listOpen;
  }
  function setListOpen(next) {
    listOpen = Boolean(next);
    listColEl.hidden = !listOpen;
    listScrimEl.hidden = !listOpen;
    panelEl.classList.toggle("is-list-open", listOpen);
    syncTabListOpenAttr();
  }
  function closePanel() { setListOpen(false); store.setArtifactPanelOpen(false); syncMobileModality(false); rootEl.querySelector("#agent-artifacts-toggle-btn")?.focus(); }

  function switchTab(tab) {
    if (tab === store.getState().artifactScopeTab) { setListOpen(!listOpen); return; }
    store.setArtifactScopeTab(tab);
    artTabBtn.setAttribute("aria-selected", tab === "artifacts" ? "true" : "false");
    scratchTabBtn.setAttribute("aria-selected", tab === "scratch" ? "true" : "false");
    setListOpen(true);
  }

  tablistEl.addEventListener("keydown", (ev) => {
    if (ev.key !== "ArrowLeft" && ev.key !== "ArrowRight") return;
    ev.preventDefault();
    const next = store.getState().artifactScopeTab === "artifacts" ? "scratch" : "artifacts";
    switchTab(next);
    (next === "artifacts" ? artTabBtn : scratchTabBtn).focus();
  });

  // Drag & keyboard resize splitter
  const onPointerMove = (ev) => {
    if (!dragging) return;
    const rect = rootEl.getBoundingClientRect();
    setPanelWidth(rect.right - ev.clientX);
  };
  const stopDrag = () => {
    if (!dragging) return;
    dragging = false;
    splitterEl.classList.remove("is-dragging");
    saveWidth(activeWidth);
  };
  splitterEl.addEventListener("pointerdown", (ev) => {
    ev.preventDefault();
    dragging = true;
    splitterEl.classList.add("is-dragging");
    splitterEl.setPointerCapture?.(ev.pointerId);
  });
  splitterEl.addEventListener("pointermove", onPointerMove);
  splitterEl.addEventListener("pointerup", stopDrag);
  splitterEl.addEventListener("pointercancel", stopDrag);
  splitterEl.addEventListener("dblclick", () => { setPanelWidth(DEFAULT_WIDTH_PX); saveWidth(activeWidth); });
  splitterEl.addEventListener("keydown", (ev) => {
    if (ev.key !== "ArrowLeft" && ev.key !== "ArrowRight") return;
    ev.preventDefault();
    const step = ev.shiftKey ? 64 : 24;
    setPanelWidth(activeWidth + (ev.key === "ArrowLeft" ? step : -step));
    saveWidth(activeWidth);
  });

  searchInput.addEventListener("input", () => { listFilter = searchInput.value.trim().toLowerCase(); renderList(store.getState()); });

  const onKeydown = (ev) => {
    if (ev.altKey && ev.shiftKey && ev.key.toLowerCase() === "a") {
      ev.preventDefault();
      store.setArtifactPanelOpen(!store.getState().artifactPanelOpen);
      return;
    }
    if (ev.key === "Escape" && store.getState().artifactPanelOpen) {
      if (listOpen) { ev.preventDefault(); setListOpen(false); (store.getState().artifactScopeTab === "scratch" ? scratchTabBtn : artTabBtn).focus(); return; }
      if ((rootEl.clientWidth || window.innerWidth) <= 900) closePanel();
    }
  };
  window.addEventListener("keydown", onKeydown);

  async function refreshLists(showErrors = false) {
    const sid = store.getState().activeSessionId;
    if (!sid || listLoading) return;
    listLoading = true;
    try {
      const [artRes, scRes] = await Promise.all([api.listArtifacts(sid), api.listScratchFiles(sid)]);
      if (store.getState().activeSessionId !== sid) return;
      store.setArtifactsList(artRes?.artifacts || [], Boolean(artRes?.truncated));
      store.setScratchFiles(scRes?.files || [], Boolean(scRes?.truncated));
      listLoading = false;
      resolvePendingJumpRef(store.getState());
    } catch (err) {
      if (showErrors) bridge?.showToast?.(err?.message || "Could not load conversation artifacts.", true);
    } finally {
      listLoading = false;
    }
  }

  function resolvePendingJumpRef(state) {
    const ref = state.artifactJumpRef;
    if (!ref) return false;
    if (ref.startsWith("@artifacts/")) {
      const rel = ref.slice("@artifacts/".length);
      for (const a of state.artifactsById.values()) {
        if (a.rel_path === rel || a.ref === ref) { store.clearArtifactJumpRef(); selectKey(`artifact:${a.id}`); return true; }
      }
      if (!listLoading) { store.clearArtifactJumpRef(); bridge?.showToast?.(`Artifact not found: ${ref}`, true); }
      return false;
    }
    if (ref.startsWith("@scratch/")) {
      const rel = ref.slice("@scratch/".length);
      const found = state.scratchFiles.find((f) => f.rel_path === rel || f.ref === ref);
      if (found) { store.clearArtifactJumpRef(); selectKey(`scratch:${found.rel_path}`); return true; }
      if (!listLoading) { store.clearArtifactJumpRef(); bridge?.showToast?.(`Scratch file not found: ${ref}`, true); }
    }
    return false;
  }

  function getItems(state) {
    if (state.artifactScopeTab === "scratch") {
      return state.scratchFiles.map((f) => ({ key: `scratch:${f.rel_path}`, scope: "scratch", ...f, id: f.rel_path, version: 1, has_diff: false, sha256: "" }));
    }
    return Array.from(state.artifactsById.values())
      .sort((a, b) => Date.parse(b.updated_at || "") - Date.parse(a.updated_at || ""))
      .map((a) => ({ key: `artifact:${a.id}`, scope: "artifact", ...a }));
  }

  function getActiveItem(state) {
    const all = [
      ...Array.from(state.artifactsById.values()).map((a) => ({ key: `artifact:${a.id}`, scope: "artifact", ...a })),
      ...state.scratchFiles.map((f) => ({ key: `scratch:${f.rel_path}`, scope: "scratch", ...f, id: f.rel_path, version: 1, has_diff: false, sha256: "" })),
    ];
    return all.find((x) => x.key === state.activeArtifactKey) || null;
  }

  function selectKey(key) {
    const state = store.getState();
    const item = [...Array.from(state.artifactsById.values()).map((a) => ({ key: `artifact:${a.id}`, ...a })), ...state.scratchFiles.map((f) => ({ key: `scratch:${f.rel_path}`, ...f }))].find((x) => x.key === key) || null;
    if (item) { viewMode = defaultModeForKind(item.kind); htmlPreviewAllowed = false; }
    loadedKey = ""; loadingKey = ""; loadingVersion = "";
    setListOpen(false);
    store.setActiveArtifactKey(key);
  }

  function renderList(state) {
    artTabCount.textContent = String(state.artifactCount || state.artifactsById.size);
    scratchTabCount.textContent = String(state.scratchFiles.length);
    artTabBtn.setAttribute("aria-selected", state.artifactScopeTab === "artifacts" ? "true" : "false");
    scratchTabBtn.setAttribute("aria-selected", state.artifactScopeTab === "scratch" ? "true" : "false");
    syncTabListOpenAttr(state.artifactScopeTab);
    truncBanner.hidden = !(state.artifactScopeTab === "artifacts" ? state.artifactsTruncated : state.scratchTruncated);

    const items = getItems(state);
    searchWrap.hidden = items.length <= 6 && !listFilter;
    const filtered = listFilter ? items.filter((i) => `${i.title} ${i.rel_path}`.toLowerCase().includes(listFilter)) : items;

    if (filtered.length === 0) {
      const msg = listFilter
        ? `No files match "${searchInput.value.trim()}".`
        : state.artifactScopeTab === "scratch"
          ? "No scratch scripts yet. Ask the agent to write a helper script to @scratch/."
          : "No conversation artifacts yet. Plans, reports, diagrams, and exports written to @artifacts/ appear here.";
      replaceContent(listEl, h("li", { className: "agent-art-state", text: msg }));
      return;
    }

    replaceContent(listEl, filtered.map((item) => {
      const [stem, ext] = splitFilenameExt(item.title || item.rel_path);
      return h("li", null, h("button", {
        type: "button",
        className: "agent-art-item-btn",
        "aria-current": state.activeArtifactKey === item.key ? "true" : null,
        on: { click: () => selectKey(item.key) },
      },
        h("span", { className: "agent-art-filename" }, h("span", { text: stem }), ext ? ext : null),
        h("span", { className: "agent-art-item-meta", text: `${item.kind} · ${formatBytes(item.size_bytes)} · ${formatCompactAge(item.updated_at)}` })
      ));
    }));
  }

  function renderToolbar(state, item) {
    if (!item) {
      activeTitleEl.textContent = state.artifactScopeTab === "scratch" ? "Scratch" : "Artifacts";
      activeMetaEl.textContent = "";
      replaceContent(modesEl);
      replaceContent(actionsEl);
      return;
    }
    activeTitleEl.textContent = item.title || item.rel_path;
    activeTitleEl.title = activeTitleEl.textContent;
    activeMetaEl.textContent = `${item.ref}${item.version > 1 ? ` · v${item.version}` : ""}`;
    activeMetaEl.title = activeMetaEl.textContent;

    const modeBtn = (mode, label) => h("button", {
      type: "button",
      className: "btn btn-sm agent-art-mode-btn",
      "aria-pressed": viewMode === mode ? "true" : "false",
      text: label,
      on: { click: () => { viewMode = mode; renderToolbar(state, item); loadAndRenderActive(state); } },
    });
    const mBtns = [];
    if (["markdown", "svg", "image", "media", "json", "xml", "csv", "diff"].includes(item.kind)) mBtns.push(modeBtn("preview", item.kind === "markdown" ? "Rendered" : item.kind === "json" || item.kind === "xml" ? "Tree" : item.kind === "csv" ? "Table" : "Preview"));
    if (item.kind !== "image" && item.kind !== "media" && item.kind !== "binary") mBtns.push(modeBtn("source", "Source"));
    if (item.kind === "json") mBtns.push(modeBtn("pretty", "Pretty"));
    if (item.has_diff) mBtns.push(modeBtn("diff", "Diff"));
    replaceContent(modesEl, mBtns);

    const sid = state.activeSessionId;
    const dlUrl = item.scope === "artifact" ? api.artifactContentUrl(sid, item.id, { download: true }) : api.scratchContentUrl(sid, item.rel_path, { download: true });
    const originNode = item.origin_msg_id ? rootEl.querySelector(`[data-message-id="${CSS.escape(item.origin_msg_id)}"]`) : null;
    replaceContent(actionsEl,
      viewMode === "source" || viewMode === "pretty" ? h("button", { type: "button", className: "btn btn-sm", "aria-pressed": wrapped ? "true" : "false", text: "Wrap", on: { click: () => { wrapped = !wrapped; activeCodeHandle?.setWrapped(wrapped); renderToolbar(state, item); } } }) : null,
      viewMode === "diff" || item.kind === "diff" ? h("button", { type: "button", className: "btn btn-sm", "aria-pressed": splitDiff ? "true" : "false", text: splitDiff ? "Split" : "Unified", on: { click: () => { splitDiff = !splitDiff; loadAndRenderActive(state); } } }) : null,
      h("button", { type: "button", className: "btn btn-sm", text: "Copy", on: { click: async () => { try { await navigator.clipboard.writeText(item.kind === "binary" || item.kind === "image" || item.kind === "media" ? item.ref : loadedText); bridge?.showToast?.("Copied", false); } catch (_) { bridge?.showToast?.("Copy failed", true); } } } }),
      h("a", { className: "btn btn-sm", href: dlUrl, download: item.rel_path.split("/").pop() || "file", text: "Download" }),
      item.scope === "artifact" ? h("button", { type: "button", className: "btn btn-sm", disabled: !state.activeSession?.workspace_root, title: state.activeSession?.workspace_root ? "Copy artifact into project workspace" : "Attach a workspace first", text: "Save to Project", on: { click: () => promoteDialog.open(item.rel_path.split("/").pop() || item.rel_path) } }) : null,
      originNode ? h("button", { type: "button", className: "btn btn-sm", text: "Origin", on: { click: () => originNode.scrollIntoView({ behavior: "smooth", block: "center" }) } }) : null,
      h("button", { type: "button", className: "btn btn-sm", text: "Delete", on: { click: async () => {
        try {
          if (item.scope === "artifact") await api.deleteArtifact(sid, item.id);
          else await api.deleteScratchFile(sid, item.rel_path);
          await refreshLists(false);
          store.setActiveArtifactKey("");
          setListOpen(true);
          announce(rootEl, `Deleted ${item.ref}`);
        } catch (err) {
          bridge?.showToast?.(err?.message || "Failed to delete file.", true);
        }
      } } })
    );
  }

  async function ensureTextLoaded(sid, item, append = false) {
    const versionKey = `${item.sha256 || item.updated_at || ""}`;
    if (!append && loadedKey === item.key && loadedVersion === versionKey) return true;
    if (loadAbort) loadAbort.abort();
    loadAbort = new AbortController();
    const offset = append ? loadedMeta.nextOffset : 0;
    const res = item.scope === "artifact"
      ? await api.fetchArtifactSlice(sid, item.id, offset, 1048576, loadAbort.signal)
      : await api.fetchScratchSlice(sid, item.rel_path, offset, 1048576, loadAbort.signal);
    loadedKey = item.key;
    loadedVersion = versionKey;
    loadedText = append ? loadedText + res.text : res.text;
    loadedMeta = { totalBytes: res.totalBytes, nextOffset: res.nextOffset, hasMore: res.hasMore, redacted: res.redacted || loadedMeta.redacted };
    return true;
  }

  async function loadAndRenderActive(state) {
    const item = getActiveItem(state);
    renderToolbar(state, item);
    activeCodeHandle = null;
    if (!item) {
      loadingKey = ""; loadingVersion = "";
      replaceContent(stageEl, h("div", { className: "agent-art-state", text: state.artifactJumpRef ? "Loading file..." : "Select a file from the list to preview it." }));
      return;
    }
    const versionKey = `${item.sha256 || item.updated_at || ""}`;
    const sid = state.activeSessionId;
    const rawUrl = item.scope === "artifact"
      ? api.artifactContentUrl(sid, item.id, { raw: true, version: item.sha256 || item.updated_at })
      : api.scratchContentUrl(sid, item.rel_path, { raw: true, version: item.updated_at });
    const dlUrl = item.scope === "artifact"
      ? api.artifactContentUrl(sid, item.id, { download: true })
      : api.scratchContentUrl(sid, item.rel_path, { download: true });

    try {
      if (viewMode === "diff") {
        loadingKey = item.key; loadingVersion = versionKey;
        replaceContent(stageEl, h("div", { className: "agent-art-state", text: "Loading diff..." }));
        const diff = await api.fetchArtifactDiff(sid, item.id);
        loadedKey = item.key; loadedVersion = versionKey; loadingKey = ""; loadingVersion = "";
        replaceContent(stageEl, buildDiffViewEl(diff.unified_diff || "", item.ref, { split: splitDiff }));
        return;
      }
      if (item.kind === "binary") {
        loadedKey = item.key; loadedVersion = versionKey; loadingKey = ""; loadingVersion = "";
        replaceContent(stageEl, renderBinaryMetaCard({ name: item.rel_path.split("/").pop(), mime: item.mime, sizeBytes: item.size_bytes, sha256: item.sha256, updatedAt: formatCompactAge(item.updated_at), downloadUrl: dlUrl }));
        return;
      }
      if (viewMode === "preview" && (item.kind === "svg" || item.kind === "image")) {
        loadedKey = item.key; loadedVersion = versionKey; loadingKey = ""; loadingVersion = "";
        replaceContent(stageEl, renderSvgOrImageViewer({ url: rawUrl, mime: item.mime, name: item.title || item.rel_path, isSvg: item.kind === "svg", rootEl }));
        return;
      }
      if (item.kind === "media") {
        loadedKey = item.key; loadedVersion = versionKey; loadingKey = ""; loadingVersion = "";
        replaceContent(stageEl, renderMediaPlayer({ url: rawUrl, mime: item.mime, name: item.title || item.rel_path }));
        return;
      }

      loadingKey = item.key; loadingVersion = versionKey;
      replaceContent(stageEl, h("div", { className: "agent-art-state", text: `Loading ${item.title || item.rel_path}...` }));
      await ensureTextLoaded(sid, item, false);
      loadingKey = ""; loadingVersion = "";
      if (item.kind === "markdown" && viewMode === "preview") {
        const mdEl = h("div", { className: "agent-msg-text probe-markdown" });
        if (typeof bridge?.renderMarkdown === "function") safeSetRenderedHtml(mdEl, bridge.renderMarkdown(loadedText, { streaming: false }));
        else mdEl.appendChild(h("pre", { className: "agent-code-view mono", text: loadedText }));
        replaceContent(stageEl, mdEl);
        return;
      }
      if (item.kind === "diff" && viewMode === "preview") {
        replaceContent(stageEl, buildDiffViewEl(loadedText, item.ref, { split: splitDiff }));
        return;
      }
      if (item.kind === "json" && viewMode === "preview") {
        replaceContent(stageEl, renderJsonTreeViewer({ text: loadedText, relPath: item.rel_path, bridge }));
        return;
      }
      if (item.kind === "xml" && viewMode === "preview") {
        replaceContent(stageEl, renderXmlTreeViewer(loadedText));
        return;
      }
      if (item.kind === "csv" && viewMode === "preview") {
        replaceContent(stageEl, renderCsvTableViewer({ text: loadedText, relPath: item.rel_path, title: item.title }));
        return;
      }
      if (item.kind === "html" && htmlPreviewAllowed) {
        const bar = h("div", { className: "agent-media-bar" },
          h("button", { type: "button", className: "btn btn-sm", text: "Back to source", on: { click: () => { htmlPreviewAllowed = false; loadAndRenderActive(state); } } }),
          h("span", { className: "agent-art-active-meta", text: "Sandboxed iframe (scripts disabled; relative assets blocked by CSP)." })
        );
        replaceContent(stageEl, bar, h("iframe", { className: "agent-art-iframe", sandbox: "", src: rawUrl, title: item.title || item.rel_path }));
        return;
      }
      const displayText = item.kind === "json" && viewMode === "pretty" ? formatPrettyJson(loadedText, item.rel_path) : loadedText;
      activeCodeHandle = renderCodeViewer({
        text: displayText, kind: item.kind, wrapped,
        hasMore: loadedMeta.hasMore, totalBytes: loadedMeta.totalBytes, loadedBytes: loadedMeta.nextOffset, redacted: loadedMeta.redacted,
        onLoadMore: async () => { await ensureTextLoaded(sid, item, true); loadAndRenderActive(store.getState()); },
      });
      const extra = item.kind === "html" ? h("div", { className: "agent-media-bar" }, h("button", { type: "button", className: "btn btn-sm", text: "Sandboxed preview", on: { click: () => { htmlPreviewAllowed = true; loadAndRenderActive(state); } } })) : null;
      replaceContent(stageEl, extra, activeCodeHandle.el);
    } catch (err) {
      if (err?.name === "AbortError") return;
      loadingKey = ""; loadingVersion = "";
      replaceContent(stageEl, h("div", { className: "agent-art-state is-error", role: "alert", text: err?.message || "Failed to load file preview." }));
    }
  }

  function update(state, reason) {
    const isOpen = Boolean(state.artifactPanelOpen);
    rootEl.classList.toggle("is-artifacts-open", isOpen);
    syncMobileModality(isOpen);
    if (isOpen && (rootEl.clientWidth || window.innerWidth) <= 1180 && (rootEl.clientWidth || window.innerWidth) > 900 && !state.sidebarCollapsed) {
      store.setSidebarCollapsed(true);
    }
    if (state.activeSessionId !== lastSessionId) {
      lastSessionId = state.activeSessionId || "";
      loadedKey = ""; loadingKey = ""; loadingVersion = "";
      listFilter = "";
      searchInput.value = "";
      if (lastSessionId && (isOpen || (state.artifactCount || 0) > 0)) refreshLists(false);
    }
    if (reason === "artifacts-panel" && isOpen) {
      refreshLists(false);
      if (state.artifactJumpRef) setListOpen(false);
      else if (!state.activeArtifactKey) setListOpen(true);
    }
    if (isOpen && state.artifactJumpRef && resolvePendingJumpRef(state)) return;
    renderList(state);
    if (isOpen) {
      const items = getItems(state);
      if (!state.activeArtifactKey && items.length > 0 && !state.artifactJumpRef) {
        store.setActiveArtifactKey(items[0].key);
        return;
      }
      const item = getActiveItem(state);
      const versionKey = item ? `${item.sha256 || item.updated_at || ""}` : "";
      const alreadyLoaded = Boolean(item && loadedKey === item.key && loadedVersion === versionKey);
      const alreadyLoading = Boolean(item && loadingKey === item.key && loadingVersion === versionKey);
      if (!item || (!alreadyLoaded && !alreadyLoading)) {
        loadAndRenderActive(state);
      }
    }
  }

  function destroy() {
    window.removeEventListener("keydown", onKeydown);
    syncMobileModality(false);
    if (loadAbort) loadAbort.abort();
    splitterEl.remove();
    slotEl.remove();
    backdropEl.remove();
    promoteDialog.destroy();
  }

  return { update, destroy, refreshLists };
}
