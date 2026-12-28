/**
 * Shared light-DOM media lightbox and undo overwrite confirmation dialogs.
 * Mounted inside #agent-root so scoped tokens, focus rings, and live regions apply.
 */

import { h } from "../dom.js";

let mediaLightboxEl = null;
let lightboxOpener = null;

export function openMediaLightbox(src, mime, name, rootEl = null) {
  const host = rootEl || document.querySelector("#agent-root") || document.body;
  if (!mediaLightboxEl || !mediaLightboxEl.isConnected) {
    const stageEl = h("div", { className: "agent-media-lightbox-stage" });
    const dlg = h(
      "dialog",
      {
        id: "agent-media-lightbox",
        className: "agent-dialog agent-media-lightbox",
        closedby: "any",
        "aria-labelledby": "agent-media-lightbox-name",
      },
      h("p", { className: "sr-only agent-dialog-live", role: "status", "aria-live": "polite", "aria-atomic": "true" }),
      h("p", { id: "agent-media-lightbox-name", className: "agent-media-lightbox-name mono", text: name || "Media" }),
      stageEl,
      h("form", { method: "dialog", className: "agent-modal-foot" }, h("button", { type: "submit", value: "close", className: "btn btn-sm", autofocus: true, text: "Close" }))
    );
    dlg.addEventListener("close", () => {
      stageEl.replaceChildren();
      if (lightboxOpener?.isConnected) lightboxOpener.focus();
      lightboxOpener = null;
    });
    host.appendChild(dlg);
    mediaLightboxEl = dlg;
  }
  lightboxOpener = document.activeElement instanceof HTMLElement ? document.activeElement : null;
  mediaLightboxEl.querySelector("#agent-media-lightbox-name").textContent = name || "Media";
  const stage = mediaLightboxEl.querySelector(".agent-media-lightbox-stage");
  stage.replaceChildren(
    mime.startsWith("video/")
      ? h("video", { src, controls: true, autoplay: true, muted: true, playsinline: true, "aria-label": name })
      : h("img", { src, alt: name || "" })
  );
  mediaLightboxEl.showModal();
}

export function confirmOverwriteDialog(rootEl, relPath) {
  const host = rootEl || document.querySelector("#agent-root") || document.body;
  const opener = document.activeElement instanceof HTMLElement ? document.activeElement : null;
  return new Promise((resolve) => {
    const dlg = h(
      "dialog",
      {
        id: "agent-undo-turn-drift-dialog",
        className: "agent-dialog agent-drift-dialog",
        closedby: "closerequest",
        "aria-labelledby": "agent-undo-turn-drift-title",
      },
      h("p", { className: "sr-only agent-dialog-live", role: "status", "aria-live": "polite", "aria-atomic": "true" }),
      h("h1", { id: "agent-undo-turn-drift-title", className: "agent-modal-title", text: "File Modified Since Edit" }),
      h("p", { className: "agent-modal-body" }, h("code", { className: "mono", text: relPath }), " changed outside this edit. Undo anyway and overwrite?"),
      h(
        "form",
        { method: "dialog", className: "agent-modal-foot" },
        h("button", { type: "submit", value: "cancel", className: "btn btn-sm", autofocus: true, text: "Cancel" }),
        h("button", { type: "submit", value: "force", className: "btn btn-danger btn-sm", text: "Overwrite" })
      )
    );
    dlg.addEventListener("close", () => {
      const ok = dlg.returnValue === "force";
      dlg.remove();
      if (opener?.isConnected) opener.focus();
      resolve(ok);
    });
    host.appendChild(dlg);
    if (typeof dlg.showModal === "function") dlg.showModal();
    else dlg.setAttribute("open", "");
  });
}
