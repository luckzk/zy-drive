# ZyDrive（多网盘管家）

桌面版 ZyDrive，走 Air Explorer 的功能路线，面向新手。

一个窗口管理 Dropbox、Google Drive、OneDrive、S3 / R2、Drime、Box、pCloud
与 MEGA（9 家）：浏览、上传下载、单向复制与双向同步。桌面管配置和看，
服务器 Agent 管定时执行。**不用 rclone，全部走各家官方 API 原生实现。**

> 状态：V0.1 功能填充（2026-11-24 晚）。S3、Dropbox、Google Drive
> 驱动均已真实现（API v2 / v3 HTTP，无第三方 SDK），本地文件夹
> 驱动已实现；OneDrive / Drime 待 V0.2。mygo 窗口/菜单/托盘/
> Bind 已接线（`cmd/desktop/mygo.go`，无 webview 时回落 dev 壳）。
> 架构设计见 `docs/architecture.md`（仓库版）与
> `~/workspace/your_files/multi-cloud-manager-architecture/multi-cloud-manager-architecture.pdf`（18 页）。
> 注册三家官方 OAuth 应用的步骤见 `docs/oauth-apps/`（README 总览 + dropbox / google-drive / onedrive 各一篇）；
> Box / pCloud 没有官方应用（换 Token 必须带 Client Secret，只能用自己的应用，指南见同目录 box.md / pcloud.md）；
> 内置官方应用的 Client ID 存在 `internal/app/builtin-oauth-clients.json`（公开标识，随程序发版），
> 用户自己的应用单独存在本机 `~/.config/zy-drive/custom-oauth-clients.json`（Secret 加密），两者永不互相覆盖。

## 已定决策（不再重议，要改先改架构文档）

| 决策 | 内容 |
|---|---|
| 形态 | 桌面先行，不做 Docker 网页版；同步任务可 offload 到服务器 Agent |
| 引擎 | 不用 rclone；五家云全部走官方 API / SDK 原生实现 |
| 技术 | Go 1.27 纯 Go（无 cgo）+ mygo Web 前端模式（React + Tailwind）+ SQLite（纯 Go 驱动） |
| 界面 | 后端逻辑借鉴 Pail，UI 层重写（Pail 只支持单个 S3，产品是多网盘）；专业项留着，默认收进高级/详情里，按能力表有无显示 |
| 同步安全 | 删除必先预览再确认；双向冲突绝不静默删（新版占名，旧版留“冲突副本”） |
| 密钥 | refresh_token、Secret Key 只存密文，日志不落明文 |

## V0.1 范围

- S3 + Dropbox 两家；浏览、上传下载、单向复制（Copy 先做，Mirror 带预览）
- 同步任务表（方向、源/目标、上次成功时间），跑之前出计划预览
- 双向同步简化版：规则定死，新版占名，另一版留冲突副本
- 同步任务可本机执行，也可 offload 到自部署的服务器 Agent（V0.9.0：定时调度、运行记录、失败重试、加密配置包下发；部署见 `docs/agent-deploy.md`）- 不做：Facebook / Instagram（后期只读导入）、Docker 网页版、40+ 云全量

## 快速开始

```sh
# 需要 Go 1.27+。本机工具链在 ~/tools/go/bin/go（go.dev 官方包）
export PATH=$HOME/tools/go/bin:$PATH

make tidy
make vet
make test
make build

# 桌面（mygo 窗口壳，失败时回落到本地 HTTP dev 壳）
./build/zy-drive-desktop --config-dir ~/.config/zy-drive

# Agent（无界面，自部署到你自己的服务器；Docker 与 systemd 部署见 docs/agent-deploy.md）
./build/zy-drive-agent --addr 127.0.0.1:8080 --config-dir ~/.config/zy-drive-agent
# 导入桌面导出的加密配置包（网盘 + 任务），口令交互输入或经 ZY_DRIVE_BUNDLE_PASSPHRASE
./build/zy-drive-agent import --file zy-drive-agent-bundle-ag-1-20261125-143000.json --config-dir ~/.config/zy-drive-agent

# CLI
./build/zy-drive ls s3://my-bucket/photos/
./build/zy-drive sync ./photos s3://my-bucket/photos/ --dry-run
```

> 二进制名随产品名：`zy-drive-desktop` / `zy-drive-agent` / `zy-drive`（2026-11-25 从 `mcm-*` 改名；旧的 `./build/mcm-desktop` 已失效，重新 `make build` 即可）。配置目录 `~/.config/zy-drive`（Agent 为 `~/.config/zy-drive-agent`）。

## Agent 一键部署（域名 + HTTPS）

服务器上跑 ZyDrive Agent、桌面经公网直连的最快办法：一个域名 + 一条脚本，其余脚本干。完整试跑方案见 [deploy/agent/DEPLOY-PLAN-v4-domain-https.md](deploy/agent/DEPLOY-PLAN-v4-domain-https.md)，脚本都在 [deploy/agent/](deploy/agent/)。

前置条件：Debian 12 服务器；一个子域名，DNS 里加 A 记录指向服务器公网 IP（Cloudflare 上须是 DNS-only，不能走代理，否则证书验证到不了 Caddy）；443 端口空闲（80 不动，留给别的服务）。

```sh
# 先在本地编好 Agent 二进制（make build），再从操作机上执行这两条。
# 域名换成你自己的，例如 agent.myahs.org；只填域名，不要带 https://、不要带端口。
SSH_OPTS="-i ~/.ssh/id_ed25519 -o BatchMode=yes -o StrictHostKeyChecking=yes"
RAW="https://raw.githubusercontent.com/luckzk/zy-drive/main/deploy/agent"

scp $SSH_OPTS build/zy-drive-agent root@<服务器>:/root/

ssh $SSH_OPTS root@<服务器> "cd /root && curl -fsSLO $RAW/setup-agent-https.sh && curl -fsSLO $RAW/install-zy-drive-agent.sh && curl -fsSLO $RAW/zy-drive-agent.service && bash /root/setup-agent-https.sh <你的域名>"
```

脚本按顺序做：前置检查（root、Debian 12、443 空闲、域名已解析到本机，不通过就停住明说）→ 没装 Agent 就装上（令牌只打印一次，立刻存进密码管理器）→ 装 Caddy → 写 Caddyfile（只走 443，证书经 TLS-ALPN-01 签发，80 全程不用）→ 验证 `https://<域名>/api/health` 与无令牌 401。已装过的重跑是安全的，令牌与归档密钥不会轮换。

跑完桌面配对：设置 → Agent，地址填 `https://<你的域名>`，令牌填安装时打印的那一个，点测试连接；然后在同步任务页点某任务的“推送到 Agent”即可。

> 注意：二进制是本地编好后 scp 上去的，不从 GitHub 下——快照推送不带二进制文件。Docker 部署仍见 [docs/agent-deploy.md](docs/agent-deploy.md)。

## macOS 应用图标（Dock / 菜单栏）

`make build` 只产出裸二进制，直接跑它时 Dock 显示通用图标——Dock 图标只存在于 `.app` 包里。拿到带图标的版本（Mac 上）：

```sh
# 1. 先生成图标 PNG（只跑一次；PNG 是二进制，推不上仓库，Mac 上必须本地跑）
#    需要先在 scripts/visual-check/ 里装好依赖与浏览器（见该目录 README）
node scripts/visual-check/export-logo-png.mjs
# 2. 打出 .app（需要 mygo CLI；没有就按提示装：go install github.com/egoist/mygo/cmd/mygo@v0.10.0）
make app
# 3. 把 build/darwin-arm64/ZyDrive.app 拖进“应用程序”，或直接双击启动
```

- Dock 图标：`mygo build` 用仓库根 `resources/icon.png` 做 `.app` 图标；缺了它 `make app` 会明确报错，不会静默打出默认图标的包。
- 菜单栏托盘图标：桌面启动时读同一份 `resources/icon.png`（`.app` 内是 `Contents/Resources/icon.png`，源码运行是仓库根那份），显示在屏幕顶部菜单栏；缺了它托盘只显示“ZyDrive”文字，不影响运行。
- 窗口内顶栏图标：应用窗口左上角的云是 `frontend/public/logo.svg`（用户提供的 SVG，构建时进 `frontend/dist`），与上面两处不是同一份文件；顶栏 logo 在 0.8.5 的 visual-check 里有断言（存在且可见）。

## 目录

```
cmd/desktop/   桌面入口（只组装）：应用层 + 本地 HTTP 开发壳，mygo 窗口接线见下
cmd/agent/     Agent 入口（只组装）：API + 调度器，无界面
cmd/cli/       CLI 入口：ls / cp / sync --dry-run
internal/app/      应用层：账号、挂载、浏览、传输、同步任务、事件（唯一业务编排入口）
internal/domain/   核心模型，不依赖任何其他包
internal/storage/  Provider 接口、能力表、注册表
internal/storage/providers/  s3（已实现）/ dropbox（占位）/ _template（新云脚手架）
internal/sync/     同步引擎：扫描、对比、计划、执行、冲突、基线状态
internal/transfer/ 传输引擎：队列、并发、限速、断点续传
internal/cache/    SQLite：节点缓存、path-ref 映射、游标、搜索、迁移
internal/auth/     OAuth、Token 刷新、密钥加密存取
internal/agentapi/ 桌面 ↔ Agent 协议：类型、服务端、客户端（两端共用）
internal/platform/ 公共层：HTTP 重试、OAuth、分片、调度（无业务状态）
internal/version/  应用版本、引擎版本、协议版本
frontend/          React + Tailwind（mygo Web 模式）
deploy/agent/      Agent Dockerfile + compose
```

## 依赖规则（违反即返工）

1. 界面不直连驱动：前端与桌面壳只能调应用层（`internal/app`）。
2. 上层不认厂商：同步、传输、搜索代码里不出现厂商判断；差异收进驱动与能力表。
3. 删除必预览；状态必落盘；密钥必加密；版本必协商（桌面与 Agent 先比协议版本）。

## 接入一家新云（7 步）

1. 复制 `internal/storage/providers/_template/` 改名，只实现核心接口与适用的可选接口。
2. 写能力表：定位方式、删除语义、分片参数、路径规则、限流参数，全部显式声明。
3. 接公共层：HTTP 重试与退避、OAuth 刷新、分片上传会话，禁止在驱动里另写一套。
4. 写账号设置页：该云特有字段只出现在自己的设置页组件里。
5. 注册表加一行；Mount 创建向导自动出现，不改向导代码。
6. 跑 `internal/storage/contracttest` 一致性套件：分页、空目录、同名文件、续传、Token 刷新、429 退避。
7. 补增量策略：有游标接游标，没有就声明全量刷新间隔。

## mygo 接线说明

桌面 UI 已按定版 Demo（2026-11-24 晚，方案 A）搬进真实前端：分组侧栏、按需 Inspector、双栏同步任务、右下角传输胶囊、Agent 列表。数据全部走 `mygo.Bind`，无 mock。`cmd/desktop` 当前是 mygo
窗口 + dev 壳回落：`cmd/desktop/mygo.go` 负责窗口、菜单、托盘与
`mygo.Bind`，Bind 目标是 `internal/app/bind.go` 的 `DesktopService`
（专用类型，避免 `*App` 的非 JSON 方法让 Bind panic）。TS 客户端
由 `mygo generate` 生成到 `frontend/src/mygo.ts`（配置见 `mygo.json`，
需 `mygo-runtime`）。无系统 webview（`mygo.WebViewAvailable()` 为
false，如无 WebKitGTK 的 Linux VM）、前端未构建或 `App.Run` 失败时，
回落到 dev 壳（`--dev-shell` 强制）：本地 HTTP 托管 frontend/ 并
暴露 `/api/health`，不崩进程。

```sh
npm install --prefix frontend   # 含 mygo-runtime
npm run build --prefix frontend # 产出 frontend/dist，mygo 窗口用它
./build/zy-drive-desktop --dev-shell # 不开窗口，只起 dev 壳
```

## 命名

项目已定名 ZyDrive，仓库 github.com/luckzk/zy-drive。

对外显示名 ZyDrive；机器标识统一成 `zy-drive`（mygo slug/identifier、配置目录 `~/.config/zy-drive`）；二进制 `zy-drive-desktop` / `zy-drive-agent` / `zy-drive`（2026-11-25 从 `mcm-*` 改名）。

## License（开源协议）

| 部分 | 协议 | 文件 |
|---|---|---|
| 核心：后端 Go（驱动、同步、传输引擎、Agent 客户端） | MPL-2.0 | 根目录 `LICENSE`，各源文件头 `SPDX-License-Identifier: MPL-2.0` |
| 界面：`frontend/`（React + Tailwind） | MIT | `frontend/LICENSE`，各源文件头 `SPDX-License-Identifier: MIT` |
| Pro 功能模块、License 激活验证、Agent 定时调度服务端 | 专有（不开源） | 私有仓库 `luckzk/zy-drive-pro` |

- Pro 功能不能只是公开仓库里的一个开关：Pro 代码放私有模块，核心通过接口调用它（见 `docs/monetization.md` 第 4 节）。
- Pro 尚未开售：免费 / Pro 分界线与定价待定，设计见 `docs/monetization.md`。
- 贡献代码即同意按对应协议开源（后端 MPL-2.0、前端 MIT），见 `CONTRIBUTING.md`。
