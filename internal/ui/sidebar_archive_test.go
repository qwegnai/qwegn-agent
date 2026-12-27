package ui_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const sidebarArchiveHarnessMJS = `
import assert from "node:assert/strict";
import path from "node:path";
import { pathToFileURL } from "node:url";

class MiniClassList {
  constructor(el) { this.el = el; this.set = new Set(); }
  syncFrom(str) {
    this.set = new Set(String(str || "").split(/\s+/).filter(Boolean));
  }
  syncTo() { this.el._className = Array.from(this.set).join(" "); }
  add(...names) { for (const n of names) if (n) this.set.add(n); this.syncTo(); }
  remove(...names) { for (const n of names) this.set.delete(n); this.syncTo(); }
  contains(n) { return this.set.has(n); }
  toggle(n, force) {
    const next = force === undefined ? !this.set.has(n) : Boolean(force);
    if (next) this.set.add(n); else this.set.delete(n);
    this.syncTo();
    return next;
  }
}

class MiniNode {
  constructor() {
    this.parentNode = null;
    this.childNodes = [];
  }
  appendChild(child) {
    if (!child) return child;
    if (child.isFragment) {
      for (const c of Array.from(child.childNodes)) this.appendChild(c);
      return child;
    }
    if (child.parentNode) child.parentNode.removeChild(child);
    child.parentNode = this;
    this.childNodes.push(child);
    return child;
  }
  insertBefore(node, ref) {
    if (!ref) return this.appendChild(node);
    if (node.parentNode) node.parentNode.removeChild(node);
    const idx = this.childNodes.indexOf(ref);
    node.parentNode = this;
    if (idx < 0) this.childNodes.push(node);
    else this.childNodes.splice(idx, 0, node);
    return node;
  }
  removeChild(child) {
    const idx = this.childNodes.indexOf(child);
    if (idx >= 0) {
      this.childNodes.splice(idx, 1);
      child.parentNode = null;
    }
    return child;
  }
  remove() {
    if (this.parentNode) this.parentNode.removeChild(this);
  }
  replaceChildren(...nodes) {
    for (const c of this.childNodes) c.parentNode = null;
    this.childNodes = [];
    for (const n of nodes) {
      if (n === null || n === undefined) continue;
      if (typeof n === "string") this.appendChild(new MiniText(n));
      else this.appendChild(n);
    }
  }
  get textContent() {
    return this.childNodes.map((c) => c.textContent).join("");
  }
  set textContent(v) {
    this.replaceChildren(new MiniText(String(v ?? "")));
  }
}

class MiniText extends MiniNode {
  constructor(text) { super(); this._text = String(text ?? ""); }
  get textContent() { return this._text; }
  set textContent(v) { this._text = String(v ?? ""); }
}

class MiniFragment extends MiniNode {
  constructor() { super(); this.isFragment = true; }
}

function matchesSimpleSelector(el, sel) {
  if (!(el instanceof MiniElement)) return false;
  if (sel.startsWith("#")) return el.id === sel.slice(1);
  if (sel.startsWith(".")) return el.classList.contains(sel.slice(1));
  const dataMatch = sel.match(/^\[data-([a-z-]+)="([^"]+)"\]$/);
  if (dataMatch) {
    const camel = dataMatch[1].replace(/-([a-z])/g, (_, c) => c.toUpperCase());
    return el.dataset[camel] === dataMatch[2];
  }
  return el.tagName.toLowerCase() === sel.toLowerCase();
}

class MiniElement extends MiniNode {
  constructor(tag) {
    super();
    this.tagName = String(tag).toUpperCase();
    this._className = "";
    this.classList = new MiniClassList(this);
    this.attrs = new Map();
    this.dataset = {};
    this.listeners = new Map();
    this.hidden = false;
    this.disabled = false;
    this.value = "";
    this.open = false;
    this.returnValue = "";
  }
  get id() { return this.attrs.get("id") || ""; }
  set id(v) { this.attrs.set("id", String(v)); }
  get className() { return this._className; }
  set className(v) { this._className = String(v || ""); this.classList.syncFrom(this._className); }
  setAttribute(k, v) {
    const s = String(v);
    this.attrs.set(k, s);
    if (k === "class") this.className = s;
    if (k === "hidden") this.hidden = true;
    if (k === "disabled") this.disabled = true;
  }
  getAttribute(k) { return this.attrs.has(k) ? this.attrs.get(k) : null; }
  hasAttribute(k) { return this.attrs.has(k); }
  removeAttribute(k) {
    this.attrs.delete(k);
    if (k === "hidden") this.hidden = false;
    if (k === "disabled") this.disabled = false;
  }
  addEventListener(type, fn) {
    if (!this.listeners.has(type)) this.listeners.set(type, new Set());
    this.listeners.get(type).add(fn);
  }
  removeEventListener(type, fn) {
    this.listeners.get(type)?.delete(fn);
  }
  focus() {}
  showModal() { this.open = true; }
  close() { this.open = false; }
  click() {
    let stopped = false;
    const ev = {
      target: this,
      currentTarget: this,
      defaultPrevented: false,
      preventDefault() { this.defaultPrevented = true; },
      stopPropagation() { stopped = true; },
    };
    let cur = this;
    while (cur && !stopped) {
      ev.currentTarget = cur;
      for (const fn of Array.from(cur.listeners?.get("click") || [])) {
        fn(ev);
      }
      cur = cur.parentNode;
    }
  }
  querySelectorAll(selector) {
    const parts = selector.trim().split(/\s+/);
    const out = [];
    const walk = (node) => {
      for (const child of node.childNodes) {
        if (child instanceof MiniElement) {
          if (matchesChain(child, parts)) out.push(child);
          walk(child);
        }
      }
    };
    const matchesChain = (el, chain) => {
      if (!matchesSimpleSelector(el, chain[chain.length - 1])) return false;
      let cur = el.parentNode;
      for (let i = chain.length - 2; i >= 0; i--) {
        while (cur && !(cur instanceof MiniElement && matchesSimpleSelector(cur, chain[i]))) {
          cur = cur.parentNode;
        }
        if (!cur) return false;
        cur = cur.parentNode;
      }
      return true;
    };
    walk(this);
    return out;
  }
  querySelector(selector) {
    return this.querySelectorAll(selector)[0] || null;
  }
}

globalThis.Node = MiniNode;
globalThis.Element = MiniElement;
globalThis.HTMLElement = MiniElement;
globalThis.HTMLButtonElement = MiniElement;
globalThis.HTMLDialogElement = MiniElement;
globalThis.localStorage = { getItem: () => null, setItem: () => {}, removeItem: () => {} };
globalThis.window = {
  location: { href: "http://127.0.0.1:8080/ui?tab=chat&session=s-active", search: "?tab=chat&session=s-active" },
  setTimeout: (fn, ms) => setTimeout(fn, ms),
  clearTimeout: (id) => clearTimeout(id),
  setInterval: (fn, ms) => setInterval(fn, ms),
  clearInterval: (id) => clearInterval(id),
  addEventListener: () => {},
  removeEventListener: () => {},
};
globalThis.document = {
  body: new MiniElement("body"),
  createElement: (tag) => new MiniElement(tag),
  createElementNS: (_ns, tag) => new MiniElement(tag),
  createTextNode: (t) => new MiniText(t),
  createDocumentFragment: () => new MiniFragment(),
  querySelector: () => null,
  querySelectorAll: () => [],
};

const assetsDir = process.env.ASSETS_DIR;
const sidebarMod = await import(pathToFileURL(path.join(assetsDir, "js/components/sidebar.js")).href);
const storeMod = await import(pathToFileURL(path.join(assetsDir, "js/store.js")).href);

const store = storeMod.createAgentStore();
const dbSessions = new Map([
  ["s-active", { id: "s-active", project_id: "p-1", title: "Active chat", status: "idle", updated_at: "2026-12-27T20:10:00Z" }],
  ["s-proj-2", { id: "s-proj-2", project_id: "p-1", title: "Second project chat", status: "idle", updated_at: "2026-12-27T20:05:00Z" }],
  ["s-proj-old", { id: "s-proj-old", project_id: "p-1", title: "Older paged project chat", status: "idle", updated_at: "2026-12-20T10:00:00Z" }],
  ["s-quick", { id: "s-quick", project_id: "", title: "Quick chat", status: "idle", updated_at: "2026-12-27T20:08:00Z" }],
]);

const api = {
  async listSessions(opts = {}) {
    const all = Array.from(dbSessions.values());
    if (opts.onlyArchived) {
      return { sessions: all.filter((s) => s.status === "archived"), next_cursor: null };
    }
    if (opts.projectId) {
      return { sessions: all.filter((s) => s.project_id === opts.projectId && s.status !== "archived"), next_cursor: null };
    }
    // Global active list omits s-proj-old to simulate >50 global sessions where older project chats live only in projectPages.
    return {
      sessions: all.filter((s) => s.id !== "s-proj-old" && s.status !== "archived"),
      next_cursor: null,
    };
  },
  async patchSession(id, patch) {
    const cur = dbSessions.get(id);
    const next = {
      ...cur,
      status: patch.archived ? "archived" : "idle",
      archived_at: patch.archived ? "2026-12-27T20:12:00Z" : null,
    };
    dbSessions.set(id, next);
    return { session: next };
  },
};

const rootEl = new MiniElement("div");
rootEl.appendChild(Object.assign(new MiniElement("p"), { id: "agent-live-polite" }));
rootEl.appendChild(Object.assign(new MiniElement("p"), { id: "agent-live-assertive" }));
const sidebarSlot = new MiniElement("div");
rootEl.appendChild(sidebarSlot);

const selected = [];
const deleted = [];
const refreshActiveOrArchived = async () => {
  const res = await api.listSessions({ onlyArchived: store.getState().archivedView });
  store.setSessions(res.sessions, res.next_cursor, false);
};

const sidebar = sidebarMod.createSidebar(sidebarSlot, store, api, {}, {
  rootEl,
  onSelectSession: (id) => selected.push(id),
  onCreateSession: () => {},
  onDeleteSession: (id) => deleted.push(id),
  onRemoteFilter: () => { void refreshActiveOrArchived(); },
  onLoadMore: () => {},
  onImported: () => {},
});

store.subscribe((st, reason) => sidebar.update(st, reason));
store.setProjects([{ id: "p-1", name: "qwegn-agent", workspace_root: "/tmp/qwegn-agent" }]);
await refreshActiveOrArchived();
store.hydrateSessionDetail({ session: dbSessions.get("s-active"), messages: [], tool_runs: [], pending_approvals: [], compactions: [] });
await new Promise((r) => setTimeout(r, 15));

// 1. Expand "Chats" group if collapsed and click project-less quick chat -> must call onSelectSession("s-quick").
const quickRow = sidebarSlot.querySelector('[data-session-id="s-quick"]');
assert.ok(quickRow, "expected quick chat row in sidebar");
quickRow.querySelector(".agent-session-select-btn").click();
assert.deepEqual(selected, ["s-quick"], "clicking quick chat must invoke onSelectSession");

// 2. Click a project chat inside loaded project group -> must call onSelectSession("s-proj-2").
const proj2Row = sidebarSlot.querySelector('[data-session-id="s-proj-2"]');
assert.ok(proj2Row, "expected project chat row s-proj-2");
proj2Row.querySelector(".agent-session-select-btn").click();
assert.deepEqual(selected, ["s-quick", "s-proj-2"], "clicking project chat must invoke onSelectSession");

// 3. Click delete button -> must invoke onDeleteSession without triggering onSelectSession.
proj2Row.querySelector(".agent-session-del").click();
assert.deepEqual(deleted, ["s-proj-2"], "clicking delete button must invoke onDeleteSession");
assert.deepEqual(selected, ["s-quick", "s-proj-2"], "delete click must not bubble to onSelectSession");

// 4. Archive project chat s-proj-2 -> must disappear immediately from active project group,
// and clicking Undo on the archive toast must restore it immediately!
proj2Row.querySelector(".agent-session-archive").click();
await new Promise((r) => setTimeout(r, 15));
assert.equal(
  sidebarSlot.querySelector('[data-session-id="s-proj-2"]'),
  null,
  "archived project chat must be removed from active project group immediately"
);
const undoBtn = rootEl.querySelector(".agent-archive-toast-action");
assert.ok(undoBtn, "expected archive undo toast button");
undoBtn.click();
await new Promise((r) => setTimeout(r, 15));
const restoredRow = sidebarSlot.querySelector('[data-session-id="s-proj-2"]');
assert.ok(restoredRow, "undoing archive must restore project chat to active project group");

// Archive again to test Archived panel selection and unarchiving across view toggles.
restoredRow.querySelector(".agent-session-archive").click();
await new Promise((r) => setTimeout(r, 15));

// 5. Switch to Archived panel -> click archived row -> must invoke onSelectSession("s-proj-2"),
// then switch back to active view -> older paged project chat s-proj-old must still be present!
const archivedChip = sidebarSlot.querySelector("#agent-sidebar-archived-chip");
archivedChip.click();
await new Promise((r) => setTimeout(r, 15));
const archivedRow = sidebarSlot.querySelector('[data-session-id="s-proj-2"]');
assert.ok(archivedRow, "expected archived row in Archived view");
archivedRow.querySelector(".agent-session-select-btn").click();
assert.deepEqual(selected, ["s-quick", "s-proj-2", "s-proj-2"], "clicking archived row must invoke onSelectSession");

// Unarchive s-proj-2 from Archived view and return to active view.
archivedRow.querySelector(".agent-session-unarchive").click();
await new Promise((r) => setTimeout(r, 15));
archivedChip.click();
await new Promise((r) => setTimeout(r, 15));

assert.ok(
  sidebarSlot.querySelector('[data-session-id="s-proj-old"]'),
  "older paged project chat s-proj-old must survive toggling Archived view"
);
assert.ok(
  sidebarSlot.querySelector('[data-session-id="s-proj-2"]'),
  "unarchived project chat s-proj-2 must reappear in active project group"
);

sidebar.destroy();
`

func TestSidebarSessionSelectAndArchive(t *testing.T) {
	t.Parallel()

	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node runtime unavailable; skipping headless sidebar ESM regression test")
	}

	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	assetsDir := filepath.Join(filepath.Dir(thisFile), "assets")

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, nodePath, "--input-type=module", "-e", sidebarArchiveHarnessMJS)
	cmd.Env = append(os.Environ(), "ASSETS_DIR="+assetsDir)
	out, runErr := cmd.CombinedOutput()
	if runErr != nil {
		t.Fatalf("sidebar ESM harness failed: %v\n%s", runErr, strings.TrimSpace(string(out)))
	}
}
