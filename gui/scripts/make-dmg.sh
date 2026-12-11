#!/bin/bash
set -euo pipefail

# Build a drag-to-Applications DMG for MCP Hub.app, branded like Butler's.
#
#   gui/scripts/make-dmg.sh [app-path] [version] [output-dir] [signing-identity]
#
# Produces <output-dir>/MCP-Hub-<version>.dmg with MCP Hub.app next to an
# /Applications link. The window is branded and pre-arranged everywhere, CI
# included: a committed Finder layout (dmg/DS_Store) and background
# (dmg/background.tiff, 1x+2x) are copied into the image, so no Finder
# scripting or GUI session is needed. See dmg/layout-settings.py for how both
# are regenerated.
#
# Signs the DMG with the identity given, or (as bundle.sh does) the first
# Developer ID Application identity in the keychain. Notarizing and stapling
# are separate steps.

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
if [ -f "${ROOT}/.env" ]; then
    set -a
    . "${ROOT}/.env"
    set +a
fi
APP="${1:-${ROOT}/target/MCP Hub.app}"
VERSION="${2:-$(sed -n 's/^version = "\(.*\)"/\1/p' "${ROOT}/Cargo.toml" | head -1)}"
OUT_DIR="${3:-${ROOT}/target}"
IDENTITY="${4:-${SIGN_IDENTITY:-${DEVELOPER_ID_APPLICATION:-$(security find-identity -v -p codesigning 2>/dev/null | sed -n 's/.*"\(Developer ID Application: [^"]*\)".*/\1/p' | head -1)}}}"

[ -d "${APP}" ] || { echo "error: app not found: ${APP} (build it with gui/scripts/bundle.sh)" >&2; exit 1; }
APP="$(cd "${APP}/.." && pwd)/$(basename "${APP}")"
mkdir -p "${OUT_DIR}"
OUT_DIR="$(cd "${OUT_DIR}" && pwd)"

VOLNAME="MCP Hub"
DMG="${OUT_DIR}/MCP-Hub-${VERSION}.dmg"
rm -f "${DMG}"
LAYOUT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/dmg"

STAGE="$(mktemp -d)"
trap 'rm -rf "${STAGE}"' EXIT
cp -R "${APP}" "${STAGE}/"
ln -s /Applications "${STAGE}/Applications"
if [ -f "${LAYOUT_DIR}/DS_Store" ] && [ -f "${LAYOUT_DIR}/background.tiff" ]; then
    cp "${LAYOUT_DIR}/DS_Store" "${STAGE}/.DS_Store"
    cp "${LAYOUT_DIR}/background.tiff" "${STAGE}/.background.tiff"
    # Show "MCP Hub", not "MCP Hub.app", under the icon (the layout expects it).
    SETFILE="$(xcrun -f SetFile 2>/dev/null || command -v SetFile || true)"
    if [ -n "${SETFILE}" ]; then
        "${SETFILE}" -a E "${STAGE}/$(basename "${APP}")"
    else
        echo ">>> SetFile not found — the DMG will show MCP Hub.app with its extension" >&2
    fi
else
    echo ">>> no branded layout in ${LAYOUT_DIR} — building a plain DMG" >&2
fi
# (hdiutil warns that create is deprecated in favor of diskutil image, which
# isn't on every macOS this builds on yet.)
hdiutil create -volname "${VOLNAME}" -srcfolder "${STAGE}" -fs HFS+ -format UDZO -ov "${DMG}" 2> >(grep -v deprecated >&2) >/dev/null

if [ -n "${IDENTITY}" ]; then
    codesign --force --timestamp --sign "${IDENTITY}" "${DMG}"
    codesign --verify "${DMG}"
else
    echo ">>> no signing identity — the DMG is unsigned" >&2
fi
echo "${DMG}"
