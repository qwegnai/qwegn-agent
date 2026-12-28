/**
 * Extracted "+ Project" creation form for sidebar.js (keeps sidebar.js well under 499 lines).
 */

import { h, iconSvg } from "../dom.js";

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
    title: "Choose folder with OS picker (includes New Folder)",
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
    h("label", { for: "agent-new-project-name", className: "agent-field-label", text: "Project name" }),
    nameInput,
    h("label", { for: "agent-new-project-path", className: "agent-field-label", text: "Working directory" }),
    h("div", { className: "agent-new-project-path-row" }, pathInput, browseBtn),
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
    "aria-label": "New project",
    title: "Create project with shared working directory",
    on: {
      click: () => {
        open = !open;
        formEl.hidden = !open;
        if (open) nameInput.focus();
      },
    },
  }, h("span", { className: "agent-btn-icon", "aria-hidden": "true" }, iconSvg("folder-plus")), h("span", { className: "agent-btn-label", text: "+ Project" }));

  return { triggerBtn, formEl };
}
