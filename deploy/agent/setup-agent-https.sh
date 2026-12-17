#!/usr/bin/env bash
# setup-agent-https.sh — ZyDrive Agent 一键部署：域名 + HTTPS（Caddy），v0.34.0
#
# 用法（在服务器上跑，见 DEPLOY-PLAN-v4-domain-https.md §2）：
#   脚本从 GitHub 下（本仓库 deploy/agent/），二进制从部署目录 scp（快照推送不带二进制文件）：
#   ssh root@<服务器> "cd /root && curl -fsSLO https://raw.githubusercontent.com/luckzk/zy-drive/main/deploy/agent/setup-agent-https.sh && curl -fsSLO https://raw.githubusercontent.com/luckzk/zy-drive/main/deploy/agent/install-zy-drive-agent.sh && curl -fsSLO https://raw.githubusercontent.com/luckzk/zy-drive/main/deploy/agent/zy-drive-agent.service"
#   scp zy-drive-agent root@<服务器>:/root/
#   ssh root@<服务器> "bash /root/setup-agent-https.sh [域名]"
# 域名是唯一要填的东西；不给就交互问。填域名，不要带 https://，不要带端口。
# 例如：bash /root/setup-agent-https.sh agent.myahs.org
#
# 脚本按顺序做：前置检查（全过才动手）→ 装 Agent（已装就跳过，绝不重生成
# 令牌/归档密钥）→ 装 Caddy → 写 Caddyfile（只走 443，80 一点不碰）→
# 启动 Agent 与 Caddy → https 验证（health + 无令牌 401）→ 打印配对地址。
# 失败时停住并打印失败步骤与回滚指引，不自动回滚（令牌只打印一次，
# 自动删 env 会丢唯一副本；自动回滚会删掉排障证据）。
# 重跑是安全的：每一步都幂等；换域名重跑只改 Caddyfile 里的域名。
#
# 不碰 zy-project-board（容器、目录 /opt/zy-project-board、端口 80/8001、
# 配置）；不装 Docker、不装 Go、不在服务器上构建；不改系统时区；
# 不碰防火墙；不把 8080 裸露公网、不改 Agent 监听地址（127.0.0.1:8080
# 原样）；不把令牌写进除 /etc/zy-drive-agent.env（0600）外的任何文件。
# 证书：Let's Encrypt，经 TLS-ALPN-01（443）签发与续期，80 全程不用；
# 不配 ACME 邮箱（Caddy 自动续期，Let's Encrypt 不发到期提醒）。
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
INSTALLER="$SCRIPT_DIR/install-zy-drive-agent.sh"
BIN_SRC="$SCRIPT_DIR/zy-drive-agent"
UNIT_SRC="$SCRIPT_DIR/zy-drive-agent.service"
ENV_FILE="/etc/zy-drive-agent.env"
CADDYFILE="/etc/caddy/Caddyfile"
MARKER="# managed by setup-agent-https.sh (ZyDrive Agent)"
EXPECTED_AGENT_VERSION="0.34.0"

# ---- 域名：唯一要填的东西 ----
DOMAIN="${1:-}"
if [ -z "$DOMAIN" ]; then
  if [ -t 0 ]; then
    read -r -p "域名（例如 agent.myahs.org，只填域名，不要带 https://，不要带端口）: " DOMAIN || {
      echo "没有给域名，停住：用法 bash setup-agent-https.sh <域名>，或交互运行时输入域名。" >&2
      exit 1
    }
  else
    echo "没有给域名，停住：用法 bash setup-agent-https.sh <域名>。" >&2
    exit 1
  fi
fi
DOMAIN="$(printf '%s' "$DOMAIN" | tr '[:upper:]' '[:lower:]' | tr -d '[:space:]')"
if ! [[ "$DOMAIN" =~ ^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$ ]]; then
  echo "域名格式不对：$DOMAIN。只要一个域名，例如 agent.myahs.org，不要带 https://、不要带端口、不要带路径。" >&2
  exit 1
fi
if [[ "$DOMAIN" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "不要填 IP：$DOMAIN。TLS 证书要域名，纯 IP 拿不到公开证书，请填域名。" >&2
  exit 1
fi

step=""
trap 'code=$?; echo "部署失败：第 [$step] 步出错（退出码 $code）。已完成的步骤不会自动回滚。" >&2
echo "出路二选一：修好原因后重跑本脚本（每一步都幂等，令牌和归档密钥不会轮换）；或跑一键回滚（见 DEPLOY-PLAN-v4 §6）。" >&2
exit $code' ERR

echo "域名：$DOMAIN"
echo "目标：https://$DOMAIN → 本机 127.0.0.1:8080（ZyDrive Agent），只走 443，80 不动。"

step="前置检查：root、Debian 12、systemd、x86_64"
[ "$(id -u)" = "0" ] || { echo "必须用 root 跑：ssh root@<服务器> 再执行。" >&2; exit 1; }
[ -f /etc/os-release ] || { echo "读不到 /etc/os-release，不知道是什么系统。" >&2; exit 1; }
# shellcheck disable=SC1091
. /etc/os-release
[ "${ID:-}" = "debian" ] && [ "${VERSION_ID:-}" = "12" ] || {
  echo "只要 Debian 12：现在是 ${ID:-未知} ${VERSION_ID:-未知}。" >&2
  exit 1
}
command -v systemctl >/dev/null || { echo "没有 systemctl：这台机器不是 systemd 系统。" >&2; exit 1; }
systemctl --version >/dev/null || { echo "systemctl 不可用。" >&2; exit 1; }
[ "$(uname -m)" = "x86_64" ] || { echo "架构是 $(uname -m)，只要 x86_64（Agent 二进制是 x86_64 静态链接）。" >&2; exit 1; }

step="前置检查：443 空闲（80 不用查——它是 zy-board 的，故意不动）"
if ss -ltn 2>/dev/null | grep -q ':443 '; then
  echo "443 已被占用，先查清占用进程再跑："
  ss -ltnp 2>/dev/null | grep ':443 ' || true
  echo "停住。" >&2
  exit 1
fi

step="前置检查：域名已经解析到这台服务器的公网 IP"
# 本机公网 IP：依次试三个服务，哪个通就用哪个。
public_ip="$(curl -4fsS --max-time 10 https://ifconfig.me 2>/dev/null || curl -4fsS --max-time 10 https://api.ipify.org 2>/dev/null || curl -4fsS --max-time 10 https://icanhazip.com 2>/dev/null || true)"
public_ip="$(printf '%s' "$public_ip" | tr -d '[:space:]')"
if ! [[ "$public_ip" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "拿不到这台服务器的公网 IP（ifconfig.me / api.ipify.org / icanhazip.com 都没通）：先查网络，再重跑。" >&2
  exit 1
fi
echo "本机公网 IP：$public_ip"
# getent ahostsv4 走系统解析（/etc/hosts + DNS），不用额外装 dig。
resolved="$(getent ahostsv4 "$DOMAIN" 2>/dev/null | awk '{print $1}' | sort -u || true)"
if [ -z "$resolved" ]; then
  echo "域名 $DOMAIN 现在解析不到任何 IP：DNS 还没生效，停住。" >&2
  echo "做法：去域名 DNS 里加一条 A 记录：$DOMAIN → $public_ip，等解析生效后再重跑本脚本（查：getent ahostsv4 $DOMAIN）。" >&2
  exit 1
fi
echo "域名解析到：$(printf '%s' "$resolved" | tr '\n' ' ')"
for ip in $resolved; do
  if [ "$ip" != "$public_ip" ]; then
    echo "域名 $DOMAIN 解析到的 $ip 不是这台服务器的公网 IP $public_ip：停住。" >&2
    echo "做法：把 $DOMAIN 的 A 记录改成 $public_ip，等解析生效后再重跑。" >&2
    echo "如果域名走了 Cloudflare 代理（橙色云）：改成 DNS-only（灰色云），代理的 IP 不是这台服务器，TLS-ALPN 验证到不了 Caddy，证书签不下来。" >&2
    exit 1
  fi
done

step="前置检查：依赖齐全（缺的后面用 apt 装）"
for c in curl ss openssl grep awk sort; do
  command -v "$c" >/dev/null || { echo "缺少依赖：$c。" >&2; exit 1; }
done
command -v apt-get >/dev/null || { echo "没有 apt-get：不是 Debian 系的包管理。" >&2; exit 1; }

# ---- Agent：没装才装，装过就跳过，绝不重生成令牌/归档密钥 ----
fresh_token=""
step="Agent：检查是否已装（已装就跳过，不动令牌和归档密钥）"
agent_installed=0
if [ -x /usr/local/bin/zy-drive-agent ] \
  && [ -f /etc/systemd/system/zy-drive-agent.service ] \
  && [ -f "$ENV_FILE" ] \
  && grep -q '^ZY_DRIVE_AGENT_TOKEN=[^[:space:]]\+$' "$ENV_FILE"; then
  agent_installed=1
  echo "Agent 已装（/usr/local/bin/zy-drive-agent + 单元文件 + 可用令牌都在），跳过安装：令牌不重新生成，归档密钥不重新生成。"
else
  echo "Agent 未装全，跑安装脚本 install-zy-drive-agent.sh（它自己管令牌与归档密钥，幂等）。"
  [ -f "$INSTALLER" ] || { echo "找不到 $INSTALLER：先把安装脚本 scp 上来（与本脚本同一目录）。" >&2; exit 1; }
  [ -f "$BIN_SRC" ] || { echo "找不到 $BIN_SRC：先把 Agent 二进制 scp 上来（与本脚本同一目录）。" >&2; exit 1; }
  [ -f "$UNIT_SRC" ] || { echo "找不到 $UNIT_SRC：先把单元文件 scp 上来（与本脚本同一目录）。" >&2; exit 1; }
  # 安装脚本认死 /root/zy-drive-agent 与 /root/zy-drive-agent.service；
  # 本脚本若不在 /root 跑，先把二进制与单元文件拷过去。
  if [ "$SCRIPT_DIR" != "/root" ]; then
    cp -f "$BIN_SRC" /root/zy-drive-agent
    cp -f "$UNIT_SRC" /root/zy-drive-agent.service
  fi
  step="Agent：跑安装脚本 install-zy-drive-agent.sh"
  bash "$INSTALLER"
  fresh_token="$(grep '^ZY_DRIVE_AGENT_TOKEN=' "$ENV_FILE" | cut -d= -f2- || true)"
  [ -n "$fresh_token" ] || { echo "安装脚本跑完了，但 $ENV_FILE 里没有令牌，停住。" >&2; exit 1; }
fi

step="Agent：启动服务（装好 Caddy 之前先让它跑起来，后面 https 验证要用到）"
if systemctl is-active --quiet zy-drive-agent; then
  echo "Agent 服务已在跑。"
else
  systemctl start zy-drive-agent
  systemctl is-active --quiet zy-drive-agent || { echo "Agent 服务启动后还是没在跑：看日志 journalctl -u zy-drive-agent -n 50。" >&2; exit 1; }
fi

# ---- Caddy：装、写配置、验证、生效 ----
step="Caddy：检查是否已装（版本 ≥ 2.6 才够用：要 auto_https disable_redirects 与 disable_http_challenge）"
caddy_ok=0
if command -v caddy >/dev/null 2>&1; then
  ver="$(caddy version 2>/dev/null | awk '{print $1}' | sed 's/^v//')"
  if [ -n "$ver" ] && [ "$(printf '%s\n%s\n' "2.6" "$ver" | sort -V | head -1)" = "2.6" ]; then
    echo "Caddy 已装：$ver，够用，跳过安装。"
    caddy_ok=1
  else
    echo "Caddy 已装但是 $ver，太旧（要 ≥ 2.6），重装。"
  fi
fi

install_caddy_official() {
  # 官方源（caddyserver.com 的安装指引）：当前稳定版。
  apt-get install -y debian-keyring debian-archive-keyring apt-transport-https curl gnupg ca-certificates || return 1
  curl -1sLf 'https://dl.cloudsmith.io/public/caddy/stable/gpg.key' | gpg --dearmor -o /usr/share/keyrings/caddy-stable-archive-keyring.gpg || return 1
  chmod o+r /usr/share/keyrings/caddy-stable-archive-keyring.gpg || return 1
  curl -1sLf 'https://dl.cloudsmith.io/public/caddy/stable/debian.deb.txt' | tee /etc/apt/sources.list.d/caddy-stable.list > /dev/null || return 1
  apt-get update || return 1
  apt-get install -y caddy || return 1
}

step="Caddy：先看现有 Caddyfile（有别家站点就停住，别等装完才发现）"
# 期望内容：全局 auto_https disable_redirects（不建 :80 的跳转服务）；
# 本站 tls issuer acme disable_http_challenge（只用 TLS-ALPN-01，不用
# HTTP-01）；反代到本机 127.0.0.1:8080。
tmp_cf="$(mktemp /tmp/Caddyfile.zy-drive.XXXXXX)"
{
  printf '%s\n' "$MARKER"
  printf '%s\n' "# ZyDrive Agent：$DOMAIN → 127.0.0.1:8080。80 端口是 zy-board 的 nginx 的，这里故意不动；"
  printf '%s\n' "# 证书走 Let's Encrypt TLS-ALPN-01（只用 443），Caddy 自动续期。"
  printf '%s\n' '{'
  printf '\t%s\n' 'auto_https disable_redirects'
  printf '%s\n' '}'
  printf '%s\n' ''
  printf '%s {\n' "$DOMAIN"
  printf '\t%s\n' 'tls {'
  printf '\t\t%s\n' 'issuer acme {'
  printf '\t\t\t%s\n' 'disable_http_challenge'
  printf '\t\t%s\n' '}'
  printf '\t%s\n' '}'
  printf '%s\n' ''
  printf '\t%s\n' 'reverse_proxy 127.0.0.1:8080'
  printf '%s\n' '}'
} > "$tmp_cf"
# 分类：ours（我们管的）/ default（Debian 自带欢迎页）/ missing（没有文件）；
# 其他内容一律停住，不覆盖别人的站。
caddyfile_kind="missing"
if [ -f "$CADDYFILE" ]; then
  if grep -qF "$MARKER" "$CADDYFILE"; then
    caddyfile_kind="ours"
  elif grep -q 'root \* /usr/share/caddy' "$CADDYFILE" \
    && grep -q '^:80' "$CADDYFILE" \
    && grep -q 'file_server' "$CADDYFILE" \
    && ! grep -qE '^[a-z0-9.-]+\.[a-z]{2,}[[:space:]]*\{' "$CADDYFILE" \
    && ! grep -qE '^[[:space:]]*import[[:space:]]' "$CADDYFILE"; then
    caddyfile_kind="default"
  else
    echo "Caddyfile（$CADDYFILE）里已有别的内容，不是我们管的、也不是 Debian 默认欢迎页：不停掉别人的站，停住。" >&2
    echo "做法：先看清里面是谁的站点（cat $CADDYFILE），决定是挪走它、还是换台机器/换域名，再重跑。" >&2
    rm -f "$tmp_cf"
    exit 1
  fi
fi
echo "现有 Caddyfile：$caddyfile_kind。"

if [ "$caddy_ok" = "0" ]; then
  step="Caddy：安装（先走官方源，失败再回落到 Debian 自带的 caddy 2.6.2）"
  # 注意：apt 装 caddy 时会尝试启动服务，但默认 Caddyfile 要占 :80，
  # 而 :80 是 zy-board 的 nginx 的——启动必失败。没关系：Debian 包的
  # postinst 里启动命令带了 || true，装包本身不会因此失败；配置写好
  # 之后我们再启动 Caddy。
  echo "更新包列表…"
  apt-get update || { echo "apt-get update 失败：先查网络/Debian 源，再重跑。" >&2; exit 1; }
  if ! install_caddy_official; then
    echo "官方源安装失败，回落到 Debian 自带的 caddy："
    rm -f /etc/apt/sources.list.d/caddy-stable.list
    apt-get update || { echo "回落后的 apt-get update 也失败了，停住。" >&2; exit 1; }
    apt-get install -y caddy || { echo "Debian 自带的 caddy 也装不上，停住：先查网络/Debian 源，再重跑。" >&2; exit 1; }
  fi
  ver="$(caddy version 2>/dev/null | awk '{print $1}' | sed 's/^v//')"
  [ -n "$ver" ] && [ "$(printf '%s\n%s\n' "2.6" "$ver" | sort -V | head -1)" = "2.6" ] || {
    echo "装完的 Caddy 是 $ver，还是不够（要 ≥ 2.6），停住。" >&2
    exit 1
  }
  echo "Caddy 已装：$ver。"
fi

step="Caddy：写 Caddyfile（只走 443，80 一点不碰）"
caddyfile_changed=0
case "$caddyfile_kind" in
  ours)
    # 我们自己的文件：内容一样就不用动，不一样就替换（换域名重跑走这里）。
    if cmp -s "$tmp_cf" "$CADDYFILE"; then
      echo "Caddyfile 已经是期望内容，不用改。"
    else
      bak="/etc/caddy/Caddyfile.bak-$(date +%Y%m%d-%H%M%S)"
      cp -f "$CADDYFILE" "$bak"
      echo "旧 Caddyfile 已备份到 $bak。"
      cp -f "$tmp_cf" "$CADDYFILE"
      caddyfile_changed=1
    fi
    ;;
  default)
    # Debian 自带的默认 Caddyfile（:80 + /usr/share/caddy 欢迎页，无真实站点）：备份后替换。
    bak="/etc/caddy/Caddyfile.debian-default.bak"
    [ -f "$bak" ] || cp -f "$CADDYFILE" "$bak"
    echo "Caddyfile 是 Debian 默认的欢迎页配置，已备份到 $bak，替换为 Agent 配置。"
    cp -f "$tmp_cf" "$CADDYFILE"
    caddyfile_changed=1
    ;;
  missing)
    cp -f "$tmp_cf" "$CADDYFILE"
    caddyfile_changed=1
    ;;
esac
rm -f "$tmp_cf"
# 换域名重跑时，旧域名的证书残留在 Caddy 的数据目录里，无害（新域名会重新签发）。

step="Caddy：校验配置并生效"
caddy validate --config "$CADDYFILE" --adapter caddyfile || {
  echo "Caddyfile 校验没过：上面的报错就是原因，修好再重跑（旧配置没动，正在跑的 Caddy 不受影响）。" >&2
  exit 1
}
if systemctl is-active --quiet caddy; then
  if [ "$caddyfile_changed" = "1" ]; then
    systemctl reload caddy
  else
    echo "Caddy 已在跑，配置没变，不用 reload。"
  fi
else
  systemctl enable --now caddy
fi
systemctl is-active --quiet caddy || { echo "Caddy 启动后还是没在跑：看日志 journalctl -u caddy -n 50。" >&2; exit 1; }

step="核对：Caddy 没有碰 80（80 仍是 zy-board 的 nginx 的）"
if ss -ltnp 2>/dev/null | grep ':80 ' | grep -qi caddy; then
  echo "Caddy 居然监听了 80：配置不对，停住——先看 cat $CADDYFILE 与 journalctl -u caddy -n 50。" >&2
  exit 1
fi
echo "Caddy 没碰 80；443 上是 Caddy："
ss -ltnp 2>/dev/null | grep ':443 ' || true

# ---- 验证：走公网 https，证明整条链路是通的 ----
step="验证：https://$DOMAIN/api/health（要 online true + 0.34.0）"
# 证书是首次握手时才签发的，签发要几秒到几十秒：单次失败不直接判死刑，
# 最多等 60 秒（12 次 × 5 秒）。这是 2026-12-01 试跑 N1 实测到的竞态——
# 脚本当时在证书签下来前一刻去验，退 1；一分钟后复查全通。
health=""
for i in $(seq 1 12); do
  if health="$(curl -fsS --max-time 20 "https://$DOMAIN/api/health" 2>/dev/null)"; then
    break
  fi
  echo "第 $i 次还不通（证书可能还在签），等 5 秒再试…"
  sleep 5
done
if [ -z "$health" ]; then
  echo "访问 https://$DOMAIN/api/health 失败：证书可能还没签下来，或 Agent 没在跑。" >&2
  echo "查：journalctl -u caddy -n 50（看证书签发）与 systemctl status zy-drive-agent --no-pager。" >&2
  echo "等一会儿再 curl 试一次，通了就不用重跑整个脚本。" >&2
  exit 1
fi
echo "$health"
echo "$health" | grep -q '"online":true' || { echo "health 里没有 online true。" >&2; exit 1; }
echo "$health" | grep -q '"agentVersion":"'"$EXPECTED_AGENT_VERSION"'"' || { echo "health 里没有 agentVersion $EXPECTED_AGENT_VERSION：Agent 版本不对，先升级 Agent 再跑。" >&2; exit 1; }
echo "$health" | grep -q '"protocolVersion":"1"' || { echo "health 里没有 protocolVersion 1。" >&2; exit 1; }

step="验证：不带令牌访问 /api/jobs 必须是 401（鉴权开着）"
code="$(curl -s -o /dev/null -w '%{http_code}' --max-time 20 "https://$DOMAIN/api/jobs")"
[ "$code" = "401" ] || { echo "不带令牌返回了 $code，不是 401：鉴权可能没开，停住——先查 Agent 配置。" >&2; exit 1; }
echo "不带令牌 → 401，鉴权开着。"

step="验证：证书信息"
echo | openssl s_client -connect "$DOMAIN:443" -servername "$DOMAIN" 2>/dev/null \
  | openssl x509 -noout -dates -issuer 2>/dev/null || echo "（证书日期没读到，但上面 https 已通，证书是有效的。）"

echo
echo "================ 部署完成 ================"
echo "配对地址：https://$DOMAIN"
if [ -n "$fresh_token" ]; then
  echo
  echo "  ★ API 令牌（这次安装新生成的，只在这里显示一次；下一行就是令牌值，整行复制）："
  echo "$fresh_token"
  echo "    现在就存进密码管理器，不要贴进聊天、不要写进别的任何文件。桌面里只填值，不要带 ZY_DRIVE_AGENT_TOKEN=。"
  echo "    桌面配对时就填这把；丢了要去服务器上 /etc/zy-drive-agent.env 里看（root 可读）。"
else
  echo "  API 令牌：已存在，未重新生成——用你之前存进密码管理器的那把。"
fi
echo "  归档加密密钥：/etc/zy-drive-agent.key（0600，属主 zy-drive-agent；丢了旧归档就解不开，轮换本轮不做）"
echo
echo "下一步（桌面，Mac）："
echo "  1. 设置 → Agent → 新增 Agent，地址填 https://$DOMAIN，令牌填上面那把，点“测试连接”。"
echo "  2. 同步任务页 → 某任务卡片 → “推送到 Agent”。"
echo "  3. 次日早上核对 02:00 定时跑没跑。"
echo "=========================================="
