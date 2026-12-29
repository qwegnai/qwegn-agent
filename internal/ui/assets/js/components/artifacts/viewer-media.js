/**
 * Media, SVG (sandboxed <img> with zoom/canvas toggle), and binary metadata viewers.
 */

import { formatBytes, h, shortSha } from "../../dom.js";
import { openMediaLightbox } from "../media-lightbox.js";

const ZOOM_STEPS = [0.5, 0.75, 1, 1.5, 2, 3, 4];

export function renderSvgOrImageViewer({ url, mime, name, isSvg, rootEl }) {
  let zoomIdx = 2;
  let fitMode = true;
  let bgMode = isSvg ? "checker" : "dark";

  const mediaEl = h("img", { src: url, alt: name, decoding: "async" });
  const dimsEl = h("span", { className: "agent-art-active-meta mono", text: "Loading dimensions..." });
  const canvasEl = h("div", { className: "agent-media-canvas", dataset: { bg: bgMode } }, mediaEl);

  const applyZoom = () => {
    if (fitMode) {
      mediaEl.removeAttribute("width");
      mediaEl.style.width = "";
      return;
    }
    const baseW = mediaEl.naturalWidth || 480;
    mediaEl.style.width = `${Math.round(baseW * ZOOM_STEPS[zoomIdx])}px`;
  };

  mediaEl.addEventListener("load", () => {
    if (mediaEl.naturalWidth > 0) {
      dimsEl.textContent = `${mediaEl.naturalWidth} × ${mediaEl.naturalHeight}`;
    } else {
      dimsEl.textContent = "Loaded";
    }
    applyZoom();
  });
  mediaEl.addEventListener("error", () => {
    dimsEl.textContent = "Preview failed to load.";
  });

  const makeBgBtn = (id, label) =>
    h("button", {
      type: "button",
      className: "btn btn-sm agent-art-mode-btn",
      "aria-pressed": bgMode === id ? "true" : "false",
      text: label,
      on: {
        click: (ev) => {
          bgMode = id;
          canvasEl.dataset.bg = id;
          for (const b of ev.currentTarget.parentElement.querySelectorAll("[data-bg-btn]")) {
            b.setAttribute("aria-pressed", b.dataset.bgBtn === id ? "true" : "false");
          }
        },
      },
      dataset: { bgBtn: id },
    });

  const bar = h(
    "div",
    { className: "agent-media-bar" },
    h("button", { type: "button", className: "btn btn-sm", text: "Fit", on: { click: () => { fitMode = true; applyZoom(); } } }),
    h("button", { type: "button", className: "btn btn-sm", text: "1:1", on: { click: () => { fitMode = false; zoomIdx = 2; applyZoom(); } } }),
    h("button", { type: "button", className: "btn btn-sm", "aria-label": "Zoom out", text: "-", on: { click: () => { fitMode = false; zoomIdx = Math.max(0, zoomIdx - 1); applyZoom(); } } }),
    h("button", { type: "button", className: "btn btn-sm", "aria-label": "Zoom in", text: "+", on: { click: () => { fitMode = false; zoomIdx = Math.min(ZOOM_STEPS.length - 1, zoomIdx + 1); applyZoom(); } } }),
    makeBgBtn("dark", "Dark"),
    makeBgBtn("light", "Light"),
    makeBgBtn("checker", "Grid"),
    !isSvg ? h("button", { type: "button", className: "btn btn-sm", text: "Enlarge", on: { click: () => openMediaLightbox(url, mime, name, rootEl) } }) : null,
    dimsEl
  );

  return h("div", null, bar, canvasEl);
}

export function renderMediaPlayer({ url, mime, name }) {
  const isVideo = String(mime || "").startsWith("video/");
  const player = isVideo
    ? h("video", { src: url, controls: true, preload: "metadata", "aria-label": name })
    : h("audio", { src: url, controls: true, preload: "metadata", "aria-label": name });
  return h("div", { className: "agent-media-canvas", dataset: { bg: "dark" } }, player);
}

export function renderBinaryMetaCard({ name, mime, sizeBytes, sha256, updatedAt, downloadUrl }) {
  return h(
    "div",
    { className: "agent-art-binary" },
    h(
      "dl",
      { className: "agent-art-binary-dl" },
      h("dt", { text: "File" }), h("dd", { className: "mono", text: name }),
      h("dt", { text: "Type" }), h("dd", { className: "mono", text: mime || "application/octet-stream" }),
      h("dt", { text: "Size" }), h("dd", { text: formatBytes(sizeBytes) }),
      sha256 ? h("dt", { text: "SHA-256" }) : null,
      sha256 ? h("dd", { className: "mono", text: shortSha(sha256) }) : null,
      updatedAt ? h("dt", { text: "Updated" }) : null,
      updatedAt ? h("dd", { text: updatedAt }) : null
    ),
    h("a", { className: "btn btn-primary btn-sm", href: downloadUrl, download: name, text: "Download file" })
  );
}
