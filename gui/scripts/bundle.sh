#!/bin/sh
# Build "MCP Hub.app": the Mac app, with the mcp-hub CLI beside it inside the
# bundle and the Icon Composer icon (light, dark, tinted and clear) compiled in.
#   gui/scripts/bundle.sh            release build, into "target/MCP Hub.app"
#   gui/scripts/bundle.sh --debug    debug build (faster, larger)
#
# Environment:
#   SIGN_IDENTITY   signing identity (default "-", ad hoc). A real identity also
#                   turns on the hardened runtime and a secure timestamp, as
#                   notarization requires.
#   VERSION         CFBundleShortVersionString and the CLI's version
#                   (default: the workspace's version)
#   BUILD_NUMBER    CFBundleVersion (default 0)
set -eu
cd "$(dirname "$0")/../.."
root=$(pwd)
profile=release
flag=--release
if [ "${1:-}" = "--debug" ]; then profile=debug; flag=; fi

version=${VERSION:-$(sed -n 's/^version = "\(.*\)"/\1/p' Cargo.toml | head -1)}
build=${BUILD_NUMBER:-0}
identity=${SIGN_IDENTITY:--}

go build -trimpath -ldflags "-s -w -X main.version=$version" -o "target/$profile/mcp-hub" ./cmd/mcp-hub
cargo build $flag -p mcp-hub-gui

app="target/MCP Hub.app"
rm -rf "$app"
mkdir -p "$app/Contents/MacOS" "$app/Contents/Resources"
cp "target/$profile/mcp-hub-gui" "target/$profile/mcp-hub" "$app/Contents/MacOS/"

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
  <key>CFBundleIdentifier</key><string>com.austindrummond.mcp-hub</string>
  <key>CFBundleName</key><string>MCP Hub</string>
  <key>CFBundleDisplayName</key><string>MCP Hub</string>
  <key>CFBundleExecutable</key><string>mcp-hub-gui</string>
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
sign "$app/Contents/MacOS/mcp-hub"
sign "$app"
codesign --verify --deep --strict "$app"
echo "built $root/$app ($version, build $build)"
