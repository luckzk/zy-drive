#!/bin/bash
# Build the Swift shell prototype (docs/swift-shell-plan.md
# stage 0). On the compile Mac the CLT has a residual
# module.modulemap; the workaround toolchain clone lives at
# ~/zydrive-fp-build/clt-fix (see ~/TOOLS.md) — pass its
# resource dir via SWIFT_RESOURCE_DIR or let this script find it.
set -euo pipefail
OUT="${1:-ZyDriveShell}"
# OUT 可能是相对调用方 cwd 的路径（package-macos.sh 传
# build/.../MacOS/ZyDrive），cd 前先转绝对，否则链接器找不到目录。
case "$OUT" in /*) ;; *) OUT="$PWD/$OUT" ;; esac
cd "$(dirname "$0")"
RESOURCE_DIR="${SWIFT_RESOURCE_DIR:-}"
if [ -z "$RESOURCE_DIR" ]; then
  for cand in "$HOME/zydrive-fp-build/clt-fix/usr/lib/swift" \
              "$HOME/zydrive-fp-build/clt-fix/lib/swift"; do
    if [ -d "$cand" ]; then RESOURCE_DIR="$cand"; break; fi
  done
fi
ARGS=(-swift-version 5 -O -target arm64-apple-macos14.0
      -framework AppKit -framework WebKit -framework FileProvider
      -framework Carbon -framework UserNotifications
      -framework UniformTypeIdentifiers)
if [ -n "$RESOURCE_DIR" ]; then
  ARGS+=(-resource-dir "$RESOURCE_DIR")
  echo "resource-dir: $RESOURCE_DIR"
fi
SDK="$(xcrun --show-sdk-path 2>/dev/null || true)"
if [ -n "$SDK" ]; then ARGS+=(-sdk "$SDK"); echo "sdk: $SDK"; fi
swiftc "${ARGS[@]}" -o "$OUT" main.swift
echo "built $OUT"
