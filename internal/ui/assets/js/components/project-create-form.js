/**
 * Extracted "+ Project" creation form for sidebar.js (keeps sidebar.js well under 499 lines).
 */

import { h } from "../dom.js";

export function createProjectCreateForm({ store, api, bridge, onCreateSession }) {
  let open = false;
  let creating = false;
  let pickingFolder = false;

  const nameInput = h("input", {
    id: "agent-new-project-name",
    type: "text",
    className: "input select-sm",
    placeholder: "Project name (e.g. qwegine)",
  });
  const pathInput = h("input", {
    id: "agent-new-project-path",
    type: "text",
    list: "agent-workspace-datalist",
    className: "input select-sm mono",
    placeholder: "Working directory (e.g. ~/Developer/ai/tmp)",
    autocorrect: "off",
    autocapitalize: "none",
    spellcheck: "false",
  });
  const errorEl = h("p", {
    id: "agent-new-project-error",
    className: "agent-field-error",
    role: "alert",
    hidden: true,
  });

  const setError = (msg) => {
    const clean = String(msg || "").trim();
    errorEl.textContent = clean;
    errorEl.hidden = !clean;
  };
  const fillBasenameIfEmpty = (dirPath) => {
    if (nameInput.value.trim()) return;
    const base = String(dirPath || "").replace(/\/+$/, "").split("/").filter(Boolean).pop();
    if (base) nameInput.value = base;
  };
  pathInput.addEventListener("input", () => setError(""));
  nameInput.addEventListener("input", () => setError(""));

  const browseBtn = h("button", {
    id: "agent-new-project-browse-btn",
    type: "button",
    className: "btn btn-sm",
    text: "Browse…",
    title: "Choose folder with standard OS dialog (includes New Folder)",
    on: {
      click: async () => {
        if (pickingFolder || creating) return;
        setError("");
        pickingFolder = true;
        browseBtn.disabled = true;
        browseBtn.textContent = "Opening…";
        try {
          const res = await api.pickWorkspace(pathInput.value.trim(), "Select or create project working directory");
          if (res?.cancelled) return;
          const chosen = res?.canonical_path || res?.path || "";
          if (chosen) {
            pathInput.value = chosen;
            fillBasenameIfEmpty(chosen);
          }
          if (res && res.agent_allowed === false) {
            setError(res.deny_reason || "Selected folder is not allowed by workspace policy.");
          }
        } catch (err) {
          setError(err?.message || "Failed to open OS folder picker.");
        } finally {
          pickingFolder = false;
          browseBtn.disabled = false;
          browseBtn.textContent = "Browse…";
        }
      },
    },
  });

  const mkdirBtn = h("button", {
    id: "agent-new-project-mkdir-btn",
    type: "button",
    className: "btn btn-sm",
    text: "+ New Folder",
    title: "Create typed folder on disk if missing",
    on: {
      click: async () => {
        if (pickingFolder || creating) return;
        setError("");
        const raw = pathInput.value.trim();
        if (!raw) {
          const base = String(store.getState().settings?.locked?.allowed_workspace_roots?.[0] || "~/Developer").replace(/\/+$/, "");
          const scaffold = `${base}/new-project`;
          pathInput.value = scaffold;
          pathInput.focus();
          pathInput.setSelectionRange(scaffold.lastIndexOf("/") + 1, scaffold.length);
          return;
        }
        creating = true;
        mkdirBtn.disabled = true;
        try {
          const res = await api.createWorkspace(raw);
          const canon = res?.canonical_path || raw;
          pathInput.value = canon;
          fillBasenameIfEmpty(canon);
          bridge?.showToast?.(res?.created ? `Created folder ${canon}` : `Folder ready: ${canon}`, false);
        } catch (err) {
          setError(err?.message || "Failed to create folder.");
        } finally {
          creating = false;
          mkdirBtn.disabled = false;
        }
      },
    },
  });

  const submitBtn = h("button", {
    id: "agent-create-project-submit",
    type: "button",
    className: "btn btn-primary btn-sm",
    text: "Create",
    on: {
      click: async () => {
        if (creating) return;
        setError("");
        const name = nameInput.value.trim();
        const ws = pathInput.value.trim();
        if (!name && !ws) return;
        creating = true;
        try {
          const resp = await api.createProject({ name, workspace_root: ws, create_if_missing: true });
          if (resp?.project) {
            store.upsertProject(resp.project);
            store.setActiveProjectId(resp.project.id);
            nameInput.value = "";
            pathInput.value = "";
            setError("");
            open = false;
            formEl.hidden = true;
            onCreateSession(resp.project.id);
          }
        } catch (err) {
          const msg = err?.message || "Failed to create project.";
          setError(msg);
          bridge?.showToast?.(msg, true);
        } finally {
          creating = false;
        }
      },
    },
  });

  const onKeydown = (ev) => {
    if (ev.key === "Enter") {
      ev.preventDefault();
      submitBtn.click();
    }
  };
  nameInput.addEventListener("keydown", onKeydown);
  pathInput.addEventListener("keydown", onKeydown);

  const formEl = h(
    "div",
    { id: "agent-new-project-form", className: "agent-new-project-form", hidden: true },
    nameInput,
    pathInput,
    h("div", { className: "agent-new-project-picker-row" }, browseBtn, mkdirBtn),
    errorEl,
    h(
      "div",
      { className: "agent-new-project-actions" },
      h("button", {
        type: "button",
        className: "btn btn-sm",
        text: "Cancel",
        on: { click: () => { setError(""); open = false; formEl.hidden = true; } },
      }),
      submitBtn
    )
  );

  const triggerBtn = h("button", {
    id: "agent-new-project-btn",
    type: "button",
    className: "btn btn-sm",
    text: "+ Project",
    title: "Create project with shared working directory",
    on: {
      click: () => {
        open = !open;
        formEl.hidden = !open;
        if (open) nameInput.focus();
      },
    },
  });

  return { triggerBtn, formEl };
}
