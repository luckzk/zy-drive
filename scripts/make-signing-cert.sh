#!/usr/bin/env bash
# make-signing-cert.sh — ZyDrive 自签代码签名证书：生成 / 恢复 / 查看
#
# 背景（docs/file-provider-architecture.md §8.2/§8.4，用户 2026-12-17 定）：
#   不开 Apple Developer Program，无 Developer ID、无公证。macOS 包用
#   自签代码签名证书签名，身份稳定——更新后 TCC 权限（完全磁盘访问等）、
#   File Provider 扩展注册与 domain 关联不丢，用户 Gatekeeper 放行一次后
#   后续版本体验接近正常应用。这张证书就是 ZyDrive 在 macOS 上的“身份”，
#   待遇与 master.key 同级：私钥导出备份、离线保管、不进仓库、不进日志。
#
# 用法：
#   bash scripts/make-signing-cert.sh [create] [--name "身份名"] [--backup <路径.p12>]
#       生成新证书并导入登录钥匙串，同时导出一份带密码的 .p12 备份。
#       身份名默认 "ZyDrive Self-Signed Code Signing"，有效期 10 年。
#       备份默认写到 ~/Desktop/zydrive-signing-cert-backup.p12（不许写进
#       仓库目录，脚本会拦）。生成完把 .p12 挪到离线介质（U 盘/密码管理器
#       附件），不要只留在这台 Mac 上。
#   bash scripts/make-signing-cert.sh restore <备份.p12> [--name "身份名"]
#       换机/重装后从 .p12 备份恢复同一身份（导入登录钥匙串 + 开信任）。
#   bash scripts/make-signing-cert.sh status [--name "身份名"]
#       查看身份是否存在、证书指纹与到期日。
#   bash scripts/make-signing-cert.sh -h
#
# 两条生成路线，本脚本走第二条（可脚本化、可复现）：
#   路线 A（图形界面，钥匙串访问的证书助理）：
#     钥匙串访问 → 菜单「钥匙串访问 → 证书助理 → 创建证书…」→
#     名称填身份名、身份类型「自签名根证书」、证书类型「代码签名」→
#     勾「让我覆盖这些默认值」可改有效期（建议 3650 天）→ 创建。
#     然后右键该证书「导出…」为 .p12 并设密码，离线备份。
#     证书助理建的证书默认对代码签名可信，一般不用再改信任设置。
#   路线 B（本脚本，openssl + security import）：
#     openssl 生成 RSA-3072 密钥 + 自签证书（extendedKeyUsage=codeSigning）
#     → 打包 .p12（密码交互输入，不进命令行、不进 shell 历史）
#     → security import 进登录钥匙串（只授权 /usr/bin/codesign 使用）
#     → security add-trusted-cert 开代码签名信任（可能弹密码框）。
#     私钥明文只存在于临时目录，脚本结束即删除；留下的只有钥匙串里的
#     身份和那份带密码的 .p12 备份。
#
# 私钥备份与保管（架构 §8.4）：
#   - .p12 + 它的密码是唯一能恢复身份的东西，两者分开存：.p12 放离线
#     介质/密码管理器附件，密码只进密码管理器，不要写在 .p12 旁边。
#   - 至少两份、不同地点（例如密码管理器一份 + U 盘一份）。
#   - 绝不进 git 仓库、绝不进打包脚本、绝不发聊天/邮件。
#   - 已有证书补做备份：钥匙串访问里选中证书（带私钥的那条）→
#     右键「导出…」→ .p12 + 设密码。security export 命令行只能整串
#     导出全部身份、选不了单张，所以补备份走图形界面，本脚本不代劳。
#
# 换机恢复：新 Mac 上跑 restore 子命令导入 .p12，输入备份密码；
#   首次 codesign 时系统可能弹「codesign 想使用钥匙串中的密钥」，
#   点「始终允许」。然后 export ZYDRIVE_SIGN_IDENTITY=<身份名> 即可打包。
#
# 证书丢失/到期后果（架构 §8.4，预先写明、不等出事再想）：
#   - 私钥丢了 = 换身份。只能生成新证书重新签名，用户侧等同换了个应用：
#     Gatekeeper 可能重新拦截要再放行、TCC 权限可能要重新授、
#     File Provider 开关/domain 关联可能要重走。功能与 Pro 权益不受影响，
#     但要提前在更新说明里告知用户按首次安装路径再放行一次
#     （docs/macos-install.md 的更新一节已有对应文案）。
#   - 私钥泄露 = 别人能冒充 ZyDrive 签名分发。发现泄露立即换新证书、
#     在官网/Release 说明里公告新证书指纹（status 子命令可看指纹），
#     旧包不要再下。
#   - 到期（10 年后）：到期前用 restore 的反向操作——先按上面补备份，
#     再生成新证书并在过渡版本里公告；签名无时间戳（package-macos.sh
#     用 --timestamp=none），证书过期后旧包签名随之失效，所以别拖到
#     过期当天才换。
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
LOGIN_KEYCHAIN="$HOME/Library/Keychains/login.keychain-db"
DEFAULT_NAME="ZyDrive Self-Signed Code Signing"
VALID_DAYS=3650

CMD="create"
NAME="$DEFAULT_NAME"
BACKUP=""
P12_SRC=""
while [ $# -gt 0 ]; do
  case "$1" in
    create|restore|status) CMD="$1"; shift ;;
    --name) [ $# -ge 2 ] || { echo "--name 后面要跟身份名。" >&2; exit 1; }; NAME="$2"; shift 2 ;;
    --backup) [ $# -ge 2 ] || { echo "--backup 后面要跟 .p12 路径。" >&2; exit 1; }; BACKUP="$2"; shift 2 ;;
    -h|--help)
      sed -n '2,/^set -euo pipefail/p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//; /^set -euo pipefail/d'
      exit 0
      ;;
    -*)
      echo "不认识的选项：$1（用法见 -h）" >&2
      exit 1
      ;;
    *)
      if [ "$CMD" = "restore" ] && [ -z "$P12_SRC" ]; then
        P12_SRC="$1"; shift
      else
        echo "多余的参数：$1（用法见 -h）" >&2
        exit 1
      fi
      ;;
  esac
done

step=""
trap 'code=$?; echo "失败：第 [$step] 步出错（退出码 $code）。" >&2; exit $code' ERR

step="前置检查：macOS、工具、登录钥匙串"
[ "$(uname -s)" = "Darwin" ] || { echo "本脚本只能在 Mac 上跑（security/钥匙串是 macOS 的）。" >&2; exit 1; }
for c in openssl security; do
  command -v "$c" >/dev/null || { echo "缺工具：$c（macOS 自带，缺了说明系统环境异常）。" >&2; exit 1; }
done
[ -f "$LOGIN_KEYCHAIN" ] || { echo "找不到登录钥匙串：$LOGIN_KEYCHAIN。先在钥匙串访问里确认登录钥匙串存在。" >&2; exit 1; }

identity_exists() {
  security find-identity -p codesigning 2>/dev/null | grep -Fq "\"$NAME\""
}
identity_valid() {
  security find-identity -v -p codesigning 2>/dev/null | grep -Fq "\"$NAME\""
}

print_status() {
  if identity_valid; then
    echo "身份「$NAME」：存在且可用于代码签名。"
  elif identity_exists; then
    echo "身份「$NAME」：在钥匙串里，但还不能用于代码签名（多半是信任没开）。"
    echo "  开法：钥匙串访问 → 找到「$NAME」证书 → 双击 → 信任 → 代码签名选「始终信任」。"
  else
    echo "身份「$NAME」：钥匙串里没有。"
    return 1
  fi
  # 证书指纹与到期日：公告/对照用，不含私钥。
  local cert_pem
  cert_pem="$(security find-certificate -c "$NAME" -p "$LOGIN_KEYCHAIN" 2>/dev/null || true)"
  if [ -n "$cert_pem" ]; then
    printf '%s\n' "$cert_pem" | openssl x509 -noout -fingerprint -sha256 -enddate 2>/dev/null | sed 's/^/  /' || true
  fi
}

# 开代码签名信任。失败不致命：身份已导入，手动开信任即可（print_status
# 会给出开法），所以这里只警告不退出。
trust_cert() {
  # $1 = 证书 PEM 文件
  step="给证书开代码签名信任（可能弹密码框）"
  if security add-trusted-cert -r trustRoot -p codeSign -k "$LOGIN_KEYCHAIN" "$1"; then
    echo "代码签名信任已开。"
  else
    echo "警告：自动开信任没成功（可能取消了密码框）。手动开：" >&2
    echo "  钥匙串访问 → 找到「$NAME」证书 → 双击 → 信任 → 代码签名选「始终信任」。" >&2
  fi
}

read_p12_password() {
  # $1 = 提示语；$2 = confirm 时要求输两遍。密码只进变量、不回显、
  # 不进命令行参数以外的任何地方（security/openssl 的 -P/-passout
  # 是本机进程参数，属可接受范围；不用环境变量，避免留在 shell 环境里）。
  local prompt="$1" confirm="${2:-}" pw1 pw2
  [ -t 0 ] || { echo "需要交互输入 .p12 密码，请在终端里直接跑本脚本（不要管道/重定向）。" >&2; exit 1; }
  IFS= read -r -s -p "$prompt" pw1; echo >&2
  [ -n "$pw1" ] || { echo "密码不能为空。.p12 没密码等于私钥明文备份，不做。" >&2; exit 1; }
  if [ "$confirm" = "confirm" ]; then
    IFS= read -r -s -p "再输一遍确认：" pw2; echo >&2
    [ "$pw1" = "$pw2" ] || { echo "两次密码不一致，停住重来。" >&2; exit 1; }
  fi
  printf '%s' "$pw1"
}

case "$CMD" in
  status)
    step="查看身份状态"
    print_status || exit 1
    echo "打包前 export：export ZYDRIVE_SIGN_IDENTITY=\"$NAME\""
    ;;

  restore)
    step="恢复：检查备份文件"
    [ -n "$P12_SRC" ] || { echo "用法：bash scripts/make-signing-cert.sh restore <备份.p12>" >&2; exit 1; }
    [ -f "$P12_SRC" ] || { echo "找不到备份文件：$P12_SRC" >&2; exit 1; }
    if identity_exists; then
      echo "钥匙串里已经有身份「$NAME」，不重复导入（同名两张证书会让 codesign 选错）。"
      print_status || true
      echo "确要换成备份里的那张，先在钥匙串访问里删掉现有证书+私钥再跑 restore。"
      exit 1
    fi
    PW="$(read_p12_password "输入 .p12 备份密码：")"
    step="恢复：导入身份到登录钥匙串"
    # -T /usr/bin/codesign：只授权 codesign 用这把私钥，不给所有应用。
    security import "$P12_SRC" -k "$LOGIN_KEYCHAIN" -P "$PW" -T /usr/bin/codesign
    unset PW
    step="恢复：导出证书部分开信任"
    TMPDIR_WORK="$(mktemp -d)"
    trap 'rm -rf "$TMPDIR_WORK"' EXIT
    security find-certificate -c "$NAME" -p "$LOGIN_KEYCHAIN" > "$TMPDIR_WORK/cert.pem"
    trust_cert "$TMPDIR_WORK/cert.pem"
    print_status || true
    echo "恢复完成。打包前 export：export ZYDRIVE_SIGN_IDENTITY=\"$NAME\""
    echo "首次打包时系统可能弹「codesign 想使用钥匙串中的密钥」，点「始终允许」。"
    ;;

  create)
    step="生成：检查同名身份与备份路径"
    if identity_exists; then
      echo "钥匙串里已经有身份「$NAME」，不重复生成（同名两张证书会让 codesign 选错，"
      echo "而且换证书等于换身份，见本脚本 -h 的丢失/换证后果）。"
      print_status || true
      echo "只是想补备份：钥匙串访问里选中该证书 → 右键「导出…」为 .p12。"
      echo "确要生成新身份（换证）：用 --name 换个名字，并按 -h 里的换证口径公告。"
      exit 1
    fi
    BACKUP="${BACKUP:-$HOME/Desktop/zydrive-signing-cert-backup.p12}"
    case "$BACKUP" in
      /*) ;;
      *) BACKUP="$(pwd)/$BACKUP" ;;
    esac
    case "$BACKUP" in
      "$REPO_ROOT"/*)
        echo "备份路径在仓库目录里（$BACKUP），私钥备份绝不进仓库。换个仓库外路径。" >&2
        exit 1
        ;;
    esac
    [ ! -e "$BACKUP" ] || { echo "备份文件已存在：$BACKUP。不覆盖旧备份，换个路径或先挪走旧的。" >&2; exit 1; }
    mkdir -p "$(dirname "$BACKUP")"

    PW="$(read_p12_password "给 .p12 备份设密码（恢复时要用，存进密码管理器）：" confirm)"

    TMPDIR_WORK="$(mktemp -d)"
    # 私钥明文只活在这个临时目录里，退出即删（rm -P 覆写后再删）。
    trap 'rm -P "$TMPDIR_WORK/key.pem" 2>/dev/null; rm -rf "$TMPDIR_WORK"' EXIT

    step="生成：openssl 生成密钥与自签证书（RSA-3072，有效期 $VALID_DAYS 天）"
    # 用配置文件写扩展，不用 -addext（macOS 自带 LibreSSL 的旧版本
    # 不支持 -addext）。extendedKeyUsage=codeSigning 是 codesign 认
    # 这张证书的前提；basicConstraints CA:false 表示它不是 CA 证书。
    cat > "$TMPDIR_WORK/openssl.cnf" <<EOF
[req]
distinguished_name = dn
x509_extensions = ext
prompt = no
[dn]
CN = $NAME
[ext]
basicConstraints = critical,CA:false
keyUsage = critical,digitalSignature
extendedKeyUsage = critical,codeSigning
subjectKeyIdentifier = hash
EOF
    openssl req -x509 -newkey rsa:3072 -nodes \
      -keyout "$TMPDIR_WORK/key.pem" -out "$TMPDIR_WORK/cert.pem" \
      -days "$VALID_DAYS" -config "$TMPDIR_WORK/openssl.cnf" 2>/dev/null
    chmod 600 "$TMPDIR_WORK/key.pem"

    step="生成：打包 .p12 备份到 $BACKUP"
    # PBE/MAC 算法写死成钥匙串认的老组合：Homebrew OpenSSL 3 默认的
    # AES-256 p12，macOS security import 读不了（MAC 校验失败）。
    # 代价是 PBE 强度一般，所以备份密码要够长、且与 .p12 分开存。
    openssl pkcs12 -export \
      -inkey "$TMPDIR_WORK/key.pem" -in "$TMPDIR_WORK/cert.pem" \
      -certpbe PBE-SHA1-3DES -keypbe PBE-SHA1-3DES -macalg sha1 \
      -name "$NAME" -out "$BACKUP" -passout "pass:$PW"
    chmod 600 "$BACKUP"

    step="生成：导入身份到登录钥匙串"
    security import "$BACKUP" -k "$LOGIN_KEYCHAIN" -P "$PW" -T /usr/bin/codesign
    unset PW

    trust_cert "$TMPDIR_WORK/cert.pem"

    print_status || true
    echo
    echo "生成完成。接下来三件事，缺一不可："
    echo "  1. 把备份挪到离线保管：$BACKUP"
    echo "     （U 盘/密码管理器附件，至少两份不同地点；不要只留在这台 Mac 上，"
    echo "     更不要进 git 仓库。密码与 .p12 分开存。）"
    echo "  2. 打包前 export 身份名：export ZYDRIVE_SIGN_IDENTITY=\"$NAME\""
    echo "  3. 跑一次打包验证：bash scripts/package-macos.sh"
    echo "     首次签名系统可能弹「codesign 想使用钥匙串中的密钥」，点「始终允许」。"
    echo "私钥丢了等于换身份、用户侧要重新放行（后果与换证流程见本脚本 -h）。"
    ;;
esac
