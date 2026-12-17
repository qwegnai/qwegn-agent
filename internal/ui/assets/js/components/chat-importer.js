/**
 * Legacy Browser Chat Importer (projects qwg.webui.chats.v1 sessions onto Agent API batches).
 */

import { h } from "../dom.js";
import { announce } from "../platform.js";

const IMPORTED_IDS_KEY = "qwg.agent.imported_chat_ids.v1";
const MAX_BATCH_BYTES = 24 * 1024 * 1024;
const ALLOWED_DATA_URL_RE = /^data:(image\/(?:png|jpeg|webp|gif)|video\/(?:mp4|webm));base64,/i;

function readImportedIds() {
  try {
    const raw = localStorage.getItem(IMPORTED_IDS_KEY);
    if (!raw) return new Set();
    const parsed = JSON.parse(raw);
    return new Set(Array.isArray(parsed) ? parsed.filter((v) => typeof v === "string") : []);
  } catch (_) {
    return new Set();
  }
}

function writeImportedIds(idSet) {
  try {
    localStorage.setItem(IMPORTED_IDS_KEY, JSON.stringify(Array.from(idSet)));
  } catch (_) {
    // Ignore storage quota errors cleanly.
  }
}

function projectMediaList(list) {
  if (!Array.isArray(list)) return [];
  const out = [];
  for (const item of list) {
    if (!item || typeof item.dataUrl !== "string" || !ALLOWED_DATA_URL_RE.test(item.dataUrl)) continue;
    out.push({ name: typeof item.name === "string" ? item.name.slice(0, 200) : "attachment", dataUrl: item.dataUrl });
  }
  return out;
}

function projectLegacySession(raw) {
  if (!raw || typeof raw !== "object" || typeof raw.id !== "string" || !raw.id) return null;
  const rawMessages = Array.isArray(raw.messages) ? raw.messages : [];
  if (rawMessages.length === 0) return null;
  const messages = [];
  for (const m of rawMessages) {
    if (!m || typeof m !== "object") continue;
    messages.push({
      id: typeof m.id === "string" ? m.id : "",
      role: typeof m.role === "string" ? m.role : "user",
      content: typeof m.content === "string" ? m.content : "",
      reasoning: typeof m.reasoning === "string" ? m.reasoning : "",
      toolCalls: Array.isArray(m.toolCalls) ? m.toolCalls : [],
      toolCallId: typeof m.toolCallId === "string" ? m.toolCallId : "",
      toolName: typeof m.toolName === "string" ? m.toolName : "",
      images: projectMediaList(m.images),
      videos: projectMediaList(m.videos),
      createdAt: Number.isFinite(Number(m.createdAt)) ? Number(m.createdAt) : 0,
    });
  }
  if (messages.length === 0) return null;
  const tempVal = raw.params?.temperature;
  const temperature = tempVal === null || tempVal === undefined || tempVal === "" ? null : Number.isFinite(Number(tempVal)) ? Number(tempVal) : null;
  return {
    id: raw.id,
    title: typeof raw.title === "string" ? raw.title : "Imported chat",
    systemPrompt: typeof raw.systemPrompt === "string" ? raw.systemPrompt : "",
    workspacePath: typeof raw.workspacePath === "string" ? raw.workspacePath : "",
    params: { temperature, reasoningEffort: typeof raw.params?.reasoningEffort === "string" ? raw.params.reasoningEffort : "inherit" },
    messages,
    createdAt: Number.isFinite(Number(raw.createdAt)) ? Number(raw.createdAt) : Date.now(),
    updatedAt: Number.isFinite(Number(raw.updatedAt)) ? Number(raw.updatedAt) : Date.now(),
  };
}

function packImportBatches(projectedSessions) {
  const encoder = new TextEncoder();
  const batches = [];
  const clientWarnings = [];
  let currentBatch = [];
  let currentBytes = 128;

  for (const session of projectedSessions) {
    let candidate = session;
    let candidateBytes = encoder.encode(JSON.stringify(candidate)).byteLength;
    if (candidateBytes > MAX_BATCH_BYTES) {
      candidate = { ...candidate, messages: candidate.messages.map((m) => ({ ...m, images: [], videos: [] })) };
      candidateBytes = encoder.encode(JSON.stringify(candidate)).byteLength;
      clientWarnings.push(`Stripped oversized media from "${candidate.title}" to stay under 24 MiB import limit.`);
    }
    if (candidateBytes > MAX_BATCH_BYTES) {
      clientWarnings.push(`Skipped "${candidate.title}": text exceeds 24 MiB batch ceiling.`);
      continue;
    }
    if (currentBatch.length > 0 && currentBytes + candidateBytes + 2 > MAX_BATCH_BYTES) {
      batches.push(currentBatch);
      currentBatch = [];
      currentBytes = 128;
    }
    currentBatch.push(candidate);
    currentBytes += candidateBytes + 2;
  }
  if (currentBatch.length > 0) batches.push(currentBatch);
  return { batches, clientWarnings };
}

export function createChatImporter(api, bridge, callbacks) {
  let importDismissed = false;
  let importBusy = false;
  let localCandidates = [];

  const summaryEl = h("p", { id: "agent-import-summary", className: "agent-import-summary" });
  const importBtn = h("button", { id: "agent-import-btn", type: "button", className: "btn btn-primary btn-sm", text: "Import Browser Chats" });
  const dismissBtn = h("button", {
    id: "agent-import-dismiss-btn",
    type: "button",
    className: "btn btn-sm",
    text: "Dismiss",
    on: { click: () => { importDismissed = true; cardEl.hidden = true; } },
  });
  const cardEl = h("div", { id: "agent-import-card", className: "agent-import-card", hidden: true }, summaryEl, h("div", { className: "agent-import-actions" }, importBtn, dismissBtn));

  function scan() {
    if (typeof bridge?.readLocalChatSessions !== "function") { localCandidates = []; return; }
    try {
      const rawVal = bridge.readLocalChatSessions();
      const parsed = typeof rawVal === "string" ? JSON.parse(rawVal) : rawVal;
      const list = Array.isArray(parsed) ? parsed : Array.isArray(parsed?.sessions) ? parsed.sessions : [];
      const done = readImportedIds();
      localCandidates = list.map(projectLegacySession).filter((s) => s !== null && !done.has(s.id));
    } catch (_) {
      localCandidates = [];
    }
  }

  function updateCard() {
    if (importDismissed || localCandidates.length === 0) { cardEl.hidden = true; return; }
    cardEl.hidden = false;
    const count = localCandidates.length;
    summaryEl.textContent = `${count} local browser ${count === 1 ? "chat" : "chats"} ready to import into durable Agent history (localStorage stays untouched).`;
  }

  const onImportClick = async () => {
    if (importBusy || localCandidates.length === 0) return;
    importBusy = true;
    importBtn.setAttribute("aria-disabled", "true");
    importBtn.textContent = "Importing…";
    const { batches, clientWarnings } = packImportBatches(localCandidates);
    const importedIds = readImportedIds();
    let importedCount = 0;
    let skippedCount = 0;
    let warningCount = clientWarnings.length;

    try {
      for (const batch of batches) {
        const res = await api.importSessions({ source: "qwg.webui.chats.v1", skip_existing: true, sessions: batch });
        for (const item of Array.isArray(res?.imported) ? res.imported : []) { if (item?.source_id) importedIds.add(item.source_id); importedCount += 1; }
        for (const item of Array.isArray(res?.skipped) ? res.skipped : []) { if (item?.source_id) importedIds.add(item.source_id); skippedCount += 1; }
        warningCount += Array.isArray(res?.warnings) ? res.warnings.length : 0;
      }
      writeImportedIds(importedIds);
      scan();
      const msg = warningCount > 0
        ? `Imported ${importedCount} browser chats (${skippedCount} skipped, ${warningCount} warnings).`
        : `Imported ${importedCount} browser chats (${skippedCount} skipped).`;
      bridge?.showToast?.(msg, false);
      announce(callbacks.rootEl, msg);
      callbacks.onImported();
    } catch (err) {
      writeImportedIds(importedIds);
      const msg = err?.message || "Browser chat import failed.";
      bridge?.showToast?.(msg, true);
      announce(callbacks.rootEl, msg, "assertive");
    } finally {
      importBusy = false;
      importBtn.removeAttribute("aria-disabled");
      importBtn.textContent = "Import Browser Chats";
      updateCard();
    }
  };
  importBtn.addEventListener("click", onImportClick);
  scan();
  updateCard();

  return {
    el: cardEl,
    update: updateCard,
    destroy() { importBtn.removeEventListener("click", onImportClick); },
  };
}
