#!/bin/sh
# Build "MCP Hub.app": the Mac app, with the mcp-hub CLI beside it inside the
# bundle and the Icon Composer icon (light, dark, tinted and clear) compiled in.
#   gui/scripts/bundle.sh            release build, into "target/MCP Hub.app"
#   gui/scripts/bundle.sh --debug    debug build (faster, larger)
#   gui/scripts/bundle.sh --install  release build, then install it to
#                                    /Applications and point the LaunchAgent
#                                    there (when it's on)
#
# Settings come from the environment, after the repository's .env (see
# .env.example) when there is one:
#   BUNDLE_ID       the app's bundle identifier (default local.mcp-hub); the
#                   CLI is signed as <BUNDLE_ID>.cli and the LaunchAgent is
#                   <BUNDLE_ID>.daemon
#   DEVELOPER_ID_APPLICATION, or SIGN_IDENTITY
#                   signing identity (default: the first Developer ID
#                   Application identity in the keychain, else "-", ad hoc).
#                   A real identity also turns on the hardened runtime and a
#                   secure timestamp, as notarization requires, and gives the
#                   app the Team ID macOS needs to show the LaunchAgent under
#                   MCP Hub's name and icon in Login Items. SIGN_IDENTITY=-
#                   forces an ad hoc signature.
#   VERSION         CFBundleShortVersionString and the CLI's version
#                   (default: the workspace's version)
#   BUILD_NUMBER    CFBundleVersion (default 0)
set -eu
cd "$(dirname "$0")/../.."
root=$(pwd)
if [ -f .env ]; then
  set -a
  . ./.env
  set +a
fi
bundle_id=${BUNDLE_ID:-local.mcp-hub}
label="$bundle_id.daemon"
profile=release
flag=--release
install=
case "${1:-}" in
  --debug) profile=debug; flag= ;;
  --install) install=1 ;;
esac

version=${VERSION:-$(sed -n 's/^version = "\(.*\)"/\1/p' Cargo.toml | head -1)}
build=${BUILD_NUMBER:-0}
identity=${SIGN_IDENTITY:-${DEVELOPER_ID_APPLICATION:-}}
identity=${identity:-$(security find-identity -v -p codesigning 2>/dev/null | sed -n 's/.*"\(Developer ID Application: [^"]*\)".*/\1/p' | head -1)}
identity=${identity:--}

go build -trimpath -ldflags "-s -w -X main.version=$version -X main.launchAgentLabel=$label" -o "target/$profile/mcp-hub" ./cmd/mcp-hub
cargo build $flag -p mcp-hub-gui

app="target/MCP Hub.app"
rm -rf "$app"
mkdir -p "$app/Contents/MacOS" "$app/Contents/Resources"
# The executable carries the app's name: macOS titles the app menu's About
# item and Activity Monitor with it.
cp "target/$profile/mcp-hub-gui" "$app/Contents/MacOS/MCP Hub"
cp "target/$profile/mcp-hub" "$app/Contents/MacOS/"

# The app icon: compile the Icon Composer file the way Xcode does, into an
# asset catalog (Liquid Glass on macOS 26) and an .icns for earlier macOS.
# Absolute paths: actool resolves relative ones against its long-lived helper
# process's directory, not this script's.
xcrun actool "$root/gui/McpHub.icon" --compile "$root/$app/Contents/Resources" \
  --platform macosx --minimum-deployment-target 13.0 --app-icon McpHub \
  --output-partial-info-plist "$(mktemp -t mcp-hub-icon)" >/dev/null

cat > "$app/Contents/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleIdentifier</key><string>$bundle_id</string>
  <key>CFBundleName</key><string>MCP Hub</string>
  <key>CFBundleDisplayName</key><string>MCP Hub</string>
  <key>CFBundleExecutable</key><string>MCP Hub</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>CFBundleIconFile</key><string>McpHub</string>
  <key>CFBundleIconName</key><string>McpHub</string>
  <key>CFBundleShortVersionString</key><string>$version</string>
  <key>CFBundleVersion</key><string>$build</string>
  <key>LSMinimumSystemVersion</key><string>13.0</string>
  <key>NSHighResolutionCapable</key><true/>
</dict>
</plist>
PLIST

# Sign the CLI, then the app. A real identity gets the hardened runtime and
# a timestamp, which notarization requires.
if [ "$identity" = "-" ]; then
  sign() { codesign --force --sign - "$@"; }
else
  sign() { codesign --force --sign "$identity" --options runtime --timestamp "$@"; }
fi
sign --identifier "$bundle_id.cli" "$app/Contents/MacOS/mcp-hub"
sign "$app"
codesign --verify --deep --strict "$app"
echo "built $root/$app ($version, build $build)"

if [ -n "$install" ]; then
  dest="/Applications/MCP Hub.app"
  osascript -e 'quit app "MCP Hub"' >/dev/null 2>&1 || true
  pkill -f "MCP Hub.app/Contents/MacOS/MCP Hub" 2>/dev/null || true
  pkill -f "MCP Hub.app/Contents/MacOS/mcp-hub-gui" 2>/dev/null || true
  rm -rf "$dest"
  ditto "$app" "$dest"
  # Keep the hub running from the installed copy, if it was kept running.
  if [ -f "$HOME/Library/LaunchAgents/$label.plist" ]; then
    "$dest/Contents/MacOS/mcp-hub" install >/dev/null
  fi
  open "$dest"
  echo "installed $dest"
fi
