#!/usr/bin/env bash
# install-zy-drive-agent.sh — ZyDrive Agent 一键安装（v0.34.0，按任务分包模型）
#
# 用法（本机执行，见 DEPLOY-PLAN-v2-new-model.md §2）：
#   scp install-zy-drive-agent.sh zy-drive-agent zy-drive-agent.service root@<服务器>:/root/
#   ssh root@<服务器> "bash /root/install-zy-drive-agent.sh"
#
# 只 enable、不 start：服务由导入成功后启动（空启动会误导验证）。
# 失败时停住并打印失败步骤与回滚命令，不自动回滚（令牌只打印一次，
# 自动删 env 会丢唯一副本；自动回滚会删掉排障证据）。
# 归档加密密钥只在文件缺失时生成，已存在绝不重生成（换文件会让
# 旧密钥封的归档成孤儿）；文件存在但为空或格式不对时直接停住。
# 重跑是安全的：每一步都幂等；服务已 enable 但还没 start 时重跑会
# 继续走完（B10a——enable 之后唯一能失败的就是最后的 is-enabled
# 自检，旧脚本却在此时拒绝重跑、只让回滚）；只有服务正在运行时
# 才拒绝覆盖（先停服务再重装）。
# 不碰 zy-project-board、不装 Docker/Go、不改系统时区、不碰防火墙。
set -euo pipefail

EXPECTED_SHA256="7c2de552a016575f59d2b0f69be385a6506102af3e9aa126e01a5524c9ae2886"
EXPECTED_VERSION="0.34.0"
BIN_SRC="/root/zy-drive-agent"
UNIT_SRC="/root/zy-drive-agent.service"
DATA_DIR="/var/lib/zy-drive-agent"
ENV_FILE="/etc/zy-drive-agent.env"
KEY_FILE="/etc/zy-drive-agent.key"

step=""
trap 'code=$?; echo "安装失败：第 [$step] 步出错（退出码 $code）。已完成的步骤不会自动回滚。" >&2
echo "出路二选一：修好原因后重跑本脚本（每一步都幂等，已 enable 未 start 时重跑会继续走完，令牌不会轮换）；或跑一键回滚（见 DEPLOY-PLAN-v2 §5）。" >&2
exit $code' ERR

step="前置检查：systemd 可用"
command -v systemctl >/dev/null || { echo "没有 systemctl：这台机器不是 systemd 系统。" >&2; exit 1; }
systemctl --version >/dev/null || { echo "systemctl 不可用。" >&2; exit 1; }

step="前置检查：架构 x86_64、静态二进制"
[ "$(uname -m)" = "x86_64" ] || { echo "架构是 $(uname -m)，只要 x86_64。" >&2; exit 1; }
[ -f "$BIN_SRC" ] || { echo "找不到 $BIN_SRC：先把二进制 scp 上来。" >&2; exit 1; }
[ -f "$UNIT_SRC" ] || { echo "找不到 $UNIT_SRC：先把单元文件 scp 上来。" >&2; exit 1; }
# ELF 文件头直读（od 是 coreutils，基础系统就有；不用 file 命令——最小化
# Debian 上可能没装它，file 不在还会让报错变成误导人的“不是 ELF 64-bit”）。
# 静态链接不单独验：下面的 SHA-256 门已把二进制钉死在已验过的静态 0.34.0 构建上。
elf_head="$(od -An -tx1 -N 20 "$BIN_SRC" 2>/dev/null | tr -s ' ' | tr -d '\n' | tr -d ' ')"
case "$elf_head" in
  7f454c4602*) ;; # 魔数 7f 45 4c 46 + 第 5 字节 02 = 64 位
  *) echo "二进制不是 ELF 64-bit：$BIN_SRC 的文件头不对（可能传错了文件）。" >&2; exit 1 ;;
esac
[ "$(printf '%s' "$elf_head" | cut -c 37-40)" = "3e00" ] || { echo "二进制不是 x86-64：$BIN_SRC 的文件头机器类型不对（可能传错了架构）。" >&2; exit 1; }

step="前置检查：二进制 SHA-256 与期望值比对（0.34.0）"
actual="$(sha256sum "$BIN_SRC" | awk '{print $1}')"
[ "$actual" = "$EXPECTED_SHA256" ] || {
  echo "SHA-256 不匹配：实际 $actual，期望 $EXPECTED_SHA256。可能传错了版本，停住。" >&2
  exit 1
}

step="前置检查：8080 空闲、依赖、磁盘"
if ss -ltn 2>/dev/null | grep -q ":8080 "; then echo "8080 已被占用，先查清占用进程再装。" >&2; exit 1; fi
for c in openssl install useradd ss; do
  command -v "$c" >/dev/null || { echo "缺少依赖：$c。" >&2; exit 1; }
done
avail_kb="$(df --output=avail -k / | tail -1 | tr -d ' ')"
[ "$avail_kb" -ge 102400 ] || { echo "根盘可用空间不足 100 MB。" >&2; exit 1; }

step="前置检查：服务正在运行才拒绝覆盖"
# B10a：只有服务正在运行才拒绝——正在跑的服务下换二进制、换
# 单元文件是不安全的。已 enable 但没 start（包括上次跑到
# enable 之后失败留下的半成品）重跑会继续走完：install 覆盖
# 二进制、enable 再次执行都是幂等的，令牌也不会轮换。
if systemctl is-active zy-drive-agent >/dev/null 2>&1; then
  echo "服务 zy-drive-agent 正在运行：先停服务（systemctl stop zy-drive-agent）再重装，或跑一键回滚（DEPLOY-PLAN-v2 §5）。" >&2
  exit 1
fi
if systemctl is-enabled zy-drive-agent >/dev/null 2>&1; then
  echo "服务已 enable、未在运行：重跑继续安装（不轮换令牌）。"
fi

step="建用户 zy-drive-agent"
if id zy-drive-agent >/dev/null 2>&1; then
  echo "用户 zy-drive-agent 已存在，跳过。"
else
  useradd -r -s /usr/sbin/nologin zy-drive-agent
fi

step="建 0700 数据目录"
install -d -m 700 -o zy-drive-agent -g zy-drive-agent "$DATA_DIR"

step="装二进制并验 version（含 0.34.0 与 protocol 1）"
install -m 755 "$BIN_SRC" /usr/local/bin/zy-drive-agent
ver_out="$(/usr/local/bin/zy-drive-agent version)"
echo "版本输出：$ver_out"
echo "$ver_out" | grep -q "$EXPECTED_VERSION" || { echo "版本输出里没有 $EXPECTED_VERSION。" >&2; exit 1; }
echo "$ver_out" | grep -q "protocol 1" || { echo "版本输出里没有 protocol 1。" >&2; exit 1; }

step="生成 API 令牌（仅当 env 文件不存在或里面没有可用令牌时；重跑绝不轮换有效令牌）"
# B10b：令牌原子写——先写同目录临时文件（0600）再 rename，
# 中途被杀也不会留空 env 文件；重跑时先校验已有文件：空文件
# 或没有 ZY_DRIVE_AGENT_TOKEN=有效值的一律视为损坏、重新生成
# （一个空令牌会让服务带着空令牌启动、API 鉴权静默关闭）。
# 写完再校验一次：文件里必须有一行非空令牌，否则停住。
token="(已存在，未重新生成)"
needs_token=1
if [ -f "$ENV_FILE" ]; then
  if grep -q '^ZY_DRIVE_AGENT_TOKEN=[^[:space:]]\+$' "$ENV_FILE"; then
    echo "$ENV_FILE 已有可用令牌，不重新生成、不覆盖。"
    needs_token=0
  else
    echo "警告：$ENV_FILE 已存在但里面没有可用令牌（空文件或令牌为空），重新生成。" >&2
  fi
fi
if [ "$needs_token" = "1" ]; then
  token="$(openssl rand -hex 24)"
  tmp_env="$(mktemp "$(dirname "$ENV_FILE")/.zy-drive-agent.env.XXXXXX")"
  chmod 600 "$tmp_env"
  printf 'ZY_DRIVE_AGENT_TOKEN=%s\n' "$token" > "$tmp_env"
  mv -f "$tmp_env" "$ENV_FILE"
  chmod 600 "$ENV_FILE"
  [ "$(stat -c %a "$ENV_FILE")" = "600" ] || { echo "$ENV_FILE 权限不是 600。" >&2; exit 1; }
fi
grep -q '^ZY_DRIVE_AGENT_TOKEN=[^[:space:]]\+$' "$ENV_FILE" || { echo "$ENV_FILE 里没有可用令牌，停住。" >&2; exit 1; }

step="生成归档加密密钥（仅当密钥文件不存在时；已存在绝不重生成）"
# 归档加密密钥：推送的配置包落盘归档前，Agent 用这把密钥以
# AES-256-GCM 封成信封（format zydrive-bundle-archive/v1）再存。
# 密钥文件 /etc/zy-drive-agent.key，内容是 32 字节随机密钥的
# base64、单行，0600、属主 zy-drive-agent（Agent 进程自己读，
# 不是 systemd 以 root 身份读 env 文件——属主必须是 Agent 用户）。
# 只在缺失时生成：换文件会让旧密钥封的归档成孤儿、解不开；
# 已存在时只核对权限（0600）与内容格式（解码为 32 字节），
# 内容一律不动。文件存在但为空或格式不对 → 视为损坏，
# 直接停住（不静默重生成）。丢了这把密钥，旧归档就解不开；
# 轮换本轮不做。密钥内容永不打印。
if [ -f "$KEY_FILE" ]; then
  echo "$KEY_FILE 已存在，不重新生成、不覆盖。"
  [ "$(stat -c %a "$KEY_FILE")" = "600" ] || chmod 600 "$KEY_FILE"
  [ "$(stat -c %U "$KEY_FILE")" = "zy-drive-agent" ] || chown zy-drive-agent:zy-drive-agent "$KEY_FILE"
  [ -s "$KEY_FILE" ] || { echo "$KEY_FILE 存在但是空的：疑似损坏，停住——不要删掉重装，先查清原因（删掉重装会让旧归档成孤儿、解不开）。" >&2; exit 1; }
  key_len="$(base64 -d "$KEY_FILE" 2>/dev/null | wc -c)"
  [ "$key_len" = "32" ] || { echo "$KEY_FILE 内容格式不对（应为 32 字节随机密钥的 base64、单行）：疑似损坏，停住——不要删掉重装，先查清原因。" >&2; exit 1; }
else
  key="$(openssl rand -base64 32)"
  key_len="$(printf '%s' "$key" | base64 -d 2>/dev/null | wc -c)"
  [ "$key_len" = "32" ] || { echo "生成的归档密钥校验失败（解码不是 32 字节），停住。" >&2; exit 1; }
  tmp_key="$(mktemp "$(dirname "$KEY_FILE")/.zy-drive-agent.key.XXXXXX")"
  chmod 600 "$tmp_key"
  printf '%s\n' "$key" > "$tmp_key"
  chown zy-drive-agent:zy-drive-agent "$tmp_key"
  mv -f "$tmp_key" "$KEY_FILE"
  chmod 600 "$KEY_FILE"
  [ "$(stat -c %a "$KEY_FILE")" = "600" ] || { echo "$KEY_FILE 权限不是 600。" >&2; exit 1; }
  [ "$(stat -c %U "$KEY_FILE")" = "zy-drive-agent" ] || { echo "$KEY_FILE 属主不是 zy-drive-agent。" >&2; exit 1; }
  key_len="$(base64 -d "$KEY_FILE" 2>/dev/null | wc -c)"
  [ "$key_len" = "32" ] || { echo "$KEY_FILE 写完校验失败（解码不是 32 字节），停住。" >&2; exit 1; }
  echo "归档加密密钥已生成：$KEY_FILE（0600，属主 zy-drive-agent；只说路径、不显示密钥内容）。"
fi

step="校验单元文件内容（装之前，不只 cp）"
# B10c：单元文件过期或指错路径时，旧脚本要到 enable 成功、
# start 才失败。在装之前就校验关键内容：ExecStart 指向的
# 二进制存在且可执行、EnvironmentFile 就是本次的 env 文件、
# User/Group 与数据目录的属主一致。
exec_bin="$(grep -m1 '^ExecStart=' "$UNIT_SRC" | cut -d= -f2- | awk '{print $1}')"
[ -n "$exec_bin" ] || { echo "单元文件里没有 ExecStart。" >&2; exit 1; }
[ -x "$exec_bin" ] || { echo "单元文件的 ExecStart 指向 $exec_bin，但它不存在或不可执行：单元文件过期或传错了，先检查。" >&2; exit 1; }
grep -q "^EnvironmentFile=$ENV_FILE$" "$UNIT_SRC" || { echo "单元文件的 EnvironmentFile 不是 $ENV_FILE：单元文件过期或传错了，先检查。" >&2; exit 1; }
grep -q '^User=zy-drive-agent$' "$UNIT_SRC" || { echo "单元文件里没有 User=zy-drive-agent。" >&2; exit 1; }
grep -q '^Group=zy-drive-agent$' "$UNIT_SRC" || { echo "单元文件里没有 Group=zy-drive-agent。" >&2; exit 1; }

step="装单元 + TZ drop-in + daemon-reload"
cp "$UNIT_SRC" /etc/systemd/system/zy-drive-agent.service
mkdir -p /etc/systemd/system/zy-drive-agent.service.d
printf '[Service]\nEnvironment=TZ=Asia/Shanghai\n' > /etc/systemd/system/zy-drive-agent.service.d/timezone.conf
systemctl daemon-reload

step="只 enable、不 start"
systemctl enable zy-drive-agent
enabled="$(systemctl is-enabled zy-drive-agent)"
[ "$enabled" = "enabled" ] || { echo "enable 后状态是 $enabled，不是 enabled。" >&2; exit 1; }

echo
echo "安装完成（v0.34.0）。"
echo "  二进制版本：$ver_out"
if [ "$token" != "(已存在，未重新生成)" ]; then
  echo "  API 令牌（这次新生成的，只显示一次；下一行就是令牌值，整行复制）："
  echo "$token"
  echo "  现在就存进密码管理器，不要贴进聊天。桌面里只填值，不要带 ZY_DRIVE_AGENT_TOKEN=。"
else
  echo "  API 令牌：$token"
fi
echo "  归档加密密钥：$KEY_FILE（0600，属主 zy-drive-agent；丢了旧归档就解不开，轮换本轮不做）"
echo "  下一步：传分包并导入（包文件名以实际导出的为准）："
echo "    scp zy-drive-agent-bundle-task-<taskID>-<时间戳>.json root@<服务器>:/root/"
echo "    ssh -t root@<服务器> \"mv /root/zy-drive-agent-bundle-task-*.json /var/lib/zy-drive-agent/ && chown zy-drive-agent:zy-drive-agent /var/lib/zy-drive-agent/zy-drive-agent-bundle-task-*.json && chmod 600 /var/lib/zy-drive-agent/zy-drive-agent-bundle-task-*.json && sudo -u zy-drive-agent /usr/local/bin/zy-drive-agent import --file /var/lib/zy-drive-agent/zy-drive-agent-bundle-task-<taskID>-<时间戳>.json --config-dir /var/lib/zy-drive-agent && rm -f /var/lib/zy-drive-agent/zy-drive-agent-bundle-task-*.json && systemctl start zy-drive-agent\""
