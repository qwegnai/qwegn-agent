/**
 * Bounded live tool output buffer helper for Agent store.
 */

import { formatBytes, formatDurationMs } from "./dom.js";

const LIVE_HEAD_BYTES = 4096;
const LIVE_TAIL_BYTES = 3584;
const LIVE_LIMIT_BYTES = 8192;
const utf8Encoder = new TextEncoder();
const utf8Decoder = new TextDecoder("utf-8", { fatal: false });

function concatUint8(a, b) {
  const out = new Uint8Array(a.byteLength + b.byteLength);
  out.set(a, 0);
  out.set(b, a.byteLength);
  return out;
}

export function appendLiveOutput(prev, chunk, serverTruncated) {
  const chunkBytes = utf8Encoder.encode(String(chunk || ""));
  const entry = prev || { rawBytes: new Uint8Array(0), headBytes: null, tailBytes: new Uint8Array(0), totalBytes: 0, truncated: false, text: "" };
  entry.totalBytes += chunkBytes.byteLength;
  entry.truncated = entry.truncated || Boolean(serverTruncated);
  if (!entry.headBytes) {
    const combined = concatUint8(entry.rawBytes, chunkBytes);
    if (combined.byteLength <= LIVE_LIMIT_BYTES) {
      entry.rawBytes = combined;
      entry.text = utf8Decoder.decode(combined);
      return entry;
    }
    entry.headBytes = combined.slice(0, LIVE_HEAD_BYTES);
    entry.tailBytes = combined.slice(combined.byteLength - LIVE_TAIL_BYTES);
    entry.rawBytes = new Uint8Array(0);
    entry.truncated = true;
  } else {
    const combinedTail = concatUint8(entry.tailBytes, chunkBytes);
    entry.tailBytes = combinedTail.byteLength > LIVE_TAIL_BYTES ? combinedTail.slice(combinedTail.byteLength - LIVE_TAIL_BYTES) : combinedTail;
    entry.truncated = true;
  }
  const omitted = Math.max(0, entry.totalBytes - entry.headBytes.byteLength - entry.tailBytes.byteLength);
  entry.text = `${utf8Decoder.decode(entry.headBytes)}\n… [${formatBytes(omitted)} omitted: open View Full Output] …\n${utf8Decoder.decode(entry.tailBytes)}`;
  return entry;
}

export function rebuildRecentWorkspaces(state) {
  const seen = new Set();
  const next = [];
  const add = (p) => {
    const clean = String(p || "").trim();
    if (clean && !seen.has(clean)) {
      seen.add(clean);
      next.push(clean);
    }
  };
  for (const p of state.projects) add(p.workspace_root);
  for (const s of state.sessions) add(s.workspace_root);
  for (const r of state.settings?.locked?.allowed_workspace_roots || []) add(r);
  const prev = state.recentWorkspaces;
  state.recentWorkspaces = next.slice(0, 16);
  return prev.length !== state.recentWorkspaces.length || prev.some((v, i) => v !== state.recentWorkspaces[i]);
}

export function hydratePlanAndQuestions(state, detail) {
  state.plan = detail?.plan ? { ...detail.plan, items: Array.isArray(detail.plan.items) ? detail.plan.items.slice() : [] } : null;
  state.queue = Array.isArray(detail?.queue) ? detail.queue.map((q) => ({ ...q })) : [];
  const qs = Array.isArray(detail?.pending_questions) ? detail.pending_questions : [];
  state.questionsById = new Map(qs.map((q) => [q.id, { ...q }]));
  const srs = Array.isArray(detail?.pending_secret_requests) ? detail.pending_secret_requests : [];
  state.secretRequestsById = new Map(srs.map((r) => [r.id, { ...r }]));
  state.subagents = Array.isArray(detail?.subagents) ? detail.subagents.map((r) => ({ ...r })) : [];
  state.agentEdges = Array.isArray(detail?.agent_edges) ? detail.agent_edges.map((e) => ({ ...e })) : [];
  state.processes = Array.isArray(detail?.processes) ? detail.processes.map((p) => ({ ...p })) : [];
}

export function applyPlanSse(state, data) {
  if (!data?.plan) return;
  state.plan = { ...data.plan, items: Array.isArray(data.plan.items) ? data.plan.items.slice() : [] };
}

export function applyQuestionSse(state, eventName, data, upsertSessionSummary) {
  if (eventName === "tool.secret_request" && data?.secret_request?.id) {
    if (!(state.secretRequestsById instanceof Map)) state.secretRequestsById = new Map();
    state.secretRequestsById.set(data.secret_request.id, { ...data.secret_request });
    if (state.activeSession) {
      state.activeSession = { ...state.activeSession, status: "awaiting_approval" };
      upsertSessionSummary(state.activeSession, true);
    }
    return;
  }
  if (eventName === "secret_request.resolved" && data?.secret_request?.id) {
    if (!(state.secretRequestsById instanceof Map)) state.secretRequestsById = new Map();
    state.secretRequestsById.set(data.secret_request.id, { ...data.secret_request });
    if (state.activeSession?.status === "awaiting_approval" && state.liveTurn) {
      const pendingQ = Array.from(state.questionsById.values()).some((q) => (q.status || "pending") === "pending");
      const pendingA = Array.from(state.approvalsById.values()).some((a) => (a.decision || "pending") === "pending");
      const pendingS = Array.from(state.secretRequestsById.values()).some((r) => (r.status || "pending") === "pending");
      if (!pendingQ && !pendingA && !pendingS) {
        state.activeSession = { ...state.activeSession, status: "running" };
        upsertSessionSummary(state.activeSession, true);
      }
    }
    return;
  }
  if (eventName === "question.requested" && data?.question?.id) {
    state.questionsById.set(data.question.id, { ...data.question });
    if (state.activeSession) {
      state.activeSession = { ...state.activeSession, status: "awaiting_approval" };
      upsertSessionSummary(state.activeSession, true);
    }
    return;
  }
  if (eventName === "question.resolved" && data?.question_id && state.questionsById.has(data.question_id)) {
    const prev = state.questionsById.get(data.question_id);
    state.questionsById.set(data.question_id, {
      ...prev,
      status: data.status || prev.status,
      answer: data.answer ?? prev.answer,
      selected_option: data.selected_option ?? prev.selected_option,
      answered_at: data.answered_at || new Date().toISOString(),
    });
    if (state.activeSession?.status === "awaiting_approval" && state.liveTurn) {
      const pendingQ = Array.from(state.questionsById.values()).some((q) => (q.status || "pending") === "pending");
      const pendingA = Array.from(state.approvalsById.values()).some((a) => (a.decision || "pending") === "pending");
      if (!pendingQ && !pendingA) {
        state.activeSession = { ...state.activeSession, status: "running" };
        upsertSessionSummary(state.activeSession, true);
      }
    }
  }
}

export function applySubagentSse(state, eventName, data) {
  if (eventName === "subagent.started") {
    const incoming = Array.isArray(data?.runs) ? data.runs : [];
    const byId = new Map((state.subagents || []).map((r) => [r.id, r]));
    for (const r of incoming) {
      if (r?.id) byId.set(r.id, { ...r, live_output: "" });
    }
    state.subagents = Array.from(byId.values());
    const edges = Array.isArray(data?.edges) ? data.edges : [];
    const edgeById = new Map((state.agentEdges || []).map((e) => [e.id, e]));
    for (const e of edges) if (e?.id) edgeById.set(e.id, { ...e });
    state.agentEdges = Array.from(edgeById.values());
    return;
  }
  if (eventName === "subagent.progress" && data?.subagent_id) {
    const nextStatus = data.status || "running";
    const clearErr = nextStatus === "running" || nextStatus === "queued";
    state.subagents = (state.subagents || []).map((r) => {
      if (r.id !== data.subagent_id) return r;
      const liveOutput = typeof data.output_tail === "string" ? data.output_tail : r.live_output;
      return {
        ...r,
        status: nextStatus,
        steps_used: data.step ?? r.steps_used,
        live_output: liveOutput,
        error_text: clearErr ? null : r.error_text,
        failure_class: clearErr ? "" : r.failure_class,
      };
    });
    return;
  }
  if (eventName === "subagent.completed" && data?.run?.id) {
    const idx = (state.subagents || []).findIndex((r) => r.id === data.run.id);
    if (idx >= 0) {
      state.subagents[idx] = { ...state.subagents[idx], ...data.run, live_output: "" };
      state.subagents = state.subagents.slice();
    } else {
      state.subagents = [...(state.subagents || []), { ...data.run, live_output: "" }];
    }
  }
}

export function applyQueueSse(state, data) {
  state.queue = Array.isArray(data?.queue) ? data.queue.map((q) => ({ ...q })) : [];
}

export function applyProcessSse(state, data) {
  state.processes = Array.isArray(data?.processes) ? data.processes.map((p) => ({ ...p })) : [];
}

export function applyMessageCreatedSse(state, data) {
  const msg = data?.message;
  if (!msg?.id) return;
  const idx = state.messages.findIndex((m) => m.id === msg.id);
  if (idx >= 0) {
    state.messages[idx] = { ...msg };
    state.messages = state.messages.slice();
    return;
  }
  const optIdx = msg.role === "user" ? state.messages.findIndex((m) => m._optimistic && m.role === "user") : -1;
  if (optIdx >= 0) {
    const next = state.messages.slice();
    next[optIdx] = { ...msg };
    state.messages = next;
  } else {
    state.messages = [...state.messages, { ...msg }];
  }
  state.messages.sort((a, b) => (a.seq || 0) - (b.seq || 0));
}

export function computeTurnDurationsByMsgId(messages, isActiveTurn, toolRunsById = null, lastTurnCompletedAt = "") {
  const out = new Map();
  const maxToolEndByMsgId = new Map();
  if (toolRunsById instanceof Map) {
    for (const run of toolRunsById.values()) {
      if (!run?.message_id) continue;
      const endMs = Math.max(Date.parse(run.finished_at || "") || 0, Date.parse(run.started_at || "") || 0);
      if (endMs > (maxToolEndByMsgId.get(run.message_id) || 0)) maxToolEndByMsgId.set(run.message_id, endMs);
    }
  }
  let turnStartMs = NaN;
  let turnEndMs = 0;
  let lastAssistantMsg = null;
  const flush = () => {
    if (Number.isFinite(turnStartMs) && lastAssistantMsg?.id && turnEndMs >= turnStartMs) {
      const dur = formatDurationMs(turnEndMs - turnStartMs);
      if (dur) out.set(lastAssistantMsg.id, dur);
    }
    turnStartMs = NaN;
    turnEndMs = 0;
    lastAssistantMsg = null;
  };
  for (const m of messages || []) {
    if (m.role === "user") {
      flush();
      const ms = !m._optimistic && m.created_at ? Date.parse(m.created_at) : NaN;
      if (Number.isFinite(ms)) turnStartMs = ms;
    } else if (Number.isFinite(turnStartMs)) {
      const msgMs = Date.parse(m.created_at || "");
      if (Number.isFinite(msgMs) && msgMs > turnEndMs) turnEndMs = msgMs;
      if (m.role === "assistant") {
        lastAssistantMsg = m;
        const toolEndMs = maxToolEndByMsgId.get(m.id) || 0;
        if (toolEndMs > turnEndMs) turnEndMs = toolEndMs;
      }
    }
  }
  if (!isActiveTurn) {
    const doneMs = lastTurnCompletedAt ? Date.parse(lastTurnCompletedAt) : NaN;
    if (Number.isFinite(doneMs) && doneMs > turnEndMs) turnEndMs = doneMs;
    flush();
  }
  return out;
}

export function findFinalAssistantMsgIds(messages, isBusy = false) {
  const out = new Set();
  let lastFinal = null;
  const flush = () => {
    if (lastFinal?.id) out.add(lastFinal.id);
    lastFinal = null;
  };
  for (const m of messages || []) {
    if (m.role === "user") {
      flush();
    } else if (m.role === "assistant") {
      const hasToolCalls = (m.parts || []).some((p) => p.kind === "tool_call");
      lastFinal = hasToolCalls ? null : m;
    }
  }
  if (!isBusy) flush();
  return out;
}

export function syncActiveSessionFromSettings(state, settings, upsertSessionSummary) {
  if (!state.activeSession || !settings?.ergonomic) return false;
  const isAp = Boolean(state.activeSession.params?.autopilot || state.activeSession.params?.goal_mode);
  state.activeSession = {
    ...state.activeSession,
    compaction_threshold_ratio: settings.ergonomic.compaction_threshold_ratio ?? state.activeSession.compaction_threshold_ratio,
    max_steps: isAp ? state.activeSession.max_steps : (settings.ergonomic.max_steps_per_turn ?? state.activeSession.max_steps),
  };
  upsertSessionSummary(state.activeSession, true);
  return true;
}

const MAX_WARNINGS = 8;

// Warning codes that raise the persistent Decision-sidecar / Seatbelt banner.
const SIDECAR_BANNER_CODES = new Set([
  "SIDECAR_DEGRADED", "SANDBOX_ENFORCED_NO_DECISION_MODEL", "HOST_SCREEN_UNAVAILABLE", "DISK_POLICY_LOCKED",
]);
// Subset that also lands in the dismissible warning list.
const SIDECAR_WARNING_CODES = new Set([
  "SANDBOX_ENFORCED_NO_DECISION_MODEL", "HOST_SCREEN_UNAVAILABLE", "DISK_POLICY_LOCKED",
]);

// applyWarningSse folds one SSE warning event into state and returns the emit reasons.
export function applyWarningSse(state, data) {
  const code = String(data.code || "");
  if (SIDECAR_BANNER_CODES.has(code)) {
    state.sidecarWarning = {
      message: data.message || "Decision model unavailable; Seatbelt sandbox enforced.",
      details: data.details || null,
    };
    const reasons = ["health"];
    if (SIDECAR_WARNING_CODES.has(code)) {
      state.warnings = [...state.warnings.slice(-(MAX_WARNINGS - 1)), { code, message: data.message || code, ts: data.ts || new Date().toISOString() }];
      reasons.push("warning");
    }
    return reasons;
  }
  if (code === "VAULT_UNAUTHORIZED" && state.activeSession) {
    state.activeSession = { ...state.activeSession, vault_authorized: false };
    return ["workspace"];
  }
  state.warnings = [
    ...state.warnings.slice(-(MAX_WARNINGS - 1)),
    { code, message: data.message || code, details: data.details || null, ts: data.ts || new Date().toISOString() },
  ];
  return ["warning"];
}
