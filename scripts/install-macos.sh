#!/usr/bin/env bash
# install-macos.sh — ZyDrive macOS 用户侧安装（脚本安装主路径）
#
# 做什么：从 GitHub Release 下载 zip → （可选）校验 SHA-256 → 解压 →
# 装到 /Applications → 只对 ZyDrive.app 去掉下载隔离属性 → 打印
# File Provider 开关三步。为什么要去隔离属性、为什么系统会提示
# 「无法验证开发者」，见 docs/macos-install.md（人话版）。
#
# 用法：
#   bash install-macos.sh --url <Release 上的 zip 地址> [--sha256 <校验和>]
#   bash install-macos.sh --file <本地已下载的 zip> [--sha256 <校验和>]
#   bash install-macos.sh --url <地址> --force     # 已装旧版时直接覆盖
#   bash install-macos.sh --url <地址> --open      # 装完直接打开 ZyDrive
#
# 下载地址也可以用环境变量给：ZYDRIVE_DOWNLOAD_URL=<地址> bash install-macos.sh
# 校验和在 Release 页与 zip 同名的 .sha256 文件里，强烈建议带上：
# 它保证你装的就是发布者打的那个包，没被掉包、没下坏。
#
# 发布者注意：下面的 DEFAULT_DOWNLOAD_URL 是占位符，正式发布时替换为
# GitHub Release 的真实 zip 地址（并同步 docs/macos-install.md 里的
# 占位符）。占位符未替换时脚本会停住报错，不会去下载一个假地址。
#
# 安全口径（架构 §8.7）：去隔离属性只对 /Applications/ZyDrive.app
# 本身执行（xattr -dr com.apple.quarantine 只作用于这一个应用），
# 不关 Gatekeeper、不改系统安全设置、不碰其他应用。应用自己不会
# 静默去隔离——这一步由用户运行本脚本时明确执行。
#
# 前提：Apple Silicon Mac（arm64 包）；macOS 14+ 才能用 Finder 挂载
# （File Provider），低版本只能用桌面本体，脚本会提醒但不拦。
# 扩展只在应用位于 /Applications 时才会被系统发现（架构 §8.5，
# M0 干净 Mac 验证中），所以本脚本固定装到 /Applications。
set -euo pipefail

# TODO(发布时替换)：GitHub Release 的 zip 真实地址。不要编造地址，
# 占位符保持原样时脚本报错停住、指引用户用 --url 指定。
DEFAULT_DOWNLOAD_URL="__REPLACE_WITH_GITHUB_RELEASE_ZIP_URL__"

DOWNLOAD_URL="${ZYDRIVE_DOWNLOAD_URL:-}"
LOCAL_FILE=""
EXPECTED_SHA256=""
FORCE=0
OPEN_AFTER=0
DEST_DIR="/Applications"
while [ $# -gt 0 ]; do
  case "$1" in
    --url) [ $# -ge 2 ] || { echo "--url 后面要跟下载地址。" >&2; exit 1; }; DOWNLOAD_URL="$2"; shift 2 ;;
    --file) [ $# -ge 2 ] || { echo "--file 后面要跟本地 zip 路径。" >&2; exit 1; }; LOCAL_FILE="$2"; shift 2 ;;
    --sha256) [ $# -ge 2 ] || { echo "--sha256 后面要跟校验和（64 位十六进制）。" >&2; exit 1; }; EXPECTED_SHA256="$2"; shift 2 ;;
    --force) FORCE=1; shift ;;
    --open) OPEN_AFTER=1; shift ;;
    -h|--help)
      sed -n '2,/^set -euo pipefail/p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//; /^set -euo pipefail/d'
      exit 0
      ;;
    https://*|http://*)
      # 直接给地址也认，少打一个 --url。
      DOWNLOAD_URL="$1"; shift
      ;;
    *)
      echo "不认识的参数：$1（用法见 -h）" >&2
      exit 1
      ;;
  esac
done

step=""
trap 'code=$?; echo "安装失败：第 [$step] 步出错（退出码 ${code}）。已装好的旧版不会被动过（覆盖发生在最后一步）。" >&2; exit $code' ERR

step="前置检查：macOS、芯片、系统版本、工具"
[ "$(uname -s)" = "Darwin" ] || { echo "本脚本只能在 Mac 上跑。" >&2; exit 1; }
[ "$(uname -m)" = "arm64" ] || {
  echo "这台 Mac 是 $(uname -m)（Intel），ZyDrive 第一版 macOS 包只支持 Apple Silicon（arm64），装不了。" >&2
  exit 1
}
for c in curl ditto xattr shasum plutil; do
  command -v "$c" >/dev/null || { echo "缺工具：${c}（macOS 自带，缺了说明系统环境异常）。" >&2; exit 1; }
done
MACOS_VERSION="$(sw_vers -productVersion 2>/dev/null || echo 0)"
MACOS_MAJOR="${MACOS_VERSION%%.*}"
if [ "${MACOS_MAJOR:-0}" -lt 14 ] 2>/dev/null; then
  echo "提醒：你的 macOS 是 ${MACOS_VERSION}，Finder 挂载（File Provider）需要 macOS 14+。"
  echo "      桌面本体照常能用，只是没有 Finder 边栏里的网盘入口。继续安装。"
fi
[ -w "$DEST_DIR" ] || { echo "$DEST_DIR 不可写。需要管理员权限的话：sudo bash install-macos.sh …（参数照旧）。" >&2; exit 1; }

# ---- 拿到 zip ----
TMPDIR_WORK="$(mktemp -d)"
trap 'rm -rf "$TMPDIR_WORK"' EXIT
ZIP_PATH="$TMPDIR_WORK/ZyDrive.zip"

if [ -n "$LOCAL_FILE" ]; then
  step="使用本地 zip：$LOCAL_FILE"
  [ -f "$LOCAL_FILE" ] || { echo "找不到本地 zip：$LOCAL_FILE" >&2; exit 1; }
  ditto "$LOCAL_FILE" "$ZIP_PATH"
else
  step="下载 zip"
  [ -n "$DOWNLOAD_URL" ] || DOWNLOAD_URL="$DEFAULT_DOWNLOAD_URL"
  if [ "$DOWNLOAD_URL" = "__REPLACE_WITH_GITHUB_RELEASE_ZIP_URL__" ]; then
    echo "还没有正式下载地址：脚本里的默认地址是发布占位符，尚未替换。" >&2
    echo "请到 ZyDrive 的 GitHub Release 页复制 zip 地址后这样跑：" >&2
    echo "  bash install-macos.sh --url <Release 上的 zip 地址> --sha256 <Release 页的校验和>" >&2
    echo "或先在浏览器下载 zip，再跑：bash install-macos.sh --file <下载的 zip 路径>" >&2
    exit 1
  fi
  case "$DOWNLOAD_URL" in
    https://*) ;;
    *) echo "下载地址必须是 https:// 开头：$DOWNLOAD_URL" >&2; exit 1 ;;
  esac
  echo "下载：$DOWNLOAD_URL"
  curl -fL --retry 3 --progress-bar -o "$ZIP_PATH" "$DOWNLOAD_URL"
fi

# ---- 校验（给了校验和才验；没给就打印实际值供对照） ----
step="校验 SHA-256"
ACTUAL_SHA256="$(shasum -a 256 "$ZIP_PATH" | awk '{print $1}')"
if [ -n "$EXPECTED_SHA256" ]; then
  EXPECTED_SHA256="$(printf '%s' "$EXPECTED_SHA256" | tr '[:upper:]' '[:lower:]' | tr -d '[:space:]')"
  if [ "$ACTUAL_SHA256" != "$EXPECTED_SHA256" ]; then
    echo "校验和对不上，停住不装：" >&2
    echo "  期望：$EXPECTED_SHA256" >&2
    echo "  实际：$ACTUAL_SHA256" >&2
    echo "可能下载损坏、或下的不是 Release 页那个包。重新下载后再试；" >&2
    echo "反复对不上就不要装，去 Release 页核对地址与校验和是不是同一版。" >&2
    exit 1
  fi
  echo "SHA-256 校验通过。"
else
  echo "没给 --sha256，跳过校验。这个包的 SHA-256 是："
  echo "  $ACTUAL_SHA256"
  echo "建议和 Release 页 .sha256 文件里的值对一眼再继续（下次带上 --sha256 自动验）。"
fi

# ---- 解压、定位 .app ----
step="解压并定位 ZyDrive.app"
mkdir -p "$TMPDIR_WORK/unpacked"
# ditto 解压保住 .app 结构与签名；不用 unzip（会丢资源叉/扩展属性）。
ditto -x -k "$ZIP_PATH" "$TMPDIR_WORK/unpacked"
APP_SRC=""
if [ -d "$TMPDIR_WORK/unpacked/ZyDrive.app" ]; then
  APP_SRC="$TMPDIR_WORK/unpacked/ZyDrive.app"
else
  APP_SRC="$(find "$TMPDIR_WORK/unpacked" -maxdepth 2 -name "ZyDrive.app" -type d | head -n 1)"
fi
[ -n "$APP_SRC" ] && [ -d "$APP_SRC" ] || {
  echo "zip 里找不到 ZyDrive.app，这个包不对（可能下错了文件）。停住不装。" >&2
  exit 1
}
# 签名自检：自签包验不过说明包在传输/解压中损坏或被改过，不装。
# 验不过只警告还是停住？停住——装一个签名坏的包只会让 Gatekeeper
# 报「已损坏」，用户更糊涂。确知包没问题时可用 --file 重跑仍会验，
# 这是故意的：没有绕过开关。
step="校验应用签名完整性"
if ! codesign --verify --deep --strict "$APP_SRC" 2>/dev/null; then
  echo "ZyDrive.app 的签名校验没过，包可能损坏或被改动，停住不装。" >&2
  echo "重新从 Release 页下载；仍失败请把这条报错发给发布者。" >&2
  exit 1
fi
echo "签名完整性校验通过。"

# 包结构校验（Swift 壳阶段 3）：新包主程序是 Swift 壳、核心在
# Helpers/zydrive-core；旧 mygo 包无 core。两种都认，缺件停住——
# 装一个缺扩展/helper 的包只会让 Finder 挂载静默失效。
step="校验包结构与版本"
APP_VERSION="$(plutil -extract CFBundleShortVersionString raw "$APP_SRC/Contents/Info.plist" 2>/dev/null || echo 未知)"
MAIN_EXEC="$(plutil -extract CFBundleExecutable raw "$APP_SRC/Contents/Info.plist" 2>/dev/null || echo ZyDrive)"
[ -x "$APP_SRC/Contents/MacOS/$MAIN_EXEC" ] || { echo "包里缺主程序 Contents/MacOS/${MAIN_EXEC}，包不完整，停住不装。" >&2; exit 1; }
[ -d "$APP_SRC/Contents/PlugIns/ZyDriveFileProvider.appex" ] || { echo "包里缺 File Provider 扩展（Contents/PlugIns/ZyDriveFileProvider.appex），Finder 挂载会用不了，停住不装。" >&2; exit 1; }
[ -x "$APP_SRC/Contents/Helpers/zydrive-fpdaemon" ] || { echo "包里缺常驻挂载后台（Contents/Helpers/zydrive-fpdaemon），包不完整，停住不装。" >&2; exit 1; }
APPEX_VERSION="$(plutil -extract CFBundleShortVersionString raw "$APP_SRC/Contents/PlugIns/ZyDriveFileProvider.appex/Contents/Info.plist" 2>/dev/null || echo 未知)"
if [ -x "$APP_SRC/Contents/Helpers/zydrive-core" ]; then
  echo "包结构：Swift 壳 + Go 核心，版本 ${APP_VERSION}（扩展 ${APPEX_VERSION}）。"
else
  echo "包结构：旧版桌面本体，版本 ${APP_VERSION}（扩展 ${APPEX_VERSION}）。"
fi
if [ "$APPEX_VERSION" != "$APP_VERSION" ]; then
  echo "提醒：扩展版本与应用版本不一致（$APPEX_VERSION vs ${APP_VERSION}），更新后若 Finder 边栏网盘不见了，"
  echo "      在 ZyDrive 设置里关开一次该网盘的 Finder 挂载即可。"
fi

# ---- 装到 /Applications ----
step="安装到 $DEST_DIR/ZyDrive.app"
DEST_APP="$DEST_DIR/ZyDrive.app"
if [ -d "$DEST_APP" ]; then
  if pgrep -f "$DEST_APP/Contents/MacOS/" >/dev/null 2>&1; then
    echo "ZyDrive 正在运行，先退出它（菜单栏/程序坞右键退出，或 Cmd+Q）再重跑本脚本。" >&2
    echo "运行中覆盖应用可能让正在跑的同步/挂载出问题，所以这里停住。" >&2
    exit 1
  fi
  if [ "$FORCE" -eq 0 ]; then
    if [ -t 0 ]; then
      read -r -p "$DEST_APP 已存在（更新会覆盖旧版，数据与设置不受影响）。继续？[y/N] " answer
      case "$answer" in
        y|Y|yes|YES) ;;
        *) echo "已取消，旧版原样保留。"; exit 0 ;;
      esac
    else
      echo "$DEST_APP 已存在。确认覆盖就加 --force 重跑。" >&2
      exit 1
    fi
  fi
  rm -rf "$DEST_APP"
fi
ditto "$APP_SRC" "$DEST_APP"
echo "已安装：$DEST_APP"

# ---- 去隔离属性（只对 ZyDrive 本身） ----
step="去掉 ZyDrive 的下载隔离属性"
# 从网上下载的文件带 com.apple.quarantine 标记，macOS 首次打开会
# 拦并提示「无法验证开发者」（ZyDrive 是自签分发、无苹果公证，
# 见 docs/macos-install.md）。下面这条只去掉 ZyDrive.app 这一个
# 应用的隔离标记，不关 Gatekeeper、不改系统设置、不碰其他应用。
xattr -dr com.apple.quarantine "$DEST_APP" 2>/dev/null || true
echo "隔离属性已去掉（只对 ZyDrive.app 本身，系统安全设置未改动）。"

echo
echo "安装完成。还差一步才能在 Finder 边栏看到网盘（File Provider 开关，"
echo "和上面的放行是两件事，只需做一次）："
echo "  1. 确认 ZyDrive 在「应用程序」里（本脚本已装好，就是这一步）；"
echo "  2. 打开「系统设置 → 通用 → 登录项与扩展」，找到 File Provider"
echo "     一栏，把 ZyDrive 的开关打开；"
echo "  3. 打开 ZyDrive，在设置里开启某个网盘的 Finder 挂载，"
echo "     再点「在 Finder 中显示」验证边栏「位置」里出现了该网盘。"
echo
echo "更新新版时重跑本脚本即可（带新版 --url/--sha256）；更新包同样带"
echo "隔离属性，本脚本会一并处理。手动下载覆盖则可能被系统再次拦截，"
echo "按 docs/macos-install.md 的放行步骤再走一次即可，不是更新坏了。"

if [ "$OPEN_AFTER" -eq 1 ]; then
  step="打开 ZyDrive"
  open "$DEST_APP"
fi
