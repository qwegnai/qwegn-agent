/**
 * Semantic sortable CSV / TSV viewer following Modern Web Guidance:
 * caption, scope="col", <button aria-description="Sortable">, aria-sort on <th>,
 * Intl.Collator + numeric comparison, in-place row reorder, single role="status" announcer.
 */

import { h } from "../../dom.js";

const PAGE_SIZE = 200;
const collator = new Intl.Collator(undefined, { numeric: true, sensitivity: "base" });

function parseDelimited(text, delimiter) {
  const rows = [];
  let row = [];
  let cell = "";
  let inQuotes = false;
  const src = String(text || "");
  for (let i = 0; i < src.length; i++) {
    const ch = src[i];
    if (inQuotes) {
      if (ch === '"' && src[i + 1] === '"') { cell += '"'; i += 1; }
      else if (ch === '"') inQuotes = false;
      else cell += ch;
      continue;
    }
    if (ch === '"') inQuotes = true;
    else if (ch === delimiter) { row.push(cell); cell = ""; }
    else if (ch === "\n") { row.push(cell); rows.push(row); row = []; cell = ""; }
    else if (ch !== "\r") cell += ch;
  }
  if (cell.length > 0 || row.length > 0) {
    row.push(cell);
    rows.push(row);
  }
  return rows;
}

function detectNumericCol(dataRows, colIdx) {
  let seen = 0;
  for (const r of dataRows.slice(0, 50)) {
    const v = String(r[colIdx] ?? "").trim();
    if (!v) continue;
    if (!Number.isFinite(Number(v))) return false;
    seen += 1;
  }
  return seen > 0;
}

export function renderCsvTableViewer({ text, relPath, title }) {
  const delimiter = String(relPath || "").toLowerCase().endsWith(".tsv") ? "\t" : ",";
  const allRows = parseDelimited(text, delimiter);
  if (allRows.length === 0) {
    return h("div", { className: "agent-art-state", text: "This table file is empty." });
  }
  const headers = allRows[0];
  const dataRows = allRows.slice(1);
  const colTypes = headers.map((_, idx) => (detectNumericCol(dataRows, idx) ? "number" : "string"));
  let page = 0;
  let sortCol = -1;
  let sortDir = "ascending";

  const statusEl = h("p", { className: "sr-only", role: "status", "aria-live": "polite" });
  const tbody = h("tbody");
  const theadRow = h("tr");
  const pagerEl = h("div", { className: "agent-csv-pager" });
  const captionId = `agent-csv-cap-${Math.random().toString(36).slice(2, 8)}`;

  const renderPage = () => {
    const ordered = dataRows.slice();
    if (sortCol >= 0) {
      const factor = sortDir === "ascending" ? 1 : -1;
      const isNum = colTypes[sortCol] === "number";
      ordered.sort((a, b) => {
        const va = String(a[sortCol] ?? "");
        const vb = String(b[sortCol] ?? "");
        return factor * (isNum ? Number(va) - Number(vb) : collator.compare(va, vb));
      });
    }
    const totalPages = Math.max(1, Math.ceil(ordered.length / PAGE_SIZE));
    page = Math.min(page, totalPages - 1);
    const slice = ordered.slice(page * PAGE_SIZE, (page + 1) * PAGE_SIZE);
    const frag = document.createDocumentFragment();
    for (const r of slice) {
      const tr = h("tr");
      for (let c = 0; c < headers.length; c++) {
        tr.appendChild(h("td", { text: String(r[c] ?? "") }));
      }
      frag.appendChild(tr);
    }
    tbody.replaceChildren(frag);
    pagerEl.replaceChildren(
      h("span", { text: `${ordered.length} rows, ${headers.length} columns` }),
      totalPages > 1 ? h("button", { type: "button", className: "btn btn-sm", disabled: page <= 0, text: "Previous", on: { click: () => { page -= 1; renderPage(); } } }) : null,
      totalPages > 1 ? h("span", { text: `Page ${page + 1} / ${totalPages}` }) : null,
      totalPages > 1 ? h("button", { type: "button", className: "btn btn-sm", disabled: page >= totalPages - 1, text: "Next", on: { click: () => { page += 1; renderPage(); } } }) : null
    );
  };

  headers.forEach((colName, idx) => {
    const th = h("th", { scope: "col", dataset: { type: colTypes[idx] } });
    const btn = h("button", {
      type: "button",
      "aria-description": "Sortable",
      text: colName || `Column ${idx + 1}`,
      on: {
        click: () => {
          sortDir = sortCol === idx && sortDir === "ascending" ? "descending" : "ascending";
          sortCol = idx;
          for (const hCell of theadRow.cells) hCell.removeAttribute("aria-sort");
          th.setAttribute("aria-sort", sortDir);
          renderPage();
          statusEl.textContent = `Sorted by ${btn.textContent}, ${sortDir}, ${dataRows.length} rows`;
        },
      },
    });
    th.appendChild(btn);
    theadRow.appendChild(th);
  });

  const table = h(
    "table",
    { className: "agent-csv-table" },
    h("caption", { id: captionId, text: title || relPath }),
    h("thead", null, theadRow),
    tbody
  );
  renderPage();

  return h(
    "div",
    null,
    statusEl,
    h("div", { className: "agent-csv-wrap", role: "region", tabindex: "0", "aria-labelledby": captionId }, table),
    pagerEl
  );
}
