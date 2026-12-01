# ZyDrive Agent 部署方案 v4（域名 + HTTPS，Caddy 一键脚本，v0.34.0）

> 本文件取代 `DEPLOY-PLAN-v3-new-model.md` 作为试跑的执行依据（v3 留着对照，不覆盖）。
> v3 与 v4 的区别只有远程通道：v3 是 Mac 终端手动建 SSH 转发隧道（用户 2026-12-01 嫌每次开终端太复杂，废弃；Cloudflare Tunnel 也曾入选，同日被域名 + HTTPS 取代），v4 是域名 + HTTPS（Caddy 反代 443，一键脚本只填域名）。分包模型本身没变（每任务一个包、包在 Agent 上归档保留、任务在包就在、删任务时才清理），安装与验证的思路沿用 v3。
> 手动导包流程仍是备用，见附录 A（配对/推送不可用时才走）。
> 依据：正式设计稿 `agent-per-task-bundle-design.md`（同目录）与 v0.34.0 代码（`POST /api/bundles` 一键推送端点）。

> 服务器事实（2026-11-29 20:22 只读检查；试跑前若服务器有变，以实查为准）：Debian 12 (bookworm) x86_64，2 核，内存 967Mi（可用 556Mi），根盘 46G、可用 39G；跑着的只有 zy-project-board 两个 Docker 容器（前端 nginx :80、后端 uvicorn :8001）+ 基础服务；端口 22、80、8001 被占，**8080 空闲，443 空闲**；服务器上没有 Go，没有任何 Agent 痕迹。
> SSH 接入：`root@161.153.90.122:22`。本机（VM）exec 的 shell 用户是 root 但 `~` 展开到 `/home/hatch`，`/root/.ssh/` 是空目录，所以本机命令须显式加 `-i /home/hatch/.ssh/id_ed25519` 与 `-o UserKnownHostsFile=/home/hatch/.ssh/known_hosts`。**Mac 终端上的命令不要照抄这两条**：用 Mac 上能连这台服务器的那把密钥（通常就是 `~/.ssh/id_ed25519`，ssh 会默认找），known_hosts 也是 Mac 默认的 `~/.ssh/known_hosts`。

## 0. 结论先行

- 运输方式：**配对一次，桌面点一下直接推**。桌面经 `https://<域名>` 直连 Agent，令牌鉴权；推的是 v2 分包结构的 JSON（传输中是 TLS 加密，鉴权靠令牌，不用口令；落盘归档时 Agent 以本地密钥加密成信封，见 §8 第 5 条）。导出的包文件只退回成底层格式/备份导出。
- 远程通道：**域名 + HTTPS（Caddy）**。服务器 80 端口被 zy-board 的 nginx 占着，Caddy 只走 443：全局 `auto_https disable_redirects`（不建 :80 的跳转服务）+ 本站 `tls { issuer acme { disable_http_challenge } }`（证书只用 TLS-ALPN-01 签发与续期，不用 HTTP-01、不碰 80）。一键脚本 `setup-agent-https.sh` 只填域名，其余全干（见 §2）。
- 部署方式：**systemd + 静态二进制**（Docker 方案要求在服务器上现场构建且无已发布镜像，967Mi 内存的机器不合适）。
- 安装脚本只 `enable`、不 `start`；但 v4 的一键脚本在 Caddy 配好后会**启动** Agent 服务（只为让 https 健康检查通过；没有任务时空跑，不耗资源）。v3 的“首次推送后手动启动”不需要了。
- 令牌只显示一次：脚本跑完当场存进密码管理器，不要贴进聊天。

## 1. 步骤清单

| # | 步骤 | 做的人 / 在哪做 |
|---|---|---|
| N1 | 一键脚本：域名进，HTTPS 出（§2）——前置检查 → 装 Agent → 装 Caddy → 写 Caddyfile → 启动 → https 验证，令牌当场存密码管理器 | 操作者，本机（经 ssh）+ 用户在场 |
| N2 | 桌面配对（§3）：设置 → Agent → 新增 Agent，地址填 `https://<域名>`，令牌填 N1 存的那把，点“测试连接” | 用户，Mac 桌面 |
| N3 | 桌面推送（§4）：同步任务页 → 某任务卡片 → “推送到 Agent” | 用户，Mac 桌面 |
| N4 | 验证（§5）：健康 + 无令牌 401（脚本 N1 里已验过一遍）+ 手动触发一次 + 轮询运行记录到出结果 | 操作者，本机（经 ssh）或服务器 |
| N5 | 次日早上核对 02:00 定时跑没跑（`GET /runs` 或看日志，二选一） | 用户/操作者 |

多任务时：安装/配对/启动只做一次，每多一个任务多一次 N3 推送（点一下）+ N4 里多验那一个任务。

## 2. 一键脚本（N1）：只填域名

```bash
# 脚本从 GitHub 下载（本仓库 deploy/agent/），二进制仍从部署目录 scp（快照推送不带二进制文件）。
# 域名换成你定的子域名，例如 agent.myahs.org（DNS 里 A 记录指向 161.153.90.122，见下）。
SSH_OPTS="-i /home/hatch/.ssh/id_ed25519 -o BatchMode=yes -o StrictHostKeyChecking=yes -o UserKnownHostsFile=/home/hatch/.ssh/known_hosts"
RAW="https://raw.githubusercontent.com/luckzk/zy-drive/main/deploy/agent"

scp $SSH_OPTS \
  ~/workspace/zydrive-agent-deploy/zy-drive-agent \
  root@161.153.90.122:/root/

ssh $SSH_OPTS root@161.153.90.122 "cd /root && curl -fsSLO $RAW/setup-agent-https.sh && curl -fsSLO $RAW/install-zy-drive-agent.sh && curl -fsSLO $RAW/zy-drive-agent.service && bash /root/setup-agent-https.sh agent.myahs.org"
```

### 前置条件（用户先准备好，脚本也会查）

1. **域名**：一个子域名，例如 `agent.myahs.org`；DNS 里加一条 A 记录：`<域名> → 161.153.90.122`，等解析生效再跑脚本（查：`getent ahostsv4 <域名>` 应返回 `161.153.90.122`）。如果域名走了 Cloudflare 代理（橙色云）：改成 DNS-only（灰色云），代理的 IP 不是这台服务器，TLS-ALPN 验证到不了 Caddy，证书签不下来。

### 脚本 `setup-agent-https.sh` 做的事（按顺序）

1. 域名校验：只接受一个域名（小写化；带 `https://`、带端口、带路径、纯 IP 都拒绝并明说）。
2. 前置检查（任何改动之前，全部通过才动手）：root；Debian 12；systemd 可用；`x86_64`；**443 空闲**（80 不用查——它是 zy-board 的，故意不动）；域名解析到的每个 A 记录都等于本机公网 IP（不一致就停住，并写明加 A 记录的办法）；`curl`/`ss`/`openssl` 等依赖在。
3. Agent：已装全（二进制 + 单元文件 + 可用令牌都在）就跳过，**令牌与归档密钥绝不重生成**；没装就跑 `install-zy-drive-agent.sh`（v3 §2 同款，含 SHA 门、令牌原子写、归档密钥只在缺失时生成）；装完启动服务。
4. Caddy：已装且版本 ≥ 2.6 就跳过；没装先走官方源（Cloudsmith，当前稳定版），失败再回落到 Debian 自带的 caddy（2.6.2），装完验版本。注意：apt 装 caddy 时会尝试启动服务，但默认 Caddyfile 要占 :80（已被 zy-board 占着）——启动必失败，没关系，Debian 包的 postinst 里启动命令带了 `|| true`，装包本身不会因此失败；配置写好之后脚本再启动 Caddy。
5. Caddyfile：先分类再写——是我们管的（含 `managed by setup-agent-https.sh` 标记）就按需替换（内容一样不动，换域名重跑走这里）；是 Debian 默认欢迎页（`:80` + `/usr/share/caddy`，无真实站点）就备份后替换；没有文件就新建；**其他内容一律停住**，不覆盖别人的站。每次替换都先备份。配置内容（已用真实 Caddy 2.6.2 `validate` + `adapt` 验过，adapt 出来的 JSON 里只有一个 server、只监听 `:443`）：
   ```
   {
       auto_https disable_redirects
   }

   <域名> {
       tls {
           issuer acme {
               disable_http_challenge
           }
       }

       reverse_proxy 127.0.0.1:8080
   }
   ```
6. `caddy validate` 校验通过才生效；已在跑就 reload，没跑就 `enable --now`；然后核对 Caddy 没有监听 80。
7. 验证（走公网 https）：`GET https://<域名>/api/health` 须返回 `online true` + `agentVersion 0.34.0` + `protocolVersion 1`；不带令牌 `GET /api/jobs` 须返回 401；打印证书有效期。
8. 收尾输出摘要：配对地址 `https://<域名>`、令牌（**只有这次新装时才显示**，当场存密码管理器）、归档密钥路径（只说路径、不显示内容）、下一步（配对 + 推送 + 次日 02:00）。

### 脚本不做什么

不碰 zy-board（容器、目录 `/opt/zy-project-board`、端口 80/8001、配置）；不装 Docker、不装 Go、不在服务器上构建；不改系统时区；不碰防火墙；不把 8080 裸露公网、不改监听地址（`--addr 127.0.0.1:8080` 原样）；不配 ACME 邮箱（Caddy 自动续期，Let's Encrypt 不发到期提醒）；不把令牌写进除 `/etc/zy-drive-agent.env`（0600）外的任何文件。重跑是安全的：每一步都幂等，换域名重跑只改 Caddyfile 里的域名。

## 3. 配对（N2）：桌面操作

设置 → Agent → 新增 Agent：

- **地址**：`https://<域名>`（例如 `https://agent.myahs.org`；不要填服务器公网 IP，Agent 只监听 127.0.0.1:8080，公网直连不到）。
- **API Token**：N1 存进密码管理器的那把（Agent 启动时配的 `ZY_DRIVE_AGENT_TOKEN`）。
- 点 **“测试连接”**：调的是这个地址的 `/api/health`，不需要 Token——通了说明域名 + Caddy + Agent 都在；不通先查 Caddy（`systemctl status caddy`、`journalctl -u caddy -n 50`，看证书签发），再查 Agent（§5）。

## 4. 推送（N3）：桌面操作

同步任务页 → 某任务卡片 → **“推送到 Agent”**：

- 推的是该任务的分包（任务 + 它用到的 1–2 个网盘，含凭证），JSON 经 TLS 直推（传输中加密；Agent 落盘归档时以本地密钥加密成信封，见 §8 第 5 条），令牌鉴权，不用文件、不用口令。
- 成功：右上角 Toast 提示；失败：卡片附近 error-box 给人话原因（域名不通、令牌不对、任务用到本地文件夹等），按提示处理后重推。
- 不能推的任务：本机跑（runOn=local）的、用到本地文件夹的——按钮置灰/不出现，title 说清原因（服务器上没有这台 Mac 的磁盘）。
- 推送是幂等的：同一任务重推会覆盖 Agent 上旧的包与任务（归档文件按任务 ID 覆盖、manifest 记更新的一份；旧包重推会被旧包保护拒绝并明说）；运行记录不受影响。
- 桌面删任务不会联动删 Agent 侧（远程删除本次不做）：Agent 上多余的任务去服务器上跑 `zy-drive-agent delete --task <旧ID>` 清理；桌面同步任务页下方“已删除的 Agent 任务”区留了墓碑与清理命令。

## 5. 验证（N4–N5）

### N4：推送后手动触发一次

脚本 N1 结尾已经验过公网 health + 401；推送后再做一次端到端（服务器上跑已有的 `verify-zy-drive-agent.sh`，走本机回环，与 v3 §5 N6 相同）：

```bash
# 服务器上执行（或经 ssh）。TASK_ID 与令牌以实际为准，令牌不要贴进聊天。
TASK_ID=<任务 ID> ZY_DRIVE_AGENT_TOKEN=<令牌> bash verify-zy-drive-agent.sh
```

依次做：`systemctl status`（服务在跑）→ `curl http://127.0.0.1:8080/api/health`（须返回 `{"online":true,"agentVersion":"0.34.0","protocolVersion":"1",...}`）→ 不带令牌访问 `/api/jobs` 应返回 401（确认鉴权开着；无令牌时鉴权直接关闭，必须验）→ 带令牌 `GET /api/jobs` 列出任务（须有该任务，`schedule` 与桌面一致，`NextRunAt` 在将来）→ `POST /api/jobs/<taskID>/run` 手动触发一次 → 每 15 秒查一次 `GET /api/jobs/<taskID>/runs`，最多等 5 分钟，出 Completed/Failed 即报结果并退出；超时则报“运行中/未出结果”，由人看 `journalctl -u zy-drive-agent -n 100`。

含删除操作的计划按 v0.20.0 行为：剥掉删除、只跑非删除部分、记 `DeferredDeletes`（“删除已暂挂，等确认”），不是直接失败。

补充验证（新模型关键项）：

- 跑完包还在：手动触发或定时跑完后，`ls /var/lib/zy-drive-agent/bundles/<taskID>.json` 仍在，600，属主 `zy-drive-agent`，mtime 未变。
- 删任务包才清（用专门建的测试任务验证）：新增 `delete --task <taskID>` → 包文件不在了 → `GET /api/jobs` 无该任务 → `list` 无该任务包 → 其他任务的包与任务不受影响。删任务时会等正在跑的实例跑完再清理；桌面删 Agent 任务不会联动删 Agent 侧，桌面同步任务页下方“已删除的 Agent 任务”区留了墓碑与清理命令，去服务器上跑 `zy-drive-agent delete --task <旧ID>` 清理。
- 多任务不串味（可选，2 个以上任务时）：`bundles/` 里两个文件各以自己的 `taskID` 命名，删其中一个后另一个不受影响。
- 重推覆盖：同一任务改配置后重推，`GET /api/jobs` 里是新配置，`bundles/<taskID>.json` 是新的，旧运行记录还在。

故障区分：

| 现象 | 原因 | 处理 |
|---|---|---|
| 桌面“测试连接”报连接失败/超时 | Caddy 没在跑，或证书没签下来，或 Agent 没在跑 | 先看 `systemctl status caddy` 与 `journalctl -u caddy -n 50`（证书签发），再看 Agent 状态 |
| 桌面推送报连接失败 | 同上 | 同上 |
| 桌面推送报 401/令牌不对 | 令牌与服务器上的不一致 | 服务器上改了令牌后，桌面配对里也要改成一样的 |
| 公网 curl 通、桌面不通 | 桌面网络或 DNS 问题 | 桌面上 `curl https://<域名>/api/health` 对照 |

### N5：次日核对 02:00

次日早上检查 02:00（Asia/Shanghai）定时触发的运行记录（`GET /api/jobs/<taskID>/runs` 或 `journalctl -u zy-drive-agent --since "02:00" --until "02:30"` 二选一）。若 02:00 没跑：先看任务 `Enabled` 与 `NextRunAt`（桌面任务页能看到），再看 Agent 日志里的 `agentrun:` 行。

## 6. 回滚

失败中途的收尾见 §2（停住、说清、不自动删）。一键回滚 Agent（沿用 v3 §6）：

```bash
ssh $SSH_OPTS root@161.153.90.122 \
"systemctl stop zy-drive-agent; \
systemctl disable zy-drive-agent; \
rm -f /etc/systemd/system/zy-drive-agent.service; \
rm -rf /etc/systemd/system/zy-drive-agent.service.d; \
rm -f /etc/zy-drive-agent.env; \
rm -f /usr/local/bin/zy-drive-agent; \
rm -rf /var/lib/zy-drive-agent; \
userdel zy-drive-agent; \
systemctl daemon-reload; \
rm -f /root/zy-drive-agent /root/zy-drive-agent.service /root/install-zy-drive-agent.sh \
/root/setup-agent-https.sh /root/zy-drive-agent-bundle-*.json"
```

约束：回滚前先确认没有任务正在跑（`systemctl stop` 会中途打断正在跑的同步）；`rm -rf /var/lib/zy-drive-agent` 会丢已导入的网盘与运行记录（网盘可重新推送恢复，运行记录丢了就是丢了），令牌也随 env 文件删除，重装后是新令牌，桌面侧保存的旧令牌同时失效（配对里要改成新的）。回滚后验证：`systemctl status zy-drive-agent` 应报 `Unit zy-drive-agent.service could not be found`，`ss -ltn` 里 8080 重新空闲，`/usr/local/bin/zy-drive-agent`、`/etc/zy-drive-agent.env`、`/var/lib/zy-drive-agent` 均不存在。zy-project-board 全程没动过。

回滚 Caddy（只在要拆掉 HTTPS 时做；只动我们管的那份）：

```bash
# 1. 如果 Caddyfile 是我们管的（含 managed by setup-agent-https.sh 标记）：
#    有备份就恢复备份（/etc/caddy/Caddyfile.bak-* 或 Caddyfile.debian-default.bak），
#    没有备份就删掉它；不是我们管的 Caddyfile 一律不动。
# 2. systemctl reload caddy（恢复了备份）或 systemctl stop caddy + systemctl disable caddy
#    （不留任何站点；只有确认 Caddy 是本次装的、且不服务其他站点时才 disable/stop）。
# 3. 证书残留在 /var/lib/caddy 里，无害；要清干净再删 /var/lib/caddy（会丢所有证书记录）。
```

## 7. 需要用户配合的步骤（执行前）

1. **定一个子域名并加 A 记录**：例如 `agent.myahs.org → 161.153.90.122`，等解析生效（`getent ahostsv4 <域名>` 返回服务器 IP）；Cloudflare 代理的要改成 DNS-only。
2. **保管好令牌**：安装时在服务器上生成，只显示一次，存密码管理器，不要贴进聊天。
3. **确认后执行**，执行时用户最好在场（令牌只显示一次，推送失败要看桌面提示）。
4. **次日早上看一眼** 02:00 定时跑没跑，报个结果。

## 8. 待定项与诚实说明（不拦本次试跑）

1. 远程通道已定型：域名 + HTTPS（Caddy）。SSH 转发与 Cloudflare Tunnel 不再作为备选——Tunnel 曾入选又被域名 + HTTPS 取代，不再维护两套方案。
2. Agent 全局设置（并发/限速等）不随包走，如需与桌面一致须另行约定。
3. `docs/agent-deploy.md` 与 compose 镜像 tag 仍是 0.9.0，建议试跑成功后顺手更新到 0.34.0（改仓库文件，需另开一轮）。
4. 防火墙（nftables/ufw）本次没查；Agent 只监听本机回环，Caddy 只开 443，试跑不受影响，远程通道定了之后再核对。
5. 归档加密（v0.34.0 已做）：`POST /api/bundles` 收到后，归档文件 `bundles/<taskID>.json` 不再是明文 JSON——Agent 先以本地归档密钥把收到的包封成信封再存（AES-256-GCM，信封格式 `{"format":"zydrive-bundle-archive/v1","nonce":"<base64>","data":"<base64>"}`，0600，0700 目录，属主 zy-drive-agent）。密钥在 `/etc/zy-drive-agent.key`：内容是 32 字节随机密钥的 base64、单行，安装脚本生成、0600、属主 zy-drive-agent，**只在文件缺失时生成，已存在绝不重生成、不覆盖**（换文件会让旧密钥封的归档成孤儿、解不开）；文件存在但为空或格式不对时安装直接停住。密钥丢了，旧归档就解不开；轮换本轮不做。防护边界：这层加密防的是备份外泄、`/var/lib` 单独泄露这类部分暴露；**整机 root 被入侵时防不住**——密钥也在同一台机器上。不要夸大。注意区分：CLI 手动导入（附录 A）的归档仍是口令加密信封（收到的加密包原样归档），与推送归档的本地密钥加密信封是两种信封，不要混写。
6. **安装脚本归档密钥步骤只做过逻辑模拟 + `bash -n`，没在真服务器上实跑过**（本 VM 无 `zy-drive-agent` 用户，`chown` 未实际跑过）——整条安装流程的第一次实跑就是本次试跑 N1。
7. 证书只走 TLS-ALPN-01：签发与续期都只用 443 的 TLS-ALPN 验证；如果将来 Let's Encrypt 改了这条验证方式、或 443 被其他服务占了，续期会失败，到时再看（Caddy 会在日志里报错，证书到期前有 30 天窗口处理）。
8. 不配 ACME 邮箱：Caddy 自动续期，但 Let's Encrypt 不会发到期提醒；续期失败只能靠日志发现，试跑后可考虑补一个定期检查（例如每月看一次证书有效期）。
9. Let's Encrypt 限额：同一域名每周最多 50 张新证书、同一账号每小时最多 5 次验证失败——正常只签一次，够用；不要短时间内反复换域名重跑脚本。
10. 2026-12-01 试跑 N1 失败一次：安装脚本用 `file` 命令验 ELF，最小化 Debian 没装 `file`，报错被误写成“二进制不是 ELF 64-bit x86-64”——其实是命令不存在，且依赖检查在 `file` 调用之后、没拦住。已改成 `od` 直读文件头验魔数 + 64 位 + x86-64（`file` 依赖已去掉；静态链接不单独验，SHA-256 门已把二进制钉死在已验过的静态 0.34.0 构建上）。失败时还没写任何东西（令牌、密钥都没生成），重跑安全。
11. 2026-12-01 试跑 N1 另外两个坑：① `raw.githubusercontent.com` 在推后十几分钟里仍给服务器发旧版安装脚本（CDN 边缘缓存滞后），第二次重跑因此又撞回同一个错；解决办法是改用提交号锁定的 raw 地址（`.../zy-drive/<commit>/deploy/agent/...`，内容不可变、永不滞后）重下，之后才通。平时用 main 分支地址没问题，刚推完就跑、或脚本刚改过，优先用提交号地址。② health 验证与证书签发竞态：脚本在证书签下来前一刻去验，退 1；一分钟后复查全通。已把验证改成最多等 60 秒（12 次 × 5 秒重试）。另：服务器时钟比实际慢约 16 分钟，排障看日志时间时注意。

---

## 附录 A：备用流程——手动导包（配对/推送不可用时才走）

> v3 的附录 A 全文搬运，仅作备用。平时不用。

| # | 步骤 | 做的人 / 在哪做 |
|---|---|---|
| B1 | 桌面端导出**分包**：同步任务页 → 某任务卡片 → “导出到 Agent” → 输口令（≥8 位） | 用户，Mac 桌面 |
| B2 | 把包文件 scp 到服务器 `/root/`（文件名以 B1 实际导出的为准） | 操作者，本机 |
| B3 | 一条导入命令：移包 → 改属主 → `import` 交互输口令 → 归档进 `bundles/` → 启动服务 | 操作者，服务器（经 ssh） |

```bash
# B2 传包（包文件名以 B1 实际导出的为准）
scp $SSH_OPTS ~/Downloads/zy-drive-agent-bundle-task-<taskID>-<YYYYMMDD-HHMMSS>.json root@161.153.90.122:/root/

# B3 导入（一条 ssh 命令做完。-t 必需：import 要交互读口令，没有 tty 读不到。
# 只有 import 成功（退出码 0）才删临时包文件、才启动；失败则停住，包文件留在原处供重导。）
ssh -t $SSH_OPTS root@161.153.90.122 \
"mv /root/zy-drive-agent-bundle-task-*.json /var/lib/zy-drive-agent/ && \
chown zy-drive-agent:zy-drive-agent /var/lib/zy-drive-agent/zy-drive-agent-bundle-task-*.json && \
chmod 600 /var/lib/zy-drive-agent/zy-drive-agent-bundle-task-*.json && \
sudo -u zy-drive-agent /usr/local/bin/zy-drive-agent import \
--file /var/lib/zy-drive-agent/zy-drive-agent-bundle-task-<taskID>-<YYYYMMDD-HHMMSS>.json \
--config-dir /var/lib/zy-drive-agent && \
rm -f /var/lib/zy-drive-agent/zy-drive-agent-bundle-task-*.json && \
systemctl start zy-drive-agent"
```

说明：

- `import` 成功后把收到的**口令加密信封原样**归档进 `/var/lib/zy-drive-agent/bundles/<taskID>.json`（0600，属主 `zy-drive-agent`），然后删除传入的临时文件。**删的只是 `/root/` 下的临时包文件，归档的包留着**——任务在包就在。注意：这是 CLI 手动导入的口令加密信封归档，与一键推送的本地密钥加密信封（§8 第 5 条）是两种信封，不要混写。
- 导入成功输出首行打印任务身份：`已导入任务包：<任务名>（<taskID>）`，再列出网盘与任务；任务数必须是 1，网盘数 1–2。
- 文件名与包内任务 ID 不一致时只打一条警告、不拒绝导入（改名是正常操作，信封内 `taskId` 为准）；旧包不覆盖新包（Agent 上已有更新的导出时，整单拒绝并明说，请在桌面上重新导出再导入）。
- 导入是原子的：入库、归档、注册调度任一步失败整单回滚，不留幽灵任务。导入成功时还会重试之前删任务时承诺删除、但没删掉的包文件（`pending_cleanups`）。
- 导入时 Agent 须未启动（或先停掉）：CLI 导入是独立进程，运行中的 Agent 进程感知不到新任务；试跑约定先导入、再启动。热加载本次不做。
- 口令交互输入（不回显）；不要用 `--passphrase`（会留 shell 历史）。口令输错时报错“口令不对，或配置包被改过”。
