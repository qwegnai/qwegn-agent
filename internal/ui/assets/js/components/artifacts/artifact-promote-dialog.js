/**
 * Native modal <dialog> to promote/copy a conversation artifact into the project workspace.
 */

import { h } from "../../dom.js";
import { requestCloseDialog } from "../../platform.js";

export function createPromoteDialog({ rootEl, api, bridge, getActiveContext }) {
  const pathInput = h("input", { type: "text", className: "input mono select-sm", placeholder: "docs/plan.md", required: true });
  const overwriteCheck = h("input", { type: "checkbox" });
  const errEl = h("p", { className: "agent-field-error", role: "alert", hidden: true });
  const form = h(
    "form",
    { className: "agent-promote-form" },
    h("label", { className: "agent-field-label" }, "Destination path inside project", pathInput),
    h("label", { className: "agent-promote-check" }, overwriteCheck, "Overwrite if file already exists"),
    errEl,
    h(
      "div",
      { className: "agent-modal-foot" },
      h("button", { type: "button", className: "btn btn-sm", on: { click: () => requestCloseDialog(dialog) }, text: "Cancel" }),
      h("button", { type: "submit", className: "btn btn-primary btn-sm", text: "Save to Project" })
    )
  );
  const dialog = h("dialog", { className: "agent-dialog", closedby: "any", "aria-label": "Save artifact to project" }, h("h2", { className: "agent-modal-title", text: "Save to Project" }), form);
  rootEl.appendChild(dialog);

  form.addEventListener("submit", async (ev) => {
    ev.preventDefault();
    const { sessionId, item } = getActiveContext();
    if (!item || item.scope !== "artifact" || !sessionId) return;
    errEl.hidden = true;
    try {
      const res = await api.promoteArtifact(sessionId, item.id, pathInput.value.trim(), overwriteCheck.checked);
      requestCloseDialog(dialog);
      bridge?.showToast?.(res?.redacted_warning ? `Saved ${res.promoted_path} (warning: matched active secret pattern)` : `Saved to ${res.promoted_path}`, false);
    } catch (err) {
      errEl.hidden = false;
      errEl.textContent = err?.message || "Failed to save artifact to project.";
    }
  });

  return {
    open(defaultDest) {
      pathInput.value = defaultDest || "";
      overwriteCheck.checked = false;
      errEl.hidden = true;
      dialog.showModal();
    },
    destroy() {
      dialog.remove();
    },
  };
}
