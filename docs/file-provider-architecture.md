# File Provider 架构设计：ZyDrive 的挂载方式

> 状态：设计稿，2026-11-30。只设计、不写代码。用户 2026-11-30 已拍板“尝试下”，
> 先出整体架构给用户过目；同日用户又定：原型暂不做，先继续完善文档
> （§9 的原型范围是启动时的范围，不代表现在开工）。
> 本文档不发版、不升版本号、不改任何代码。
>
> 修订（2026-12-17，用户确认）：保持一盘一个 domain、中转架构不变；
> 单个 ZyDrive 入口聚合各盘的方案已考虑并否决（§4.1）。同日并入七项
> 优化：变更流分发层（§5）、控制面/数据面分离（§2.3、§6.2、§6.3）、
> 代理 ID 身份（§3.2、§5.5）、懒枚举（§5.3）、统一文件操作服务层
> （§3.4）、条件写与哈希跳过（§6.3、§6.4）、常驻 helper 预留（§10.1）。
> 其中变更流分发层取代旧稿“FP 复用 `cursors` 表同一个键”的写法——
> 持续同步与免重扫增量上线后，游标已绑基线、按任务消费，共用会互相
> 吞变更。
>
> 修订二（2026-12-17，用户决定）：**第一版做 OneDrive + Google Drive
> 两家挂载**，取代旧稿「原型先接 Dropbox 一家」。Dropbox 顺延到
> P1 首位（紧随第一版、其余各家之前）。旧稿选 Dropbox 的理由
> （路径型 ref 简单、longpoll、无原生文档陷阱）保留在 §9.2 作历史
> 记录；改的原因是用户决定先覆盖这两家，代价是第一版就要啃 ID 型
> ref、原生文档只读、OneDrive token 轮换三件硬事，§9.2/§9.3 已按
> 新口径重排：OneDrive 先行、Google Drive 紧随。实施细分见
> `docs/file-provider-implementation-plan.md`。
>
> 修订三（2026-12-17，用户决定四项）：① Google 共享盘第一版不做；
> ② Drive 新建同名文件拒绝（不允许靠 Finder 新建出同名共存）；
> ③ Pro 过期后已开启 domain 保留只读（§9.6）；④ **不开 Apple
> Developer Program**——无 Developer ID、无公证、不进 Mac App Store，
> 分发走自签签名 + 用户手动放行 Gatekeeper，用户明确接受
> 「无法验证开发者」拦截、认为不影响卖订阅。④ 的真正风险不在
> Gatekeeper 提示，而在受限 entitlement 无 provisioning profile
> 授权时扩展能不能被系统发现/加载，验证提前到 M0 第一件事，
> 回退阶梯见 §8.3，决策门在 M0 结束（§10.2）。
>
> 写作规则：所有“现状”描述都对照代码核实过（来源见文内引用与附录 B），
> 没核实的东西一律标 **待核实**，需要用户拍板的标 **需用户定**，
> 不把没核实的东西写成定论。许可证红线见 §10.5。

## 0. 一句话与结论先行

**结论：File Provider（FP）是 ZyDrive 的挂载方式，替代 FUSE，不共存（用户 2026-11-30 定）。** 形态是 FreeMount 的模式 A：一个薄的 Swift
`NSFileProviderReplicatedExtension`（`.appex`）+ ZyDrive 自己的 Go 守护进程，
两者之间走带鉴权的本地回环 HTTP；扩展里不放任何云盘逻辑、不碰任何 Token，
9 家驱动、Token 刷新、断点续传、冲突规则全部留在 Go 侧复用。**不用 rclone**——
FreeMount 用 rclone 当后端只是因为作者没有自己的驱动，ZyDrive 有。

2026-12-17 修订后的关键形状：扩展与 daemon 之间**控制面走回环 HTTP
（只传元数据与指令），数据面走 App Group 共享容器暂存文件**，文件字节
不穿过扩展进程；每盘一个**变更发现器**产出带序号的变更日志，FP、
持续同步、界面刷新各记各的消费位置；文件身份用 ZyDrive 自己的
**代理 ID**（持久 UUID），驱动 ref 不出 daemon；枚举**懒加载**，
不预先镜像全树；文件操作抽成**统一服务层**，界面、同步、FP 共用，
以后 Windows Cloud Files / WebDAV 服务端直接复用。

这个结论的三个前提（已核实）：

1. **没有能直接拿来用的 FP 通用框架。** 调研结论：所有量产实现都是“薄扩展 +
   自家同步引擎”；最接近的 FreeMount（MIT）也只是一个骨架 + rclone 后端，
   后端换成谁都得自己写。见 `~/workspace/research_notes/file-provider-accelerators-libraries-20261130-0349/report.md`。
2. **Go 写不了扩展本身。** 调研穷举未发现任何 Go 写的 FP 扩展；所有扩展都是
   Swift/ObjC，`.appex` 的主类必须是 `NSObject` 的子类。Go 只能做后端，
   通过回环 HTTP / XPC / socket 被扩展调用。
3. **FUSE 设计稿 §3 的“File Provider 以后只换表面”需要修正。** 按需拉取、
   写回上传、冲突判断这套“核心逻辑”确实能复用，但“同一个缓存”不成立：
   FP 的本地副本由系统管理（`~/Library/CloudStorage/<domain>/`），
   不是 `internal/mount` 的挂载缓存（`~/Library/Caches/com.luckzk.zy-drive/mount`）。
   修正对照见附录 A。

## 1. 目标与非目标

### 1.1 FP 模式是什么

- 用户在 Finder 边栏“位置”下看到每朵云（每个账号）是一个独立条目，
  点开即是该云盘的文件树；文件平时是占位符（只有名字、大小、时间，
  不占磁盘），打开时才下载，保存后传回云端。体验与 OneDrive / Dropbox /
  iCloud Drive 的官方客户端一致。
- 不用装任何驱动，不用过系统扩展审批，不怕 macOS 升级后驱动挂掉——
  这正是 2026-11-30 用户在 macFUSE 审批 + FUSE-T 不兼容上踩的坑。
- 它是**同步占位符模型**，不是虚拟盘：没有 `/Volumes` 盘符，
  没有 `~/ZyDrive` 单一卷，文件住在 `~/Library/CloudStorage/<domain>/`。

### 1.2 FP 模式不是什么

- **不是真 POSIX 卷。** git 仓库、大文件原地改、数据库文件、视频剪辑
  这些 FUSE 设计稿 §15 列的不适合场景，在 FP 下同样不适合（且更差：
  FP 连 FUSE 的文件锁语义都没有）。需要真盘符的场景继续走 FUSE。
- **不是同步任务。** FP 不替代 `internal/sync` 的同步引擎（计划/预览/
  执行、双向冲突、删除安全闸）；FP 是“在 Finder 里直接改云盘”，
  同步任务是“按计划把两边批量对齐”。两者会同时碰同一批云端文件，
  交互见 §6.6。
- **不是 WebDAV / NFS / FSKit。** 不另起本地 NFS 服务器（那是 rclone /
  Mountain Duck 卷模式的路），不走 FSKit（2026 年尚无多家云盘产品
  把 FSKit 当默认，Cryptomator 的 FSKit 还是 beta）。

### 1.3 与 FUSE 挂载的关系：FP 替代 FUSE，不共存（用户 2026-11-30 定）

| 维度 | FUSE 挂载（v0.19.0 已实现） | File Provider（本文档） |
|---|---|---|
| 呈现 | 一个虚拟盘 `~/ZyDrive`，每盘一个顶层文件夹 | Finder 边栏每（云盘，账号）一个位置条目 |
| 驱动 | macFUSE（系统扩展审批）或 FUSE-T（go-fuse 不兼容，见下） | 无驱动，系统自带 |
| 本地副本 | `~/Library/Caches/com.luckzk.zy-drive/mount`，应用自管 | `~/Library/CloudStorage/<domain>/`，系统自管 |
| 适用 | 要真盘符、要自定义缓存位置、CLI/git 用户 | 怕装驱动、怕系统升级、只想在 Finder 里随手改文件的用户 |
| 状态 | P0 已实现，未在真机上验证通过；**FP 原型验通后移除** | 设计稿 + 原型待做 |

**替代的落地点（已定方向）：**

- 只有一种挂载形态：FP。每盘一个 FP 开关，存在 mount 的 config map 里
  （见 §4.3），缺省关；不再有“FUSE 开关与 FP 开关互相独立、同一盘可双开”
  的双模式设计。
- FUSE 后端（`internal/mount`、挂载开关五态、缓存档位、退出未上传提示）
  在 FP 原型通过 §9.4 验收后移除，不是现在删：原型之前 FUSE 是唯一已
  实现的挂载形态，删早了等于没挂载可用。移除时连同设置页“挂载”专页里的
  FUSE 开关一起下掉，只留 FP 开关。
- 本地文件夹不参与（它本身就在磁盘上，没有 FP domain 的意义）。
- 用户 2026-11-27 定的“FUSE 先行、File Provider 以后”中的“以后”就是现在；
  “先行”的 FUSE 在 FP 接手后退役，不再安排真机验证。

### 1.4 这轮“尝试”的范围边界

- **第一版只做**：§9 的范围——FreeMount 骨架 + FruitBasket 示例，
  接 OneDrive + Google Drive 两家（顺序与理由见 §9.2），跑通枚举 +
  下载 + 打开 + 保存回传 + 改名/移动/删除 + 冲突副本。
  （2026-11-30 用户定原型暂不做、先完善文档；2026-12-17 用户定
  第一版两家，取代 Dropbox 单盘原型。）
- **第一版不做**：Dropbox 及其余各家接入（Dropbox 在 P1 首位）、
  多账号同名打磨、缩略图、自定义动作、固定保留（pinning）UI、
  FP 与同步任务的基线联动、App Store 上架；
  Google 共享盘（Shared Drives）第一版不做（§9.2，用户 2026-12-17 定）。
  签名/分发不走 Developer ID 与公证（用户 2026-12-17 定不开付费
  开发者账号，§8.2），自签分发是既定形态、不是待定项。
- **这轮结束时必须回答的问题**（见 §9.4 验收标准与 §10.4）：
  无付费账号时扩展能不能被系统发现/加载（§8.3，M0 第一件事）、
  沙箱扩展能不能稳定连上 Go 守护进程（回环 HTTP 还是必须 XPC 中转），
  以及全量做下来大概多大的量——原型不回答这三个问题就等于没试。

## 2. 整体形状

### 2.1 进程图

```text
Finder / fileproviderd（系统）
   │  NSFileProvider 协议（枚举 / 拉取 / 上传 / 改名 / 删除 / 逐出）
   ▼
ZyDriveFileProvider.appex ── Swift，NSFileProviderReplicatedExtension
   │  只做三件事：① 把系统调用翻译成 HTTP 请求  ② 把 HTTP 响应翻译成
   │  NSFileProviderItem  ③ 维护本 domain 的枚举锚点（anchor）
   │  不含任何云盘逻辑，不含任何 Token，不直接调任何云 API
   │  控制面：带鉴权的回环 HTTP（127.0.0.1 临时端口 + Bearer token），
   │  只传元数据与指令；数据面：App Group 共享容器暂存文件（§2.3），
   │  文件字节不穿过扩展进程
   ▼
zy-drive-desktop（Go，桌面进程内；P3 起可独立为常驻 helper，§10.1）
   │  internal/fpapi（新包）：FP 专用 HTTP API（§3.2），只做协议适配
   │  统一文件操作服务层（新抽，§3.4）：列目录/下载/上传/改名/删除/
   │  冲突判断，界面 binds、同步引擎、FP 共用同一份
   │  变更流分发层（§5）：每盘一个变更发现器 → 带序号变更日志 →
   │  FP / 持续同步 / 界面刷新各记各的消费位置
   │  复用：App.ProviderFor、9 家驱动、TokenSource、断点续传、
   │  冲突规则、删除语义、transfer 限速器、nodes 缓存表
   ▼
各家云 API（Dropbox / Google Drive / OneDrive / S3 / Drime / Box / pCloud / MEGA）
```

### 2.2 三个进程/实体的责任边界

| 实体 | 责任 | 不负责 |
|---|---|---|
| 系统（fileproviderd + Finder） | 管理本地副本树、占位符、下载/逐出、Finder 状态展示、磁盘空间回收 | 不懂任何云盘 |
| `.appex`（Swift） | 翻译层：系统调用 ↔ HTTP；枚举锚点；把 daemon 的错误翻译成人话的 `NSFileProviderError` | 不调云 API，不存 Token，不做同步决策 |
| Go 守护进程（桌面进程内） | 一切云盘逻辑：枚举、拉取、上传、改名、删除、变更发现、冲突判断、Token 刷新 | 不直接操作 Finder，不管理本地副本树 |

### 2.3 数据流（一次“打开文件”）

1. 用户在 Finder 里双击 `~/Library/CloudStorage/<domain>/照片/a.jpg`（占位符）。
2. 系统调扩展的 fetch（按需下载），扩展向 daemon 发
   `POST /fp/v1/{domain}/download`（只带代理 ID，§3.2），
   daemon 返回共享容器里的暂存文件路径与进度查询方式。
3. daemon 用 `App.ProviderFor(mountID)` 拿驱动，调 `OpenRead` 流式下载
   直接写暂存文件（整文件下载——FP 的物化本来就是整文件，
   扩展不做流式直读；见 §6.2）。文件字节只落一次盘，
   不经 HTTP 再穿过扩展进程。
4. 扩展把暂存文件 URL 交给系统，系统完成物化，编辑器打开；
   下载进度经扩展的 `NSProgress` 报给 Finder。
5. 用户保存：系统检测到本地副本变了，调扩展的 modify/upload；
   扩展把本地文件硬链接进共享容器暂存区（同卷近零成本，
   硬链接不可用时才复制），把暂存路径发给 daemon；
   daemon 直接读暂存文件走上传流程（§6.3）：哈希未变跳过、
   条件写防竞态、远端变了按冲突规则处理（§6.4），绝不静默覆盖。
   暂存文件在上传确认后由 daemon 清理。

### 2.4 为什么是“回环 HTTP”而不是 XPC（主路径）

- FreeMount 与 Nimbus 都是这个模式且已跑通：Swift 扩展 → 已认证的
  `rclone rcd` 回环 HTTP。ZyDrive 的 daemon 本来就是 Go，
  把 `rclone rcd` 换成自己的 FP API 是同一条缝。
- 扩展是沙箱进程：Oak（FSKit 项目，同一沙箱约束）的文档指出，
  沙箱可能拦住扩展直接连 daemon 的 Unix socket，需要 XPC 中转
  （两跳：扩展 → XPC broker → daemon 的 socket）。回环 HTTP 是否
  被拦，**待核实**——原型第一步就是验证这个（§9.3 M0）。
-  fallback 已定：若回环 HTTP 在签名/沙箱配置下连不上，改走 FreeDroid
  的模式 B——扩展内嵌一个小 Swift XPC service（broker），只转发字节，
  线路契约（§3.2 的 HTTP API 语义）不变，只换传输。XPC 服务名必须带
  Team ID 前缀（` <TEAM_ID>.<reverse-DNS>`），且与 App Group 共享
  （FreeDroid 迁移文档已核实该规则）。

### 2.5 凭证与配置怎么到扩展手里（FreeMount 模式）

- **描述符（非秘密）**：App Group 共享容器里放一个 JSON 描述符，
  内容只有 daemon 端口、domain 列表（domainID ↔ mountID 映射）、
  不含任何 Token。daemon 启动时写，扩展每次调用前重读
  （扩展随时会被系统启停，不持有长期状态）。
- **回环鉴权 token**：每个 domain 一个随机 Bearer token，
  存在共享 Keychain（access group 共享），由桌面在注册 domain 时生成、
  轮换；daemon 启动时从 Keychain 读入内存校验。Token 只证明
  “调用者是本机的 ZyDrive 扩展”，不代表任何云盘身份。
- **无付费账号时的回退**：App Group / 共享 Keychain 属受限
  entitlement，无 provisioning profile 时可能不可用（§8.3）。
  回退阶梯下描述符与 token 的落点随之变化（描述符文件 0600、
  扩展自身沙箱容器），本节写的是首选形态，阶梯见 §8.3。
- **云盘凭证**：永远不进描述符、不进 Keychain、不进扩展。
  扩展看不到 AccessToken / RefreshToken / MEGA 会话；
  所有云调用都在 daemon 内完成（§7）。

## 3. 各组件分工与接口

### 3.1 扩展层（Swift，新 Xcode 工程 `ZyDriveFileProvider/`）

扩展只做翻译层。骨架照抄 FreeMount 的 `FreeMountFileProvider/` 结构，
用 FruitBasket 的流程逐项校验（FruitBasket 是苹果官方示例，
WWDC21 session 10182 的演示工程）。

| 扩展职责 | 对应系统调用（行为描述） | 调用的 daemon 接口（§3.2） |
|---|---|---|
| 枚举一个文件夹的子项 | 列出某目录下的全部条目（分页） | `GET children` |
| 枚举自上次锚点以来的变化 | 返回新增/修改/删除的条目 + 新锚点 | `GET changes?anchor=` |
| 取一个条目的元数据 | 按 identifier 取单个条目 | `GET item?ref=` |
| 物化（下载） | 把云端文件下载到系统给的位置 | `POST download`（daemon 写暂存文件，扩展交 URL） |
| 创建条目 | 新建文件/文件夹 | `POST mkdir` / `POST upload`（暂存路径，空文件可无暂存） |
| 修改条目 | 本地副本变了，传回云端 | 本地文件硬链接进暂存区后 `POST upload`（只传路径） |
| 重命名/移动 | 改名或换父目录 | `POST rename` |
| 删除条目 | 删云端文件/文件夹 | `POST delete` |
| 逐出（释放本地副本） | 系统要求释放磁盘时删本地副本、留占位符 | 无需调 daemon（只删本地副本） |
| 缩略图 | 为未下载的文件提供缩略图 | `GET thumbnail?ref=`（仅 SupportsThumbnail 的盘；否则 404，系统退回 QuickLook） |
| 自定义动作 | Finder 右键菜单（如“在 ZyDrive 中打开”） | 不调 daemon；跳回桌面应用（P1 以后，见 §9.5） |

**扩展必须遵守的三条铁律：**

1. **无状态。** 扩展随时会被系统启停（SP Drive 的原话：扩展“keeps no
   state of its own”）。每次调用都重读 App Group 描述符（daemon 端口、
   domain 映射）与共享 Keychain（回环 token）；枚举锚点存在 daemon 侧
   （§5.4），扩展只负责传 anchor、不自己算。
2. **不直接调云。** 扩展进程里没有任何云 API 代码、没有任何 OAuth 逻辑。
   这一点与 Nextcloud 不同：Nextcloud 的扩展直接调 WebDAV（Swift kit 自带
   同步引擎）；ZyDrive 的扩展是纯代理，云逻辑全在 Go 侧。
   代价是 daemon 必须跑着（§3.3 的运行态说明），好处是 9 家驱动零重复。
3. **错误翻译成人话。** daemon 返回的错误是 ZyDrive 的人话文案
   （与现有 `ProviderError` 的做法一致：`storage: <provider>.<Op>: <err>`，
   不含 Token）；扩展把它映射成 `NSFileProviderError`，不在 Finder 里
   贴原始堆栈。daemon 挂了时扩展报“无法连接 ZyDrive”（不是云盘的错，
   不要误导用户去重新授权）。

**扩展的本地元数据：** 扩展不维护自己的元数据数据库。枚举与变化
全部问 daemon（daemon 读 §5.5 的 `fp_items` 表）。这与 Nextcloud
（扩展自带 Realm 库）不同，是刻意的取舍：原型期少一个同步点；
代价是桌面退出后枚举变旧（§3.3）。P1 再评估是否把 `fp_items` 放进
App Group 共享容器、让扩展直接读。

### 3.2 Go 守护进程的 FP 专用 HTTP API（新包 `internal/fpapi`）

这是 FreeMount 的 `rclone rcd` RC API 在 ZyDrive 的对应物——
但**不用 rclone 的 RC 协议**，自己定一套 FP 专用的、更小的接口。
全部在 `127.0.0.1` 临时端口上，只接受 Bearer token（§2.5），
只服务本机扩展。接口列表（新写的接口名，现状是“无此接口”，
不是现有接口的改名）：

| 接口 | 方法与路径 | 入参 | 出参 / 行为 |
|---|---|---|---|
| 健康检查 | `GET /fp/v1/health` | — | `{ok, version}`；扩展启动时先调它，确认 daemon 在 |
| 列 domain | `GET /fp/v1/domains` | — | 全部已注册 domain：`{domainId, mountId, displayName, provider, status}` |
| 取根条目 | `GET /fp/v1/{domain}/root` | — | 根目录的 `FPItem` |
| 列子项 | `GET /fp/v1/{domain}/children?parentId=&pageToken=` | parentId（代理 ID，空 = 根） | `{items: [FPItem], nextPageToken}`；懒枚举（§5.3）：daemon 现列该目录（走浏览缓存）再返回；分页，避免一次返回上万条（Nextcloud 的教训：单批超过建议值约 100 倍、约 2 万条时系统断言，见调研报告 §1） |
| 取单条目 | `GET /fp/v1/{domain}/item?id=` | 代理 ID | 一个 `FPItem` |
| 取变化 | `GET /fp/v1/{domain}/changes?anchor=` | anchor = 变更日志序号（空 = 从现在开始，不重放历史） | `{items: [FPItem（含 deleted 标记）], newAnchor}`；只回系统已知范围内的变化（§5.3） |
| 下载 | `POST /fp/v1/{domain}/download` | `{id}` | `{stagingPath, size}`；daemon 流式写共享容器暂存文件（§6.2），扩展把该 URL 交给系统；进度经扩展 `NSProgress` 报告，daemon 侧进度可查 |
| 上传 | `POST /fp/v1/{domain}/upload` | `{id 或 parentId+name, stagingPath, size, mtime, baseVersion}` | daemon 读暂存文件上传（§6.3）：哈希未变跳过、条件写防竞态；有 `ResumableUploader` 的盘走断点续传（6/9，见 §3.3）；返回新的 `FPItem` |
| 新建文件夹 | `POST /fp/v1/{domain}/mkdir?parentId=&name=` | — | 返回 `FPItem`；S3 上是建零字节占位对象（与现有 `Mkdir` 语义一致） |
| 重命名/移动 | `POST /fp/v1/{domain}/rename?id=&newName=&newParentId=` | — | 同盘内移动；代理 ID 不变（§5.5）；S3 是 Copy + Delete（非原子，见 FUSE 设计稿 §14） |
| 删除 | `POST /fp/v1/{domain}/delete?id=` | — | 调 `Provider.Delete`；进回收站还是永久删除按 `Caps().DeleteToTrash`（§6.5） |
| 缩略图 | `GET /fp/v1/{domain}/thumbnail?id=` | — | 仅 `SupportsThumbnail` 的盘提供；否则 404 |
| 触发刷新 | `POST /fp/v1/{domain}/refresh` | — | 立即跑一次该 domain 的变更发现（§5），不等轮询 |

**`FPItem`（daemon 与扩展之间的条目模型，新结构）：**

```json
{
  "id": "ZyDrive 代理 ID（持久 UUID，§5.5；扩展只见这个）",
  "parentId": "父目录代理 ID（根为 \"\"）",
  "name": "显示名",
  "isDir": false,
  "size": 12345,
  "modTime": "2026-11-30T05:00:00Z",
  "createdAt": "2026-11-30T04:00:00Z",
  "hash": "内容哈希（若驱动能提供）",
  "hashKind": "sha256 / content_hash / etag…",
  "mime": "image/jpeg",
  "version": "远端版本号/ETag（冲突判断用）",
  "deleted": false
}
```

`FPItem` 与 `domain.Node` 的对应关系（已核实字段，见 `internal/domain/node.go`）：
`name`/`isDir`/`size`/`modTime`/`createdAt`/`hash`/`hashKind`/`mime`
直接取自 `Node`。**身份用代理 ID（2026-12-17 修订，取代旧稿的
StableID/路径派生）**：`id` 是 daemon 在 `fp_items` 里持久化的 UUID，
`Node.StableID`（Google Drive file ID、Dropbox id、OneDrive item ID 等）
与驱动 `ref`（路径或 ID）只存 daemon 侧、永不发给扩展。理由：
路径型盘改名即换身份，系统会当删除+新建、本地副本要重下；ID 型与
路径型 ref 双形态混用已在任务编辑器里出过事故（2026-12-17，
v0.72.71 的 Drive 文件夹打不开）。代理 ID 让十家盘身份语义统一，
改名只更新映射、ID 不变。`parentId` 与 `version` 同样由 daemon 在
`fp_items` 表里维护（§5.5）。

### 3.3 复用现有能力清单（已核实，全部是已存在的代码）

| 能力 | 现状（已核实） | FP 怎么用 |
|---|---|---|
| 9 家驱动 | `internal/storage/providers/` 下 9 家 + 本地；核心接口 8 方法（`List/Stat/OpenRead/Upload/Mkdir/Rename/Delete/Caps`，`internal/storage/provider.go`） | daemon 的全部云调用都走 `App.ProviderFor(mountID)`（`internal/app/mounts.go:26`），FP 不新增驱动、不改驱动接口 |
| 多账号隔离 | Provider 实例按 Mount 建（`ProviderFor` 注释：“two mounts of the same kind each built their own provider… with their own token, cache and cursors”）；每个 Mount 有自己的 Token、缓存、游标 | 每个 FP domain 对应一个 Mount，隔离天然成立（§4） |
| Token 刷新 | `internal/storage/oauth.TokenSource`：单飞（并发请求共享一次在途刷新）、60 秒过期余量；`FormRefresher`（`FormRefresherWithProxy`）由 Dropbox/Google Drive/OneDrive/Box/Drime 五家共用；各驱动从 `cfg.Extra["refresh_token"]` 取 refresh token（`internal/app/mountload.go` 加载凭证时填入） | daemon 直接复用；扩展不碰 Token（§7） |
| 断点续传 | `storage.ResumableUploader` + `internal/storage/upload.Session/Store`（`upload_sessions` 表，含 fingerprint、ExpiresAt、Provider 归属校验）；已实现 7 家：S3、Dropbox、Google Drive、OneDrive、Box、Drime、天翼；pCloud、MEGA 未实现（见 §5/§6 的逐家表） | FP 上传走同一条路：daemon 的 upload 先查 `upload_sessions` 再决定续传还是新建会话 |
| 冲突规则 | `internal/sync/conflict.go`：本地参与的冲突绝不按 mtime 自动判新旧，默认保留双方；冲突副本命名 `name (conflict copy from <side> <date>).ext` | FP 上传前的远端比对复用同一条规则（§6.4）；“保留较新”只在两边都是云盘时才作为用户显式选择出现 |
| 删除语义 | `Caps().DeleteToTrash`（进回收站还是永久删除）；删除默认关 + 安全闸（`internal/sync/deletegate.go`，20 个 / 10%，恰好等于不触发）是**同步引擎**的规则 | FP 的 Finder 删除不走同步引擎（§6.5）：删除默认关与安全闸**不拦截** Finder 删除；保护来自回收站语义 + S3 永久删除的 UI 警告 |
| 变更发现 | `storage.DeltaSource`（Google Drive/Dropbox/OneDrive）+ 持续同步的游标机制（游标绑基线、按任务存 `sync_watch_state`，`internal/app/continuous.go`）+ FUSE 的 watcher（delta 轮询 60 秒、无 delta 轮询 5 分钟，`internal/mount/watcher.go:39,48`） | 抽成变更流分发层（§5）：每盘一个发现器产出带序号变更日志，FP/持续同步/界面各记消费位置；**不共用游标**（旧稿“复用 `cursors` 同一个键”已作废） |
| API 限速与优先级 | `transfer.Limiter` 只管字节速率；各驱动自带退避 | 新增每盘 API 请求限速器，界面/同步/FP 共用；FP 这类用户当场等的操作优先级高于后台同步，防 429 也防同步把 FP 饿死（§6.3） |
| 本地文件名索引 | `nodes` 表（`mount_id, path, ref, is_dir, size, mod_time, hash, hash_kind, mime`，主键 `(mount_id, path)`）+ `idmap` 表（path ↔ ref）+ `UpsertNodes/ListCached`（`internal/cache/nodes.go`） | 作为 FP 元数据的参考实现，但 FP 的权威元数据是新表 `fp_items`（§5.5，理由见该节） |
| 传输限速 | `internal/transfer.Limiter`（全局字节限速器，`SetRate/Rate`）+ `transfer.Queue`（进度、续传记录） | FP 的下载/上传走同一限速器（与传输/同步共用；P0 不另设分限速，与 FUSE 设计稿 §9 同款取舍） |
| 设置键 | 通用 KV（`settings` 表）；已有 `mountCacheLimitGB`、`searchCrossMountLive` 等 | FP 开关与新设置沿用同一 KV，不新增设置表（§4.3） |
| 事件总线 | `internal/app/events.go` 的 `EventBus`（`browse.refreshed` / `job.done` 等） | FP 状态变化（domain 上线/掉线/重新授权）走同一总线推给前端（新增事件类型，不另发明推送机制） |

### 3.4 必须新写的清单（无现成代码，全是新工作）

| 新写的部分 | 位置（建议） | 说明 |
|---|---|---|
| FP 扩展（Swift） | 新 Xcode 工程 `ZyDriveFileProvider/` | 扩展、枚举器、条目映射、HTTP 客户端、错误翻译；骨架可抄 FreeMount（MIT）+ FruitBasket（苹果示例，抄前先核对其许可原文——调研报告标注“未取回确切许可文本”） |
| FP 专用 HTTP API | 新包 `internal/fpapi` | §3.2 的全部接口；只做协议适配（鉴权、分页、错误文案、暂存路径校验），文件操作本身调统一服务层 |
| 统一文件操作服务层 | 新包（如 `internal/fileops`），从界面 binds 与同步引擎抽出 | 列目录/下载/上传/改名/删除/冲突判断一份实现，界面、同步、FP 共用；Windows Cloud Files、WebDAV 服务端以后直接复用。抽取时保持现有行为不变，先有测试再搬 |
| 变更流分发层 | 新包（如 `internal/changefeed`）+ 变更日志表 | §5：每盘一个发现器、带序号日志、消费者各自记位置、日志定期修剪 |
| 暂存区管理 | daemon 侧新模块 | 共享容器暂存文件的命名、硬链接/复制回退、上传确认后清理、崩溃残留清扫（§6.2/§6.3） |
| Swift 小助手 | 与扩展同一 Xcode 工程、共享 Swift 代码 | domain 注册/注销/改名（§4.4），不赌 Go purego 绑定；DTO 与 Go 侧由同一份 schema 生成，避免手写两份漂移 |
| Domain 注册与生命周期管理 | `internal/app` 新文件（如 `fpdomains.go`）+ 新表 `fp_domains`（迁移 v56） | §4；调用 `NSFileProviderManager.addDomain/removeDomain` 由 Swift 小助手代调（§4.4，2026-12-17 定，不赌 Go 绑定） |
| FP 元数据表 | 新表 `fp_items`（迁移 v56） | §5.5；daemon 的变化发现写，扩展的枚举读（经 HTTP，不直读库） |
| 变更发现的 FP 接线 | `internal/fpapi` + 复用 `internal/mount/watcher.go` 的模式 | 把 watcher 的“delta/轮询 → 失效缓存”改成“delta/轮询 → 写 `fp_items` + 推进 anchor”；watcher 本身是 FUSE 的，不直接复用（它失效的是 FUSE 的 `dirListing` 与挂载缓存） |
| 前端 FP 开关与状态 | `frontend/src/pages/Settings.tsx`（已有 `'mount'` 专页，`Settings.tsx:1112` 的 TABS 定义、`:1933` 的专页面板）+ 侧栏状态点 | 每盘 FP 开关（§4.3）、domain 状态（在线/掉线/需重新授权）、“在 Finder 中显示”入口 |
| 打包流程 | `Makefile` 的 `app` 目标 + 新脚本 `scripts/` | §8.7：xcodebuild 编扩展 → 注入 `.app/Contents/PlugIns/` → 自签证书签名（无 Developer ID、无公证，用户 2026-12-17 定） |

## 4. 域（domain）生命周期

### 4.1 一 domain 对一 Mount（已定）

- **映射：一个 `domain.Mount`（即一个账号）对应一个 `NSFileProviderDomain`。**
  这是 Nextcloud / Zephyr / FreeDroid / FreeMount 四家一致的做法：
  Nextcloud “one domain per account”，Zephyr “each linked account gets its
  own place in the Finder sidebar and its own index”，FreeMount “one domain
  per connection”。
- **domain 标识：UUID。** Nextcloud PR #8726 的先例：domain identifier 用 UUID，
  老的基于账号 ID 的遗留 identifier 保留不动（迁移时不改已存在 domain 的 ID，
  避免 Finder 里出现重复条目）。ZyDrive 照办：新建 domain 一律 UUID，
  与 Mount ID 分开存（Mount ID 是业务 ID，domain ID 是系统 ID，
  两者映射存在 `fp_domains` 表里，不混用）。
- **单入口聚合方案已否决（2026-12-17，用户确认）**：只注册一个
  ZyDrive domain、顶层文件夹是各网盘，看似省代码，实际只省 domain
  生命周期样板，却新增变化锚点聚合（一家 Token 过期/429 拖住全入口
  刷新）、跨盘拖拽被系统当同盘移动要自理跨云复制与失败处理、
  顶层网盘文件夹禁改名删除、固定保留/逐出不能按盘分。一盘一 domain
  一家坏不影响其他家，开关/授权/删除语义干净，保持不变。
- **domain 显示名：Mount.DisplayName。** 两个同名盘时 Finder 里会撞名——
  处理与 FUSE 的顶层文件夹重名同款（FUSE 设计稿 §7：清洗 + `-2`/`-3` 后缀），
  但 FP 的显示名改起来比 FUSE 麻烦（要调 `NSFileProviderManager` 改名），
  所以重名时在显示名后追加提供方短标签（如 `工作（Google Drive）`），
  具体文案 P1 定。**待核实**：domain 显示名能否在注册后改、改名是否丢本地副本。

### 4.2 生命周期事件与 Mount 的对应关系

| Mount 侧事件 | FP domain 侧动作 |
|---|---|
| 用户打开某盘的 FP 开关（§4.3） | 生成 UUID → 调 `addDomain` 注册 → 写 `fp_domains` 行 → daemon 开始为该 domain 跑变更发现 |
| 用户关闭 FP 开关 | 调 `removeDomain`（保留本地副本还是删除，见下）→ 删 `fp_domains` 行 → 停变更发现 |
| 用户删除 Mount（`RemoveMount`） | 先删 domain（同上），再删 Mount 行、凭证、游标（现有 `DeleteMount` 已删 `cursors` 行，`internal/cache/mounts.go:229`） |
| 用户重命名 Mount（改 DisplayName） | domain 显示名同步改（**待核实**能否改名）；改不了则提示用户“改名后 FP 里仍显示旧名，关掉重开 FP 开关可刷新” |
| Mount 授权过期（`auth_expired`） | domain 不删除，标记离线；Finder 里条目仍在，打开文件时扩展报“需要重新授权”，桌面侧用现有 `UpdateMountCredentials` 流程重授权（§7.3）；重授权成功后 domain 自动恢复，不用重新注册 |
| 桌面退出 / 崩溃 | domain 保留（系统持有）；daemon 停了，枚举靠系统本地副本，打开文件失败（§3.3）；下次启动 daemon 恢复，domain 自动续跑 |
| 桌面卸载 | 系统清理 `~/Library/CloudStorage/<domain>/` 下的本地副本（系统行为）；云端文件不受影响 |

**关闭开关时本地副本删不删（已定，§10.4 Q5，用户 2026-11-30）：**
保留本地副本，不删；关开关时告知用户本地副本还在、由用户自己删。
设置里给“删除本地副本”入口。原型期先做保留（最简单）。
（决策前考虑过的另一选项是删除本地副本：干净，代价是重开要重新下载。
Nextcloud/Dropbox 的做法也是保留。）

### 4.3 开关与存储（沿用 config map 先例）

- **新键 `fp_enabled`，值 `"1"`/`"0"`，缺省 `"0"`（关）。**
  存在 mount 的 config map 里，与 `proxy_ref` / `mount_enabled` /
  `search_live` 同款做法（`internal/domain/mount.go` 的注释已写明该先例；
  加载时由 `internal/cache/mounts.go` 的 `ListMounts` 填充到 `domain.Mount`
  的内存字段，不新增 mounts 表列、不新增迁移）。
- `domain.Mount` 加内存字段 `FPEnabled bool`（`json:"fpEnabled"`），
  与 `MountEnabled` 同款。
- **新 Bind：** `SetFPEnabled(ctx, mountID, enabled)`（`internal/app/bind.go`，
  与 `SetMountEnabled` 并列，`bind.go:644`）；`GetFPStatus()` 返回
  每 domain 的状态（在线 / 同步中 / 掉线 / 需重新授权 / 未开启）。
- **开关位置：** 设置 → 挂载专页（`Settings.tsx` 已有 `'mount'` 专页），
  每盘一行：FUSE 开关与 FP 开关并排（或上下两行），状态词保留。
  主页面侧栏卡片不放 FP 开关（与 v0.26.0 把 FUSE 开关移出侧栏的决定一致：
  开关归设置页，侧栏只留状态词）。

### 4.4 谁调 `addDomain` / `removeDomain`（待核实）

domain 的注册/注销是 `NSFileProviderManager` 的 API，调用方是**桌面应用**
（不是扩展）。Go 有两个现成绑定可用：

- `github.com/tmc/apple/fileprovider`（MIT，purego/cgo 生成绑定）与
  `github.com/progrium/darwinkit`（MIT，cgo 生成绑定，含 `macos/fileprovider/`）。
  调研已核实：这两个绑定“让 Go 应用**调用** FP API”，但不能让 Go 当扩展主类。
- **已定（2026-12-17 修订）：直接用 Swift 助手，不赌 Go 绑定。**
  一个极小的 Swift 助手（命令行工具或 XPC service），只负责 domain
  注册/注销/改名，Go 侧调它；助手不碰云逻辑，只做系统调用转发，
  与扩展同一 Xcode 工程、共享模型与 HTTP 客户端代码。
  FreeDroid 的内嵌 XPC service 是同款思路的现成参考（MIT）。
  Go 绑定（`tmc/apple`、`progrium/darwinkit`）调研已核实能调用 FP
  API，但 domain 管理是确定性系统调用，不值得为省一个小助手去
  验证 purego 绑定的回调与错误路径。
- **M0 验证**：助手注册一个测试 domain，在“登录项与扩展”里看到它、
  `removeDomain` 后消失；改名是否需要重新注册、重注册时本地副本
  是否保留，一并实测记录。

## 5. 变更与枚举层

**变更流分发层（2026-12-17 修订，取代旧稿的游标共用写法）。**
持续同步（2026-12-15）与免重扫增量（2026-12-17）上线后，delta 游标
已是绑基线、按任务消费的资源；FP 再共用同一条游标流会与同步任务
互相吞变更。改为：

- **每盘一个变更发现器**：delta 的盘持自己的游标轮询/长轮询，
  无 delta 的盘轮询已访问目录做差分（§5.2）；同一盘只跑一份，
  不因消费者多而多打 API（429 惩罚重的 Drime 尤其重要）。
- **产出进带序号的变更日志**（新表，如 `change_log`：mount_id、seq、
  代理 ID、变更类型、快照字段、时间）。FP domain、持续同步任务、
  界面刷新都是消费者，各自持久化消费位置（seq），互不干扰；
  FP 的 anchor 就是日志序号（§5.4）。
- **日志修剪**：保留窗口覆盖最慢消费者；消费者位置落后于窗口时
  回退全量枚举/完整同步（与游标失效回退同一条路），不静默丢变更。
- 持续同步现有游标机制迁移到消费日志是 P3 的事；原型期 FP 先用
  日志，同步任务保持现状，两边发现器在原型期可并存（同盘双轮询
  仅原型期接受，P2 前合并）。

### 5.1 9 家的 change feed 现状（逐家核实，代码为准）

| 盘 | 增量机制 | 实现位置 | FP 枚举怎么用 |
|---|---|---|---|
| Google Drive | `changes.list`（`startPageToken` → `nextPageToken`/`newStartPageToken`；`removed` 标记删除） | `internal/storage/providers/drive/drive.go:823`（`Delta`）；`SupportsDelta: true` | 发现器持 pageToken，变更入变更日志（§5 分发层） |
| Dropbox | `list_folder` cursor + `longpoll`（长轮询，有变化再拉） | `internal/storage/providers/dropbox/dropbox.go:690`（`Delta`）；`SupportsDelta: true` | 发现器持 cursor + longpoll，变更入变更日志（§5 分发层） |
| OneDrive | `/me/drive/root/delta` | `internal/storage/providers/onedrive/onedrive.go:1475`（`Delta`）；`SupportsDelta: true` | 发现器持 deltaLink，变更入变更日志（§5 分发层） |
| S3 / R2 | **无**（`SupportsDelta: false`，注释“no cursor; full scan + ETag compare”） | — | 兜底：已访问目录定时全量 List 比对（§5.2） |
| Drime | **无**（`SupportsDelta: false`） | — | 兜底同 S3；且 429 惩罚约 15 小时，轮询必须克制（只轮询已访问目录、失败一次就停） |
| Box | **无**（`SupportsDelta: false`） | Box 有 Events API（`/events`）但**未核实**是否可用、是否需轮询游标 | **待核实**：Box Events 能否接成 `DeltaSource`；核实前走兜底轮询 |
| pCloud | **无**（`SupportsDelta: false`） | — | 兜底轮询；pCloud 有 `diff` 订阅接口的传闻，**未核实**，不写进设计 |
| MEGA | **无**（`SupportsDelta: false`） | — | 兜底轮询；MEGA 的全树遍历慢，大账号的枚举延迟要写进 UI 文案 |
| 本地 | 不参与 FP | — | 本地文件夹不建 domain（§1.3） |

**游标归属（2026-12-17 修订）：** delta 游标只属于变更发现器，
不直接暴露给任何消费者；消费者只认变更日志序号。换凭证时发现器
游标与该盘变更日志一并清掉重建（旧账号的游标不能留给新账号，
与现有 `DeleteMount`/换凭证清游标的规则一致）。

### 5.2 没有 feed 的盘用什么兜底（轮询/快照）

兜底就是 FUSE 的 watcher 已经在做的事，输出目标改成变更日志（§5 分发层）：

- **只轮询已访问过的目录**（FUSE 设计稿 §11.2 的规则，watcher 的
  `pollVisitedDirs`，`internal/mount/watcher.go:123`），不是全盘扫描；
  间隔 5 分钟（`pollInterval = 5 * time.Minute`，`watcher.go:48`），
  delta 的盘 60 秒（`deltaPollInterval`，`watcher.go:39`）。
- **比对口径：** ref + size + mtime（watcher 的 `dirChanged`，
  `watcher.go:164`）。有可信 hash 的盘再比 hash（Dropbox content_hash、
  S3 ETag；Drime 的 `hash` 是 URL 安全 ID、**不是**内容哈希，
  只能比 size + mtime——`internal/storage/providers/drime/drime.go:13`
  已注明）。
- **兜底的延迟要写进产品文案：** 无 feed 的盘，远端改动最长 5 分钟
  才出现在 Finder 里（且只针对已打开过的目录）。这是 FP 模式的已知
  体验上限，不是 bug；Nimbus 的实测值也是“活跃目录约 1 分钟、
  其他目录约 10 分钟”（调研报告 §6b）。

### 5.3 枚举的两种查询（系统要什么，daemon 给什么）

- **懒枚举（2026-12-17 修订）：不预先镜像全树。** 文件夹子项在系统
  打开该目录时现列（daemon 调驱动 List、走现有浏览缓存），
  `fp_items` 只记系统已经知道的条目（枚举过、已下载、固定保留）
  与删除墓碑。上万文件的账号打开 Finder 不先全扫一遍；
  没打开过的目录远端变了不主动推，打开时自然刷新。
- **全量枚举（working set）：** 只回系统已知范围（已枚举/已下载/
  固定保留的条目），不回全树。daemon 从 `fp_items` 表读（§5.5），
  分页返回（§3.2 的 `pageToken`），单批不超建议值（Nextcloud 的
  2 万条断言教训）。
- **增量枚举（changes）：** 系统传 anchor（变更日志序号），daemon 返回
  自该序号以来、且落在系统已知范围内的新增/修改/删除 + 新 anchor；
  范围外的变化只更新 `fp_items`/浏览缓存，不打扰系统。
  信号合并：短时间内的批量变化（如同步任务传了上千文件）合并成
  一次 `signalEnumerator`，不逐条敲系统。
- **空 anchor 的语义：** “从现在开始，不重放历史”——返回当前
  日志尾序号为新 anchor，变化为空。

### 5.4 锚点（anchor）的存储

- anchor = 变更日志序号（§5 分发层），十家盘统一格式；
  delta 游标与轮询快照都是发现器内部状态，不进 anchor。
- anchor 推进的时机：daemon 成功把一批变化交给系统后推进；
  失败不推进（下次重跑同一段，不丢变化）。
- anchor 落后于日志保留窗口：回退全量枚举（working set 重建），
  不静默跳过中间变化。

### 5.5 本地元数据存储：新表 `fp_items`（迁移 v56）

**为什么不用现成的 `nodes` 表当 FP 的权威元数据：**

- `nodes` 表是**浏览缓存**，主键是 `(mount_id, path)`——路径一改名，
  行就失效；FP 需要跨改名的稳定身份（`StableID`），`nodes` 没有这列。
- `nodes` 没有删除标记（tombstone）：云端删了文件，`nodes` 只是某次
  重扫后不再出现；FP 的增量枚举必须明确告诉系统“这个 id 被删了”，
  需要 tombstone。
- `nodes` 没有版本号/ETag：FP 的冲突判断需要远端版本号，`nodes` 只有
  size + mtime + hash。

**新表 `fp_items`（迁移 v56，与现有 `nodes`/`idmap`/`cursors` 并列）：**

```sql
CREATE TABLE IF NOT EXISTS fp_items (
    domain_id  TEXT NOT NULL,
    item_id    TEXT NOT NULL,   -- ZyDrive 代理 ID（持久 UUID，§3.2）；改名不变
    parent_id  TEXT NOT NULL,   -- 父条目代理 ID；根为 ""
    stable_id  TEXT NOT NULL DEFAULT '', -- 驱动 StableID（若有），只存 daemon 侧
    ref        TEXT NOT NULL,   -- 驱动定位符（路径或 ID），只存 daemon 侧
    name       TEXT NOT NULL,
    is_dir     INTEGER NOT NULL DEFAULT 0,
    size       INTEGER NOT NULL DEFAULT -1,
    mod_time   TEXT NOT NULL DEFAULT '',
    hash       TEXT NOT NULL DEFAULT '',
    hash_kind  TEXT NOT NULL DEFAULT '',
    mime       TEXT NOT NULL DEFAULT '',
    version    TEXT NOT NULL DEFAULT '',  -- 远端版本号/ETag（冲突判断用）
    deleted    INTEGER NOT NULL DEFAULT 0, -- tombstone：1 = 已删，保留到 anchor 推进后清理
    updated_at TEXT NOT NULL,
    PRIMARY KEY (domain_id, item_id)
);
CREATE INDEX IF NOT EXISTS idx_fp_items_parent ON fp_items(domain_id, parent_id);
```

- 写方：懒枚举列目录时 upsert 该目录子项（发代理 ID 或复用已有映射）；
  变更日志消费时更新已知条目、删除记 tombstone。**不做全树预灌。**
- 读方：`changes`/`item` 只读这张表；`children` 现列目录（走浏览
  缓存，缓存命中时不打云），列完写回本表。枚举离线时回缓存并标注
  可能过期，不假装新鲜。
- 代理 ID 回收：条目删除且 tombstone 被 anchor 越过后可清理行；
  同路径重建文件发新代理 ID，不复活旧 ID（避免系统把新文件当旧
  文件的延续）。
- `fp_domains` 表（同迁移 v56）：`domain_id, mount_id, display_name,
  fp_enabled` 快照、`created_at`。Mount 删了就删对应的行（§4.2）。

## 6. 占位符与物化/逐出、上传/下载流程、冲突与版本、删除语义

### 6.1 占位符与物化（系统拥有，应用只配合）

- **占位符：** 复制型 FP（`NSFileProviderReplicatedExtension`）下，
  系统在 `~/Library/CloudStorage/<domain>/` 里为每个云端条目建一个
  dataless 占位符（只有名字、大小、时间，不占磁盘）。
  占位符的创建/删除由系统根据 daemon 提供的枚举结果做，应用不直接写。
- **物化（下载）：** 用户打开占位符 → 系统调扩展 fetch → 扩展调 daemon
  `POST download`（§3.2）→ daemon 整文件流式写共享容器暂存文件 →
  扩展把暂存 URL 交给系统完成物化。物化后的文件是普通本地文件，
  可离线打开。文件字节不穿过扩展进程（§2.3）。
- **逐出（释放）：** 磁盘紧张时系统自动逐出最久未用的已下载副本
  （只删本地副本，云端不动）；用户也可在 Finder 里右键“移除下载”
  手动逐出。应用不决定逐出策略，但 daemon 的 `fp_items` 里
  **不记录**物化状态（那是系统的事，应用问了也不准）。
- **与 FUSE 缓存的区别（附录 A 的修正点）：** FUSE 的挂载缓存是应用自管
  的（`mount_cache` 表、LRU、5 分钟保护、dirty 标记）；FP 的本地副本
  是系统自管的，应用**没有** LRU、没有上限档位、没有“清理缓存”按钮——
  `mountCacheLimitGB`（2/5/10/20 GB）那套设置对 FP 完全不适用。
  想控制 FP 占用的唯一办法是逐出（系统自动）与“只下载打开过的文件”
  （本来就是按需的）。

### 6.2 下载流程（daemon 侧）

1. 扩展 `POST /fp/v1/{domain}/download`，只带代理 ID。
2. daemon 查 `fp_items` 取 ref/size/mtime（校验用），调
   `Provider.OpenRead` 流式下载直接写共享容器暂存文件
   （不进任何缓存表——FP 的副本在系统手里，daemon 不再留一份；
   暂存文件在系统物化完成后清理，崩溃残留由清扫兜底）。
3. **进度与 Range：** 下载进度由扩展 `NSProgress` 报给 Finder，
   daemon 侧提供已下载字节数查询。Provider 没有 Range 读接口
   （FUSE 设计稿 §9 已确认），FP 物化本来就是整文件，不需要 Range；
   旧稿“临时文件 + SectionReader 响应 Range”随数据面分离一并取消。
4. **Google Drive 原生文档（Docs/Sheets/Slides）：** 没有可下载字节，
   驱动的 `OpenRead` 走 `files.export` 导出成 Office 格式
   （`internal/storage/providers/drive/drive.go:426-440`，
   `exportMimes` 映射 docx/xlsx/pptx，另有 drawing→png）。FP 物化出来的就是导出的 Office
   文件——与 FUSE 设计稿 §14 的“导出打开”同一条规则。
   **但回传是断的：** 用户改完导出的 `.docx` 保存，daemon 无法把它
   写回成原生 Google Doc（那需要 import 流程，不是普通 Upload）。
   所以原生文档在 FP 下是**只读物化**（打开能看，保存会报“该文件
   不支持在 Finder 里编辑”的人话错误）。
   同行全是只读，没有例外：Google 官方客户端把原生文档放成本地几百
   字节的 `.gdoc` 快捷方式（JSON，含文档 URL 与 ID），双击在浏览器里
   打开；ExpanDrive 同样在浏览器编辑器里打开，不下载；rclone 挂载上
   原生文档是 0 字节 stub，只能导出下载（Docs→docx），不能新建、不
   能原地改。也就是说行业里只有两种形态——浏览器快捷方式与导出下载，
   没有一家能把改动写回原生文档。ZyDrive 选导出下载，与 FUSE 的既定
   规则保持一致（用户 2026-11-28 已接受导出打开；Q7 已定只读，见
   §10.4）。**第一版 Google Drive 在范围内（2026-12-17 修订）**，
   原生文档只读物化是第一版必做项（§9.2/§9.3 M2），不是 P1 的事；
   回传 import 是另一个功能，不在 Q7 里。显示策略：Finder 里显示
   导出名带扩展名（如 `报告.docx`，与导出格式一致，不冒充原生名），
   保存时报 `read_only_native` 人话错误（实施计划 §2.2/§12.2）；
   导出映射现状已核实：文档→docx、表格→xlsx、演示→pptx、
   绘图→png（`drive.go` 的 `exportMimes`），其余 google-apps 类型
   （表单、站点等）无导出映射，第一版枚举时显示占位但打开报
   只读/不支持，逐类型清单实施时核实回填。
5. **大文件：** 首次打开要等整文件下完（与 FUSE P0 同款取舍）；
   `Caps().MaxFileSize` 与磁盘剩余空间是上限；daemon 下载失败
   （断网、429）时扩展报“下载失败，请重试”，不静默给一个空文件。

### 6.3 上传流程（daemon 侧）

1. 扩展把系统给的本地文件硬链接进共享容器暂存区（同卷近零成本；
   硬链接不可用时复制），再 `POST /fp/v1/{domain}/upload`，
   只传暂存路径、size、mtime 与物化时的 baseVersion。
   文件字节不穿过扩展进程（FP 的上传本来就是整文件，扩展不做分片）。
   **待核实（M0）**：沙箱扩展能否把 CloudStorage 内的文件硬链接到
   App Group 容器；不能则回退复制，协议不变。
2. daemon 先算暂存文件哈希：与 `fp_items` 记录的哈希一致则跳过上传
   （很多应用保存时只碰 mtime 不改内容），直接回成功。
   哈希变了再做冲突检查（§6.4）：支持条件写的盘带 baseVersion
   条件上传（OneDrive ETag If-Match、Dropbox rev 等；两家驱动现状均未解析 ETag、未实现条件写，第一版要新加并真账号核实，见 §9.2；能力进
   `Caps()`），不支持的盘退回 Stat 比对。快速连续保存做合并
   （debounce，只传最后一版，中间版不逐个上云）。
3. 上传本体：
   - 有 `ResumableUploader` 的盘（S3、Dropbox、Google Drive、OneDrive、Box、
     Drime，共 6 家）：查 `upload_sessions` 表，按 `Session.Fingerprint`
     校验源文件未被改过（`internal/storage/upload/session.go`），
     能续传就续传，不能就新建会话；会话过期（`ExpiresAt` 已过或
     服务器报未知会话）删行重建。
   - 无 `ResumableUploader` 的盘（pCloud、MEGA）：整文件 `Upload`，
     中断从头传（与现有传输行为一致；pCloud 是 roadmap 上未做的缺口，
     MEGA 是已验证不可行——go-mega 上传持每调用随机 key + 内存 MAC 链、
     无重建路径，见能力矩阵表 D；FP 不顺带补）。
4. 上传走 `transfer.Limiter`（与传输/同步共用字节限速器，§3.3），
   API 请求走每盘限速器且 FP 优先级高于后台同步。
5. 上传成功后 daemon 更新 `fp_items`（新 size/mtime/hash/version），
   往变更日志记一条自产变更（其他消费者照常收到），清理暂存文件。
6. 上传失败：daemon 记失败原因返回扩展；扩展报给系统，系统把文件
   标为“未同步”留在本地副本里（Finder 里能看到同步失败状态），
   用户下次打开/保存时重试。**daemon 不自己循环重试上传**
   （循环重试是 Drime 429 的起因之一；重试由用户动作触发）。

### 6.4 冲突与版本处理（复用 `internal/sync/conflict.go` 的规则）

上传前的远端比对（daemon 在 `POST upload` 里做）：

0. **条件写优先（2026-12-17 修订）**：物化时记下的 baseVersion
   随上传带回，支持条件写的盘直接以它为前提上传，远端已被改过
   则条件失败、转冲突副本——关掉“Stat 检查完到上传完成之间远端
   又被改”的竞态窗口。不支持条件写的盘走下面 Stat 比对。
1. `Stat` 远端，取 size + mtime；能拿到可信 hash 时比 hash
   （Dropbox content_hash、S3 ETag；Drime 的 hash 是 URL 安全 ID、
   不是内容哈希，只能比 size + mtime——见 §5.2）。
2. 没变 → 正常上传。
3. 变了（别的电脑/手机改过）→ **不覆盖**：本地版本改名
   `name (conflict copy from this Mac <yyyy-MM-dd>).ext` 上传
   （`conflict.go` 的 `ConflictCopyName`，与 FUSE 的写回冲突改名、
   同步引擎的冲突副本同一格式），界面（Finder 里能看到冲突副本文件，
   桌面应用里给一条提示）告诉用户“另一边也改了这个文件，
   你的版本已另存为冲突副本”。
4. **本地参与的冲突绝不按 mtime 自动判新旧**（`conflict.go` 的铁律：
   本地 OS mtime 与云端服务器时间不可比）。FP 的场景里“本地”就是
   Finder 里的这份副本——系统没有给扩展一个可信的“本地改动时间 vs
   云端改动时间”的比较基础，所以 FP 上传冲突一律走“保留双方”，
   不提供“保留较新”的自动选项。“保留较新”只在两边都是云盘的
   同步任务里才作为用户显式选择出现（`conflict.go` 的注释已写明），
   FP 不适用。
5. **版本（Versions）：** `Caps().SupportsVersions` 的盘（Google Drive/S3/
   Dropbox/OneDrive，四家 Caps 均为 true，见能力矩阵表 D；v0.12.0 已实现
   `ListVersions/RestoreVersion`）在 FP 下不新增 UI：Finder 里看不到版本历史；用户想恢复旧版回 ZyDrive
   界面用文件详情里的版本列表。FP 的上传产生的新版本与界面上传
   的行为一致（同一套驱动），不另做版本策略。

### 6.5 删除语义（Finder 删除 ≠ 同步删除）

必须先讲清一个容易误解的点：

- **同步任务的删除**（`internal/sync` 的计划里出现删除项）受两道保护：
  ① 删除默认关（`sync.delete_default`，默认关，`internal/app/settings.go:46`）；
  ② 安全闸（`internal/sync/deletegate.go`，>20 个或 >10% 触发三选一，
  恰好等于不触发）。这两道都是**同步引擎**的规则。
- **Finder 里的删除**（用户在 FP 的位置里删文件）**不走同步引擎**，
  所以上面两道保护**都不拦截**它——就像 FUSE 设计稿 §16 写明的：
  “挂载盘上的删除直接调 Provider Delete；Finder 里删文件没有 ZyDrive
  界面的二次确认”。FP 同款。
- 实际保护来自各家回收站语义（`Caps().DeleteToTrash`）：
  Google Drive/Dropbox/OneDrive/Drime 删进回收站（可恢复），S3 是永久删除
  （不可恢复）。daemon 的 `POST delete` 按 Caps 原样执行，
  **S3 的 FP domain 必须在设置页明确警告“这里删除是永久删除，
  不进回收站”**（原型期 S3 不在范围内，但规则先定下来）。
- daemon 删完后在 `fp_items` 里记 tombstone，推进 anchor，
  系统随即把占位符从 Finder 里拿掉。

### 6.6 FP 与同步任务的相互作用（已知缺口，原型期不解决）

- FP 的改动（上传/删除/改名）**不更新同步引擎的基线**
  （`sync_baselines` 表，`internal/sync/state.go` 的 `Baseline`）。
  后果：一个文件先在 Finder（FP）里改了，之后跑同步任务时，
  同步引擎会把它当成“源端变了”正常同步——大多数情况下这是对的
  （FP 改的就是云端文件，同步看到的就是新版）；但如果同一文件
  在同步的另一边也被改了，同步会报冲突（默认保留双方，见 §6.4），
  不会静默丢数据。
- 反过来，同步任务的改动会通过变更发现（§5）进入 `fp_items`，
  Finder 里随之更新——这是正常的，FP 本来就是云盘的另一面。
- **基线联动（已定方向，见 §10.4 Q8）：** FP 的改动发生在 Finder 里，
  同步引擎本来是不知道的。不联动就会误报：你在 Finder 里改了 a.txt，
  FP 把它传上云了，下次同步一跑，发现云上的 a.txt 跟基线不一样，
  就会以为“云端变了”，要么拷下来覆盖，要么报冲突——其实是你自己
  刚改的。联动的方向定为 **FP 上传时刷新相关任务的基线**：daemon
  本来就是唯一的写者，改动发生的那一刻顺手把基线刷了，没有窗口期。
  备选方案（同步扫描时读 `fp_items`）不用：它让每次同步都去耦合 FP
  的状态，所有任务都多一条读路径，而且上传和下次扫描之间仍有窗口期。
  反方向（同步改了文件 → `fp_items`）同样走“daemon 单一写者”原则，
  一并解决。注意点：只刷覆盖该路径的任务；与上传记录同一个事务，
  要么都写要么都不写；记下来源（这次改动来自 FP），同步日志能看到；
  冲突规则不变，本地侧不按 mtime 自动判。实现放 P3，原型期不做
  （原型期不同步 `sync_baselines`，不在 FP 上传时触合同步任务）。

### 6.7 Finder 里能做的操作（用户视角）

下表是 FP 接入后用户在 Finder 里能做的事。大部分是系统自带能力，
扩展只要正确实现对应的回调，入口就出现；不是 ZyDrive 自己画界面。
具体菜单项以 M0 原型在真机上为准。

| 操作 | 能不能 | 说明 |
|---|---|---|
| 浏览、打开文件 | 能 | 双击按需下载（物化）；大文件要整文件下完才能打开（§6.2） |
| 新建文件夹 | 能 | Finder 右键“新建文件夹”；扩展接 createItem，daemon 调驱动建云端文件夹 |
| 新建文件 | Finder 没有这个入口 | macOS Finder 历来没有“新建文件”。办法：从别的 App“存储为”存进来；拖一个文件进来；复制现有文件再改；或走 ZyDrive App 自己的入口（桌面端文件浏览已有新建文件夹/上传；“新建文本文档”这类可以在 App 里加）。这是 Finder 的限制，不是 FP 的限制 |
| 上传 | 能 | 拖文件/文件夹进来、复制粘贴、从 App 存储，都是上传；走 §6.3 整文件上传 + 断点续传 |
| 重命名 | 能 | Finder 改名；云端改名走驱动 Rename（Google Drive ID 型 ref 注意映射） |
| 移动 | 能 | 同一盘内拖动是移动；跨盘（一个云盘拖到另一个云盘）是下载 + 上传的复制；移进移出 FP 位置也一样 |
| 删除 | 能 | 拖进废纸篓；语义见 §6.5（Finder 删除 ≠ 同步删除；进云端回收站或永久删除按各家来） |
| 复制、重复 | 能 | 系统行为；复制出 FP 位置就是下载一份 |
| 现在下载 / 移除下载 | 能 | 右键系统菜单：钉住离线可用，或只留占位符释放本地空间；扩展配合逐出（evict） |
| 预览 | 能 | 空格 Quick Look；已下载的文件直接预览；占位符预览时系统先物化，可能要等下载 |
| 标记、标签、搜索 | 能（已下载的） | 标签存在本地文件上；已下载内容进 Spotlight；云端占位符不进索引（系统行为） |
| 分享、在 ZyDrive 中打开 | P1 | 自定义动作（§3.1），原型期没有，右键只有系统自带项 |
| 看版本历史 | 不能在 Finder 里看 | 走 ZyDrive App 的版本功能（已有 Versions 接口的盘才有） |

做不了 / 受限的（与上面同一批事实，不重复展开）：
- Google Drive 原生文档只读（§6.2 第 4 点，已定）。
- 不是真磁盘：git、数据库文件、终端工具别指望；没有硬链接/符号链接；Time Machine 不备份 FP 位置。
- 桌面退出后不能上传下载（Q6 已定）。

## 7. Token 刷新与凭证流转

### 7.1 原则：扩展永远看不到云盘凭证

- 扩展的沙箱进程读不到桌面的 SQLite（`~/Library/Application Support`
  下的 ZyDrive 数据库不在共享容器里），也读不到 `master.key`。
  **设计上也不让它读到**：扩展只调 daemon 的 HTTP API，
  所有云调用都在 daemon 进程内完成。
- 云盘凭证的唯一持有者是 daemon（桌面进程）：内存里的 `TokenSource`
  + 磁盘上 AES-256-GCM 加密的 `secrets` 表（`internal/auth/secrets.go`，
  密文格式 salt 16B || nonce 12B || AES-256-GCM；主密钥来自
  `master.key`，每台机器首次运行随机生成、永不覆盖，
  `internal/auth/masterkey.go` 的 `LoadOrCreateMasterKey`）。

### 7.2 刷新流程（daemon 内，复用现有代码）

1. 驱动每次调云 API 前经 `TokenSource.Token(ctx)` 拿 AccessToken
   （`internal/storage/oauth/token.go`）：未过期直接返回；
   过期（60 秒余量）时单飞刷新——并发请求共享一次在途刷新，
   不会一次 401  burst 刷出五个新 Token。
2. `Refresher` 从 `cfg.Extra["refresh_token"]` 取 refresh token
   （`internal/app/mountload.go` 在加载 Mount 时把解密出的凭证填进
   `storage.Config`：`cfg.Token = creds.AccessToken`、
   `cfg.Extra["refresh_token"] = creds.RefreshToken`、
   `cfg.Extra["client_secret"] = creds.ClientSecret`；
   MEGA 是 `mega_session_id` / `mega_master_key`，存的是会话不是密码）。
3. 刷新成功：新 AccessToken 进内存 `TokenSource`（`token.go` 的
   `s.token = next`）；**轮换出的新 RefreshToken 只在内存里，
   没有任何代码把它写回 `secrets` 表**——这是逐家 grep 核实过的结论
   （2026-11-30），不是推测：
   - `TokenSource` 没有写回回调（无 `OnRefreshed` 钩子；`Current()` 的
     唯一调用者是 `internal/auth/refresh.go:35` 的 `NeedsRefresh()`，
     而 `auth.Refresher`（`NewRefresher`/`ValidToken`/`NeedsRefresh`）
     全仓库零调用者，是死代码）。
   - 唯一写 `secrets` 的入口是 `SaveMountAndSecret`，只在三处调用：
     用户重新授权（`internal/app/accounts.go:822` 的
     `UpdateMountCredentials`）、配置包导入
     （`internal/app/bundle.go:429`）、Agent 导入分包
     （`internal/agentrun/bundle.go:143`）——三处都不是刷新路径。
   - 五家 OAuth 驱动（Dropbox/Google Drive/OneDrive/Box/Drime）都在
     Provider 内用 `FormRefresher` 刷新，401 时 `OnAuthExpired` 调
     `ts.Refresh(ctx)`，新 token 只进内存；重启后重新从 `secrets`
     读旧 refresh token。
   - Agent 侧同款：刷新后也不写回；Agent 常驻运行，重启才暴露问题。
   所以“轮换后是否写回”分两层：写回机制不存在；要不要写回，取决于
   各家 refresh token 是否轮换（逐家结论见下表）。修复方向是 P1，
   不在 FP 原型里：给 `TokenSource` 加 `OnRefreshed` 回调，桌面侧
   接到后重加密写回 `secrets`（复用 `SaveMountAndSecret`）；Agent 侧
   同理。`token.go` 的 `Current()` 注释“供 Agent 持久化”目前无代码
   实现，是过期注释，修的时候顺带改。

   **Q9 逐家结论（代码核实 + 各家行为）：**

   | 盘 | refresh token 轮换吗 | 重启后用旧 token 的后果 | 结论 |
   |---|---|---|---|
   | Dropbox | 不轮换（长期有效；token 端点只返回 access_token，`FormRefresher` 在响应无新 RT 时保留旧 RT，`refresh.go:98-99`） | 无 | ✓ 不写回也没事 |
   | Google Drive | 不轮换（同 Dropbox） | 无 | ✓ 不写回也没事 |
   | OneDrive | 轮换（每次刷新都发新 RT；本仓库 mock 测试 `onedrive_test.go:261` 返回 `refresh_token: rt-2` 即按轮换写的） | 新 RT 只在内存；重启后用旧 RT；旧 RT 能否继续用取决于微软宽限策略，**未在真账号上验证** | ⚠ 有真实风险：最坏情况是重启后刷新失败报 `auth_expired`、要重新授权；需真账号验证（刷新后重启，看挂载是否仍加载） |
   | Box | 轮换（mock 测试 `box_test.go:149` 返回 `rt2`） | 同 OneDrive；旧 token 是否仍可用未在真账号上验证 | ⚠ 同上，需真账号验证 |
   | Drime | OAuth 模式轮换（mock 测试 `drime_test.go:209` 返回 `rt2`）；PAT 模式无 refresh_token、不刷新 | OAuth 模式同 OneDrive；PAT 模式无影响 | ⚠ OAuth 模式需真账号验证；PAT 模式安全 |
   | pCloud | 不适用（`TokenSource` 的 refresher 为 nil，token 永不换，`pcloud.go:108`） | — | — |
   | MEGA | 不适用（会话制，无 OAuth 刷新） | — | — |
   | S3/R2、本地 | 不适用（AK/SK 或无凭证） | — | — |
4. **daemon 是唯一的刷新者。** 扩展不刷新、Agent 不刷新 FP 的 Token。
   OneDrive 滚动刷新（约 90 天不用即失效）的分叉规则与云同步设计稿
   §7 同款问题：FP 不引入第二种刷新路径，分叉问题由“唯一刷新者”
   原则消掉——只有一个进程会拿 refresh token 去换。

### 7.3 刷新失败与重新授权路径

| 失败 | 处理 |
|---|---|
| 401 / token 过期但 refresh token 还在 | `TokenSource` 自动刷新一次；再失败才报错（不循环重试） |
| `invalid_grant` / refresh token 已死（吊销、Google Drive 测试模式 7 天过期、OneDrive 90 天不用） | daemon 把该 Mount 标 `auth_expired`（复用 v0.9.3 的 `MountAuthExpired` 状态），domain 标记离线；扩展对 Finder 报“需要重新授权”；用户在设置 → 网盘点“重新授权”，走现有 `UpdateMountCredentials`（`internal/app/bind.go`）流程；成功后 domain 自动恢复，**不用重新注册 domain** |
| MEGA 会话过期（error -16 之类） | 同上：标 `auth_expired`，提示重新授权；MEGA 重新授权后旧会话可能继续有效（2026-11-26 用户实测：重置密码后旧会话继续有效），以驱动实际行为为准 |
| 扩展调 daemon 时 daemon 不在（桌面退出了） | 扩展报“无法连接 ZyDrive，请打开 ZyDrive 应用”——这是 daemon 缺失，不是授权问题，不要误导用户去重新授权 |

### 7.4 回环鉴权 token 的流转（扩展 ↔ daemon，与云盘凭证无关）

- 生成：桌面注册 domain 时生成一个随机 token（每 domain 一个），
  存在共享 Keychain（access group 共享，FreeMount 模式），
  同时把“哪个 domain 用哪个 token”的映射存在 App Group 描述符里
  （描述符本身不含 token 值，只含 token 在 Keychain 里的标识）。
- 校验：daemon 启动时从 Keychain 读入内存；扩展每次请求带
  `Authorization: Bearer <token>`；daemon 校验 domain 与 token 的对应关系。
- 轮换：domain 重新注册时换新 token；旧 token 立即作废。
  桌面退出时 token 不失效（存在 Keychain 里），下次启动继续用。
- **不要把回环 token 和云盘 Token 混为一谈**：回环 token 只证明
  “调用者是本机 ZyDrive 扩展”，丢了也只能调本机 daemon 的 FP API，
  拿不到任何云盘数据（daemon 的调用还要过 Mount 的授权状态检查）。

## 8. 签名与打包

### 8.1 现状（已核实）：现在没有任何签名

- `Makefile` 的 `app` 目标只做一件事：`mygo build -platform darwin/arm64 -skip-dmg`
  （`APP_PLATFORM ?= darwin/arm64`），产出 `build/darwin-arm64/ZyDrive.app`。
  没有签名步骤，没有公证步骤，没有 entitlements 文件，没有 Xcode 工程。
- `mygo.json`：`identifier: com.luckzk.zy-drive`，`name: ZyDrive`，
  `main: ./cmd/desktop`，`out: build`；Go 1.27.3，mygo v0.10.0。
- 结论：签名/打包对 FP 是**从零新建**，不是在现有流程上加一步。

### 8.2 已定口径：不开 Apple Developer Program（用户 2026-12-17 定）

- **决定**：不开 Apple Developer Program（$99/年）。无 Developer ID
  证书、无公证（notarization）、不进 Mac App Store。用户原话要点：
  没有付费开发者账号也就是被 Gatekeeper 拦截或提示「无法验证
  开发者」，这个能接受，不影响卖订阅。
- **分发形态**：自签证书签名（§8.4 取舍，优先于 ad-hoc）+ 用户
  手动放行。首次打开的放行路径写进安装引导（§8.7）：右键打开 →
  或系统设置「隐私与安全性」里点「仍要打开」→ 必要时终端
  `xattr -dr com.apple.quarantine /Applications/ZyDrive.app`
  去隔离属性。三条路径按顺序给，不让用户自己搜。
- **订阅售卖不受影响（口径写明）**：Pro 激活码/订阅走 ZyDrive
  自有渠道，与 Apple 账号、签名、公证无关，苹果不抽成也不审核。
  唯一关联是体验：购买页与设置页必须**提前**告知 Gatekeeper
  放行步骤（§8.7），避免付费后装不上、以为买了假货来退款。
- 旧稿「Q1 需用户定、M3/P4 再定」作废，Q1 关闭（§10.4）。
  唯一能推翻本决定的情形是 §8.3 回退阶梯全灭——那时不是
  「要不要公证」的问题，而是挂载功能根本分发不了，决策门
  提前到 M0 结束（§8.3 阶梯第 ④ 级）。

| 材料 | 说明 | 状态 |
|---|---|---|
| 自签代码签名证书 | 签 `.app` 与 `.appex`（同一身份）；本机钥匙串生成，私钥备份保管（§8.4） | 已定形态；证书生成与保管流程 M0 落地 |
| App Group | 如 `group.com.luckzk.zy-drive`，桌面应用与扩展共享容器（描述符 + 暂存，§2.5） | **受限 entitlement，待 M0 验证**（§8.3）；确切 key 以 FreeMount 工程为准 |
| 共享 Keychain 访问组 | 如 `$(AppIdentifierPrefix)com.luckzk.zy-drive`，放回环 token（§7.4） | **受限 entitlement，待 M0 验证**（§8.3）；回退为描述符文件 0600 |
| File Provider 扩展 entitlement | 扩展 target 声明 FP 能力 | 待核实（确切 key 以 FreeMount/FruitBasket 工程为准，不凭记忆写）；是否受限、M0 一并验 |
| `.appex` 位置 | `ZyDrive.app/Contents/PlugIns/ZyDriveFileProvider.appex` | 已核实（苹果规范：扩展在宿主应用的 PlugIns 目录下） |
| Developer ID / 公证 | 不做（用户决定） | 已定不做 |

### 8.3 真正的风险：受限 entitlement 无 profile 授权（M0 第一件事）

Gatekeeper 拦截只是提示，用户点「仍要打开」就过。真正的风险是
**功能能不能跑**：App Group、共享 Keychain 访问组这类受限
entitlement，正常路径靠 provisioning profile 授权（付费账号
签发）。没有付费账号、只有自签/ad-hoc 签名时，系统可能：

- 扩展根本不出现在「登录项与扩展 → File Provider」开关列表里；
- 扩展进程一启动就被 AMFI（代码签名强制）杀掉；
- App Group 容器拿不到（`containerURL` 返回 nil），描述符与
  暂存无处放；
- 共享 Keychain 读写被拒（`errSecMissingEntitlement` 类错误）。

以上均为**待核实**，不写成定论——自签 + 受限 entitlement 在
不同 macOS 版本上的实际行为没有 ZyDrive 的实测数据。因此验证
提前到 **M0 第一件事**，且必须在**干净 Mac** 上验（无 Xcode、
无开发证书、模拟用户从网上下载 zip、解压、拖进 /Applications、
手动放行的全过程），开发机上跑通不算数（开发机有个人 Team
的 profile，会掩盖问题）。

M0 干净 Mac 验证清单（逐项记录结论，失败项进回退阶梯）：

1. 自签 `.app`（含 `.appex`）下载解压后，Gatekeeper 放行路径
   三条（右键打开 / 仍要打开 / xattr）哪条通、提示原文是什么。
2. ZyDrive 是否出现在 File Provider 开关列表，能否打开开关。
3. 小助手 `addDomain` 能否注册 domain，Finder 边栏是否出现条目。
4. 扩展进程能否启动并连上 daemon（health 日志为证），有没有
   被 AMFI 杀（系统日志/崩溃报告为证）。
5. App Group 容器能否共享：daemon 写描述符、扩展读到端口；
   暂存文件 daemon 写、扩展读，硬链接是否可用。
6. 共享 Keychain 能否用：小助手写回环 token、扩展与 daemon 读。
7. 更新一版（换包覆盖）后：开关状态、domain、TCC 权限是否保留，
   Gatekeeper 是否再次拦截（§8.7 更新口径的依据）。

**回退阶梯（按顺序试，上一级通了就停，不预先全做）：**

| 级 | 形态 | 代价 |
|---|---|---|
| ① | 自签 + App Group 照常；回环 token 不进共享 Keychain，改放描述符文件（0600 权限，内容含 token） | token 落盘明文（本机文件权限保护，威胁模型同 §7.4：丢了只能调本机 daemon）；描述符从「非秘密」变秘密文件，权限与清理口径随之改 |
| ② | 无 App Group：描述符与暂存改放**扩展自身沙箱容器**（`~/Library/Containers/<扩展 bundle id>/Data/…`）；daemon 非沙箱、可写该路径，扩展读自己容器；上传硬链接目标改扩展容器内暂存区 | daemon 要知道并写扩展容器路径（路径约定写死 + 扩展首次启动时把容器路径经 health 握手报给 daemon）；容器路径随 bundle id 变，改名即迁移 |
| ③ | XPC broker 中转：扩展经 XPC 连小助手/daemon，描述符与 token 经 XPC 传，暂存仍走 ② 的容器路径 | 多一个常驻组件与 XPC 服务名规则（FreeDroid 模式，§2.4）；传输层与回环 HTTP 二选一的结论被本级覆盖 |
| ④ | 以上全灭：回头再议付费账号 | **决策门在 M0 结束**，不在 M3：届时影响写明——不开账号则第一版挂载无法分发、只能本机自用，FP 投入止损或改走 FUSE 维持现状；开账号则 §8.2 口径整体翻案、打包流程加 Developer ID + 公证 |

### 8.4 自签证书 vs ad-hoc

- **ad-hoc 签名**（`codesign -s -`）：无身份，每版构建 code hash
  都变。后果：更新后 TCC 权限（完全磁盘访问、辅助功能等）可能
  要重新授、扩展注册与 domain 关联可能要重走、钥匙串访问弹框
  反复出现。好处是零准备。
- **自签证书**（钥匙串自建代码签名证书）：身份稳定，更新后 TCC
  权限与扩展注册不丢（同一签名身份），Gatekeeper 放行一次后
  后续版本体验更接近正常应用。代价是证书要保管：**私钥丢了
  等于换身份**，用户侧等同换了个应用（权限重授、可能要重新
  放行）；私钥泄露则别人能冒充 ZyDrive 签名分发。
- **已定倾向：自签证书。** 私钥导出备份、离线保管（与 master.key
  同级待遇），打包脚本从钥匙串取证书、不把私钥进仓库；
  证书有效期设长（如 10 年），到期/丢失的换证流程在发布文档
  里预先写明，不等出事再想。

### 8.5 扩展的发现条件（待核实）

- Nextcloud/ownCloud 的文档写明：扩展只在应用位于 `/Applications`
  时才被系统发现（不在 `/Applications` 里，File Provider 开关里看不到）。
  ownCloud 的文档还写了另外两个条件：磁盘须是 APFS、macOS 13+。
  ZyDrive 是否同款，**待核实**（M0 在干净 Mac 上验证，§8.3 清单：
  下载解压、手动放行、拖进 `/Applications` 再看开关里有没有；
  三个条件逐项试，哪个是真门槛、哪个只是文档写法，M0 给结论）。
- 用户需在“系统设置 → 通用 → 登录项与扩展 → File Provider”里
  一次性打开 ZyDrive 的开关（Air Live Drive 的文档同款要求，
  macOS 13+）。这是 FP 模式唯一的一次手动授权，设置页 FP 专页里
  要给引导（三步：应用放进 `/Applications` → 设置里打开 ZyDrive
  开关 → 回来点“在 Finder 中显示”验证）；检测开关状态：能检测到
  就显示“已开启”，检测不到就给跳转指引；检测手段**待核实**——
  `NSFileProviderManager` 能否从应用侧读到 domain 的启用状态。
  M0 验证的候选手段（不写成定论，逐个试）：
  (a) 应用侧调 `NSFileProviderManager` 的 domain 查询，看能否读到
  启用状态；(b) `pluginkit -m -p com.apple.fileprovider` 命令行列出
  已注册的 FP 扩展，确认扩展是否被系统发现；(c) 兜底：检测不到就
  不检测，直接给用户跳转指引，让用户在设置里确认。

### 8.6 macOS 版本下限（已定 14+）

- 苹果官方：复制型 FP 要求 macOS 11+。
- 各家实践：FreeMount 14+；Nextcloud README 写 13、实际 14
  （33.0.0 引入沙箱后 13 上跑不了）；Nimbus 15+；FreeDroid 15.4+。
- **建议：FP 目标 macOS 14+。** 理由：FreeMount 骨架本身就是 14+，
  照抄不用降级适配；用户的机器是 Tahoe 26，不受影响；ZyDrive
  桌面本身的下限（mygo 的下限）不受 FP 影响——FP 只是桌面里的
  一个可选模式，低版本 macOS 上 FP 开关直接隐藏（Caps 规则：
  能力缺失隐藏，不置灰）。
- **已定：14+**（用户 2026-11-30，见 §10.4 Q2）。

### 8.7 打包流程、分发引导、更新与订阅口径

**打包脚本（`scripts/package-macos.sh`，替代旧稿 §8.3 的公证流程）：**

```
1. mygo build -platform darwin/arm64 -skip-dmg          （不变）
2. xcodebuild -project ZyDriveFileProvider.xcodeproj     （编扩展 + 小助手）
3. cp -R ZyDriveFileProvider.appex \
      build/darwin-arm64/ZyDrive.app/Contents/PlugIns/  （注入）
4. codesign 内层先签 .appex 与小助手，再签整个 .app，
   身份为自签证书（§8.4），带各自 entitlements
5. codesign --verify --deep --strict 自检
6. ditto -c -k --keepParent 打 zip 分发（.dmg 另议，mygo 现为 -skip-dmg）
```

- 无公证、无 hardened runtime 强制要求（那是公证的前提，已不做）；
  entitlements 两个文件（应用/扩展）确切 key 以 FreeMount 工程为准、
  M0 核实回填。Xcode 工程放仓库根 `ZyDriveFileProvider/`。
- 第一版不改 `make app` 默认行为（仍产出不含扩展的包），含扩展的
  自签包只走新脚本；全量阶段再议是否合并，避免污染现有发布流程。
- 自签私钥不进仓库、不进脚本、不进日志；脚本从本机钥匙串取证书。

**分发与首次打开引导（设置页 + 官网 + 下载页同口径，只标注不执行官网改动）：**

1. 下载 zip、解压、把 ZyDrive.app 拖进「应用程序」。
2. 首次打开被 Gatekeeper 拦截时：右键点应用选「打开」→ 弹窗再点
   「打开」；或系统设置 → 隐私与安全性 → 找到 ZyDrive 点「仍要打开」。
3. 仍打不开的兜底：终端执行
   `xattr -dr com.apple.quarantine /Applications/ZyDrive.app`
   后再打开（文案写明这条是去掉下载隔离标记、只对 ZyDrive 本身执行）。
4. 打开后开启挂载还要去「登录项与扩展 → File Provider」打开
   ZyDrive 开关（§8.5 三步引导），与 Gatekeeper 放行是两件事，
   引导里分开写、不混成一步。

**更新流程影响：**

- 每版下载更新的新包同样带隔离属性，Gatekeeper **可能再次拦截**，
  按首次打开路径再放行一次——这是无公证分发的既定代价，更新
  提示文案提前说明，不让用户以为更新坏了。M0 清单第 7 项实测
  「更新后是否再次拦截、开关/domain/TCC 是否保留」，结论回填本节。
- 应用内检查更新下载的包同样带隔离属性：处理口径与手动下载一致
  （引导放行），**不做**应用自己 `xattr` 去隔离的静默处理
  （那是绕过系统安全提示，口径上不做；用户手动执行可以）。
- 自签身份稳定（§8.4）使更新后扩展注册与 domain 关联大概率保留，
  M0 实测为准；若每版都要重开 File Provider 开关，引导文案与
  更新节奏都要按这个事实调整。

**订阅售卖口径：**

- Pro 激活码/订阅走自有渠道，与 Apple 账号无关（§8.2）；
  购买页、下载页、设置页 Pro 引导三处提前告知：macOS 首次打开
  会提示「无法验证开发者」，按引导放行即可，功能与付费权益不受
  影响。告知在付款前，不在付款后。

## 9. 第一版范围（OneDrive + Google Drive）

### 9.1 目标

回答两个问题（§1.4）：① 沙箱扩展能不能稳定连上 Go 守护进程；
② 全量做下来大概多大的量。第一版不追求功能全，只追求这两家的
挂载链路完整可信：枚举、下载、上传、改名、移动、删除、冲突、
离线与授权过期都走通。

### 9.2 为什么是这两家、什么顺序

**历史记录（旧稿，2026-11-30）**：原型原定先接 Dropbox 一家——
路径型 ref（路径即身份，无 ID 映射复杂度）、`list_folder` cursor +
longpoll 简单可靠、`content_hash` 可比对、没有原生文档导出陷阱；
Google Drive 因 ID 型 ref + 原生文档断点被放第二家，OneDrive 因
ID 型 ref、上传会话分片 5 MiB、路径总长约 400 字符被放后面。
**2026-12-17 用户决定改做 OneDrive + Google Drive**，Dropbox
顺延 P1 首位。旧理由不作废，只是让位于覆盖面：第一版就要啃
ID 型 ref 与原生文档，换来两家主流盘先可用。

**顺序：OneDrive 先行，Google Drive 紧随。** 理由（对照代码核实）：

| 维度 | OneDrive（先） | Google Drive（后） |
|---|---|---|
| 身份 | ID 型（`IDBased: true`），代理 ID 映射在此验证 | ID 型，同款映射复用 |
| 变更 | delta（`/me/drive/root/delta`，deltaLink 分页，删除有 deleted facet；无父引用的活条目标 `pathUnknown`，`onedrive.go:1896`） | changes.list（startPageToken，removed/trashed 标记，父路径重建，`drive.go:1692`） |
| 原生文档 | 无 | 有，只读物化（§6.2 第 4 点），第一版硬问题 |
| 哈希 | sha1Hash 可信（quickXorHash 不外露） | md5Checksum 可信 |
| 条件写 | 驱动未解析 eTag/cTag、未实现 If-Match，要新加并真账号核实 | 驱动未解析 ETag/headRevisionId、未实现条件写，要新加并核实；核实不过则退回 Stat+md5 比对 |
| 断点续传 | 已实现，上传会话分片 5 MiB（`chunkSize`） | 已实现，分片 32 MiB（v0.72.72） |
| 上限 | 单文件 250 GiB、路径总长约 400 字符、非法字符与保留名已在 Caps 声明 | 单文件 5 TiB；750 GB/天上传限额（已知口径，悬停说明与错误文案要写明） |
| 账号差异 | 个人版 vs 工作/学校：回收站须 drive-scoped 端点（已有教训，Caps 注释）；delta/上传端点差异待核实 | 个人 vs Workspace；共享盘驱动未接（无 supportsAllDrives），见下 |
| Token | refresh token 轮换且不写回（Q9），第一版顺带修 | 不轮换，无此风险 |

先 OneDrive 的好处：没有原生文档这个变量，先把 ID 型映射、delta
发现器、条件写、暂存上传整条链验证干净；Google Drive 接入时只
新增 changes 发现器、原生文档只读、同名共存三件增量。反过来先
Drive 也能做，但第一版第一个里程碑就要同时啃原生文档，定位问题
时分不清是链路问题还是 Drive 特例。

**两家硬问题清单**（处理与验收细则在实施计划 §8.1/§8.2）：

- OneDrive：delta 分页与 `pathUnknown` 条目处理；ETag 条件写
  新加（itemFields 加 eTag、上传路径带 If-Match，真账号核实
  个人/工作两类账号）；上传会话分片与过期重建；路径 400 字符与
  非法字符/保留名校验（Caps 已声明）；删除进回收站；个人 vs
  工作/学校端点差异；**refresh token 轮换不写回建议第一版顺带修**
  （`OnRefreshed` 回调 + secrets 写回）：OneDrive 是第一家，
  daemon 长驻 + 重启后 auth_expired 的风险在第一版就会暴露，
  修复量小且惠及 Box/Drime，不等 P1。
- Google Drive：ID 型 ref 与代理 ID 映射（同名文件靠代理 ID
  区分、显示名加后缀，实施计划 §9）；changes 游标与 removed
  标记；原生文档只读物化与保存报错；750 GB/天限额的 403/429
  错误映射与退避；条件写核实（不过则 Stat+md5 兜底并明说）；
  **共享盘（Shared Drives）第一版不做（用户 2026-12-17 定）**——
  驱动未接 supportsAllDrives，共享盘文件第一版不出现在 Finder
  里；设置页 FP 专页与网盘悬停说明写明「Google 共享盘暂不支持
  挂载，个人盘文件正常显示」，不让用户以为文件丢了。

### 9.3 里程碑（M0–M3）

| 里程碑 | 做什么 | 验收标准 |
|---|---|---|
| **M0：骨架跑通 + 无付费账号验证（第一件事）** | 先在**干净 Mac**（无 Xcode/开发证书、模拟用户下载）按 §8.3 清单逐项验：自签包 Gatekeeper 放行、扩展出现在 File Provider 开关、addDomain 注册、扩展不被 AMFI 杀、App Group 共享、共享 Keychain、更新一版后状态保留；同时 FreeMount 骨架 + FruitBasket 流程校验、Xcode 工程（扩展 + 小助手）、daemon health、共享容器暂存与硬链接验证 | ① §8.3 清单七项逐项有结论（日志/截图为证）② 回退阶梯落在哪一级有结论；全灭则触发 M0 决策门（§8.3 阶梯 ④）③ 回环 HTTP 与 XPC broker 二选一有结论 ④ 暂存硬链接通/不通有结论（不通则定复制回退）⑤ 小助手注册/注销 domain 通 |
| **M1：OneDrive 枚举 + 下载** | OneDrive 账号注册 domain；`fp_domains` + `fp_items`（代理 ID）+ 变更日志落地；OneDrive delta 发现器；`children`（懒枚举）/`changes`/`item` 接口通；Finder 里看到 OneDrive 文件树（占位符）；双击经暂存下载打开 | ① Finder 里 domain 有文件树，未打开目录不触发全树扫描（日志为证）② 打开 10 MB 文件完整下载、Finder 有进度 ③ 已打开目录里远端新建文件后 60 秒内出现（delta → 变更日志 → 信号链路）④ 个人与工作/学校账号各验一遍（用户有哪类验哪类，缺的标未验） |
| **M2：OneDrive 写入 + Drive 枚举下载** | OneDrive `upload`（暂存）/`mkdir`/`rename`/`delete` 通，哈希跳过、ETag 条件写（或兜底比对）冲突副本、改名代理 ID 不变；Token 写回修复落地；Google Drive domain 注册、changes 发现器、懒枚举、暂存下载、原生文档只读物化 | ① OneDrive 新建/改名/删除同步，改名后已下载不重下 ② 模拟远端先改 → 冲突副本不覆盖；只碰 mtime 保存不上传 ③ 刷新 token 后重启桌面，OneDrive 挂载仍可用 ④ Drive 文件树与下载通；原生文档打开能看、保存报只读人话错；同名文件两个都在、能区分打开 |
| **M3：Drive 写入 + 收尾结论** | Drive 上传/改名/移动/删除、冲突与同名处理、750 GB 限额错误映射；桌面退出/重授权行为；故障注入一轮；写第一版结论文档（§9.4 清单） | ① Drive 新建/改名/删除同步，冲突副本正确 ② 退出桌面后占位符仍在、打开报“请打开 ZyDrive”；重授权后自动恢复 ③ 结论文档交用户定全量顺序（Q1 已定不开付费账号，§8.2，不再议） |

### 9.4 第一版完成的标准

1. M0–M3 验收全部通过（Mac 真机实测，VM 里验不了——本 VM 无
   macOS、无 Xcode、无签名身份）。
2. 两个核心问题的答案写进结论文档，有实测证据（日志/录屏）。
3. 后续各家工作量估算有依据（按两家实际耗时外推）。
4. 结论文档包含：回环/XPC 结论、暂存硬链接结论、条件写两家
   各自结论、Token 写回验证结果、风险清单更新、P1 起顺序建议。

### 9.5 第一版明确不做的事

- Dropbox、S3/Drime/Box/pCloud/MEGA/天翼接入（Dropbox 在 P1 首位，
  其余 P2）；多账号同名打磨（同厂商第二账号能开但显示名撞名处理
  在 P2，第一版文案明说）。
- Google 共享盘（Shared Drives，第一版不做，用户 2026-12-17 定，§9.2）。
- 缩略图、自定义 Finder 动作、固定保留（pinning）UI。
- FP 与同步任务的基线联动（§6.6，P3）。
- Developer ID 签名与公证（用户 2026-12-17 定不开付费账号，§8.2；
  自签分发 + 手动放行是既定形态，§8.7）。
- App Store 上架、检查更新接线。
- FUSE 挂载的任何改动（第一版不动 `internal/mount`，见 §9.6 并存呈现）。

### 9.6 第一版发布口径

- **Pro 呈现**：FP 暂定 Pro（Q3）。未购 Pro 时设置页挂载专页的
  FP 开关可见但带 Pro 标记，点开启走现有 Pro 升级引导，不静默
  隐藏（让用户知道有这个功能）。
- **Pro 过期后保留只读（用户 2026-12-17 定）**：已开启的 domain
  不关闭、不消失，降级为只读——能枚举、能下载打开、能逐出释放
  空间、能关开关与删本地副本；不能上传保存、新建、改名、移动、
  删除云端文件，写操作一律报人话文案「挂载是 Pro 功能，订阅
  已过期，续费后自动恢复；文件仍可查看和下载」。设置页状态词
  显示「已开启 · 只读（Pro 已过期）」并给续费入口。过期期间
  本地副本被改动：改动只留在本地、不上传，Finder 同步状态标
  未同步；续费恢复后 daemon 重新校验（哈希/条件写/冲突副本
  全流程，§6.3/§6.4），不因过期期间的改动静默覆盖云端。
  过期判定与宽限期走现有 Pro 接线，不为 FP 新造一套。
- **设置页 FP 专页第一版包含**：OneDrive/Google Drive 每盘开关 +
  状态词（实施计划 §6.2 状态机）、首次开启三步引导、在 Finder
  中显示、删除本地副本、重置 FP 数据、桌面退出不能传的明示文案；
  其余各盘不显示 FP 开关（能力缺失隐藏，不置灰），只在专页顶部
  一句「其余网盘陆续支持」。
- **FUSE 与 FP 并存呈现**：第一版两者都在设置页挂载专页，但分开
  两组并标注：FP 组「Finder 挂载（OneDrive / Google Drive）」、
  FUSE 组「旧版挂载（需要 macFUSE）」；同一盘不许双开（开 FP 时
  若该盘 FUSE 开着，提示先关 FUSE，反之亦然），避免两个入口改
  同一份文件互相打架。FUSE 移除时点见 §10.1/实施计划 §13.1。
- **官网功能表**：第一版发布时同步标注「Finder 挂载：OneDrive、
  Google Drive（Pro）」，其余各家不标；下载页与购买页提前告知
  Gatekeeper 放行步骤（§8.7，付款前告知）；本文只标注口径，
  不执行官网改动。

## 10. 里程碑、风险与未决问题

### 10.1 全量里程碑（原型通过后的建议顺序，不是承诺）

| 阶段 | 内容 | 前置 |
|---|---|---|
| P0 第一版 | §9 的 M0–M3（OneDrive 先行、Google Drive 紧随） | 用户 2026-12-17 定第一版两家；等用户说开始 |
| P1 打磨 + Dropbox | Dropbox 接入（P1 首位，longpoll 发现器、rev 条件写）；缩略图；自定义动作（“在 ZyDrive 中打开”）；桌面退出后行为打磨 | 第一版结论通过 |
| P2 多盘 | S3、Drime、Box、pCloud、MEGA、天翼逐家接入；无 delta 盘的兜底轮询接线（§5.2）；S3 永久删除警告；多账号同名 domain | P1 |
| P3 联动 | FP 与同步任务的基线联动（§6.6）；持续同步迁移到变更日志消费、合并同盘双轮询（§5）；daemon 独立为常驻 helper、界面当客户端（退出窗口 FP 照常上传下载，数据库与凭证收归 helper 单写）【2026-12-18 已提前落地：注册方式改 LaunchAgent 而非 SMAppService——无付费账号自签/ad-hoc 下 SMAppService 不可靠，见 file-provider-v1-status.md 常驻 helper 节】；XPC broker（若回环 HTTP 在某配置下不通） | P2 |
| P4 发布打磨 | 自签分发打磨：打包脚本进 `make app` 默认出含扩展的自签包、Gatekeeper 放行引导完善、更新流程实测口径落地（§8.7）；Mac 真机全量验证。无 Developer ID/公证（Q1 已定不开） | P3 |

**每阶段的准入与准出（不满足不进入下一阶段）：**

- P1 准入：M0–M3 验收通过 + 结论文档交用户并拍板做全量。
  准出：Dropbox 接入跑通 + 缩略图 + 自定义动作
  （“在 ZyDrive 中打开”）+ 桌面退出后行为打磨。
- P2 准入：P1 准出。准出：S3、Drime、Box、pCloud、MEGA、天翼
  逐家接入 + 无 delta 盘的兜底轮询接线（§5.2）+ S3 永久删除警告
  + 多账号同名 domain 可区分。
- P3 准入：P2 准出。准出：基线联动落地（§6.6，Q8 方向）+ `fp_items`
  进 App Group 共享容器（或明确不做的原因）+ XPC broker（若回环 HTTP
  在某配置下不通；若全通则不做）。
- P4 准入：P3 准出。准出：`make app` 默认出含扩展的自签包、
  干净 Mac 下载→放行→开启挂载全流程走通 + Mac 真机全量验证通过。

### 10.2 风险清单

| 风险 | 说明 | 应对 / 状态 |
|---|---|---|
| 沙箱扩展连不上 daemon | 回环 HTTP 可能被沙箱拦（Oak 的文档有此警告）；XPC broker 是备选但未经 ZyDrive 实测 | 原型 M0 验证；**待核实** |
| 无付费账号的 entitlement 风险 | 已定不开 Developer Program（§8.2）：Gatekeeper 拦截只是提示、用户接受；但 App Group/共享 Keychain 受限 entitlement 无 profile 授权时扩展可能不被发现/被 AMFI 杀，功能可能根本跑不起来 | M0 第一件事在干净 Mac 按 §8.3 清单验证；回退阶梯四级（描述符 token → 扩展容器 → XPC broker → M0 决策门再议付费账号） |
| FUSE 未验 + FP 新开，两头欠账 | v0.19.0 的 FUSE 挂载至今未在真机验证通过；FP 原型又开一条线 | 两条线不互相阻塞，但排期上要认：FP 全量前，FUSE 的真机验证仍欠着（checklist 里） |
| 扩展崩溃循环 | Nextcloud issue #10522：本地条目记录损坏时扩展反复崩溃（每 30–60 秒一个新进程），直到重置 domain 状态 | daemon 写 `fp_items` 时做校验（item_id 非空、parent 存在）；domain 状态重置入口（设置页“重置 FP 数据”）留好 |
| 变化批量过大 | Nextcloud 的教训：单批变化超过建议值约 100 倍（约 2 万条）时系统断言 | `children`/`changes` 强制分页（§3.2），单批上限待原型实测后定 |
| XPC/daemon 故障不透明 | Nextcloud 用户反馈：XPC 失败只显示“无法与辅助应用通信”，原因查不到 | daemon 的错误带人话原因 + 结构化日志；扩展把 daemon 的错误原文透传，不自己编 |
| FreeMount 不成熟 | 0 星 / 20 提交 / 无签名发布；代码只读过 README/架构层，未逐行审计 | 只抄骨架结构，不直接依赖其代码；抄之前逐文件读（原型 M0 的任务） |
| 桌面必须跑着 | 原型期 daemon 在桌面进程内；退出桌面后 FP 只能看占位符、不能下载上传 | 写进产品文案（设置页 FP 专页明说）；P3 独立 SMAppService 常驻 helper（§10.1），原型期架构预留（daemon 与界面之间只走既有接口，不直读对方内存） |
| 暂存硬链接被沙箱拦 | 扩展把 CloudStorage 文件硬链接进 App Group 容器可能被沙箱/卷边界拒绝 | M0 验证；不通回退复制进暂存区，协议与流程不变，只是多一次本地拷贝 |
| 变更日志膨胀 | 日志只增不减会吃磁盘；修剪过头会让慢消费者丢变更 | 保留窗口覆盖最慢消费者 + 定期修剪；消费者落后于窗口回退全量枚举/完整同步（§5） |
| 代理 ID 映射丢失 | `fp_items` 损坏/被清后代理 ID 全换，系统会把所有文件当新文件，本地副本可能重下 | 映射表随数据库备份；重置 FP 数据入口明确警告后果（§10.2 扩展崩溃循环同款入口） |
| 同步基线不同步 | §6.6：FP 改动不更新同步基线 | 原型期不解决；全量 P3 前必须有方案，否则 FP 与同步任务混用会出“改了又回来”的困惑 |
| Google Drive 原生文档回传断点 | §6.2 第 4 点：导出的 Office 文件改完写不回原生 Doc | 第一版范围内：只读物化 + 人话报错（已定）；体验不可接受时 M3 决策门改浏览器快捷方式形态 |
| OneDrive token 轮换不写回 | refresh token 轮换后新值只在内存，重启后旧 token 可能失效（Q9） | 第一版顺带修 OnRefreshed 写回（§9.2），M2 真账号验刷新后重启 |

### 10.3 已核实 / 待核实 / 需用户定 —— 总表

**已核实（代码或调研报告有据可查）：**

- Provider 8 方法 + 可选接口；Delta 只有 3 家；断点续传 7 家；
  TokenSource 单飞 + 60 秒余量；凭证 AES-256-GCM + master.key；
  持续同步游标绑基线按任务存；`nodes`/`idmap` 表结构；冲突规则与删除闸阈值；
  FUSE 的 watcher 间隔（60 秒 / 5 分钟）；`make app` 无签名；
  mygo.json 的 identifier；FreeMount 模式 A 与 MIT 协议；
  Nextcloud 的 UUID domain 与 GPL/LGPL；FreeDroid 的 XPC 规则；
  Go 写不了扩展（穷举未发现反例）。

**待核实（原型期验证，不写进定论）：**

0. 无付费账号时受限 entitlement（App Group/共享 Keychain/FP 能力）
   在干净 Mac 上是否可用、扩展是否被发现/加载（M0 第一件事，§8.3）。
1. 回环 HTTP 在签名/沙箱配置下是否通（M0）。
2. Swift 小助手注册/注销 domain、改名与本地副本保留（M0，§4.4）。
   另：共享容器暂存硬链接在沙箱下是否可用（M0，§6.3）。
3. 扩展在 `/Applications` 外是否能被发现（M0）。
4. domain 显示名注册后能否改（P1）。
5. FP 开关状态能否从应用侧检测（P1）。
6. Box Events / pCloud diff 能否接成 `DeltaSource`（P2）。
7. 各家刷新后是否都写回新 RefreshToken——**代码部分已核实**
   （2026-11-30，见 §7 步骤 3）：写回机制不存在；Dropbox/Google Drive
   不轮换所以没事；OneDrive/Box/Drime（OAuth）轮换且不写回，重启后
   行为待真账号验证；修复方向是 TokenSource 加 OnRefreshed 回调（第一版顺带修，§9.2）。
8. FruitBasket 示例代码的许可原文（抄之前核）。
9. 扩展的 `.appex` entitlements 确切 key（以 FreeMount 工程为准）。

**需用户定（§10.4）：** 见下节。

### 10.4 需用户定的问题

| # | 问题 | 建议 | 不定会卡住什么 |
|---|---|---|---|
| Q1 | **Apple Developer Program（$99/年）开不开？** | **已定：不开**（用户 2026-12-17）。无 Developer ID/公证/上架，自签分发 + 用户手动放行 Gatekeeper，用户接受「无法验证开发者」提示、认为不影响卖订阅（§8.2/§8.7）。唯一翻案情形：§8.3 回退阶梯全灭，M0 决策门再议 | 签名与分发形态（§8）；M0 验证顺序 |
| Q2 | **FP 的 macOS 下限：14+ 还是 13？** | **已定：14+**（用户 2026-11-30；FreeMount 骨架本身 14+，用户机器 Tahoe 26 不受影响） | 原型 M0 的 Xcode 部署目标 |
| Q3 | **FP 免费还是 Pro？** | **已定：暂定 Pro**（用户 2026-11-30；文档原建议免费，因挂载已定免费，但 FP 开发量远大于 FUSE） | P1 之后的排期（Pro 功能要进 pro 仓库走位） |
| Q4 | **新盘默认开 FP 还是全关？** | **已定：默认全关**（用户 2026-11-30；FP 是显式动作，用户逐盘开） | 设置页 FP 专页的默认值 |
| Q5 | **关闭 FP 开关时本地副本删不删？** | **已定：保留本地副本**（用户 2026-11-30；告知用户、由用户自己删；设置里仍给“删除本地副本”入口，§4.2） | `removeDomain` 的调用参数 |
| Q6 | **桌面退出后 FP 不能下载上传，接受吗？** | **已定：接受**（用户 2026-11-30；P3 独立 SMAppService 常驻 helper 后解除，§10.1） | 原型 M3 的文案 |
| Q7 | **Google Drive 原生文档在 FP 下只读物化，接受吗？** | **已定：只读**（用户 2026-11-30）。同行全是只读：Google 官方客户端把原生文档放成本地几百字节的 `.gdoc` 快捷方式，双击在浏览器里打开；ExpanDrive 同样浏览器打开、不下载；rclone 挂载上是 0 字节 stub，只能导出下载，不能新建、不能原地改。两种形态——浏览器快捷方式与导出下载——ZyDrive 选后者，与 FUSE 的导出打开规则一致。第一版落地只读 + 人话报错；回传 import 是另一个功能 | 第一版 Google Drive 接入范围 |
| Q8 | **FP 与同步任务的基线联动，P3 做还是现在定方案？** | **已定：要联动，方向为 FP 上传时刷新相关任务基线**（用户 2026-11-30 接受推荐；实现放 P3）。理由：daemon 是唯一的写者，改动发生时顺手刷基线，没有窗口期，不会冒出误报冲突；备选（同步扫描时读 `fp_items`）让每次同步都耦合 FP 状态，且仍有窗口期。注意点：只刷覆盖该路径的任务、与上传记录同一事务、记来源、冲突规则不变 | P3 的设计返工量 |
| Q10 | **Google 共享盘第一版做不做？** | **已定：不做**（用户 2026-12-17）。共享盘不出现在 Finder，设置页与悬停说明明说（§9.2） | 第一版 Google Drive 接入范围 |
| Q11 | **Drive 新建同名文件拒绝还是允许共存？** | **已定：拒绝**（用户 2026-12-17）。Finder 新建/改名/移动到同名一律 `already_exists` 拒绝，与其他盘语义一致；远端已有同名共存文件照常枚举、后缀区分、分别打开（实施计划 §8.2/§9） | 第一版 Drive 写入语义 |
| Q12 | **Pro 过期后已开启 domain 怎么办？** | **已定：保留只读**（用户 2026-12-17）。能看/能下载/不能写，续费自动恢复，过期期间本地改动不上传、恢复后走冲突全流程（§9.6） | 第一版发布口径与状态机 |
| Q9 | **逐家确认刷新后是否都写回 secrets 表？** | **已核实代码部分**（2026-11-30，见 §7 步骤 3）：写回机制不存在；Dropbox/Google Drive 不轮换，没事；OneDrive/Box/Drime（OAuth）轮换且不写回，重启后行为待真账号验证；修复是第一版给 TokenSource 加 OnRefreshed 回调（OneDrive 先行，风险第一版就暴露） | FP 的 Token 刷新正确性 |

### 10.5 许可证红线（不可违反）

- **FreeMount（MIT）、FreeDroid（MIT）、Zephyr（MIT）、FolderSafe（Apache-2.0）：**
  可以抄骨架、可以并入 MPL-2.0 核心与 Pro 模块（保留原 LICENSE 声明与版权头）。
- **Nextcloud（GPL-2.0）/ NextcloudFileProviderKit（LGPL-3.0）/ Nimbus（GPL-3.0）/
  Cyberduck（GPL-3.0）/ Cryptomator iOS（GPL-3.0）：只看、不抄。**
  抄“模式”（薄扩展 + `RemoteInterface` 式后端协议 + UUID domain + XPC 服务）
  可以；抄代码进 MPL-2.0 核心或 Pro 模块不行。LGPL-3.0 的代码能否用于
  MPL-2.0 的独立组件是法律问题，不是技术问题——需要时问律师，
  本文档不替用户定。
- **FruitBasket（苹果示例代码）：** 抄之前先取回确切许可文本
  （调研报告标注未取回；苹果示例代码一般按 Apple Developer 条款使用，
  不是 MIT/Apache—— verbatim 抄进 shipped 产品前必须核）。
- **SP Drive：** 无 LICENSE = 保留所有权利，只读、不抄。
- **SeaDrive：** GUI 是 Apache-2.0 但 daemon 是 GPL-3.0；
  `file-provider-mgr.cpp` 只作结构参考，不抄实现。

## 附录 A：与 FUSE 设计稿 §3 的修正对照

FUSE 设计稿 `docs/fuse-mount-design.md` §3 写道：“按需核心与呈现表面无关……
File Provider 以后只换表面（同一套核心 + 同一个缓存 + 同一套 Provider 调用）”。
写 FP 架构时逐项复核，修正如下：

| FUSE §3 的说法 | FP 架构的复核结论 |
|---|---|
| 同一套核心（占位符元数据、按需拉取、本地缓存与清理、固定保留、写回上传） | **部分成立。** 占位符元数据、按需拉取、写回上传的“逻辑”（什么时候拉、什么时候传、冲突怎么判）能复用；但“本地缓存与清理、固定保留”是 FUSE 缓存的实现细节，FP 下由系统接管，应用侧不存在 |
| 同一个缓存 | **不成立。** FUSE 缓存（`mount_cache` 表 + `~/Library/Caches/…/mount`）与 FP 的本地副本（`~/Library/CloudStorage/<domain>/`，系统管理）是两套东西，不共用目录、不共用表、不共用 LRU。FP 没有应用侧缓存上限档位 |
| 同一套 Provider 调用 | **成立。** 9 家驱动、TokenSource、断点续传全部复用（§3.3）；FP 新增的只是调用这些驱动的入口（`internal/fpapi`），不是新驱动 |
| “File Provider 以后只换表面” | **修正为“换表面 + 换本地副本管理 + 新增 domain/枚举/锚点三层”。** 表面（扩展）是新写的，本地副本管理是系统接管的，domain 生命周期、枚举、锚点是 FP 独有的三层；复用的是云盘逻辑层 |

## 附录 B：核实依据索引

**代码（写文档前逐项 grep 核实，2026-11-30）：**

- `internal/storage/provider.go`：Provider 8 方法；`Searcher`/`DeltaSource`/
  `Sharer`/`ShareRevoker` 可选接口；`Delta` 的空 cursor 语义。
- `internal/storage/providers/{dropbox,drive,onedrive}/*.go`：`Delta` 实现
  （list_folder cursor + longpoll / changes.list / /delta）；
  `internal/storage/providers/{s3,drime,box,pcloud,mega,local}/*.go`：
  `SupportsDelta: false`。
- `internal/storage/providers/{s3,dropbox,drive,onedrive,box}/**` 与
  `internal/storage/providers/drime/resume.go`：`ResumableUploader`
  的 6 家实现；pCloud/MEGA 无。
- `internal/storage/upload/session.go`：`Session`（RemoteID/RemoteKey/
  Provider/ExpiresAt/Fingerprint/Meta）与 `Store` 接口。
- `internal/domain/mount.go`：Mount 全部字段；config map 先例
  （`proxy_ref`/`mount_enabled`/`search_live`）。
- `internal/domain/node.go`：Node 全部字段；StableID 的语义与 S3/本地的例外。
- `internal/domain/caps.go`：Caps 全部字段；`SupportsMount` 仅 3 家。
- `internal/cache/migrate.go`：55 个迁移（v1–v55，以 `migrate_test.go` 断言的
  `SchemaVersion() == 55` 为准；其中 v54 favorites、v55 recents 系 v0.32.0 新增）；全部表名。下一个迁移（`fp_items` /
  `fp_domains`）是 v56（同一迁移建两表）。
- `internal/cache/nodes.go`：`nodes`/`idmap`/`cursors` 三张表的读写函数
  （`UpsertNodes/ListCached/SaveCursor/LoadCursor/PutIDMap/RefForPath`）。
- `internal/cache/mounts.go`：`SaveMountAndSecret`、换凭证清游标、
  `DeleteMount` 删游标、config map 填充 `MountEnabled`。
- `internal/app/mountload.go`：`buildPersistedMount` 的凭证解密与
  `storage.Config` 填充；`LoadMountsAsync`。
- `internal/app/mounts.go:26`：`ProviderFor`（按 Mount 建实例的唯一入口）。
- `internal/app/bind.go:636-682`：`GetMountStatus/SetMountEnabled/
  GetMountCacheInfo/ClearMountCache/RetryMount`。
- `internal/app/settings.go`：全部设置键与默认值。
- `internal/app/events.go`：`EventBus` 与已有事件类型。
- `internal/storage/oauth/token.go`：`TokenSource` 单飞 + 60 秒余量；
  `internal/storage/oauth/refresh.go`：`FormRefresher`。
- `internal/auth/secrets.go` / `internal/auth/masterkey.go`：
  AES-256-GCM、salt 16B || nonce 12B、PBKDF2 100k、master.key 机制。
- `internal/sync/conflict.go`：冲突规则与 `ConflictCopyName`；
  `internal/sync/deletegate.go`：20 / 10% 阈值与“恰好等于不触发”。
- `internal/sync/state.go`：`Baseline` 与 `BaselineStore`。
- `internal/mount/mount.go`：`Service`/`Deps`/`dirListing`；
  `internal/mount/watcher.go:39,48`：60 秒 / 5 分钟轮询；
  `internal/mount/cache.go`：挂载缓存实现；
  `internal/mount/driver.go`：驱动检测与错误分类；
  `internal/mount/fs.go`：`volumeServer`/`volumeBackend` 抽象。
- `cmd/desktop/main.go:144,151,171,186`：启动顺序。
- `Makefile` + `mygo.json`：`make app` 流程、identifier、Go 1.27.3、mygo v0.10.0。
- `frontend/src/pages/Settings.tsx:1112`：设置页已有 `'mount'` 专页。
- `internal/storage/providers/drive/drive.go:426-440,805-833`：
  原生文档 `files.export`、Search 无父路径、`Delta` 实现。
- `internal/storage/providers/onedrive/onedrive.go:131-134`：分片 5 MiB。
- `internal/storage/providers/drime/drime.go:13`：hash 是 URL 安全 ID、不是内容哈希。

**调研报告（2026-11-30，均为二手资料，引用时已注明出处）：**

- `~/workspace/research_notes/file-provider-accelerators-libraries-20261130-0349/report.md`：
  FreeMount（MIT，模式 A）、FruitBasket、Nextcloud（GPL/LGPL，UUID domain、
  XPC + socket、Realm 库、2 万条断言、崩溃循环 #10522）、FreeDroid
  （MIT，XPC broker、Team ID 前缀规则）、Enter Space（gomobile 20 MB 上限、
  FP 不能流式）、Oak（沙箱拦 Unix socket，两跳 XPC）、Manifa
  （App Group socket）、无通用 FP 框架、无 Go 写的扩展。
- `~/workspace/research_notes/peer-products-macos-mount-mechanisms-20261130-0336/report.md`：
  FP 的代价（`~/Library/CloudStorage`、Time Machine 不备份、云端文件不进
  Spotlight、非真 POSIX 卷、元数据重负载慢）；Mountain Duck 双模式；
  ExpanDrive 从 MacFUSE 切 FP；Air Live Drive 一次性开关。
- `docs/fuse-mount-design.md`（2026-11-27）：FUSE 的全部设计基线、
  §3 的“只换表面”原话（本文档附录 A 已修正）、§11 的轮询规则、
  §14 的各家差异约束、§16 的删除语义。
- `docs/cloud-sync-design.md`（2026-11-27）：凭证模型（只同步长效凭证、
  AccessToken 不同步）、Token 刷新竞态（§7）、master.key 机制。
- `docs/roadmap-next.md`：v0.19.0–v0.30.0 的落地记录、
  第 7/20/21/22 项的规则原文、v0.23.0 的断点续传泛化范围。
