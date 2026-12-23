# File Provider 第一版实施状态（v0.73.0）

> 2026-12-17 用户下令开始实施。设计见
> `file-provider-architecture.md`，细分见
> `file-provider-implementation-plan.md`。本文记录代码落地
> 情况、与计划的出入、Mac 上待验清单。未推送，等用户下令。

## 已落地（VM 内可测部分全部完成）

| 工作包 | 落地情况 |
|---|---|
| WP-01 协议 | fpapi 协议按计划 §2 实现；DTO 在 Go（`internal/fpapi`）与 Swift（`ZyDriveFileProvider/Shared/DTO.swift`）各一份手写对齐，**未做 schema 代码生成**（出入见下） |
| WP-02 数据层 | 迁移 v79 五表（fp_domains/fp_items/change_log/change_consumers/change_feed_state/fp_staging）+ `internal/cache/fp.go` DAO + 单测 |
| WP-03 变更流 | `internal/changefeed`：发现器框架（自适应轮询见下、kick 合并、游标持久化、修剪）、OneDrive delta / Google Drive changes 共用 DeltaSource 接线、消费者 offset、anchor_expired |
| WP-04 fileops | `internal/fileops` 新包：列/下载/上传（哈希跳过、条件写、冲突副本、Stat+哈希兜底）/改名/删除/文件名规则。**界面 binds 与同步引擎未迁移**（计划 §1.3 允许的第一版临时接法，债记在此，P1 前抽取） |
| WP-05 fpapi | `internal/fpapi` 全接口：health/domains/root/children/item/changes/download/upload/mkdir/rename/delete/thumbnail/refresh/tasks/ack；鉴权、分页 token、任务模型+幂等、暂存登记与路径校验、并发上限、错误码表。mock provider 契约测试覆盖枚举/下载/上传/冲突副本/改名保 ID/删除墓碑/同名拒绝/原生只读/Pro 过期只读/路径穿越 |
| WP-06/07/08 Swift | `ZyDriveFileProvider/` 扩展+小助手。**2026-12-17 已在用户 Mac 用 swiftc 编译通过**（CLT Swift 6.0.3/SDK 15.2，arm64/macOS 14；appex 组装+ad-hoc 签名 verify 过），编译期 API 修正 6 处见该目录 README；未真机运行，M0 未做 |
| WP-09 打包 | `scripts/package-macos.sh`（自签、内层先签、zip+sha256）、`scripts/make-signing-cert.sh`、`scripts/install-macos.sh`（脚本安装主路径）、`docs/macos-install.md`；Makefile 加 `package`/`package-adhoc`，`make app` 不变 |
| WP-10 设置页 | 设置→挂载页新增「Finder 挂载（Pro）」组：OneDrive/Google Drive 每盘开关+状态词+Pro 标记、共享盘不做文案、Gatekeeper 放行提示、在 Finder 中显示、删除本地副本、重置 FP 数据；FUSE 组并存、同盘双开后端拦截（FUSE 已于 v0.73.9 移除） |
| WP-11 OneDrive | delta 发现器接线、懒枚举、暂存下载/上传、eTag 解析（itemFields 加 eTag/cTag）、`UploadConditional`（PUT If-Match，≤4MiB；大文件回退 Stat+sha1）、路径 400/非法字符/保留名校验 |
| WP-12 Google Drive | changes 发现器接线、ID 映射+同名共存后缀、原生文档只读物化（导出名带扩展名、保存报 read_only_native）、新建同名拒绝、headRevisionId 解析、条件写无真实前置条件→Stat+md5 兜底（Caps 如实声明 false）、403 限额映射 rate_limited |
| WP-13 Token 写回 | `oauth.TokenSource.SetOnRefreshed` + `storage.Config.OnTokenRefreshed`；OneDrive/Google Drive/Dropbox/Box/Drime 驱动接线；桌面与 Agent 共用 `mountRuntime` 写回加密 secret（失败不丢旧 token、只记日志） |
| WP-14 收尾 | 本文档；故障注入 VM 部分由契约测试覆盖（任务失败态、anchor 过期、路径穿越），Mac 部分待真机 |

Pro 接线：公开仓库只有接口（`internal/app/progate.go` 的
`SetProChecker`/`ProEntitled`）与 UI 入口；默认未购状态，
`ZYDRIVE_PRO_DEV=1` 为本机测试解锁（不持久化）。Pro 过期
已开启 domain 转只读（写接口 `pro_expired`），续费自动恢复。

描述符/暂存落点：daemon 同时写 App Group 容器与扩展自身
容器两处描述符（0600，含回环 token，阶梯①），暂存用第一个
可写候选。哪一级真能用由 M0 干净 Mac 验证定。

## 与计划的出入（明说，不默默欠）

1. WP-01 未做 schema 代码生成：Go/Swift DTO 手写对齐，
   改协议必须同批改两边（计划 §0 规则保留）。
2. WP-04 只抽了 fpapi 用的 fileops，binds/同步未迁移。
3. ~~children 未接浏览缓存~~（2026-12-19 晚已接目录元数据
   缓存+预取，见文末节）；大目录分页是列完再分页，不是
   流式分页。
4. OneDrive 条件写只覆盖 ≤4MiB 简单 PUT；大文件 Stat+sha1
   兜底，竞态窗口存在（计划 §8.1 已预告）。
5. Google Drive 无条件写（files.update 无文档化 If-Match），
   Stat+md5 兜底。
6. 信号合并在 daemon 侧 1s 节流合并后调桥 `signal`
   （2026-12-18 由 5s 尾随 debounce 改：首个变更 1s 内
   发信号，窗口内合并，持续变更不无限推迟）。
7. 诊断导出按钮（计划 §12.1）未做，P1 补。

## 编译机冒烟结论（2026-12-17，macOS 14.8.7，不算 M0）

- 宿主 app 组装成功：VM 交叉编译桌面（mygo 无 cgo）+ 前端 dist
  进 `Contents/Resources/frontend/dist`（桌面已加 bundle 内查找，
  此前打包版无 UI 回落 dev shell）+ appex 注入 PlugIns + 小助手
  Helpers + 桥 dylib Frameworks，ad-hoc 签名
  `codesign --verify --deep --strict` 过。
- **pluginkit 发现**：`pluginkit -a` 注册后扩展出现在
  `com.apple.fileprovider-nonui` 列表，`-e use` 后带 `+` 启用标记
  （~/Applications 与 /Applications 均可）。
- **小助手调用结论（关键）**：裸命令行小助手与
  `Contents/Helpers` 内独立 .app（即使 bundle id 与宿主相同）
  调 add/remove/getDomains 均报「找不到有效文件提供者」；
  只有含扩展的宿主 App **主进程**调用成功（list/register/
  remove 实测 ok）。已改架构：Swift 桥 dylib
  `libzydrivefp.dylib`（`Helper/Bridge.swift`）由桌面 Go 进程
  purego dlopen 进程内调用，小助手降为诊断工具。
- 桌面在编译机启动正常（mygo 窗口，测试 config 目录）；
  无真账号，未验设置页开开关注册 domain 与枚举。
- **自签未成**：openssl 自签证书导入专用钥匙串后 codesign
  报找不到 identity（证书未受信任，`add-trusted-cert` 需 GUI
  交互，SSH 做不了）。证书与 .p12 备份在编译机
  `~/zydrive-fp-build/`（密码文件同目录 600，**须用户挪进
  密码管理器并离线备份**）；用户在编译机 GUI 跑
  `scripts/make-signing-cert.sh` 或给证书开代码签名信任后，
  重签即得自签包。本次 M0 包为 **ad-hoc 签名**，身份不稳定，
  只作 M0 验证用。
- M0 包：`ZyDrive-0.73.0-macos-arm64.zip`
  sha256 `d60521c23e359fa24f86f032d750ced9e9453ff3a823c91dce33e6369610a617`，
  编译机 `~/zydrive-fp-build/release/` 与 VM `release/` 各一份
  （本地产物，不进推送批次）。使用机清单见
  `file-provider-m0-checklist.md`。

## 编译机无账号实测（2026-12-17 晚，用户授权操作编译机）

- 清理冒烟残留后只留 `/Applications/ZyDrive.app` 一份；
  ad-hoc 签名 verify 过，pluginkit 扩展已发现且带启用标记。
  **注意**：`codesign --deep` 重签会剥掉 appex 的
  entitlements，必须内层先签（appex 带 Extension.entitlements、
  dylib/helper、最后 app 带 App.entitlements）。
- app 启动正常（进程在、菜单栏在；SSH 启动窗口未到前台，
  无辅助功能权限无法 GUI 自动化，窗口观感待用户 GUI 确认）。
- 种子测试 domain（假 OneDrive mount + fp_domains state=on）
  验证：启动后 fpapi 回环监听、描述符双落点
  （App Group 容器 + 扩展容器 Data/，均 0600）、
  health/domains/root/changes 200、坏 token 401 人话、
  children 无账号时原报 500 internal，已修错误映射为
  auth_expired（「未能加载/重新授权」类）。
- **domain 注册成功但 user-disabled**：fileproviderctl dump
  显示测试 domain（FP测试盘）已注册、root 在 App Group
  容器，但状态 user-disabled、supports enumeration 0，
  CloudStorage 无条目、扩展进程未被拉起。pluginkit 启用
  标记不等于系统设置里的 File Provider 开关——须用户在
  编译机 GUI 系统设置打开 ZyDrive 的 File Provider 开关后，
  才能验边栏/枚举/扩展进程。
- 修复：InitFileProvider 启动时重新注册已开启 domain
  （idempotent add，更新/重装后边栏自恢复，M0 更新保留项），
  描述符先写再注册。

## 编译机真账号实测（2026-12-17 晚，fpapi 直测）

用户使用机配置已装入编译机（zip 已删，DB 备份
`app.db.pre-fp-test`）；OneDrive 用 sp@sdyun、Google Drive
hub@inc.mba。开挂载无 GUI 入口，种子 fp_domains state=on
后重启走 InitFileProvider 注册（与 GUI 开关的差别：未走
SetFPEnabled 的 Pro/授权前置检查（当时含 FUSE 双开拦截，v0.73.9 已删），fp_enabled 标志未写）。
两 domain 均已注册但 **user-disabled**（系统设置 File
Provider 开关未开，待用户 GUI 打开）；CloudStorage 只有官方
OneDrive 的「OneDrive-个人」，与 ZyDrive domain 共存无冲突
迹象（官方端是否同账号未确认，测试写入经 fpapi 直达云端，
未把官方同步当扩展行为）。

fpapi 真账号全流程（只用自建「ZyDrive挂载测试」目录，
测完已删）：

- **OneDrive 全过**：根枚举 17 项、建目录、上传新建、同名
  409、下载物化内容一致、修改上传、陈旧 baseVersion 触发
  冲突副本（原文件不覆盖）、改名保代理 ID、移动、changes、
  删除。
- **Google Drive**：根枚举、建目录、上传新建、同名 409、
  下载、改名保 ID、移动、changes、删除过；修改上传与
  冲突副本先失败，根因两条（均已修并部署编译机）：
  1. 改名后 fp_items.ref 残留旧路径（OneDrive Ref 是显示
     路径但 IDBased=true）→ 后续移动 404。修：改名后
     Stat dst 刷新 Ref/StableID/Version。
  2. 已有文件上传传裸文件 ID，Drive 驱动当根目录文件名，
     在云端根目录误建以 ID 命名的文件、原文件未更新。
     修：上传 ref 改 parentRef+name。误建文件已清理（回收站）。
- Drive 修改/冲突复测被编译机代理中断：小火箭
  127.0.0.1:1082 connection refused（app 配置走该代理），
  两家枚举 500、changefeed delta 同因报错（delta 轮询本身
  已在跑）。待用户重启小火箭后复测 Drive 修改+冲突，
  并在系统设置打开 File Provider 开关验边栏/扩展进程/
  Finder 枚举。原生 Google 文档在根+一层未找到，未验。
- 2026-12-17 23:15 复测（小火箭已重启）：代理恢复，
  OneDrive 枚举 17、Google Drive 枚举正常；Drive 修改
  上传+下载 v2 一致过；冲突时原文件保住 v2，但冲突副本
  落到云端根目录且以文件 ID 命名（不在测试目录），
  疑似部署二进制未含 fpapi parentRef+name 修复，待新版
  二进制部署后复测确认。根目录已有数个同类冲突副本
  残留（测试产物，未删，等用户确认）。
- **domain 启用根因（2026-12-17 23:20 实测）**：appex
  Info.plist 缺 `NSExtensionFileProviderSupportsEnumeration`
  → fileproviderctl dump `supports enumeration: 0`，
  domain 注册后 user-disabled、边栏无条目、系统无弹窗。
  补键后重签重启：supports enumeration: 1，CloudStorage
  出现 `ZyDrive-sp@sdyun`、`ZyDrive-hub@inc.mba` 复制型
  domain（FPFS root 已建），但仍 user-disabled
  （FP -2011 domainDisabled），须用户在系统里启用：
  macOS 15+「通用 → 登录项与扩展 → File Provider」；
  macOS 14 登录项页无扩展区（用户截图实证），走
  「隐私与安全性 → 扩展 → File Provider」或 Finder
  边栏「位置」勾选。ad-hoc 签名+App Group 无 profile
  未阻止 domain 注册与复制型 root 建立；pluginkit 扩展
  已 elected（+）。
- **状态词假阳性已修**：桥 list 返回系统 userEnabled，
  GetFPStatus 以系统状态为准，未启用显示
  `system_disabled` + 按 macOS 版本的启用引导；设置页
  文案改双版本口径。新桥 dylib 已在编译机编译通过
  （userEnabled 属性名核实），新版桌面+前端已部署编译机
  （2026-12-17 23:39，签名 verify 过，边栏两条目保留）。
- 新版复测 Drive 全过：枚举、修改上传、下载 v2 一致、
  冲突副本正确落测试目录（命名正确、内容 v3）、
  原文件保住 v2、清理完成。原生文档根目录无样本未验。
  domain 仍 user-disabled、扩展进程未拉起，等用户在
  系统里启用后验 Finder 枚举/物化。

## Mac 上待用户做的事（按会话）

1. ~~编译扩展~~ **已完成**；~~组装宿主 app~~ **已完成**
   （2026-12-17，见上）；剩使用机 M0 干净机七项。
2. **M0 干净机七项**（架构 §8.3）：自签包下载放行、FP 开关
   出现、addDomain、AMFI、App Group、共享 Keychain/描述符、
   更新保留。定回退阶梯落点；全灭触发决策门再议付费账号。
3. **M1**：OneDrive 占位符/懒枚举/下载进度/远端新建 60s
   出现、设置页开关与引导；个人/工作账号各一（如有）。
4. **M2**：OneDrive 新建/改名/删除/冲突副本/哈希跳过/改名
   不重下/Token 刷新后重启；Google Drive 枚举下载/原生
   文档只读/同名双开/新建同名被拒。
5. **M3**：Google Drive 写入/冲突、退出桌面行为、重授权
   恢复、故障注入（杀 daemon/断网/睡眠/磁盘满）。
6. 真账号核实：OneDrive If-Match（个人/工作）、Google
   Drive 750GB 限额文案、ETag/headRevisionId 实际返回。

测试时解锁 Pro：启动前设环境变量 `ZYDRIVE_PRO_DEV=1`。

## 验证结果（VM）

- `go build ./...`、`go vet ./...`、`make lint`（含
  golangci-lint，PATH 补 `~/go/bin`）全过。
- 新增单测：cache FP DAO、changefeed、fileops 文件名、
  fpapi 契约、oauth 写回回调；`internal/app` 全量测试过。
- 前端 `npx tsc -b`、`npm run build` 过；`mygo generate`
  已跑（mygo.ts +66 行）。
- Swift 源码 2026-12-17 在用户 Mac 编译通过（见上表），
  打包脚本只过 `bash -n`。

## 变更轮询策略（2026-12-18，用户多轮定版）

- 统一 30s 轮询（无 5s 活跃档）：每盘独立相位错峰
  （mount ID 哈希相位），无 Finder 活动 30 分钟后降
  60s。打开挂载文件夹（root/children 枚举）立即 kick
  一次当前盘增量（异步不阻塞枚举、2s 合并、退避
  优先）；变更信号 1s 节流合并后 signal Finder。
  Touch（物化/写）只记活动不 kick。
- 两条准入通道互不阻塞：首次基线（空游标）独立名额
  1，日常增量并发上限 2；新增盘首次不挡其他盘增量。
  通道内枚举 kick 为优先等待者，跳过排队的普通轮询
  （退避仍优先于 kick）。
- 分页让行：OneDrive/Google Drive/Dropbox 驱动新增
  DeltaPage 分页接口（中间游标可持久化，Delta 仍全量
  排空供持续同步）；changefeed 逐页落盘游标，单盘
  分页满 5s 且有盘排队时释放名额让行、排到队尾续跑，
  大盘不饿死小盘。单页请求超时 30s（非分页驱动整轮
  60s），超时释放名额走退避（失败 30s 起翻倍、429 类
  60s 起、上限 5 分钟），已完成页游标不回退。
- 结构化日志：每轮一行 `[fp-poll] level= mount= kind=
  lane=incremental|baseline kick= queue= dur= pages=
  changes= result=`，空轮询 debug，变更/慢请求 >5s/
  长排队/错误退避 info（unknown mount 未就绪重试
  debug）。每 5 分钟一行 `[fp-poll-summary]`（各盘
  轮次/平均耗时/最大排队/变更/错误 + 当前并发）。
  桌面此前无日志文件体系（只有 stderr），新增落点
  `~/.config/zy-drive/logs/desktop.log`（标准 logger
  双写、启动时 >10MB 轮转 .1、0600）。
- 单测：间隔策略、错峰相位、并发上限、大盘分页不
  饿死小盘、首次通道不挡增量、kick 优先、单页超时
  释放+退避、日志与汇总格式；changefeed/fpapi/三家
  驱动测试+vet 过。未升版本、未推送。
- 已部署编译机（交叉编译桌面二进制 rsync 增量传输、
  替换重签重启，签名 verify 过）：app 运行中，两
  domain 边栏条目保留，desktop.log 已见真实轮询行
  （OneDrive 约 30s 一轮 dur 0.4–2s、Google Drive
  dur 约 1.1s，queue=0s）。云端变更到 Finder 显示的
  端到端时延待用户启用 domain 后测。

## 常驻 helper（2026-12-18，用户下令开搞，P3 提前）

挂载后台（fpapi + changefeed + descriptor）拆到登录项
常驻进程 `zydrive-fpdaemon`（`cmd/fphelper`，打包进
`Contents/Helpers/`），桌面退出后 Finder 挂载照常
下载/上传/刷新。

- **注册方式：LaunchAgent plist**（`~/Library/LaunchAgents/
  com.luckzk.zy-drive.fphelper.plist`，RunAtLoad +
  KeepAlive 仅非正常退出 + ThrottleInterval 10s 防崩溃
  循环），不用 SMAppService：无付费账号自签/ad-hoc 下
  SMAppService 注册不可靠（要正规签名 bundle），
  LaunchAgent ad-hoc 可用、app 更新后 plist 指向 bundle
  内新二进制自动生效。与架构 §10.1 原稿的偏差记在此。
- **协调**：helper 写 `<configDir>/fp-helper.json`（0600，
  pid/控制端口/fpapi 端口/版本/控制 token），控制 API
  health/reload/shutdown（回环+token）。桌面启动探测：
  健康且版本一致→桌面不启内嵌 fpapi/feed（helper 为
  挂载真相）；版本不一致→关旧拉新（domain/占位符是
  系统的，不受影响）；拉不起来→回退内嵌，设置页状态词
  如实显示。domain 注册/注销仍在桌面主进程（桥），
  开关操作后桌面通知 helper reload（feed 启停+
  descriptor 重写+signal）。
- **并发**：同开同一 SQLite（WAL + busy_timeout 5s，
  既有）；token 写回加跨进程文件锁
  （`token-refresh.lock`，锁内重读 blob），防桌面/helper
  双刷互覆。残余风险：两进程同用旧 refresh token 并发
  刷新时靠服务商宽限/失败重试，写回本身已串行化。
  fp_items/change_log 写入方唯一（helper；回退内嵌时
  桌面），桌面只读状态。
- **设置页**：挂载节新增「挂载常驻后台」开关，默认开
  （只在有 FP domain 开启时才运行，没开挂载的用户零
  成本）；关=停 daemon+删 LaunchAgent+回退内嵌。状态
  文案以探测结果为准（运行中版本/未运行原因/内嵌
  托管），Toast 通知。
- helper 只加载 FP 已开启的盘（LoadFPMounts），无关盘
  卡死不拖 daemon；5 分钟自检 reload + 开关被关自动
  退出。Pro 判定与桌面同源（ZYDRIVE_PRO_DEV 经 plist
  环境变量透传，正式 License 接线时两进程同查）。
- **编译机实测（2026-12-18）**：新版桌面+daemon+前端
  部署重签 verify 过；桌面启动自动装 LaunchAgent 拉起
  helper（日志 `desktop embedded runtime off`），轮询
  由 helper 推进；杀桌面后 helper 独立存活，fpapi
  health/root 枚举 200，轮询日志继续；重开桌面同 pid
  单 helper 不双跑；kill -9 helper 后 launchd 自动拉起
  新 pid、descriptor 更新、health 恢复。扩展进程已在
  跑（用户已在系统启用），Finder 枚举/物化端到端仍待
  用户 GUI 确认；helper 进程 signal Finder 是否成功
  已加首错日志，待日志实证。开关关回退路径单测覆盖，
  GUI 实测待用户。
- 单测：开关默认/持久化、plist 内容、控制握手、版本
  不匹配回退、禁用不接管；app/fpapi/changefeed/cache
  全量 + vet + 前端 tsc/build 过。未升版本、未推送。

## Dropbox 接入 + 日志脱敏（2026-12-18，用户下令开始做）

Dropbox 为 Finder 挂载第三家（P1 首位），复用
fpapi/fileops/changefeed：

- **驱动**：Caps 开 `SupportsFileProvider` +
  `SupportsConditionalWrite`；`Node.Version` = rev；
  `UploadConditional` = WriteMode.update{rev} +
  autorename:false + strict_conflict:true（单次上传与
  会话 finish commit 两路），rev 不符/文件已删返回
  ErrConflict，**不产生 Dropbox 的 conflicted copy、
  不静默覆盖**，FP 层转自有冲突副本。同名：路径大小写
  不敏感，挂载层 checkSameName 拒绝新建同名（409），
  Dropbox autorename 全程关闭，不会自动改名。删除进
  Dropbox「已删除文件」（30 天可恢复），无回收站列表
  接口，挂载里不显示回收站（设置页文案已写明）。
  上传分片沿用会话（4MiB chunk、>150MiB 会话、断点
  续传 UploadResumable 不变；条件写大文件走会话
  finish commit 带 mode）。token 写回此前已接。
- **变更**：changefeed 新增 longpoll 唤醒——DeltaWaiter
  盘（Dropbox）游标建立后持有 list_folder/longpoll
  （120s，notify 域名不带 Authorization 头的既有修复
  不变），云端变更秒级触发增量轮，不再等 30s 轮询；
  无变更超时重等不烧增量轮；kick 可打断等待；等待
  失败回退一轮轮询计时防热循环；等待不占增量名额。
  游标失效（Dropbox reset/Drive invalid token/OneDrive
  resync）清游标下一轮重建基线，不再永久退避（连接
  reset 不误判）。fpapi changes 上sert 跟随父目录
  （远端移动 delete-old+upsert-new 同 stable ID，
  代理 ID 不变、parent 更新）。
- **哈希跳过**：fileops HashFile 新增 Dropbox
  content_hash（4MiB 分块 SHA-256 串联），未改保存
  不发请求。
- **设置页**：挂载组文案加 Dropbox（含删除去向）；
  开关由 Caps 自动出现。能力矩阵表 E 新增 Finder
  挂载行。
- **日志脱敏**：新包 `internal/logredact`，桌面与
  fphelper 的标准 logger 输出（stderr+desktop.log）
  全量经脱敏 writer：URL 查询/fragment 参数全值打码
  （保留 scheme/host/path/参数名）、userinfo、长不透明
  路径段、Authorization/Cookie/X-Api-Key 头、JSON/表单/
  冒号形态 token/secret/password/cursor 等键、裸
  Bearer/JWT；普通行（含 [fp-poll]）逐字节不变。
  changefeed 错误入库（SetFeedState）同步脱敏。残余
  （同日后续收口，见下节）：存量 desktop.log 可能已有
  旧 delta token（建议删旧日志）。
- **单测**：Dropbox 驱动 FP 契约（Caps/rev/条件写
  单次+会话/冲突不覆盖/墓碑）、fpapi Dropbox 形态
  契约（路径 ref 枚举/物化/修改/冲突副本/改名保 ID/
  大小写同名 409/远端移动+删除墓碑）、changefeed
  longpoll 唤醒与游标失效、content_hash、logredact
  20 组脱敏+15 条不变行。changefeed/fileops/fpapi/
  dropbox/logredact/app 测试 + vet + golangci-lint
  （相关包）+ 前端 tsc/build 全过。未升版本、未推送。
- **编译机部署（2026-12-18）**：新桌面+fpdaemon+前端
  经 s22871 中转传输（临时服务已清理）、替换重签
  verify 过、helper 与桌面重启正常；种子 zk-dropbox
  domain 后重启注册成功，CloudStorage 出现
  `ZyDrive-zk-dropbox`，descriptor 含该 domain；
  OneDrive/Google Drive 轮询不受影响。**真账号
  fpapi 全流程被代理挡住**：编译机小火箭 127.0.0.1:1082
  到 api.dropboxapi.com / notify.dropboxapi.com 持续
  5s 超时（content.dropboxapi.com 与 www.dropbox.com
  通，graph 通），枚举/增量均 Service Unavailable
  并按退避重试。须用户在小火箭给 dropboxapi.com 加
  代理规则（DOMAIN-SUFFIX,dropboxapi.com,PROXY）后
  复测；测试脚本留在编译机 `/tmp/fp_dropbox_test.py`
  （枚举/建目录/上传/同名 409/物化/修改/陈旧 rev
  冲突副本/改名保 ID/longpoll 时延/changes/删除
  清理，只用自建测试目录）。系统启用仍等用户 GUI
  （边栏条目已在，点启用后验 Finder 枚举）。

## 日志脱敏残余收口（2026-12-18，同批次）

上一节记下的残余逐处核实后全部收口（均真实存在）：

- **agent 二进制**：`cmd/agent` 入口标准 logger 经
  logredact writer（journald/日志文件同桌面口径）；
  import/list 等子命令的 fmt 用户输出不经脱敏、不误伤。
- **cli 二进制**：`cmd/cli` 本身不用标准 logger（结果走
  fmt），但它调用的 provider 库走标准 logger、且
  `fatal` 错误行直出 stderr（S3 错误可带预签名 URL/
  Authorization）——两者均脱敏，ls 结果输出不变。
- **mpv 日志**：mpv 子进程 stdout/stderr 原直写
  `/tmp/zydrive-mpv.log`，mpv 会把打开的回环播放 URL
  （`/preview/<32 位 hex token>`）回显进日志、文件活过
  会话。现经 logredact writer 落盘（双流共用一个
  writer 防行交错，cleanup 时 Flush 尾行）；为此
  logredact 新增规则：URL 路径段纯 hex ≥32 位打码
  （Drive ID 是 base64url、文件名带点/前缀、UUID 带
  连字符，均不受影响，单测覆盖）。
- **三处 DB 错误文本**：在 cache 层统一入库前 Redact
  ——continuous watchstate `last_error`、fp domain
  `LastError`、sync run `error`（含 run_items 逐项
  error、run_details 进度 JSON 里的日志行/lastError/
  失败项、MarkInterruptedRuns 的 reason）。同形态相邻
  三处一并收口：change_feed_state `last_err`（原仅
  changefeed 调用点脱敏，现 cache 层兜底，幂等）、
  fp_staging `error_message`（insert+update）、
  transfers `error`（vault 密封前脱敏）。**功能性
  token 本体不动**：watchstate/feed 的 cursor（delta
  恢复令牌）、fp domain token 照常入库，只脱敏错误
  文本；调用方结构体不被改写。
- **单测**：cache 入库脱敏全覆盖（秘密不落库、游标/
  token 原样、普通错误逐字节不变）+ agent/cli 入口
  接线 + mpv fake 子进程回显 URL 落盘打码 +
  logredact hex 路径段与不变行。相关包测试 + vet +
  golangci-lint 过。未升版本、未推送、未部署。
- **仍残余**：存量文件不回溯——旧 desktop.log、
  /tmp/zydrive-mpv.log、agent journald 旧日志、以及
  DB 里此前已入库的错误文本（watchstate/fp domain/
  runs 等旧行）可能仍含旧 token；新写入已全脱敏。
  旧日志建议删除；DB 旧行随下轮运行被新值覆盖
  （runs 历史行不覆盖，token 多为已过期 delta/
  预签名，如需可手动清）。界面层内存中的错误文本
  （进度面板 lastError 等）未脱敏——只活在进程内、
  不落盘，落盘副本（run_details）已脱敏。

## 图标修复（2026-12-19 晚，用户截图）

- **根因**：`export-logo-png.mjs` 第 2 步视口误写 1024x723，
  `resources/icon.png` 实为 1024x723 非正方形，被 mygo 拉进
  方形 .icns/Dock 槽位横向压扁。已修脚本：icon.png 1024x1024
  画布、云朵 820x579 居中（宽约 80%，实测内容 804x563 居中）；
  新增 `resources/tray-icon.png` 64x64（云朵 60x42 近满幅）供
  菜单栏，`cmd/desktop/mygo.go` 菜单栏去掉 Title 只留图标
  （ToolTip 保留），tray 图标缺失回退 app 图标。
  `package-macos.sh` 注入 tray-icon.png 并校验 icon.png 正方形
  （sips），`make check-icon` 同校验；`.gitignore` 补 tray 图标。
- **验证**：脚本重跑三图尺寸正确；本地 PIL 生成 icns 档位
  16@2x/32@2x/128/128@2x/256/256@2x/512/512@2x 齐全；
  `go vet ./cmd/desktop/`、`make check-icon`、`bash -n` 过。
  打包机已换装正方形 icon.png/tray-icon.png/AppIcon.icns
  （iconutil 本地生成）并分层重签，`codesign --verify --deep
  --strict` 过、扩展 pluginkit 注册仍在。桌面未重启（目录缓存
  任务并行部署中）：菜单栏去字与 Dock 新图标随下一次桌面
  二进制部署/重启生效，部署时须带上新 icon.png/tray-icon.png。

## 目录元数据缓存 + 预取（2026-12-19 晚，用户实测提出）

用户首次打开顶层下一层文件夹不立即打开——懒枚举下本地
没存目录，children 现调 API。本批补齐：

- **本地存目录元数据**（迁移 v81 `fp_dir_cache`）：每盘
  文件夹完整 children 列表落本地（子项即 fp_items 行，
  含名称/大小/时间/类型/父级/缓存时间）。枚举优先返回
  缓存（stale-while-revalidate：先给缓存、后台刷新后
  signal Finder），无缓存才同步等 API；`cached` 字段
  如实返回。刷新做对账：枚举型子项消失即墓碑，
  materialized/pinned 不动（可能是未传完的本地文件）。
- **失效**：changefeed 新增 OnEntries 钩子，远程 delta 与
  本地 FP 操作（RecordLocal）同批精准标记受影响父目录
  stale 并排后台刷新；TTL 10 分钟兜底。
- **后台预取循环**：挂载开启后从根广度优先预取目录
  元数据，60s 种子循环补 stale/过期/未缓存前沿（重启
  续跑）。**2026-12-21 用户指出限深 6/每盘 2000 文件夹
  /50000 项是「获取一半数据」，已全部去掉：全树完整
  预取，不限深度/数量**；节奏（单 worker+150ms）、
  省电暂停、点击优先只影响速度不影响完整性，大盘
  耗时长如实显示进度（设置页已缓存/已知待获取/全部
  已缓存，日志每 50 文件夹带 queued）。唯一熔断是
  异常环路（文件夹指向自己上级）：跳过该分支并写
  日志+设置页警告，不静默截断。队列加索引防大盘
  入队 O(n²)。单测覆盖 12 层深链、2100 文件夹全暖
  且 pending 归零、环路熔断、种子续跑前沿。实测发现
  已删远端文件夹会让整盘暂停 30s/个，改为墓碑跳过
  不暂停。编译机部署（桌面+fpdaemon+dist、分层重签、
  扩展启用与三盘条目在、接电源）：缓存文件夹
  134→165→196 持续推进，已知最深 8 层（超旧限深），
  死文件夹秒级墓碑；全树暖完耗时待日志汇总。与增量共用预算口径：后台预取在 delta 轮次
  在飞、挂载退避（429 优先）、电池供电、30 分钟无
  Finder 活动时暂停；单 worker 串行 + 150ms 节奏；
  错误退避 30s 起（429 类 60s 起）翻倍至 5 分钟。
  电源状态 darwin `pmset -g batt`（缓存 1 分钟），
  探测失败按接电源算不误停。
- **点击优先**：枚举某文件夹时该目录 stale 刷新最高
  优先级插队，其子文件夹预取其次（打开一层暖下一层），
  后台 BFS 最低；队列内同目录合并升级优先级，阻塞的
  后台任务不挡用户任务。
- **文件内容不预下载**：物化仍按需/用户固定。设置页
  挂载节文案如实说明只存目录信息；每盘显示目录缓存
  文件夹数/项数/约占用，可「清除目录缓存」（保留
  materialized 项与祖先文件夹的代理 ID）。
- **日志**：`[fp-cache]` 枚举 miss/stale/慢行、预取进度
  （每 50 文件夹）、暂停退避；每 5 分钟
  `[fp-cache-summary]` 含命中率与平均枚举耗时。
- **测试**：cache DAO（往返/stale/统计/清除保留）、
  fpapi（miss→hit 不再调 API、SWR 失效刷新+signal、
  TTL、 BFS 无枚举自暖二层、优先级与深空闲/退避
  策略）新增；既有契约测试回收站恢复/替换枚举改为
  按 Finder 信号重枚举轮询（SWR 语义）。cache/
  changefeed/fpapi/app 测试、vet、make lint、前端
  tsc/build 全过。未升版本、未推送。
- **打包机实测（2026-12-19 晚）**：新桌面+fpdaemon+前端
  +新 icon.png（1024×1024）/tray-icon.png 一并部署，
  分层带 entitlements 重签（appex entitlements 在、
  pluginkit 扩展 0.73.0 启用标记在、CloudStorage 三盘
  条目在），桌面重启后菜单栏去字/Dock 新图标随新二进制
  生效（GUI 观感待用户确认）。迁移 v81 自动应用。
  打包机当时**电池供电**，后台 BFS 预取按省电策略
  暂停（策略生效证据）；点击优先通道照常：fpapi 直测
  三盘根目录首次 515–1246ms（miss 调 API）→ 二次
  21–34ms（cached=true）；二层文件夹首次 471–612ms
  → 二次 17–27ms。枚举顺带暖下一层，数十秒内已缓存
  21 个文件夹/273 项。接电源后后台 BFS 应自动续暖
  全树，`[fp-cache-summary]` 命中率待用户 10 盘测试
  时一并看。

## 桌面 SIGTRAP 崩溃取证（2026-12-22）

- 2026-12-22 00:36:43 v0.73.6（pid 87421，12-21 22:32
  启动）EXC_BREAKPOINT/SIGTRAP，故障线程 JSC Heap
  Collector Thread，栈顶 raise ← runtime.raise_trampoline
  ← runtime.asmcgocall（旧版符号化）；desktop-stderr.log
  无 Go fatal/panic 文本（fd2 捕获已生效），desktop.log
  崩溃前后无异常，fpdaemon/扩展/三盘挂载不受影响，
  轮询持续。桌面已于 07:11 重新打开，helper 单实例。
- 同签名已 4 次：12-18 15:24/22:51（v0.73.0）、
  12-20 09:04（v0.73.3）、12-22 00:36（v0.73.6）。
  早于目录全树预取/自定义下拉/license A 期，与
  App.agents 竞态无关（无 fatal 文本）。定性：Go
  runtime 与 JavaScriptCore 信号机制（JSC VM traps 用
  SIGUSR1+SIGTRAP）相互作用的推测，未证；吞 SIGTRAP/
  SIGUSR1 会破坏 JSC trap，不做。
- 仪器化：crashlog.Open 加 debug.SetTraceback("crash")，
  下次死亡先把全 goroutine 栈落 desktop-stderr.log。
  本地已改+crashlog 测试/vet 过，未升版本未推送；
  部署随下一批整包（桌面+dist+fpdaemon 一起换），
  本次未单独替换二进制（本地交叉编译与已装包大小/
  构建方式不一致，防降级）。
