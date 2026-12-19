/**
 * Tool Execution Card, Unified Diff Builder, Streaming Blob Viewer Modal & Hash-Checked Undo
 * (Spec 03 §4.4). All diffs, outputs, and arguments render strictly via textContent.
 */

import { capPreviewText, createCopyIconButton, formatBytes, formatDuration, h, isValidSha256, shortSha } from "../dom.js";
import { announce, requestCloseDialog } from "../platform.js";
import { createDiffStatEl } from "./diff-stats.js";
import { jumpToFilteredWarning } from "./warning-review.js";

const SLICE_LIMIT = 1048576;

const TOOL_STATUS_META = {
  pending_approval: { glyph: "⚠", label: "Awaiting Approval" },
  running: { glyph: "◐", label: "Running" },
  succeeded: { glyph: "✓", label: "Succeeded" },
  failed: { glyph: "✕", label: "Failed" },
  denied: { glyph: "⊘", label: "Denied" },
  cancelled: { glyph: "■", label: "Cancelled" },
  timed_out: { glyph: "⏱", label: "Timed Out" },
};

function summarizeToolTarget(run) {
  if (run.edited_path) return run.edited_path;
  const args = run.args;
  if (!args || typeof args !== "object") return "";
  const str = String(args.path || args.url || args.dest_path || args.command || args.query || args.question || args.title || args.server_name || args.subagent_id || args.action || args.pattern || "").replace(/\s+/g, " ").trim();
  return str.length > 72 ? `${str.slice(0, 72)}…` : str;
}

function buildUnifiedDiffEl(diffText, editedPath) {
  const scrollEl = h("div", {
    className: "agent-diff-scroll mono",
    role: "region",
    tabindex: "0",
    "aria-label": `Unified diff for ${editedPath || "file"}`,
  });

  let oldLine = 0;
  let newLine = 0;
  for (const rawLine of String(diffText || "").split("\n")) {
    let kind = "ctx";
    let prefix = " ";
    let oldNum = "";
    let newNum = "";
    let content = rawLine;

    if (rawLine.startsWith("@@")) {
      kind = "hunk";
      prefix = "@@";
      const match = /@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@/.exec(rawLine);
      if (match) {
        oldLine = Number(match[1]);
        newLine = Number(match[2]);
      }
      content = rawLine.slice(2).trimStart();
    } else if (rawLine.startsWith("+++") || rawLine.startsWith("---")) {
      kind = "meta";
      prefix = rawLine.slice(0, 3);
      content = rawLine.slice(3);
    } else if (rawLine.startsWith("+")) {
      kind = "add";
      prefix = "+";
      newNum = newLine > 0 ? String(newLine++) : "";
      content = rawLine.slice(1);
    } else if (rawLine.startsWith("-")) {
      kind = "del";
      prefix = "-";
      oldNum = oldLine > 0 ? String(oldLine++) : "";
      content = rawLine.slice(1);
    } else {
      if (oldLine > 0) oldNum = String(oldLine++);
      if (newLine > 0) newNum = String(newLine++);
      content = rawLine.startsWith(" ") ? rawLine.slice(1) : rawLine;
    }

    scrollEl.appendChild(
      h(
        "div",
        { className: `agent-diff-line is-${kind}` },
        h("span", { className: "agent-diff-num", text: oldNum }),
        h("span", { className: "agent-diff-num", text: newNum }),
        h("span", { className: "agent-diff-prefix", text: prefix }),
        h("span", { className: "agent-diff-text", text: content })
      )
    );
  }
  return scrollEl;
}

export function createToolDialogs(rootEl, store, api, bridge) {
  let activeBlobAbort = null;
  let activeObjectUrl = "";
  let currentBlobSha = "";
  let currentOffset = 0;
  let currentDecoder = null;
  let loadingSlice = false;
  let pendingDriftRunId = "";
  let pendingDriftSessionId = "";

  const undoBusyHint = h("span", { id: "agent-undo-busy-hint", className: "sr-only", text: "Stop the active turn before undoing edits." });

  const blobLiveEl = h("p", { className: "sr-only agent-dialog-live", role: "status", "aria-live": "polite", "aria-atomic": "true" });
  const blobTitleEl = h("h1", { id: "agent-blob-title", className: "agent-modal-title", text: "Tool Output" });
  const blobMetaEl = h("span", { id: "agent-blob-meta", className: "agent-modal-meta mono" });
  const blobWrapBtn = h("button", { id: "agent-blob-wrap-btn", type: "button", className: "btn btn-sm", "aria-pressed": "false", text: "Wrap" });
  const blobCopyBtn = h("button", { type: "button", className: "btn btn-sm", command: "--copy", commandfor: "agent-blob-code", text: "Copy" });
  const blobDownloadLink = h("a", { id: "agent-blob-download", className: "btn btn-sm", download: "tool-output.txt", text: "Download" });
  const blobCloseBtn = h("button", { type: "button", className: "btn btn-sm", command: "close", commandfor: "agent-blob-dialog", autofocus: true, text: "Close" });
  const blobCodeEl = h("code", { id: "agent-blob-code" });
  const blobPreEl = h("pre", { className: "agent-blob-pre mono", role: "region", tabindex: "0", "aria-label": "Full tool output" }, blobCodeEl);
  const blobLoadMoreBtn = h("button", { id: "agent-blob-more-btn", type: "button", className: "btn btn-primary btn-sm", hidden: true, text: "Load Next 1 MiB" });

  const blobDialog = h(
    "dialog",
    { id: "agent-blob-dialog", className: "agent-dialog agent-blob-dialog", closedby: "any", "aria-labelledby": "agent-blob-title" },
    blobLiveEl,
    h(
      "div",
      { className: "agent-modal-head" },
      h("div", { className: "agent-modal-title-wrap" }, blobTitleEl, blobMetaEl),
      h(
        "div",
        { className: "agent-modal-actions" },
        blobWrapBtn,
        h("span", { className: "agent-copy-wrap" }, blobCopyBtn, h("span", { className: "agent-copy-tip", role: "status" })),
        blobDownloadLink,
        blobCloseBtn
      )
    ),
    blobPreEl,
    h("div", { className: "agent-modal-foot" }, blobLoadMoreBtn)
  );

  const driftLiveEl = h("p", { className: "sr-only agent-dialog-live", role: "status", "aria-live": "polite", "aria-atomic": "true" });
  const driftPathEl = h("code", { id: "agent-undo-drift-path", className: "mono" });
  const driftExpectedEl = h("code", { id: "agent-undo-drift-expected", className: "mono" });
  const driftActualEl = h("code", { id: "agent-undo-drift-actual", className: "mono" });
  const driftDialog = h(
    "dialog",
    { id: "agent-undo-drift-dialog", className: "agent-dialog agent-drift-dialog", closedby: "closerequest", "aria-labelledby": "agent-undo-drift-title" },
    driftLiveEl,
    h("h1", { id: "agent-undo-drift-title", className: "agent-modal-title", text: "File Modified Since Edit" }),
    h("p", { className: "agent-modal-body" }, "The file ", driftPathEl, " changed outside this edit. Restoring will overwrite the current workspace version."),
    h("dl", { className: "agent-drift-hashes" }, h("dt", { text: "Expected SHA-256" }), h("dd", null, driftExpectedEl), h("dt", { text: "Current SHA-256" }), h("dd", null, driftActualEl)),
    h(
      "form",
      { method: "dialog", className: "agent-modal-foot" },
      h("button", { type: "submit", value: "cancel", className: "btn btn-sm", autofocus: true, text: "Cancel" }),
      h("button", { type: "submit", value: "force", className: "btn btn-danger btn-sm", text: "Force Restore" })
    )
  );

  const hostEl = h("div", { className: "agent-dialogs-host" }, undoBusyHint, blobDialog, driftDialog);
  rootEl.appendChild(hostEl);

  const onWrapToggle = () => {
    const next = blobWrapBtn.getAttribute("aria-pressed") !== "true";
    blobWrapBtn.setAttribute("aria-pressed", next ? "true" : "false");
    blobPreEl.classList.toggle("is-wrapped", next);
  };
  blobWrapBtn.addEventListener("click", onWrapToggle);

  function cleanupBlobResources() {
    if (activeBlobAbort) { activeBlobAbort.abort(); activeBlobAbort = null; }
    if (activeObjectUrl) { URL.revokeObjectURL(activeObjectUrl); activeObjectUrl = ""; }
    currentBlobSha = "";
    currentOffset = 0;
    currentDecoder = null;
    loadingSlice = false;
    blobLoadMoreBtn.removeAttribute("aria-disabled");
    blobLoadMoreBtn.textContent = "Load Next 1 MiB";
  }

  const onBlobClose = () => { blobDialog.returnValue = ""; cleanupBlobResources(); };
  blobDialog.addEventListener("close", onBlobClose);

  async function loadNextBlobSlice() {
    if (loadingSlice || blobLoadMoreBtn.getAttribute("aria-disabled") === "true") return;
    if (!isValidSha256(currentBlobSha)) return;
    loadingSlice = true;
    if (activeBlobAbort) activeBlobAbort.abort();
    activeBlobAbort = new AbortController();
    blobLoadMoreBtn.setAttribute("aria-disabled", "true");
    blobLoadMoreBtn.textContent = "Loading…";

    try {
      const { buffer, totalBytes, hasMore } = await api.fetchBlobSlice(
        currentBlobSha,
        currentOffset,
        SLICE_LIMIT,
        activeBlobAbort.signal
      );
      if (!currentDecoder) currentDecoder = new TextDecoder("utf-8");
      const decoded = currentDecoder.decode(new Uint8Array(buffer), { stream: hasMore });
      currentOffset += buffer.byteLength;
      blobCodeEl.textContent = (blobCodeEl.textContent || "") + decoded;
      blobMetaEl.textContent = `${formatBytes(currentOffset)} / ${formatBytes(totalBytes)}`;
      blobLoadMoreBtn.hidden = !hasMore;
      announce(
        rootEl,
        hasMore
          ? `Loaded ${formatBytes(currentOffset)} of ${formatBytes(totalBytes)}`
          : `Loaded full output (${formatBytes(totalBytes)})`
      );
    } catch (err) {
      if (err?.name === "AbortError") return;
      const msg = err?.message || "Failed to load tool output blob.";
      blobMetaEl.textContent = msg;
      announce(rootEl, msg, "assertive");
    } finally {
      loadingSlice = false;
      blobLoadMoreBtn.removeAttribute("aria-disabled");
      blobLoadMoreBtn.textContent = "Load Next 1 MiB";
    }
  }
  blobLoadMoreBtn.addEventListener("click", loadNextBlobSlice);

  async function openBlobViewer(run) {
    cleanupBlobResources();
    blobTitleEl.textContent = `${run.tool_name || "Tool"} Output`;
    blobCodeEl.textContent = "";
    blobMetaEl.textContent = "Loading…";
    blobLoadMoreBtn.hidden = true;

    const blobId = run.output_blob_id;
    if (blobId && isValidSha256(blobId)) {
      currentBlobSha = blobId;
      currentOffset = 0;
      currentDecoder = new TextDecoder("utf-8");
      blobDownloadLink.href = api.blobDownloadUrl(blobId);
      blobDownloadLink.download = `${run.tool_name || "output"}-${blobId.slice(0, 8)}.txt`;
      if (!blobDialog.open) blobDialog.showModal();
      await loadNextBlobSlice();
      return;
    }

    const inlineText = String(run.output_inline || "");
    blobCodeEl.textContent = inlineText;
    blobMetaEl.textContent = formatBytes(run.output_bytes || new TextEncoder().encode(inlineText).byteLength);
    activeObjectUrl = URL.createObjectURL(new Blob([inlineText], { type: "text/plain;charset=utf-8" }));
    blobDownloadLink.href = activeObjectUrl;
    blobDownloadLink.download = `${run.tool_name || "output"}.txt`;
    if (!blobDialog.open) blobDialog.showModal();
  }

  async function executeUndo(run, force = false) {
    const sessionId = store.getState().activeSessionId || "";
    try {
      const res = await api.undoToolRun(run.id, force, sessionId);
      store.markToolRunUndone(run.id, res?.undone_at);
      const msg = `Restored ${res?.rel_path || run.edited_path || "file"}`;
      bridge?.showToast?.(msg, false);
      announce(rootEl, msg);
    } catch (err) {
      if (err?.code === "SESSION_BUSY") {
        const msg = "Stop the active turn before undoing edits.";
        bridge?.showToast?.(msg, true);
        announce(rootEl, msg, "assertive");
        return;
      }
      if (err?.code === "UNDO_DRIFT_CONFLICT" && !force) {
        const details = err.details || {};
        pendingDriftRunId = run.id;
        pendingDriftSessionId = sessionId;
        driftPathEl.textContent = details.rel_path || run.edited_path || "workspace file";
        driftExpectedEl.textContent = shortSha(details.expected_sha256);
        driftActualEl.textContent =
          details.actual_sha256 === null || details.actual_sha256 === undefined
            ? "<deleted>"
            : shortSha(details.actual_sha256);
        driftDialog.returnValue = "";
        if (!driftDialog.open) driftDialog.showModal();
        announce(rootEl, "Workspace file changed since edit; confirm force restore or cancel.");
        return;
      }
      const msg = err?.message || "Undo failed.";
      bridge?.showToast?.(msg, true);
      announce(rootEl, msg, "assertive");
    }
  }

  const onDriftClose = async () => {
    const decision = driftDialog.returnValue;
    driftDialog.returnValue = "";
    const runId = pendingDriftRunId;
    const sessionId = pendingDriftSessionId;
    pendingDriftRunId = "";
    pendingDriftSessionId = "";
    if (decision !== "force" || !runId) return;
    if (sessionId && store.getState().activeSessionId !== sessionId) return;
    await executeUndo(store.getState().toolRunsById.get(runId) || { id: runId }, true);
  };
  driftDialog.addEventListener("close", onDriftClose);

  return {
    openBlobViewer,
    executeUndo,
    destroy() {
      cleanupBlobResources();
      blobWrapBtn.removeEventListener("click", onWrapToggle);
      blobDialog.removeEventListener("close", onBlobClose);
      blobLoadMoreBtn.removeEventListener("click", loadNextBlobSlice);
      driftDialog.removeEventListener("close", onDriftClose);
      if (blobDialog.open) requestCloseDialog(blobDialog);
      if (driftDialog.open) driftDialog.close();
      hostEl.remove();
    },
  };
}

const COMPACT_READ_TOOLS = new Set([
  "read_file",
  "search_files",
  "qwg_vault_query",
  "qwg_vault_status",
  "qwg_episodic_recover",
  "qwg_status",
]);

export function isCompactReadTool(run) {
  return Boolean(run && run.status === "succeeded" && COMPACT_READ_TOOLS.has(run.tool_name));
}

function summarizeRunDurationMs(runs) {
  let total = 0;
  for (const r of runs) {
    if (!r.started_at || !r.finished_at) continue;
    const d = Date.parse(r.finished_at) - Date.parse(r.started_at);
    if (Number.isFinite(d) && d > 0) total += d;
  }
  return total > 0 ? `${Math.round(total)} ms` : "";
}

function summarizeBurstToolNames(runs) {
  const counts = new Map();
  for (const r of runs) {
    const n = r.tool_name || "tool";
    counts.set(n, (counts.get(n) || 0) + 1);
  }
  return Array.from(counts.entries())
    .map(([n, c]) => (c > 1 ? `${n} (${c})` : n))
    .join(", ");
}

export function renderToolBurstGroup(runs, opts) {
  const names = summarizeBurstToolNames(runs);
  const totalDur = summarizeRunDurationMs(runs);
  const groupKey = `burst:${runs.map((r) => r.id).join(",")}`;
  const isOpen = opts.isOpenKey?.has(groupKey);

  const summary = h(
    "summary",
    { className: "agent-compact-pill-summary" },
    h(
      "span",
      { className: "agent-compact-pill-left" },
      h("span", { className: "agent-pill-glyph is-succeeded", "aria-hidden": "true", text: "✓" }),
      h("span", { className: "agent-pill-name mono", text: `${runs.length} tool calls` }),
      h("span", { className: "agent-pill-preview mono", text: names })
    ),
    h(
      "span",
      { className: "agent-compact-pill-right" },
      totalDur ? h("span", { className: "agent-pill-dur mono", text: totalDur }) : null,
      h("span", { className: "agent-pill-chev", "aria-hidden": "true", text: "▸" })
    )
  );

  const body = h(
    "div",
    { className: "agent-compact-burst-list" },
    runs.map((run) => renderToolCard(run, opts))
  );

  return h(
    "details",
    {
      className: "agent-compact-pill is-tool-burst",
      open: isOpen ? true : null,
      on: { toggle: (ev) => opts.onToggleGroup?.(groupKey, Boolean(ev.currentTarget?.open)) },
    },
    summary,
    body
  );
}

export function renderToolCard(run, opts) {
  const status = run.status || "running";
  const meta = TOOL_STATUS_META[status] || TOOL_STATUS_META.running;
  const targetSummary = summarizeToolTarget(run);
  const duration = formatDuration(run.started_at, run.finished_at);
  const isSessionBusy = opts.sessionStatus === "running" || opts.sessionStatus === "awaiting_approval";

  const actions = [];
  const rawOutput = opts.liveOutput?.text !== undefined ? opts.liveOutput.text : String(run.output_inline || "");
  const preview = capPreviewText(rawOutput);
  const outputBytes = Number(run.output_bytes) || 0;
  if (Boolean(run.output_blob_id) || outputBytes > 8192 || preview.truncated) {
    actions.push(
      h("button", {
        type: "button",
        className: "btn btn-sm",
        dataset: { toolAction: "view-blob", runId: run.id },
        text: outputBytes > 0 ? `View Full (${formatBytes(outputBytes)})` : "View Full Output",
        on: { click: () => opts.onViewBlob(run) },
      })
    );
  }
  if (run.tool_name === "edit_file" && run.undoable === true && !run.undone_at) {
    actions.push(
      h("button", {
        type: "button",
        className: "btn btn-sm",
        dataset: { toolAction: "undo-edit", runId: run.id },
        "aria-disabled": isSessionBusy ? "true" : null,
        "aria-describedby": isSessionBusy ? "agent-undo-busy-hint" : null,
        text: "Undo Edit",
        on: {
          click: (ev) => {
            if (ev.currentTarget?.getAttribute("aria-disabled") === "true") return;
            opts.onUndo(run);
          },
        },
      })
    );
  }
  if (run.status === "running" && opts.onStop) actions.push(h("button", { type: "button", className: "btn btn-sm btn-danger", title: "Stop this command and the agent turn", text: "Stop", on: { click: () => opts.onStop(run) } }));
  const copyPayload = run.diff_unified || rawOutput || (run.args && Object.keys(run.args).length > 0 ? JSON.stringify(run.args, null, 2) : "");
  if (copyPayload) {
    actions.push(
      createCopyIconButton({
        getText: () => copyPayload,
        label: run.diff_unified ? "Copy diff" : "Copy tool output",
      })
    );
  }

  const bodyNodes = [];
  if (actions.length > 0 || run.error_code || run.undone_at || String(run.guard_reason || "").startsWith("[unsandboxed]") || (run.source === "mcp" && run.server_name)) {
    const subMeta = [];
    if (String(run.guard_reason || "").startsWith("[unsandboxed]")) subMeta.push(h("span", { className: "agent-unsandboxed-pill mono", text: "unsandboxed" }));
    if (run.source === "mcp" && run.server_name) subMeta.push(h("span", { className: "knob-pill mono", text: `mcp:${run.server_name}` }));
    if (run.error_code) subMeta.push(h("span", { className: "agent-error-pill mono", text: run.error_code }));
    if (run.undone_at) subMeta.push(h("span", { className: "agent-status-badge is-undone", text: "✓ Undone" }));
    bodyNodes.push(
      h("div", { className: "agent-compact-pill-actions" }, h("div", { className: "agent-tool-meta" }, subMeta), h("div", { className: "agent-tool-actions" }, actions))
    );
  }
  if (run.args && Object.keys(run.args).length > 0) {
    bodyNodes.push(
      h("pre", { className: "agent-tool-args mono", role: "region", tabindex: "0", "aria-label": `Arguments for ${run.tool_name || "tool"}` }, h("code", { text: JSON.stringify(run.args, null, 2) }))
    );
  }
  if (run.tool_name === "edit_file" && run.diff_unified) {
    bodyNodes.push(buildUnifiedDiffEl(run.diff_unified, run.edited_path));
  }
  if (preview.text) {
    bodyNodes.push(
      h("pre", { className: "agent-tool-output mono", role: "region", tabindex: "0", "aria-label": "Tool output preview" }, h("code", { text: preview.text }))
    );
  }
  if (run.tool_name === "run_shell") bodyNodes.push(h("p", { className: "agent-tool-note", text: "Shell filesystem changes cannot be undone automatically." }));

  const leftNodes = [
    h("span", { className: `agent-pill-glyph is-${status}`, "aria-hidden": "true", text: meta.glyph }),
    h("code", { className: "agent-pill-name mono", text: run.tool_name || "tool" }),
  ];
  if (targetSummary) leftNodes.push(h("span", { className: "agent-pill-preview mono", text: targetSummary }));

  const rightNodes = [];
  if (rawOutput.includes("[QUARANTINED: prompt injection filtered")) {
    rightNodes.push(h("button", { type: "button", className: "agent-filtered-cue", title: "Click to inspect filtered prompt-injection content", text: "⚠ Filtered", on: { click: (ev) => { ev.preventDefault(); ev.stopPropagation(); jumpToFilteredWarning(ev.currentTarget, run.id); } } }));
  }
  if (run.tool_name === "edit_file" && run.diff_unified) {
    rightNodes.push(createDiffStatEl(run.diff_unified));
  }
  if (duration) rightNodes.push(h("span", { className: "agent-pill-dur mono", text: duration }));
  if (status === "running") rightNodes.push(h("span", { className: "agent-pill-dur", text: "running" }));
  rightNodes.push(h("span", { className: "agent-pill-chev", "aria-hidden": "true", text: "▸" }));

  return h(
    "details",
    {
      className: `agent-compact-pill agent-tool-card is-${status}`,
      dataset: { toolRunId: run.id, status },
      open: opts.isOpen ? true : null,
      on: { toggle: (ev) => opts.onToggleOpen(run.id, Boolean(ev.currentTarget?.open)) },
    },
    h(
      "summary",
      { className: "agent-compact-pill-summary" },
      h("span", { className: "agent-compact-pill-left" }, leftNodes),
      h("span", { className: "agent-compact-pill-right" }, rightNodes)
    ),
    h("div", { className: "agent-tool-body agent-compact-pill-body" }, bodyNodes)
  );
}
