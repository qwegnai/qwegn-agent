/**
 * Offline XML / text-plist collapsible Light-DOM tree viewer using DOMParser("application/xml").
 */

import { h } from "../../dom.js";

function buildXmlNode(node, depth) {
  if (node.nodeType === Node.TEXT_NODE) {
    const trimmed = (node.nodeValue || "").trim();
    if (!trimmed) return null;
    return h("div", { className: "agent-tree-node agent-tree-str", text: trimmed });
  }
  if (node.nodeType === Node.COMMENT_NODE) {
    return h("div", { className: "agent-tree-node agent-tok-com", text: `<!--${node.nodeValue || ""}-->` });
  }
  if (node.nodeType !== Node.ELEMENT_NODE) return null;

  const attrs = Array.from(node.attributes || []).map((a) => ` ${a.name}="${a.value}"`).join("");
  const children = Array.from(node.childNodes || []).map((c) => buildXmlNode(c, depth + 1)).filter(Boolean);
  if (children.length === 0) {
    return h("div", { className: "agent-tree-node" }, h("span", { className: "agent-tree-tag", text: `<${node.tagName}` }), attrs ? h("span", { className: "agent-tree-attr", text: attrs }) : null, h("span", { className: "agent-tree-tag", text: " />" }));
  }
  if (children.length === 1 && node.firstChild?.nodeType === Node.TEXT_NODE) {
    return h("div", { className: "agent-tree-node" }, h("span", { className: "agent-tree-tag", text: `<${node.tagName}` }), attrs ? h("span", { className: "agent-tree-attr", text: attrs }) : null, h("span", { className: "agent-tree-tag", text: ">" }), h("span", { className: "agent-tree-str", text: (node.textContent || "").trim() }), h("span", { className: "agent-tree-tag", text: `</${node.tagName}>` }));
  }
  const details = h(
    "details",
    { className: "agent-tree-node", open: depth < 2 ? true : null },
    h("summary", null, h("span", { className: "agent-tree-tag", text: `<${node.tagName}` }), attrs ? h("span", { className: "agent-tree-attr", text: attrs }) : null, h("span", { className: "agent-tree-tag", text: ">" }))
  );
  for (const child of children) details.appendChild(child);
  return details;
}

export function renderXmlTreeViewer(text) {
  const doc = new DOMParser().parseFromString(String(text || ""), "application/xml");
  const parseErr = doc.querySelector("parsererror");
  if (parseErr || !doc.documentElement) {
    return h(
      "div",
      null,
      h("div", { className: "agent-art-warn-banner", role: "alert", text: "Could not parse XML. Showing raw source." }),
      h("pre", { className: "agent-code-view mono", text })
    );
  }
  const host = h("div", { className: "agent-tree-list mono" }, buildXmlNode(doc.documentElement, 0));
  const bar = h(
    "div",
    { className: "agent-tree-bar" },
    h("button", { type: "button", className: "btn btn-sm", text: "Expand all", on: { click: () => { for (const d of host.querySelectorAll("details")) d.open = true; } } }),
    h("button", { type: "button", className: "btn btn-sm", text: "Collapse all", on: { click: () => { for (const d of host.querySelectorAll("details")) d.open = false; } } })
  );
  return h("div", null, bar, host);
}
