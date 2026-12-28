/**
 * Composer Floating Palettes: / Slash (Commands, Installed Skills, MCP Tools),
 * @ Mentions (@file from inherited project workspace, @chat from conversations),
 * and Inline System Prompt Preset Selector.
 */

import { h, replaceContent } from "../dom.js";

const BUILTIN_COMMANDS = [
  { name: "/plan", desc: "Toggle read-only Plan mode or /plan <task> to draft & approve a plan" },
  { name: "/challenge", desc: "Switch to Design Challenger preset to falsify assumptions & compare tradeoffs" },
  { name: "/goal", desc: "Break down & iterate autonomously until solved (/goal <task>)" },
  { name: "/automation", desc: "Guide creating a background automation via Q&A (/automation <goal>)" },
  { name: "/orchestrate", desc: "Switch to Orchestrator preset for multi-agent DAG delegation" },
  { name: "/delegate", desc: "Prefill a delegate_task subagent/DAG prompt without switching preset" },
  { name: "/stop-agents", desc: "Stop all active queued or running subagents in this conversation" },
  { name: "/web", desc: "Toggle web search, fetch & download for this conversation" },
  { name: "/host", desc: "Toggle Host Mode: run outside the Seatbelt sandbox (/host on|off)" },
  { name: "/add-dir", desc: "Attach an extra folder to this session (/add-dir <path>)" },
  { name: "/autopilot", desc: "Toggle supervised Autopilot execution (budgets, verify & supervise)" },
  { name: "/compact", desc: "Losslessly summarize older turns to reclaim context" },
  { name: "/reload-skills", desc: "Rescan project & global SKILL.md files without restarting" },
  { name: "/preset", desc: "Switch system prompt preset for this conversation" },
  { name: "/mode", desc: "Cycle approval mode (read-only / ask / sandbox-auto)" },
  { name: "/new", desc: "Start a fresh conversation inheriting project workspace" },
  { name: "/clear", desc: "Clear attached context chips and draft text" },
  { name: "/help", desc: "Show slash commands, skills, and @ mentions usage" },
];

export function createComposerPalettes(wrapEl, inputEl, store, api, callbacks) {
  let mode = null; // "slash" | "mention" | "preset" | null
  let selectedIdx = 0;
  let currentItems = [];
  let cachedFiles = [];
  let cachedChats = [];
  let fetchDebounce = 0;
  let lastSlashQuery = "";
  let lastSkillsFetchAt = 0;
  let skillsFetchInFlight = false;

  const popoverEl = h("div", { id: "agent-composer-palette", className: "agent-palette-popover", role: "listbox", "aria-label": "Composer suggestions", hidden: true });
  wrapEl.insertBefore(popoverEl, wrapEl.firstChild);
  inputEl.setAttribute("role", "combobox");
  inputEl.setAttribute("aria-autocomplete", "list");
  inputEl.setAttribute("aria-controls", "agent-composer-palette");
  inputEl.setAttribute("aria-expanded", "false");

  const onOutsidePointerDown = (ev) => {
    if (!mode || popoverEl.hidden) return;
    if (ev.target instanceof Node && !wrapEl.contains(ev.target)) close();
  };
  const onWrapKeydown = (ev) => {
    if (ev.target === inputEl) return;
    handleKeydown(ev);
  };
  document.addEventListener("pointerdown", onOutsidePointerDown);
  wrapEl.addEventListener("keydown", onWrapKeydown);

  function close() {
    mode = null;
    selectedIdx = 0;
    currentItems = [];
    popoverEl.hidden = true;
    popoverEl.replaceChildren();
    inputEl.setAttribute("aria-expanded", "false");
    inputEl.removeAttribute("aria-activedescendant");
  }

  function syncActiveOption() {
    const opts = popoverEl.querySelectorAll('[role="option"]');
    let activeEl = null;
    opts.forEach((btn, idx) => {
      const isAct = idx === selectedIdx;
      btn.classList.toggle("is-active", isAct);
      btn.setAttribute("aria-selected", isAct ? "true" : "false");
      if (isAct) activeEl = btn;
    });
    if (activeEl?.id) {
      inputEl.setAttribute("aria-activedescendant", activeEl.id);
      activeEl.scrollIntoView?.({ block: "nearest" });
    } else {
      inputEl.removeAttribute("aria-activedescendant");
    }
  }

  function renderPaletteRows(groups) {
    currentItems = [];
    const nodes = [];
    let flatIdx = 0;

    for (const grp of groups) {
      if (!grp.items || grp.items.length === 0) continue;
      nodes.push(h("div", { className: "agent-palette-group", text: grp.title }));
      for (const item of grp.items) {
        const idx = flatIdx++;
        currentItems.push(item);

        const left = [
          item.dotClass ? h("span", { className: `agent-mcp-dot is-${item.dotClass}`, "aria-hidden": "true" }) : null,
          h("span", { className: "agent-palette-title mono", text: item.title }),
          item.desc ? h("span", { className: "agent-palette-desc", text: item.desc }) : null,
        ].filter(Boolean);

        const btn = h(
          "button",
          {
            id: `agent-palette-opt-${idx}`,
            type: "button",
            role: "option",
            "aria-selected": idx === selectedIdx ? "true" : "false",
            className: idx === selectedIdx ? "agent-palette-item is-active" : "agent-palette-item",
            on: { click: () => item.onSelect() },
          },
          h("span", { className: "agent-palette-left" }, left),
          item.badge ? h("span", { className: `agent-source-tag ${item.badgeClass || ""}`, text: item.badge }) : null
        );
        nodes.push(btn);
      }
    }

    if (nodes.length === 0) {
      nodes.push(h("div", { className: "agent-palette-desc", text: "No matching items." }));
    }
    popoverEl.hidden = false;
    inputEl.setAttribute("aria-expanded", "true");
    replaceContent(popoverEl, nodes);
    syncActiveOption();
  }

  function stripTrailingTrigger(sigil) {
    const re = sigil === "/" ? /(?:^|\s)\/[^\s]*$/ : /(?:^|\s)@[^\s]*$/;
    inputEl.value = inputEl.value.replace(re, (m) => (m.startsWith(" ") ? " " : ""));
  }

  function renderSlash(query = "") {
    const q = query.trim().toLowerCase();
    const state = store.getState();

    const cmdItems = BUILTIN_COMMANDS.filter(
      (c) => !q || c.name.toLowerCase().includes(q) || c.desc.toLowerCase().includes(q)
    ).map((c) => ({
      title: c.name,
      desc: c.desc,
      badge: "cmd",
      onSelect: () => {
        close();
        callbacks.onCommand?.(c.name);
      },
    }));

    const skillItems = (state.skills || [])
      .filter((s) => !q || s.name.toLowerCase().includes(q) || String(s.description || "").toLowerCase().includes(q))
      .slice(0, 35)
      .map((s) => ({
        title: `/${s.name}`,
        desc: s.description || s.source,
        badge: s.source || "global",
        badgeClass: `is-${s.source || "global"}`,
        onSelect: () => {
          stripTrailingTrigger("/");
          close();
          callbacks.onAttachRef?.({ kind: "skill", label: `/skill: ${s.name}`, skill_name: s.name });
          inputEl.focus();
        },
      }));

    const mcpItems = [];
    for (const srv of state.mcpServers || []) {
      for (const tool of srv.tools || []) {
        const label = `${srv.name}/${tool.name}`;
        if (!q || label.toLowerCase().includes(q) || String(tool.description || "").toLowerCase().includes(q)) {
          mcpItems.push({
            dotClass: srv.status || "offline",
            title: label,
            desc: srv.status === "offline" ? "server offline (Reconnect in sidebar)" : (tool.description || srv.origin),
            badge: srv.status || "mcp",
            onSelect: () => {
              stripTrailingTrigger("/");
              close();
              callbacks.onAttachRef?.({
                kind: "mcp",
                label: `/mcp: ${label}`,
                server_name: srv.name,
                tool_name: tool.name,
              });
              inputEl.focus();
            },
          });
        }
      }
    }

    renderPaletteRows([
      { title: "Commands", items: cmdItems },
      { title: "Installed Skills", items: skillItems },
      { title: "MCP Servers & Tools", items: mcpItems.slice(0, 40) },
    ]);
  }

  function renderMention(query = "") {
    const fileItems = cachedFiles.map((f) => ({
      title: `@${f.split("/").pop()}`,
      desc: f,
      badge: "file",
      badgeClass: "is-project",
      onSelect: () => {
        stripTrailingTrigger("@");
        close();
        callbacks.onAttachRef?.({ kind: "file", label: `@file: ${f.split("/").pop()}`, path: f });
        inputEl.focus();
      },
    }));

    const chatItems = cachedChats.map((c) => ({
      title: `@${c.title || "Conversation"}`,
      desc: c.project_name || "Chats",
      badge: "chat",
      badgeClass: "is-qwg",
      onSelect: () => {
        stripTrailingTrigger("@");
        close();
        callbacks.onAttachRef?.({ kind: "chat", label: `@chat: ${c.title || c.id}`, session_id: c.id });
        inputEl.focus();
      },
    }));

    renderPaletteRows([
      { title: "Workspace Files", items: fileItems },
      { title: "Other Conversations", items: chatItems },
    ]);
  }

  async function fetchMentions(query) {
    const sessId = store.getState().activeSessionId;
    if (!sessId) {
      cachedFiles = [];
      cachedChats = [];
      if (mode === "mention") renderMention(query);
      return;
    }
    try {
      const [fRes, cRes] = await Promise.all([
        api.searchSessionFiles(sessId, query).catch(() => ({ files: [] })),
        api.searchMentionSessions(sessId, query).catch(() => ({ sessions: [] })),
      ]);
      cachedFiles = Array.isArray(fRes?.files) ? fRes.files : [];
      cachedChats = Array.isArray(cRes?.sessions) ? cRes.sessions : [];
      if (mode === "mention") renderMention(query);
    } catch (_) {
      // Keep previous cached items cleanly.
    }
  }

  function renderPresets() {
    const state = store.getState();
    const activePreset = state.activeSession?.preset_id || "coding-agent";
    const items = (state.presets || []).map((p) => ({
      title: p.name,
      desc: p.description,
      badge: p.id === activePreset ? "✓" : "",
      badgeClass: p.id === activePreset ? "is-project" : "",
      onSelect: () => {
        close();
        callbacks.onSelectPreset?.(p);
      },
    }));
    renderPaletteRows([{ title: "System Prompt Presets", items }]);
  }

  function refreshSkillsIfStale() {
    if (skillsFetchInFlight || typeof api.listSkills !== "function") return;
    const now = Date.now();
    if (now - lastSkillsFetchAt < 3000) return;
    lastSkillsFetchAt = now;
    skillsFetchInFlight = true;
    const ws = store.getState().activeSession?.workspace_root || "";
    api.listSkills(ws)
      .then((res) => {
        if (Array.isArray(res?.skills)) {
          store.setSkills(res.skills);
          if (mode === "slash") renderSlash(lastSlashQuery);
        }
      })
      .catch(() => {})
      .finally(() => { skillsFetchInFlight = false; });
  }

  function openSlash(query = "") {
    mode = "slash";
    lastSlashQuery = query;
    selectedIdx = 0;
    renderSlash(query);
    refreshSkillsIfStale();
  }

  function openMention(query = "") {
    mode = "mention";
    selectedIdx = 0;
    renderMention(query);
    window.clearTimeout(fetchDebounce);
    fetchDebounce = window.setTimeout(() => fetchMentions(query), 80);
  }

  function openPresets() {
    if (mode === "preset") { close(); return; }
    mode = "preset";
    selectedIdx = 0;
    renderPresets();
  }

  function handleInput() {
    const val = inputEl.value;
    const slashMatch = val.match(/(?:^|\s)\/([^\s]*)$/);
    const atMatch = val.match(/(?:^|\s)@([^\s]*)$/);
    if (slashMatch) {
      openSlash(slashMatch[1]);
    } else if (atMatch) {
      openMention(atMatch[1]);
    } else if (mode === "slash" || mode === "mention") {
      close();
    }
  }

  function handleKeydown(ev) {
    if (!mode || popoverEl.hidden) return false;
    if (ev.key === "Escape") {
      ev.preventDefault();
      close();
      return true;
    }
    if (ev.key === "ArrowDown" && currentItems.length > 0) {
      ev.preventDefault();
      selectedIdx = (selectedIdx + 1) % currentItems.length;
      syncActiveOption();
      return true;
    }
    if (ev.key === "ArrowUp" && currentItems.length > 0) {
      ev.preventDefault();
      selectedIdx = (selectedIdx - 1 + currentItems.length) % currentItems.length;
      syncActiveOption();
      return true;
    }
    if (ev.key === "Enter" && !ev.shiftKey && !ev.isComposing && currentItems[selectedIdx]) {
      ev.preventDefault();
      currentItems[selectedIdx].onSelect();
      return true;
    }
    return false;
  }

  return {
    openSlash: () => (mode === "slash" ? close() : openSlash("")),
    openMention: () => (mode === "mention" ? close() : openMention("")),
    openPresets,
    close,
    handleInput,
    handleKeydown,
    destroy() {
      window.clearTimeout(fetchDebounce);
      document.removeEventListener("pointerdown", onOutsidePointerDown);
      wrapEl.removeEventListener("keydown", onWrapKeydown);
      popoverEl.remove();
    },
  };
}
