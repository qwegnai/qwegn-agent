/**
 * Session-attached extra folders (Host Mode Tier A multi-root).
 *
 * Owns the "+ Add Folder…" button, the OS folder picker round-trip, and the chip
 * list with detach buttons. Split out of workspace-bar.js to keep that module under
 * the 500-line asset cap.
 */

import { h, replaceContent } from "../dom.js";
import { addSessionFolder, removeSessionFolder, resolveSessionAdditionalRoots } from "./host-mode.js";

/**
 * Builds the attached-folders UI.
 * @param {{ store: Record<string, any>, api: Record<string, any>, bridge: Record<string, any>, rootEl: HTMLElement, onError?: (msg: string) => void }} ctx
 */
export function createAttachedFolders({ store, api, bridge, rootEl, onError }) {
  const button = h("button", {
    id: "agent-attach-folder-btn",
    type: "button",
    className: "btn btn-sm",
    text: "+ Add Folder…",
    title: "Attach an additional folder alongside this workspace (stays inside the Seatbelt sandbox)",
  });

  const listEl = h("div", {
    id: "agent-attached-roots",
    className: "agent-attached-roots",
    role: "group",
    "aria-labelledby": "agent-attached-roots-label",
    hidden: true,
  });

  const rowEl = h(
    "div",
    { className: "agent-workspace-form" },
    h("span", { id: "agent-attached-roots-label", className: "agent-field-label", text: "Attached folders" }),
    listEl
  );

  const onErrorSafe = (msg) => { if (typeof onError === "function") onError(msg); };

  const onAttach = async () => {
    const session = store.getState().activeSession;
    if (!session || button.disabled) return;
    button.disabled = true;
    button.textContent = "Opening…";
    try {
      const res = await api.pickWorkspace(session.workspace_root || "", "Select folder to attach to this session");
      if (res?.cancelled) return;
      const chosen = res?.canonical_path || res?.path || "";
      if (!chosen) return;
      if (res?.agent_allowed === false) {
        onErrorSafe(res.deny_reason || "Selected folder is not allowed by workspace policy.");
        return;
      }
      onErrorSafe("");
      await addSessionFolder({ store, api, bridge, rootEl, path: chosen });
    } catch (err) {
      onErrorSafe(err?.message || "Failed to open OS folder picker.");
    } finally {
      button.disabled = false;
      button.textContent = "+ Add Folder…";
      update(store.getState());
    }
  };
  button.addEventListener("click", onAttach);

  function update(state) {
    const session = state?.activeSession;
    const busy = !session || session.status === "running" || session.status === "awaiting_approval";
    button.disabled = busy;

    const roots = session ? resolveSessionAdditionalRoots(session) : [];
    listEl.hidden = roots.length === 0;
    rowEl.hidden = roots.length === 0;
    replaceContent(
      listEl,
      roots.map((root) => h(
        "span",
        { className: "agent-inline-chip is-folder mono", title: root },
        root,
        h("button", {
          type: "button",
          className: "agent-context-chip-x",
          "aria-label": `Detach ${root}`,
          text: "×",
          on: {
            click: async () => {
              await removeSessionFolder({ store, api, bridge, rootEl, path: root });
              update(store.getState());
            },
          },
        })
      ))
    );
  }

  function destroy() {
    button.removeEventListener("click", onAttach);
  }

  return { button, rowEl, update, destroy };
}