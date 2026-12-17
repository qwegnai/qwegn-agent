#!/usr/bin/env bash
# notarize_check.sh — Verify hardened-runtime codesign (and notarytool when credentials exist).
set -euo pipefail

BIN="${1:-bin/qwg-agent}"
[[ -x "$BIN" ]] || { echo "notarize_check.sh: missing executable $BIN" >&2; exit 1; }

IDENTITY="${APPLE_DEVELOPER_ID_APP:-${QWG_SIGN_IDENTITY:--}}"
NOTARY_PROFILE="${QWG_NOTARY_PROFILE:-}"

SIGN_FLAGS=(--force --sign "$IDENTITY")
if [[ "$IDENTITY" == "-" ]]; then
  SIGN_FLAGS+=(--timestamp=none)
else
  SIGN_FLAGS+=(--options runtime --timestamp)
fi

/usr/bin/codesign "${SIGN_FLAGS[@]}" "$BIN"
/usr/bin/codesign --verify --deep --strict --verbose=2 "$BIN"

if [[ "$IDENTITY" != "-" && -n "$NOTARY_PROFILE" ]]; then
  WORK="$(mktemp -d)"
  trap 'rm -rf "$WORK"' EXIT
  ZIP="$WORK/qwg-agent.zip"
  /usr/bin/ditto -c -k --keepParent "$BIN" "$ZIP"
  xcrun notarytool submit "$ZIP" --keychain-profile "$NOTARY_PROFILE" --wait
fi

echo "notarize_check.sh: PASS ($BIN signed with '$IDENTITY')"
