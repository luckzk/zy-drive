#!/usr/bin/env bash
# package-macos.sh — ZyDrive macOS 打包（File Provider 第一版，自签分发）
#
# 一条命令出含 File Provider 扩展的自签 .app 并打 zip：
#   mygo build（桌面本体）→ xcodebuild（扩展 + 小助手，未签名）
#   → 注入 PlugIns/ 与 Helpers/ → 自签证书内层先签 → 自检 → ditto 打 zip。
#
# 口径（docs/file-provider-architecture.md §8.2/§8.4/§8.7，用户 2026-12-17 定）：
#   不开 Apple Developer Program：无 Developer ID、无公证、不进 App Store。
#   用自签代码签名证书签名（身份稳定，更新后 TCC 权限与扩展注册不丢），
#   用户首次打开手动放行 Gatekeeper（引导见 docs/macos-install.md）。
#   不改 `make app` 默认行为：make app 仍产出不含扩展的包，含扩展的自签包
#   只走本脚本。
#
# 用法（在 Mac 上、仓库根目录或任意目录均可）：
#   export ZYDRIVE_SIGN_IDENTITY="ZyDrive Self-Signed Code Signing"
#   bash scripts/package-macos.sh
#
#   证书还没有？先跑 scripts/make-signing-cert.sh 生成并备份私钥，
#   它会打印要 export 的身份名。私钥只在本机钥匙串 + 离线备份里，
#   不进仓库、不进本脚本、不进日志（架构 §8.4）。
#
# 选项：
#   --adhoc          ad-hoc 签名（identity -），仅本机测试。
#                    警告：ad-hoc 无身份、每版 code hash 都变，更新后
#                    TCC 权限/扩展注册/domain 关联可能要重走（§8.4），
#                    绝不能拿 ad-hoc 包当正式分发包发给用户。
#   --skip-mygo      跳过 mygo build（复用 build/darwin-arm64/ZyDrive.app），
#                    M0 反复试签名/entitlements 变体时省时间。
#   --skip-xcodebuild 跳过 xcodebuild（复用上次编出的 .appex 与小助手）。
#   -h, --help       显示本说明。
#
# 可调环境变量（默认按 WP-06 的工程约定，工程落地后对不上就改这里，
# 不要改脚本逻辑）：
#   ZYDRIVE_SIGN_IDENTITY  自签证书身份名（必填，除非 --adhoc）。
#   XCODE_PROJECT          默认 ZyDriveFileProvider/ZyDriveFileProvider.xcodeproj
#                          （仓库根 ZyDriveFileProvider/ 下，架构 §8.7）。
#   FP_SCHEME              扩展 scheme，默认 ZyDriveFileProvider。
#   HELPER_SCHEME          小助手 scheme，默认 zydrive-fphelper；
#                          设为空字符串表示扩展 scheme 已连带编出小助手、
#                          不再单独编。
#   APP_ENTITLEMENTS       桌面 .app 的 entitlements；不设则在
#                          ZyDriveFileProvider/ 下找 App.entitlements。
#   EXTENSION_ENTITLEMENTS 扩展的 entitlements；不设则同上找
#                          Extension.entitlements。
#   HELPER_ENTITLEMENTS    小助手的 entitlements（可选）；不设则找
#                          Helper.entitlements，找不到就无 entitlements 签。
#   M0 回退阶梯（架构 §8.3）试不同 entitlement 组合时，用上面三个变量
#   指向变体文件即可，不用改脚本。
#
# 产物：
#   build/darwin-arm64/ZyDrive.app           （含扩展、已签名）
#   build/ZyDrive-<版本>-macos-arm64.zip     （分发包，版本读 VERSION 文件）
#   build/ZyDrive-<版本>-macos-arm64.zip.sha256  （校验和，给安装脚本用）
#
# 失败时停住并打印失败步骤；已完成的步骤不自动回滚（重跑本脚本即可，
# 每一步都可重入：注入前先删旧 .appex/小助手，签名用 --force 覆盖）。
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
cd "$REPO_ROOT"

APP_DIR="build/darwin-arm64/ZyDrive.app"
DERIVED_DATA="build/xcode-derived"
PRODUCTS_DIR="$DERIVED_DATA/Build/Products/Release"
APPEX_NAME="ZyDriveFileProvider.appex"
HELPER_NAME="zydrive-fphelper"

ADHOC=0
SKIP_MYGO=0
SKIP_XCODEBUILD=0
for arg in "$@"; do
  case "$arg" in
    --adhoc) ADHOC=1 ;;
    --skip-mygo) SKIP_MYGO=1 ;;
    --skip-xcodebuild) SKIP_XCODEBUILD=1 ;;
    -h|--help)
      sed -n '2,/^set -euo pipefail/p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//; /^set -euo pipefail/d'
      exit 0
      ;;
    *)
      echo "不认识的选项：$arg（可用：--adhoc --skip-mygo --skip-xcodebuild -h）" >&2
      exit 1
      ;;
  esac
done

step=""
trap 'code=$?; echo "打包失败：第 [$step] 步出错（退出码 $code）。已完成的步骤不会自动回滚，修好原因后重跑本脚本即可。" >&2; exit $code' ERR

# ---- 前置检查（全过才动手，避免编了半天才发现没证书） ----
step="前置检查：macOS、工具、图标、Xcode 工程、entitlements、签名身份"
[ "$(uname -s)" = "Darwin" ] || { echo "本脚本只能在 Mac 上跑（xcodebuild/codesign/ditto 都是 macOS 工具）。" >&2; exit 1; }
if [ "$(uname -m)" != "arm64" ]; then
  echo "警告：这台 Mac 是 $(uname -m)，不是 Apple Silicon。本脚本固定打 arm64 包（架构 §8.7），Intel 包不在第一版范围。" >&2
fi
for c in xcodebuild codesign ditto security shasum; do
  command -v "$c" >/dev/null || { echo "缺工具：$c。xcodebuild 需要装 Xcode（不只是 Command Line Tools）；其余是 macOS 自带，缺了说明系统环境异常。" >&2; exit 1; }
done
if [ "$SKIP_MYGO" -eq 0 ]; then
  command -v mygo >/dev/null || { echo "mygo CLI 不在 PATH。安装：go install github.com/egoist/mygo/cmd/mygo@v0.10.0（与 Makefile 的 app 目标同口径）。" >&2; exit 1; }
  # 与 Makefile 的 check-icon 同口径：没有图标 .app 会用通用图标。
  [ -f resources/icon.png ] || { echo "resources/icon.png 不存在，.app 会用通用图标。先重新生成：node scripts/visual-check/export-logo-png.mjs" >&2; exit 1; }
  # 图标必须正方形：非正方形源图会被 mygo 拉进方形的 .icns/Dock
  # 槽位压扁（2026-12-19 用户截图，源图曾是 1024x723）。口径为
  # 1024x1024 白底满幅、云朵 640x452 居中：透明底在 macOS 26
  # 被圆角方块补浅绿底并放大裁切（2026-12-22 用户截图）。
  ICON_W="$(sips -g pixelWidth resources/icon.png 2>/dev/null | awk '/pixelWidth/{print $2}')"
  ICON_H="$(sips -g pixelHeight resources/icon.png 2>/dev/null | awk '/pixelHeight/{print $2}')"
  [ -n "$ICON_W" ] && [ "$ICON_W" = "$ICON_H" ] || { echo "resources/icon.png 不是正方形（${ICON_W}x${ICON_H}），Dock 图标会被压扁。重新生成：node scripts/visual-check/export-logo-png.mjs" >&2; exit 1; }
fi

XCODE_PROJECT="${XCODE_PROJECT:-ZyDriveFileProvider/ZyDriveFileProvider.xcodeproj}"
# 架构 §8.7 流程图里写的是 ZyDriveFileProvider.xcodeproj、文字说工程放
# 仓库根 ZyDriveFileProvider/；两个位置都认，默认先找目录内那个。
if [ ! -d "$XCODE_PROJECT" ] && [ -d "ZyDriveFileProvider.xcodeproj" ]; then
  XCODE_PROJECT="ZyDriveFileProvider.xcodeproj"
fi
[ -d "$XCODE_PROJECT" ] || {
  echo "找不到 Xcode 工程：$XCODE_PROJECT" >&2
  echo "File Provider 扩展工程（WP-06）还没落地，或路径与约定不一致。" >&2
  echo "工程在别处时用 XCODE_PROJECT=<路径> 指定后重跑。" >&2
  exit 1
}
FP_SCHEME="${FP_SCHEME:-ZyDriveFileProvider}"
HELPER_SCHEME="${HELPER_SCHEME-zydrive-fphelper}"

# entitlements：env 指定优先；否则在工程目录下按约定文件名找。
# 确切 key 以 WP-06 工程为准（架构 §8.2 表格：待核实、M0 回填），
# 本脚本只负责把文件传给 codesign，不生成、不改内容。
find_entitlements() {
  # $1 = 文件名；找到打印路径，找不到打印空。
  find ZyDriveFileProvider -maxdepth 3 -name "$1" -type f 2>/dev/null | sort | head -n 1
}
APP_ENTITLEMENTS="${APP_ENTITLEMENTS:-$(find_entitlements App.entitlements)}"
EXTENSION_ENTITLEMENTS="${EXTENSION_ENTITLEMENTS:-$(find_entitlements Extension.entitlements)}"
HELPER_ENTITLEMENTS="${HELPER_ENTITLEMENTS:-$(find_entitlements Helper.entitlements)}"
[ -n "$APP_ENTITLEMENTS" ] && [ -f "$APP_ENTITLEMENTS" ] || {
  echo "找不到桌面 .app 的 entitlements（App.entitlements）。" >&2
  echo "WP-06 落地后应在 ZyDriveFileProvider/ 下；或用 APP_ENTITLEMENTS=<路径> 指定。" >&2
  exit 1
}
[ -n "$EXTENSION_ENTITLEMENTS" ] && [ -f "$EXTENSION_ENTITLEMENTS" ] || {
  echo "找不到扩展的 entitlements（Extension.entitlements）。" >&2
  echo "WP-06 落地后应在 ZyDriveFileProvider/ 下；或用 EXTENSION_ENTITLEMENTS=<路径> 指定。" >&2
  exit 1
}
if [ -n "$HELPER_ENTITLEMENTS" ] && [ ! -f "$HELPER_ENTITLEMENTS" ]; then
  echo "HELPER_ENTITLEMENTS 指向的文件不存在：$HELPER_ENTITLEMENTS" >&2
  exit 1
fi

# 签名身份：自签证书名从环境变量读；缺失就停住并指引生成流程，
# 绝不默默退回 ad-hoc（那会打出一个身份不稳定的“正式包”，§8.4）。
if [ "$ADHOC" -eq 1 ]; then
  IDENTITY="-"
  echo "警告：--adhoc 模式，仅本机测试。ad-hoc 无签名身份、每版 code hash 都变，"
  echo "      更新后 TCC 权限/扩展注册/domain 关联可能要重走（架构 §8.4）。"
  echo "      这个包不要发给用户、不要上传 Release。"
else
  IDENTITY="${ZYDRIVE_SIGN_IDENTITY:-}"
  [ -n "$IDENTITY" ] || {
    echo "没给签名身份：环境变量 ZYDRIVE_SIGN_IDENTITY 为空。" >&2
    echo "自签证书生成（只需一次，私钥务必离线备份）：" >&2
    echo "  bash scripts/make-signing-cert.sh" >&2
    echo "然后按它打印的命令 export ZYDRIVE_SIGN_IDENTITY 再重跑本脚本。" >&2
    echo "只想本机试打包流程可用 --adhoc（仅测试，不能分发）。" >&2
    exit 1
  }
  if ! security find-identity -v -p codesigning 2>/dev/null | grep -Fq "\"$IDENTITY\""; then
    echo "钥匙串里找不到可用的代码签名身份：「$IDENTITY」" >&2
    echo "当前钥匙串里的代码签名身份：" >&2
    security find-identity -v -p codesigning 2>/dev/null | sed 's/^/  /' >&2 || true
    echo "还没生成证书就跑：bash scripts/make-signing-cert.sh" >&2
    echo "换了新 Mac 就从离线备份恢复：bash scripts/make-signing-cert.sh restore <备份.p12>" >&2
    echo "证书在但不在上面列表里，多半是信任设置没开：钥匙串访问 → 找到该证书 →" >&2
    echo "信任 → 代码签名选「始终信任」（make-signing-cert.sh 的说明里有细节）。" >&2
    exit 1
  fi
fi

VERSION="$(tr -d '[:space:]' < VERSION)"
[ -n "$VERSION" ] || { echo "VERSION 文件为空，定不了 zip 文件名。" >&2; exit 1; }
ZIP_PATH="build/ZyDrive-$VERSION-macos-arm64.zip"

echo "版本：$VERSION"
echo "签名身份：$([ "$ADHOC" -eq 1 ] && echo 'ad-hoc（仅本机测试）' || echo "$IDENTITY")"
echo "Xcode 工程：$XCODE_PROJECT（scheme：$FP_SCHEME${HELPER_SCHEME:+ + $HELPER_SCHEME}）"
echo "entitlements：app=$APP_ENTITLEMENTS extension=$EXTENSION_ENTITLEMENTS helper=${HELPER_ENTITLEMENTS:-（无）}"
echo "产物：$APP_DIR → $ZIP_PATH"

# ---- 1. 桌面本体 ----
if [ "$SKIP_MYGO" -eq 0 ]; then
  step="1/6 mygo build 桌面本体（darwin/arm64，-skip-dmg）"
  # 与 Makefile 的 app 目标同一条命令；mygo 会先跑 mygo.json 里的
  # buildCommand（前端 npm run build），所以这一步慢是正常的。
  mygo build -platform darwin/arm64 -skip-dmg
else
  step="1/6 跳过 mygo build（--skip-mygo），检查已有 .app"
  echo "跳过 mygo build，复用已有 $APP_DIR"
fi
[ -d "$APP_DIR" ] || { echo "mygo 没产出 $APP_DIR（或 --skip-mygo 时它不存在）。先去掉 --skip-mygo 跑一遍，或查 mygo 输出。" >&2; exit 1; }

# ---- 2. 扩展 + 小助手（先不签，注入后再统一内层先签） ----
if [ "$SKIP_XCODEBUILD" -eq 0 ]; then
  step="2/6 xcodebuild 编扩展（$FP_SCHEME，Release，未签名）"
  # CODE_SIGNING_ALLOWED=NO：构建期不签，签名统一在第 4 步做——
  # 这样签名身份/entitlements 只在一个地方决定，M0 试回退阶梯
  # （架构 §8.3）换 entitlements 变体不用改 Xcode 工程设置。
  xcodebuild -project "$XCODE_PROJECT" -scheme "$FP_SCHEME" \
    -configuration Release -derivedDataPath "$DERIVED_DATA" \
    ARCHS=arm64 ONLY_ACTIVE_ARCH=NO \
    CODE_SIGNING_ALLOWED=NO CODE_SIGNING_REQUIRED=NO \
    build
  if [ -n "$HELPER_SCHEME" ]; then
    step="2/6 xcodebuild 编小助手（$HELPER_SCHEME，Release，未签名）"
    xcodebuild -project "$XCODE_PROJECT" -scheme "$HELPER_SCHEME" \
      -configuration Release -derivedDataPath "$DERIVED_DATA" \
      ARCHS=arm64 ONLY_ACTIVE_ARCH=NO \
      CODE_SIGNING_ALLOWED=NO CODE_SIGNING_REQUIRED=NO \
      build
  fi
else
  step="2/6 跳过 xcodebuild（--skip-xcodebuild），检查已有产物"
  echo "跳过 xcodebuild，复用 $PRODUCTS_DIR 里的产物"
fi

APPEX_SRC="$PRODUCTS_DIR/$APPEX_NAME"
[ -d "$APPEX_SRC" ] || APPEX_SRC="$(find "$DERIVED_DATA" -name "$APPEX_NAME" -type d 2>/dev/null | sort | head -n 1)"
[ -n "$APPEX_SRC" ] && [ -d "$APPEX_SRC" ] || {
  echo "xcodebuild 产物里找不到 $APPEX_NAME（在 $DERIVED_DATA 下找过）。" >&2
  echo "多半是 FP_SCHEME 与工程里的 scheme 名对不上（当前：$FP_SCHEME），" >&2
  echo "用 xcodebuild -project $XCODE_PROJECT -list 看真实 scheme 名后以 FP_SCHEME= 指定。" >&2
  exit 1
}
HELPER_SRC="$PRODUCTS_DIR/$HELPER_NAME"
[ -f "$HELPER_SRC" ] || HELPER_SRC="$(find "$DERIVED_DATA" -name "$HELPER_NAME" -type f 2>/dev/null | sort | head -n 1)"
[ -n "$HELPER_SRC" ] && [ -f "$HELPER_SRC" ] || {
  echo "xcodebuild 产物里找不到小助手 $HELPER_NAME（在 $DERIVED_DATA 下找过）。" >&2
  echo "多半是 HELPER_SCHEME 与工程里的 scheme 名对不上（当前：${HELPER_SCHEME:-空}），" >&2
  echo "或小助手 target 的产物名不是 $HELPER_NAME。用 xcodebuild -list 核对后以 HELPER_SCHEME= 指定。" >&2
  exit 1
}

# ---- 3. 注入 .app ----
step="3/6 注入扩展与小助手到 $APP_DIR"
# .appex 位置是苹果规范：宿主应用 Contents/PlugIns/（架构 §8.2）。
# 小助手放 Contents/Helpers/，Go 侧按这个相对路径找它调 addDomain 等。
mkdir -p "$APP_DIR/Contents/PlugIns" "$APP_DIR/Contents/Helpers" "$APP_DIR/Contents/Frameworks"
# domain 管理桥 dylib（2026-12-17 编译机实测：add/remove/getDomains
# 必须宿主 App 主进程调用，小助手子进程不行；桌面 dlopen 本 dylib
# 进程内调用，见 ZyDriveFileProvider/Helper/Bridge.swift）。
swiftc -emit-library -o "$APP_DIR/Contents/Frameworks/libzydrivefp.dylib" \
  ZyDriveFileProvider/Helper/Bridge.swift -framework FileProvider \
  -target arm64-apple-macos14.0
# 前端 dist 随包（桌面按 Contents/Resources/frontend/dist 查找，
# 不带则打包版无 UI 回落 dev shell，M0 冒烟发现）。
mkdir -p "$APP_DIR/Contents/Resources/frontend"
rm -rf "$APP_DIR/Contents/Resources/frontend/dist"
ditto frontend/dist "$APP_DIR/Contents/Resources/frontend/dist"
# 菜单栏图标（桌面按 Contents/Resources/tray-icon.png 查找，
# 缺失时回退 app 图标；mygo build 只带 icon.png）。tray 为
# 彩色云朵透明底，不用模板图（v0.73.6 模板在 macOS 26 菜单栏成白矩形）。
if [ -f resources/tray-icon.png ]; then
  ditto resources/tray-icon.png "$APP_DIR/Contents/Resources/tray-icon.png"
fi
rm -rf "$APP_DIR/Contents/PlugIns/$APPEX_NAME"
ditto "$APPEX_SRC" "$APP_DIR/Contents/PlugIns/$APPEX_NAME"
rm -f "$APP_DIR/Contents/Helpers/$HELPER_NAME"
ditto "$HELPER_SRC" "$APP_DIR/Contents/Helpers/$HELPER_NAME"
chmod +x "$APP_DIR/Contents/Helpers/$HELPER_NAME"
# 常驻 helper daemon（2026-12-18）：Go 二进制，LaunchAgent 拉起，
# 桌面退出后挂载后台继续。交叉编译 arm64 注入 Helpers/。
GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build -trimpath \
  -o "$APP_DIR/Contents/Helpers/zydrive-fpdaemon" ./cmd/fphelper
chmod +x "$APP_DIR/Contents/Helpers/zydrive-fpdaemon"
echo "已注入：Contents/PlugIns/$APPEX_NAME、Contents/Helpers/$HELPER_NAME、Contents/Helpers/zydrive-fpdaemon"

# ---- 4. 签名：内层先签，最后签整个 .app ----
step="4/6 签名（内层先签：扩展 → 小助手 → 整个 .app）"
# 顺序不能反：签 .app 会把内层代码的签名封进外层封印里，内层后改
# （含重签）会让外层封印失效。所以扩展、小助手先签，.app 最后签。
#
# 不加 --options runtime（hardened runtime）：架构 §8.7 口径——
# hardened runtime 是公证的前提，本项目不做公证、没有强制要求；
# 开了反而要为 Go 二进制/扩展逐项配 hardened-runtime 专用
# entitlements（allow-jit、disable-library-validation 等），
# 第一版不引入这个变量。M0 若发现某 macOS 版本对自签包有额外
# 要求，再按实测回填本节。
# --timestamp=none：自签证书没有苹果时间戳服务背书，签名有效性
# 跟证书有效期走（证书设 10 年，见 make-signing-cert.sh）；显式关掉
# 也让打包不依赖网络、结果可复现。
codesign --force --sign "$IDENTITY" --timestamp=none \
  --entitlements "$EXTENSION_ENTITLEMENTS" \
  "$APP_DIR/Contents/PlugIns/$APPEX_NAME"
if [ -n "$HELPER_ENTITLEMENTS" ]; then
  codesign --force --sign "$IDENTITY" --timestamp=none \
    --entitlements "$HELPER_ENTITLEMENTS" \
    "$APP_DIR/Contents/Helpers/$HELPER_NAME"
else
  codesign --force --sign "$IDENTITY" --timestamp=none \
    "$APP_DIR/Contents/Helpers/$HELPER_NAME"
fi
codesign --force --sign "$IDENTITY" --timestamp=none \
  "$APP_DIR/Contents/Helpers/zydrive-fpdaemon"
codesign --force --sign "$IDENTITY" --timestamp=none \
  "$APP_DIR/Contents/Frameworks/libzydrivefp.dylib"
codesign --force --sign "$IDENTITY" --timestamp=none \
  --entitlements "$APP_ENTITLEMENTS" \
  "$APP_DIR"

# ---- 5. 自检 ----
step="5/6 codesign --verify --deep --strict 自检"
codesign --verify --deep --strict --verbose=2 "$APP_DIR"
echo "签名自检通过。签名信息（存档备查，换证/排障时对照）："
codesign -dvv "$APP_DIR" 2>&1 | grep -E '^(Identifier|Authority|TeamIdentifier|Signature)=' | sed 's/^/  app: /' || true
codesign -dvv "$APP_DIR/Contents/PlugIns/$APPEX_NAME" 2>&1 | grep -E '^(Identifier|Authority|TeamIdentifier|Signature)=' | sed 's/^/  appex: /' || true

# ---- 6. 打 zip ----
step="6/6 ditto 打 zip 到 $ZIP_PATH"
rm -f "$ZIP_PATH" "$ZIP_PATH.sha256"
# ditto -c -k --keepParent：保住 .app 的资源叉/签名结构，
# zip 里顶层就是 ZyDrive.app，解压即拖进 /Applications。
ditto -c -k --keepParent "$APP_DIR" "$ZIP_PATH"
(cd build && shasum -a 256 "$(basename "$ZIP_PATH")" > "$(basename "$ZIP_PATH").sha256")
echo "完成："
echo "  $APP_DIR"
echo "  $ZIP_PATH"
echo "  $ZIP_PATH.sha256（$(awk '{print $1}' "$ZIP_PATH.sha256")）"
if [ "$ADHOC" -eq 1 ]; then
  echo "提醒：这是 ad-hoc 测试包，不要上传 Release、不要发给用户。"
else
  echo "发布时把 zip 与 .sha256 一起传 GitHub Release；安装引导见 docs/macos-install.md。"
  echo "干净 Mac 验证（架构 §8.3 清单）没过之前，这个包只能算 M0 测试包。"
fi
