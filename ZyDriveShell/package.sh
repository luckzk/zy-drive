#!/bin/bash
# Assemble a Swift-shell ZyDrive.app for stage 1+2 verification
# (docs/swift-shell-plan.md). Takes an existing packaged
# ZyDrive.app as the base (appex, fpdaemon, frontend dist,
# icons, entitlements already correct) and swaps in the Swift
# shell as Contents/MacOS/ZyDrive plus zydrive-core in
# Contents/Helpers/. Layered signing, inner first; never
# codesign --deep alone (strips appex entitlements,
# 2026-12-17 lesson).
#
# Usage: package.sh <base ZyDrive.app> <out ZyDrive.app> [version]
# Expects next to this script: ZyDriveShell (built shell),
# zydrive-core (darwin/arm64). Env: SIGN_ID (default ad-hoc -).
set -euo pipefail
cd "$(dirname "$0")"
BASE="${1:?base app path}"
OUT="${2:?out app path}"
VERSION="${3:-$(cat ../VERSION 2>/dev/null || echo 0.0.0)}"
SIGN_ID="${SIGN_ID:--}"

[ -x ./ZyDriveShell ] || { echo "missing ./ZyDriveShell (run build.sh)"; exit 1; }
[ -x ./zydrive-core ] || { echo "missing ./zydrive-core (GOOS=darwin GOARCH=arm64 go build ./cmd/core)"; exit 1; }
[ -d "$BASE/Contents/PlugIns" ] || { echo "base app has no PlugIns (appex): $BASE"; exit 1; }

rm -rf "$OUT"
cp -R "$BASE" "$OUT"

# Shell becomes the main executable; keep the mygo binary name
# out of the bundle so nothing launches the old path.
rm -f "$OUT/Contents/MacOS/"*
cp ./ZyDriveShell "$OUT/Contents/MacOS/ZyDrive"
chmod +x "$OUT/Contents/MacOS/ZyDrive"
cp ./zydrive-core "$OUT/Contents/Helpers/zydrive-core"
chmod +x "$OUT/Contents/Helpers/zydrive-core"

# Tray icon must be the colour cloud (macOS 26 template lesson).
if [ -f ../resources/tray-icon.png ]; then
  cp ../resources/tray-icon.png "$OUT/Contents/Resources/tray-icon.png"
fi

PLIST="$OUT/Contents/Info.plist"
plutil -replace CFBundleExecutable -string ZyDrive "$PLIST"
plutil -replace CFBundleShortVersionString -string "$VERSION" "$PLIST"
plutil -replace CFBundleVersion -string "$VERSION" "$PLIST"
if ! plutil -extract CFBundleIdentifier raw "$PLIST" >/dev/null 2>&1; then
  plutil -insert CFBundleIdentifier -string com.luckzk.zy-drive "$PLIST"
fi

# Layered signing: appex (keep its entitlements) -> helpers ->
# shell -> app. Extract existing entitlements where present.
sign_with_entitlements() {
  local target="$1" tmp
  tmp="$(mktemp)"
  if codesign -d --entitlements :- "$target" >"$tmp" 2>/dev/null && [ -s "$tmp" ]; then
    codesign --force --sign "$SIGN_ID" --entitlements "$tmp" "$target"
  else
    codesign --force --sign "$SIGN_ID" "$target"
  fi
  rm -f "$tmp"
}

for appex in "$OUT/Contents/PlugIns/"*.appex; do
  [ -d "$appex" ] && sign_with_entitlements "$appex"
done
for helper in "$OUT/Contents/Helpers/"*; do
  [ -f "$helper" ] && sign_with_entitlements "$helper"
done
# Bridge dylib if present.
for lib in "$OUT/Contents/Frameworks/"*.dylib; do
  [ -f "$lib" ] && codesign --force --sign "$SIGN_ID" "$lib"
done
sign_with_entitlements "$OUT/Contents/MacOS/ZyDrive"
codesign --force --sign "$SIGN_ID" "$OUT"
codesign --verify --deep --strict "$OUT"
echo "packaged $OUT version=$VERSION sign=$SIGN_ID"
ls "$OUT/Contents/MacOS" "$OUT/Contents/Helpers"
