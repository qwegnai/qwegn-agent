/**
 * Explicit Deletion Confirmation Dialog for Projects and Conversations.
 * Guarantees explicit user acknowledgement and clearly states that the
 * user's working directory and files on disk are never touched.
 */

import { h, replaceContent } from "../dom.js";
import { announce } from "../platform.js";

export function createConfirmDeleteDialog(rootEl) {
  let pendingResolve = null;

  const titleEl = h("h1", { id: "agent-confirm-delete-title", className: "agent-modal-title", text: "Confirm Deletion" });
  const introEl = h("p", { className: "agent-modal-body" });
  const listEl = h("ul", { className: "agent-delete-list" });
  const safePathEl = h("code", { className: "mono" });
  const safeNoteEl = h(
    "p",
    { className: "agent-delete-safe-note" },
    h("strong", { text: "Working directory untouched: " }),
    safePathEl,
    h("span", { className: "agent-delete-safe-tail", text: " and all files inside it on disk will NOT be modified or deleted." })
  );

  const ackInput = h("input", { id: "agent-confirm-delete-ack", type: "checkbox" });
  const ackLabelText = h("span", { text: "I confirm permanently deleting this Agent history, scratch, and workspace entry." });
  const ackWrap = h("label", { className: "agent-delete-ack", for: "agent-confirm-delete-ack" }, ackInput, ackLabelText);

  const cancelBtn = h("button", { type: "submit", value: "cancel", className: "btn btn-sm", autofocus: true, text: "Cancel" });
  const submitBtn = h("button", {
    id: "agent-confirm-delete-submit",
    type: "submit",
    value: "confirm",
    className: "btn btn-danger btn-sm",
    disabled: true,
    text: "Delete",
  });

  const dialog = h(
    "dialog",
    {
      id: "agent-confirm-delete-dialog",
      className: "agent-dialog agent-confirm-delete-dialog",
      closedby: "closerequest",
      "aria-labelledby": "agent-confirm-delete-title",
    },
    h("div", { className: "agent-dialog-live sr-only", role: "status", "aria-live": "polite" }),
    titleEl,
    introEl,
    listEl,
    safeNoteEl,
    ackWrap,
    h("form", { method: "dialog", className: "agent-modal-foot" }, cancelBtn, submitBtn)
  );

  rootEl.appendChild(dialog);

  const onAckChange = () => {
    submitBtn.disabled = !ackInput.checked;
  };
  const onDialogClose = () => {
    const confirmed = dialog.returnValue === "confirm" && ackInput.checked;
    ackInput.checked = false;
    submitBtn.disabled = true;
    const resolve = pendingResolve;
    pendingResolve = null;
    if (resolve) resolve(confirmed);
  };
  ackInput.addEventListener("change", onAckChange);
  dialog.addEventListener("close", onDialogClose);

  function confirm({ kind = "session", name = "", workspacePath = "", sessionCount = 0 } = {}) {
    if (pendingResolve) {
      pendingResolve(false);
      pendingResolve = null;
    }
    const isProj = kind === "project";
    const isAuto = kind === "automation";
    const label = String(name || (isProj ? "Untitled project" : (isAuto ? "Untitled automation" : "Untitled session")));
    titleEl.textContent = isProj ? "Delete Project?" : (isAuto ? "Delete Automation?" : "Delete Conversation?");
    replaceContent(introEl, [
      "You are about to delete ",
      h("strong", { text: label }),
      ". The following Agent data will be permanently removed:",
    ]);

    const items = isProj
      ? [
          "Project entry and its Agent workspace binding",
          `All ${sessionCount} conversation${sessionCount === 1 ? "" : "s"}, messages, and tool run history in this project`,
          "All Agent scratch directories for this project and its conversations",
        ]
      : isAuto
        ? [
            "Automation definition, trigger schedule, and webhook route",
            "All harvested permission grants for this automation",
            "Automation run history and associated scratch directories",
          ]
        : [
            "Conversation messages, tool runs, and approval history",
            "Conversation Agent scratch directory",
            "Agent workspace association (if no longer referenced elsewhere)",
          ];
    replaceContent(listEl, items.map((txt) => h("li", { text: txt })));

    const wsClean = String(workspacePath || "").trim();
    if (wsClean) {
      safePathEl.textContent = wsClean;
      safePathEl.hidden = false;
      safeNoteEl.lastChild.textContent = " and all files inside it on disk will NOT be modified or deleted.";
    } else {
      safePathEl.textContent = "";
      safePathEl.hidden = true;
      safeNoteEl.lastChild.textContent = "No working directory is attached; local files on disk will NOT be modified or deleted.";
    }

    ackInput.checked = false;
    ackLabelText.textContent = isAuto
      ? "I confirm permanently deleting this automation, its grants, and run history."
      : "I confirm permanently deleting this Agent history, scratch, and workspace entry.";
    submitBtn.disabled = true;
    submitBtn.textContent = isProj ? "Delete Project" : (isAuto ? "Delete Automation" : "Delete Conversation");
    dialog.returnValue = "cancel";

    if (typeof dialog.showModal === "function") {
      dialog.showModal();
    } else {
      dialog.setAttribute("open", "");
    }
    cancelBtn.focus();
    announce(rootEl, `${titleEl.textContent} Confirmation required.`);

    return new Promise((resolve) => {
      pendingResolve = resolve;
    });
  }

  function destroy() {
    ackInput.removeEventListener("change", onAckChange);
    dialog.removeEventListener("close", onDialogClose);
    if (pendingResolve) {
      pendingResolve(false);
      pendingResolve = null;
    }
    if (dialog.open && typeof dialog.close === "function") dialog.close("cancel");
    dialog.remove();
  }

  return { confirm, destroy };
}
