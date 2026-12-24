#!/usr/bin/env bash
# package-macos.sh — ZyDrive macOS 打包（Swift 壳阶段 3，docs/swift-shell-plan.md）
#
# 默认打 Swift 壳包：Swift 壳（Contents/MacOS/ZyDrive）+ Go 核心
# zydrive-core（Contents/Helpers/）+ 常驻 fpdaemon + File Provider
# 扩展 appex + 诊断小助手 + 桥 dylib，swiftc 直编（与 GitHub CI
# release-macos.yml 同一条已实测路线，不依赖 Xcode 工程 scheme），
# 分层签名内层先签（绝不能只 codesign --deep，会剥 appex
# entitlements 并丢扩展注册，2026-12-17/18 教训）。
# --shell=mygo 打旧 mygo 桌面包（保留一个大版本可切回，计划 §7）。
#
# 口径（docs/file-provider-architecture.md §8，用户 2026-12-17 定）：
#   不开 Apple Developer Program：无 Developer ID、无公证。
#   自签证书签名（身份稳定）或 --adhoc 本机测试；用户首次打开
#   手动放行 Gatekeeper（引导见 docs/macos-install.md）。
#
# 用法（在 Mac 上）：
#   export ZYDRIVE_SIGN_IDENTITY="ZyDrive Self-Signed Code Signing"
#   bash scripts/package-macos.sh [--shell=swift|mygo] [--pro]
#   bash scripts/package-macos.sh --adhoc            # 本机测试
#   bash scripts/package-macos.sh --dry-run          # 只校验+打印计划（Linux 可跑）
#
# 选项：
#   --shell=swift|mygo  桌面壳，默认 swift（阶段 3 切换；mygo 保留切回）。
#   --pro               官方包：core/desktop 带 -tags pro（私有模块
#                       zy-drive-pro 须已 replace 到本地检出，见私有
#                       仓库 CI 口径；公开构建不要加）。
#   --adhoc             ad-hoc 签名，仅本机测试，不能分发。
#   --skip-frontend     跳过前端构建（复用 frontend/dist）。
#   --skip-mygo         仅 --shell=mygo：复用已有 build/darwin-arm64/ZyDrive.app。
#   --dry-run           校验参数/文件并打印将执行的步骤，不构建。
#   -h, --help          显示本说明。
#
# 版本同包校验（计划 §5 防半更新）：VERSION 文件 = app Info.plist =
# appex Info.plist = zydrive-core --version = fpdaemon --version，
# 任一不一致停住不打 zip。壳运行时再校验 core 版本（main.swift）。
#
# 产物：
#   build/darwin-arm64/ZyDrive.app
#   build/ZyDrive-<版本>-macos-arm64.zip + .sha256
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
cd "$REPO_ROOT"

APP_DIR="build/darwin-arm64/ZyDrive.app"
APPEX_NAME="ZyDriveFileProvider.appex"

SHELL_KIND="swift"
ADHOC=0
PRO=0
SKIP_FRONTEND=0
SKIP_MYGO=0
DRY_RUN=0
for arg in "$@"; do
  case "$arg" in
    --shell=swift|--shell=mygo) SHELL_KIND="${arg#--shell=}" ;;
    --shell=*) echo "不认识的壳：${arg}（可用 --shell=swift 或 --shell=mygo）" >&2; exit 1 ;;
    --pro) PRO=1 ;;
    --adhoc) ADHOC=1 ;;
    --skip-frontend) SKIP_FRONTEND=1 ;;
    --skip-mygo) SKIP_MYGO=1 ;;
    --skip-xcodebuild) echo "提示：--skip-xcodebuild 已废弃（扩展改 swiftc 直编），忽略。" >&2 ;;
    --dry-run) DRY_RUN=1 ;;
    -h|--help)
      sed -n '2,/^set -euo pipefail/p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//; /^set -euo pipefail/d'
      exit 0
      ;;
    *)
      echo "不认识的选项：${arg}（可用：--shell=swift|mygo --pro --adhoc --skip-frontend --skip-mygo --dry-run -h）" >&2
      exit 1
      ;;
  esac
done

step=""
trap 'code=$?; echo "打包失败：第 [$step] 步出错（退出码 ${code}）。已完成的步骤不会自动回滚，修好原因后重跑本脚本即可。" >&2; exit $code' ERR

VERSION="$(tr -d '[:space:]' < VERSION)"
[ -n "$VERSION" ] || { echo "VERSION 文件为空，定不了包版本。" >&2; exit 1; }
ZIP_PATH="build/ZyDrive-$VERSION-macos-arm64.zip"
GO_TAGS=""
# 编译机 CLT 残留 module.modulemap 绕法（~/TOOLS.md）：克隆工具链在
# ~/zydrive-fp-build/clt-fix 时给所有 swiftc 传 -resource-dir 指过去；
# CI/正常 Mac 无此目录，不传。SWIFT_RESOURCE_DIR 可显式指定。
SWIFT_ARGS=()
if [ -n "${SWIFT_RESOURCE_DIR:-}" ]; then
  SWIFT_ARGS=(-resource-dir "$SWIFT_RESOURCE_DIR")
else
  for cand in "$HOME/zydrive-fp-build/clt-fix/usr/lib/swift" \
              "$HOME/zydrive-fp-build/clt-fix/lib/swift"; do
    if [ -d "$cand" ]; then SWIFT_ARGS=(-resource-dir "$cand"); break; fi
  done
fi
[ "$PRO" -eq 1 ] && GO_TAGS="-tags pro"

APP_ENTITLEMENTS="${APP_ENTITLEMENTS:-ZyDriveFileProvider/App.entitlements}"
EXTENSION_ENTITLEMENTS="${EXTENSION_ENTITLEMENTS:-ZyDriveFileProvider/Extension/Extension.entitlements}"
HELPER_ENTITLEMENTS="${HELPER_ENTITLEMENTS:-ZyDriveFileProvider/Helper/Helper.entitlements}"

# ---- 干跑：校验仓库侧文件 + 打印计划（Linux/CI 语法门） ----
if [ "$DRY_RUN" -eq 1 ]; then
  step="干跑校验"
  for f in "$APP_ENTITLEMENTS" "$EXTENSION_ENTITLEMENTS" "$HELPER_ENTITLEMENTS" \
           ZyDriveFileProvider/Extension/Info.plist \
           ZyDriveFileProvider/Helper/Bridge.swift \
           ZyDriveShell/main.swift cmd/core/main.go cmd/fphelper \
           scripts/install-macos.sh docs/macos-install.md; do
    [ -e "$f" ] || { echo "干跑校验失败：缺 $f" >&2; exit 1; }
  done
  if [ -f resources/icon.png ]; then
    python3 -c "import struct,sys; d=open('resources/icon.png','rb').read(24); w,h=struct.unpack('>II',d[16:24]); sys.exit(0 if w==h else 1)" \
      || { echo "干跑校验失败：resources/icon.png 不是正方形，Dock 图标会被压扁。重新生成：node scripts/visual-check/export-logo-png.mjs" >&2; exit 1; }
  else
    echo "干跑提示：resources/icon.png 不存在（打包机/CI 现场生成），正式打包前必须有。"
  fi
  echo "干跑通过：将打包 ZyDrive ${VERSION}（shell=$SHELL_KIND pro=$PRO adhoc=${ADHOC}）"
  echo "  1. 前端构建（skip=${SKIP_FRONTEND}）"
  if [ "$SHELL_KIND" = "swift" ]; then
    echo "  2. swiftc 编 Swift 壳 + go build zydrive-core（${GO_TAGS}）组装 .app 骨架（Info.plist/icns 版本=${VERSION}）"
  else
    echo "  2. mygo build 桌面本体（skip=${SKIP_MYGO}）"
  fi
  echo "  3. swiftc 直编 appex（Info.plist 版本=${VERSION}）+ 小助手 + 桥 dylib；go build fpdaemon"
  echo "  4. 注入 dist/tray 图标；版本同包校验（app/appex/core/fpdaemon=${VERSION}）"
  echo "  5. 分层签名内层先签（appex→小助手→fpdaemon→core→桥→主程序→app，禁只 --deep）"
  echo "  6. codesign --verify --deep --strict 自检 + ditto 打 $ZIP_PATH"
  exit 0
fi

# ---- 前置检查 ----
step="前置检查：macOS、工具、图标、entitlements、签名身份"
[ "$(uname -s)" = "Darwin" ] || { echo "本脚本只能在 Mac 上跑（swiftc/codesign/ditto 都是 macOS 工具）。Linux 上用 --dry-run 校验。" >&2; exit 1; }
if [ "$(uname -m)" != "arm64" ]; then
  echo "警告：这台 Mac 是 $(uname -m)，不是 Apple Silicon。本脚本固定打 arm64 包。" >&2
fi
for c in swiftc codesign ditto security shasum go plutil sips iconutil; do
  command -v "$c" >/dev/null || { echo "缺工具：${c}。swiftc 需要 Xcode 或 Command Line Tools；go 需要 Go 工具链；其余是 macOS 自带。" >&2; exit 1; }
done
if [ "$SHELL_KIND" = "mygo" ] && [ "$SKIP_MYGO" -eq 0 ]; then
  command -v mygo >/dev/null || { echo "mygo CLI 不在 PATH。安装：go install github.com/egoist/mygo/cmd/mygo@v0.10.0" >&2; exit 1; }
fi
[ -f resources/icon.png ] || { echo "resources/icon.png 不存在，.app 会用通用图标。先重新生成：node scripts/visual-check/export-logo-png.mjs" >&2; exit 1; }
ICON_W="$(sips -g pixelWidth resources/icon.png 2>/dev/null | awk '/pixelWidth/{print $2}')"
ICON_H="$(sips -g pixelHeight resources/icon.png 2>/dev/null | awk '/pixelHeight/{print $2}')"
[ -n "$ICON_W" ] && [ "$ICON_W" = "$ICON_H" ] || { echo "resources/icon.png 不是正方形（${ICON_W}x${ICON_H}），Dock 图标会被压扁。重新生成：node scripts/visual-check/export-logo-png.mjs" >&2; exit 1; }
for f in "$APP_ENTITLEMENTS" "$EXTENSION_ENTITLEMENTS" "$HELPER_ENTITLEMENTS"; do
  [ -f "$f" ] || { echo "找不到 entitlements：$f" >&2; exit 1; }
done
if [ "$ADHOC" -eq 1 ]; then
  IDENTITY="-"
  echo "警告：--adhoc 模式，仅本机测试。ad-hoc 无签名身份、每版 code hash 都变，"
  echo "      更新后 TCC 权限/扩展注册/domain 关联可能要重走。这个包不要发给用户。"
else
  IDENTITY="${ZYDRIVE_SIGN_IDENTITY:-}"
  [ -n "$IDENTITY" ] || {
    echo "没给签名身份：环境变量 ZYDRIVE_SIGN_IDENTITY 为空。" >&2
    echo "自签证书生成（只需一次，私钥务必离线备份）：bash scripts/make-signing-cert.sh" >&2
    echo "只想本机试打包流程可用 --adhoc（仅测试，不能分发）。" >&2
    exit 1
  }
  if ! security find-identity -v -p codesigning 2>/dev/null | grep -Fq "\"$IDENTITY\""; then
    echo "钥匙串里找不到可用的代码签名身份：「${IDENTITY}」" >&2
    security find-identity -v -p codesigning 2>/dev/null | sed 's/^/  /' >&2 || true
    echo "还没生成证书就跑：bash scripts/make-signing-cert.sh" >&2
    exit 1
  fi
fi

echo "版本：$VERSION  壳：$SHELL_KIND  pro：$PRO"
echo "签名身份：$([ "$ADHOC" -eq 1 ] && echo 'ad-hoc（仅本机测试）' || echo "$IDENTITY")"
echo "产物：$APP_DIR → $ZIP_PATH"

# ---- 1. 前端 ----
if [ "$SKIP_FRONTEND" -eq 0 ]; then
  step="1/6 前端构建"
  (cd frontend && npm run build)
else
  step="1/6 跳过前端构建（--skip-frontend）"
fi
[ -f frontend/dist/index.html ] || { echo "frontend/dist/index.html 不存在，打包版会无 UI。先 cd frontend && npm run build，或去掉 --skip-frontend。" >&2; exit 1; }

# ---- 2. 桌面本体 ----
mkdir -p build/darwin-arm64
if [ "$SHELL_KIND" = "swift" ]; then
  step="2/6 组装 Swift 壳 .app 骨架 + 编壳/core"
  rm -rf "$APP_DIR"
  mkdir -p "$APP_DIR/Contents/MacOS" "$APP_DIR/Contents/Helpers" \
           "$APP_DIR/Contents/PlugIns" "$APP_DIR/Contents/Frameworks" \
           "$APP_DIR/Contents/Resources/frontend"
  # Info.plist：版本与 VERSION 同源（版本同包校验第 4 步核）。
  cat > "$APP_DIR/Contents/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>CFBundleName</key><string>ZyDrive</string>
	<key>CFBundleDisplayName</key><string>ZyDrive</string>
	<key>CFBundleExecutable</key><string>ZyDrive</string>
	<key>CFBundleIdentifier</key><string>com.luckzk.zy-drive</string>
	<key>CFBundleShortVersionString</key><string>$VERSION</string>
	<key>CFBundleVersion</key><string>$VERSION</string>
	<key>CFBundlePackageType</key><string>APPL</string>
	<key>CFBundleIconFile</key><string>AppIcon</string>
	<key>CFBundleIconName</key><string>AppIcon</string>
	<key>LSMinimumSystemVersion</key><string>14.0</string>
	<key>NSHighResolutionCapable</key><true/>
	<key>NSPrincipalClass</key><string>NSApplication</string>
</dict>
</plist>
PLIST
  plutil -lint "$APP_DIR/Contents/Info.plist"
  # icns：icon.png（1024 透明画布+纯绿云）→ iconset → AppIcon.icns。
  ICONSET="$(mktemp -d)/AppIcon.iconset"
  mkdir -p "$ICONSET"
  for size in 16 32 128 256 512; do
    sips -z $size $size resources/icon.png --out "$ICONSET/icon_${size}x${size}.png" >/dev/null
    sips -z $((size*2)) $((size*2)) resources/icon.png --out "$ICONSET/icon_${size}x${size}@2x.png" >/dev/null
  done
  iconutil -c icns "$ICONSET" -o "$APP_DIR/Contents/Resources/AppIcon.icns"
  # Swift 壳（build.sh 处理编译机 CLT 残留绕法）。
  bash ZyDriveShell/build.sh "$APP_DIR/Contents/MacOS/ZyDrive"
  chmod +x "$APP_DIR/Contents/MacOS/ZyDrive"
  # Go 核心。
  # shellcheck disable=SC2086
  GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build -trimpath $GO_TAGS \
    -o "$APP_DIR/Contents/Helpers/zydrive-core" ./cmd/core
  chmod +x "$APP_DIR/Contents/Helpers/zydrive-core"
else
  if [ "$SKIP_MYGO" -eq 0 ]; then
    step="2/6 mygo build 桌面本体（darwin/arm64，-skip-dmg）"
    if [ "$PRO" -eq 1 ]; then
      GOFLAGS="-tags=pro ${GOFLAGS:-}" mygo build -platform darwin/arm64 -skip-dmg
    else
      mygo build -platform darwin/arm64 -skip-dmg
    fi
  else
    step="2/6 跳过 mygo build（--skip-mygo），检查已有 .app"
    echo "跳过 mygo build，复用已有 $APP_DIR"
  fi
  [ -d "$APP_DIR" ] || { echo "mygo 没产出 ${APP_DIR}（或 --skip-mygo 时它不存在）。" >&2; exit 1; }
  mkdir -p "$APP_DIR/Contents/Helpers" "$APP_DIR/Contents/PlugIns" \
           "$APP_DIR/Contents/Frameworks" "$APP_DIR/Contents/Resources/frontend"
  # mygo 包版本对齐 VERSION（mygo.json version 应已一致，这里强制同源）。
  plutil -replace CFBundleShortVersionString -string "$VERSION" "$APP_DIR/Contents/Info.plist"
  plutil -replace CFBundleVersion -string "$VERSION" "$APP_DIR/Contents/Info.plist"
fi

# ---- 3. 扩展 + 小助手 + 桥 + fpdaemon（swiftc 直编，CI 同路线） ----
step="3/6 swiftc 编扩展/小助手/桥 + go build fpdaemon"
APPEX="$APP_DIR/Contents/PlugIns/$APPEX_NAME"
rm -rf "$APPEX"
mkdir -p "$APPEX/Contents/MacOS"
swiftc ${SWIFT_ARGS[@]+"${SWIFT_ARGS[@]}"} -swift-version 5 -O -parse-as-library \
  -module-name ZyDriveFileProvider \
  -target arm64-apple-macos14.0 \
  -framework FileProvider -framework UniformTypeIdentifiers \
  -Xlinker -e -Xlinker _NSExtensionMain \
  -o "$APPEX/Contents/MacOS/ZyDriveFileProvider" \
  ZyDriveFileProvider/Shared/DTO.swift \
  ZyDriveFileProvider/Shared/Descriptor.swift \
  ZyDriveFileProvider/Shared/DaemonClient.swift \
  ZyDriveFileProvider/Extension/Extension.swift \
  ZyDriveFileProvider/Extension/Enumerator.swift \
  ZyDriveFileProvider/Extension/Item.swift \
  ZyDriveFileProvider/Extension/Staging.swift \
  ZyDriveFileProvider/Extension/Progress.swift
cp ZyDriveFileProvider/Extension/Info.plist "$APPEX/Contents/Info.plist"
/usr/libexec/PlistBuddy \
  -c "Set :CFBundleExecutable ZyDriveFileProvider" \
  -c "Set :CFBundleIdentifier com.luckzk.zy-drive.fileprovider" \
  -c "Set :CFBundleName ZyDriveFileProvider" \
  -c "Set :CFBundleDevelopmentRegion en" \
  -c "Set :CFBundleShortVersionString $VERSION" \
  -c "Set :CFBundleVersion $VERSION" \
  -c "Set :NSExtension:NSExtensionPrincipalClass ZyDriveFileProvider.ZyDriveFileProviderExtension" \
  "$APPEX/Contents/Info.plist"
plutil -extract LSMinimumSystemVersion raw "$APPEX/Contents/Info.plist" >/dev/null 2>&1 || \
  /usr/libexec/PlistBuddy -c "Add :LSMinimumSystemVersion string 14.0" "$APPEX/Contents/Info.plist"
plutil -lint "$APPEX/Contents/Info.plist"

swiftc ${SWIFT_ARGS[@]+"${SWIFT_ARGS[@]}"} -swift-version 5 -O -target arm64-apple-macos14.0 -framework FileProvider \
  -o "$APP_DIR/Contents/Helpers/zydrive-fphelper" \
  ZyDriveFileProvider/Shared/DTO.swift \
  ZyDriveFileProvider/Shared/Descriptor.swift \
  ZyDriveFileProvider/Shared/DaemonClient.swift \
  ZyDriveFileProvider/Helper/main.swift
chmod +x "$APP_DIR/Contents/Helpers/zydrive-fphelper"

# domain 管理桥 dylib：宿主 App 主进程 dlopen 进程内调用
# （子进程调 NSFileProviderManager 必失败，2026-12-17 实测；
# Swift 壳模式下由 core 进程 dlopen，同理）。
swiftc ${SWIFT_ARGS[@]+"${SWIFT_ARGS[@]}"} -swift-version 5 -O -emit-library -target arm64-apple-macos14.0 \
  -framework FileProvider \
  -o "$APP_DIR/Contents/Frameworks/libzydrivefp.dylib" \
  ZyDriveFileProvider/Helper/Bridge.swift

GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build -trimpath \
  -o "$APP_DIR/Contents/Helpers/zydrive-fpdaemon" ./cmd/fphelper
chmod +x "$APP_DIR/Contents/Helpers/zydrive-fpdaemon"

# 前端 dist + 菜单栏彩色云朵图标随包。
rm -rf "$APP_DIR/Contents/Resources/frontend/dist"
ditto frontend/dist "$APP_DIR/Contents/Resources/frontend/dist"
# 菜单栏图标必须随包且只能是这张纯绿云透明图；缺失就停住，
# 不许壳在运行时拿应用图标/杂文件顶替（2026-12-24 用户截图：
# 菜单栏白底方块）。生成：node scripts/visual-check/export-logo-png.mjs
[ -f resources/tray-icon.png ] || { echo "resources/tray-icon.png 不存在，菜单栏图标会缺失。先重新生成：node scripts/visual-check/export-logo-png.mjs" >&2; exit 1; }
ditto resources/tray-icon.png "$APP_DIR/Contents/Resources/tray-icon.png"
echo "已组装：MacOS 主程序、Helpers（core/fpdaemon/小助手）、PlugIns/appex、Frameworks/桥"

# macOS 26 图标：旧式透明底 icns 会被系统缩进采样底色的浅绿底板
# （squircle jail，2026-12-23 用户截图）。正路是 Icon Composer
# .icon（resources/AppIcon.icon，fill:none 无背景、只有绿云层）经
# Xcode 26 actool 编成 Assets.car，macOS 26 按 CFBundleIconName 读
# 它；旧系统忽略 Assets.car、继续用 AppIcon.icns。actool 须 Xcode
# 26+：CI 选 Xcode_26 并设 REQUIRE_ASSETS_CAR=1 强制产出，本地
# 只有 CLT 的编译机跳过并警告（那台是 macOS 14，看 icns 即可）。
ICON_TMP="$(mktemp -d)"
# actool --version 输出 XML plist（com.apple.actool.version →
# short-bundle-version，如 26.0），不是一行文本——v0.73.12 CI
# 就是 grep 文本永远匹配不上、被 REQUIRE 门误停的。按 plist 抽。
ACTOOL_MAJOR=""
if xcrun --find actool >/dev/null 2>&1; then
  ACTOOL_MAJOR="$(xcrun actool --version 2>/dev/null | tr -d '\n' | sed -n 's:.*<key>short-bundle-version</key>[[:space:]]*<string>\([0-9][0-9]*\).*:\1:p' | head -1)"
fi
echo "actool 主版本：${ACTOOL_MAJOR:-未识别}"
if [ -n "$ACTOOL_MAJOR" ] && [ "$ACTOOL_MAJOR" -ge 26 ]; then
  xcrun actool resources/AppIcon.icon \
    --compile "$ICON_TMP" \
    --app-icon AppIcon \
    --include-all-app-icons \
    --enable-on-demand-resources NO \
    --development-region en \
    --target-device mac \
    --minimum-deployment-target 26.0 \
    --platform macosx \
    --output-partial-info-plist "$ICON_TMP/partial.plist"
  [ -f "$ICON_TMP/Assets.car" ] || { echo "actool 没产出 Assets.car（退出码不可信，以文件为准），停住" >&2; exit 1; }
  ditto "$ICON_TMP/Assets.car" "$APP_DIR/Contents/Resources/Assets.car"
  plutil -replace CFBundleIconName -string AppIcon "$APP_DIR/Contents/Info.plist"
  echo "Assets.car 已编入（macOS 26 图标：无背景绿云）"
elif [ "${REQUIRE_ASSETS_CAR:-0}" = "1" ]; then
  echo "REQUIRE_ASSETS_CAR=1 但 actool 主版本是 ${ACTOOL_MAJOR:-未识别}（须 ≥26），停住不发无 Assets.car 的包" >&2
  exit 1
else
  echo "警告：无 Xcode 26 actool，跳过 Assets.car（macOS 26 图标会带系统底板；CI 包不受影响）" >&2
fi
rm -rf "$ICON_TMP"

# ---- 4. 版本同包校验 ----
step="4/6 版本同包校验（app/appex/core/fpdaemon=${VERSION}）"
check_plist_version() {
  local plist="$1" label="$2" v
  v="$(plutil -extract CFBundleShortVersionString raw "$plist")"
  [ "$v" = "$VERSION" ] || { echo "版本不一致：$label=${v}，VERSION=${VERSION}。停住不打 zip（防半更新）。" >&2; exit 1; }
  echo "  $label=$v"
}
check_plist_version "$APP_DIR/Contents/Info.plist" "app"
check_plist_version "$APPEX/Contents/Info.plist" "appex"
FPDAEMON_V="$("$APP_DIR/Contents/Helpers/zydrive-fpdaemon" --version | awk '{print $2}')"
[ "$FPDAEMON_V" = "$VERSION" ] || { echo "版本不一致：fpdaemon=${FPDAEMON_V}，VERSION=${VERSION}。internal/version.AppVersion 与 VERSION 须同批升。" >&2; exit 1; }
echo "  fpdaemon=$FPDAEMON_V"
if [ "$SHELL_KIND" = "swift" ]; then
  CORE_V="$("$APP_DIR/Contents/Helpers/zydrive-core" --version | awk '{print $2}')"
  [ "$CORE_V" = "$VERSION" ] || { echo "版本不一致：core=${CORE_V}，VERSION=${VERSION}。internal/version.AppVersion 与 VERSION 须同批升。" >&2; exit 1; }
  echo "  core=$CORE_V"
fi

# ---- 5. 签名：内层先签，最后签整个 .app（禁只 --deep） ----
step="5/6 分层签名（appex→小助手→fpdaemon→core→桥→主程序→app）"
codesign --force --sign "$IDENTITY" --timestamp=none \
  --entitlements "$EXTENSION_ENTITLEMENTS" "$APPEX"
codesign --force --sign "$IDENTITY" --timestamp=none \
  --entitlements "$HELPER_ENTITLEMENTS" \
  "$APP_DIR/Contents/Helpers/zydrive-fphelper"
codesign --force --sign "$IDENTITY" --timestamp=none \
  "$APP_DIR/Contents/Helpers/zydrive-fpdaemon"
if [ "$SHELL_KIND" = "swift" ]; then
  codesign --force --sign "$IDENTITY" --timestamp=none \
    "$APP_DIR/Contents/Helpers/zydrive-core"
fi
codesign --force --sign "$IDENTITY" --timestamp=none \
  "$APP_DIR/Contents/Frameworks/libzydrivefp.dylib"
MAIN_EXEC="$(plutil -extract CFBundleExecutable raw "$APP_DIR/Contents/Info.plist")"
codesign --force --sign "$IDENTITY" --timestamp=none \
  "$APP_DIR/Contents/MacOS/$MAIN_EXEC"
codesign --force --sign "$IDENTITY" --timestamp=none \
  --entitlements "$APP_ENTITLEMENTS" "$APP_DIR"
codesign --verify --deep --strict --verbose=2 "$APP_DIR"
echo "签名自检通过。"
codesign -dvv "$APP_DIR" 2>&1 | grep -E '^(Identifier|Authority|TeamIdentifier|Signature)=' | sed 's/^/  app: /' || true
codesign -dvv "$APPEX" 2>&1 | grep -E '^(Identifier|Authority|TeamIdentifier|Signature)=' | sed 's/^/  appex: /' || true

# ---- 6. 打 zip ----
step="6/6 ditto 打 zip 到 $ZIP_PATH"
rm -f "$ZIP_PATH" "$ZIP_PATH.sha256"
ditto -c -k --keepParent "$APP_DIR" "$ZIP_PATH"
(cd build && shasum -a 256 "$(basename "$ZIP_PATH")" > "$(basename "$ZIP_PATH").sha256")
echo "完成：${APP_DIR}（shell=$SHELL_KIND pro=${PRO}）"
echo "  $ZIP_PATH"
echo "  $ZIP_PATH.sha256（$(awk '{print $1}' "$ZIP_PATH.sha256")）"
if [ "$ADHOC" -eq 1 ]; then
  echo "提醒：这是 ad-hoc 测试包，不要上传 Release、不要发给用户。"
else
  echo "发布时把 zip 与 .sha256 一起传 GitHub Release；安装引导见 docs/macos-install.md。"
fi
