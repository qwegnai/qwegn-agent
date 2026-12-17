#!/usr/bin/env python3
"""lint_webui.py — Audit embedded offline Modern Web Platform assets under internal/ui/assets/."""
from __future__ import annotations

import json
import pathlib
import re
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
ASSETS_DIR = ROOT / "internal" / "ui" / "assets"

MAX_LINES = 800
WARN_LINES = 500

ALLOWED_XML_NAMESPACES = {
    "http://www.w3.org/2000/svg",
    "http://www.w3.org/1999/xhtml",
    "http://www.w3.org/1999/xlink",
}

URL_RE = re.compile(r"https?://[^\s'\"`<>)]+", re.IGNORECASE)
INLINE_HANDLER_RE = re.compile(r"<[a-zA-Z][^>]*\bon[a-z]+\s*=", re.IGNORECASE)
UNSAFE_HTML_RE = re.compile(
    r"\b(?:outerHTML\s*=|insertAdjacentHTML\s*\(|document\.write\s*\(|innerHTML\s*=(?!\s*(?:''|\"\"|``)))"
)
CARD_PANEL_CONTAINER_RE = re.compile(r"\.card-panel\s*\{[^}]*container-type\s*:", re.DOTALL)
SANITIZER_STYLE_RE = re.compile(
    r"AGENT_MD_SANITIZER[\s\S]{0,4000}?attributes\s*:\s*\[[^\]]*['\"]style['\"]",
    re.MULTILINE,
)


def strip_js_comments(text: str) -> str:
    """Remove // and /* */ comments while preserving string literals containing http://."""
    out = []
    i = 0
    n = len(text)
    in_str = ""
    while i < n:
        ch = text[i]
        if in_str:
            out.append(ch)
            if ch == "\\" and i + 1 < n:
                out.append(text[i + 1])
                i += 2
                continue
            if ch == in_str:
                in_str = ""
            i += 1
            continue
        if ch in ("'", '"', "`"):
            in_str = ch
            out.append(ch)
            i += 1
            continue
        if ch == "/" and i + 1 < n and text[i + 1] == "/":
            while i < n and text[i] != "\n":
                i += 1
            continue
        if ch == "/" and i + 1 < n and text[i + 1] == "*":
            i += 2
            while i + 1 < n and not (text[i] == "*" and text[i + 1] == "/"):
                if text[i] == "\n":
                    out.append("\n")
                i += 1
            i += 2
            continue
        out.append(ch)
        i += 1
    return "".join(out)


def main() -> int:
    if not ASSETS_DIR.is_dir():
        print(f"lint_webui.py: SKIP ({ASSETS_DIR} not yet created)")
        return 0

    errors: list[str] = []
    warnings: list[str] = []
    checked = 0

    for path in sorted(ASSETS_DIR.rglob("*")):
        if not path.is_file():
            continue
        rel = path.relative_to(ROOT)
        suffix = path.suffix.lower()
        if suffix not in {".js", ".css", ".html", ".json", ".svg"}:
            continue
        checked += 1
        text = path.read_text(encoding="utf-8")
        lines = text.splitlines()
        if len(lines) > MAX_LINES:
            errors.append(f"{rel}: {len(lines)} lines exceeds hard cap {MAX_LINES}")
        elif len(lines) > WARN_LINES:
            warnings.append(f"{rel}: {len(lines)} lines exceeds soft target {WARN_LINES}")

        scan_text = strip_js_comments(text) if suffix == ".js" else text
        for lineno, line in enumerate(scan_text.splitlines(), start=1):
            for match in URL_RE.finditer(line):
                url = match.group(0).rstrip(".,;:")
                if url not in ALLOWED_XML_NAMESPACES:
                    errors.append(f"{rel}:{lineno}: external URL forbidden in offline UI: {url}")

        if suffix in {".js", ".html"}:
            for match in INLINE_HANDLER_RE.finditer(scan_text):
                errors.append(f"{rel}: inline event handler attribute forbidden: {match.group(0)[:60]}")
            for match in UNSAFE_HTML_RE.finditer(scan_text):
                errors.append(f"{rel}: unsafe HTML sink forbidden: {match.group(0)[:60]}")
            if SANITIZER_STYLE_RE.search(scan_text):
                errors.append(f"{rel}: raw 'style' attribute forbidden in AGENT_MD_SANITIZER")

        if suffix == ".css":
            if CARD_PANEL_CONTAINER_RE.search(text):
                errors.append(f"{rel}: .card-panel must never set container-type (breaks Qwegn parity)")

    manifest_path = ASSETS_DIR / "manifest.json"
    if manifest_path.is_file():
        try:
            manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
        except json.JSONDecodeError as exc:
            errors.append(f"{manifest_path.relative_to(ROOT)}: invalid JSON: {exc}")
        else:
            for key in ("entry", "css", "styles", "modules", "assets"):
                val = manifest.get(key)
                items = [val] if isinstance(val, str) else (val if isinstance(val, list) else [])
                for item in items:
                    if isinstance(item, str):
                        clean = item.lstrip("/")
                        if clean.startswith("ui/agent/"):
                            clean = clean[len("ui/agent/"):]
                        if not (ASSETS_DIR / clean).is_file():
                            errors.append(f"manifest.json references missing asset: {item}")

    for w in warnings:
        print(f"WARN: {w}")
    if errors:
        for e in errors:
            print(f"FAIL: {e}", file=sys.stderr)
        return 1

    print(f"lint_webui.py: PASS ({checked} asset files verified)")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
