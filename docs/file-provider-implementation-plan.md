# File Provider 实施细分计划：工作包、协议与验收

> 状态：实施计划，2026-12-17。配套架构文档
> `docs/file-provider-architecture.md`（下称「架构 §x」），本文只做细分，
> 不重议已定事项：中转架构（Swift 薄扩展 → Go daemon → 统一 Provider）、
> 一盘一个 domain、变更流分发层 + 带序号变更日志、控制面 HTTP / 数据面
> 共享容器暂存、代理 ID、懒枚举、统一文件操作服务层、条件写 + 哈希跳过、
> Swift 小助手管 domain、macOS 14+、FP 暂定 Pro、
> 默认全关、关开关保留本地副本、Google 原生文档只读、桌面退出不能传
> （P3 常驻 helper 解除）。
>
> 修订二（2026-12-17，用户决定四项）：① Google 共享盘第一版不做；
> ② Drive 新建同名文件拒绝；③ Pro 过期后已开启 domain 保留只读
> （§6.4）；④ **不开 Apple Developer Program**——无 Developer ID/
> 公证/上架，自签分发 + 用户手动放行 Gatekeeper，用户接受
> 「无法验证开发者」提示。④ 使受限 entitlement 验证提前到 M0
> 第一件事（干净 Mac，架构 §8.3），回退阶梯与 M0 决策门见
> §1.3/§13.3；WP-24 改为自签分发打磨，Q1 关闭。
>
> 修订（2026-12-17，用户决定）：**第一版做 OneDrive + Google Drive
> 两家**（OneDrive 先行、Drive 紧随，理由见架构 §9.2），取代旧稿
> 「原型先 Dropbox」；Dropbox 顺延 P1 首位。工作包重排为
> WP-01～25，子任务级清单见 §1.4，接口签名草案见 §2.6/§2.7，
> 第一版用例枚举见 §11.5。原未定事项（Q1 开发者账号、共享盘、
> 同名新建、Pro 过期降级）已于 2026-12-17 全部定案，见修订二。
>
> 与架构文档的两处现状出入（2026-12-17 对照代码核实，实施时以代码为准）：
> ① 数据库迁移已到 v78，架构 §5.5 写的「迁移 v56」已过期，FP 表用实施时
> 的下一个迁移号；② 天翼云盘 Caps 已声明断点续传（`cloud189.go:419`），
> 支持断点续传的是 7 家（架构 §3.3 写 6 家，成文时天翼未接入）。
>
> 写作规则同架构文档：已核实的写实，没核实的标 **待核实**，需用户拍板的
> 标 **需用户定**。工作量只给相对档 S/M/L，不编人天。真机验证是瓶颈：
> 每个工作包标注是否需要用户 Mac 验证，验证点集中成 §11.4 的清单，
> 按里程碑攒成一次会话，不逐包打扰。

## 0. 怎么用这份计划

- 开工顺序 = §1 工作包编号顺序（依赖列为准，编号只是标签）。
- 每个里程碑结束有决策门（§13）：用户拍板才进下一段，不默认续跑。
- 协议、数据模型、暂存、状态机四节（§2–§5、§7）是开工前定死的契约，
  实现中要改先改本文再改代码，避免 Swift/Go 两侧各改一半对不上。
- 逐家接入（§8）每家一张清单，接入时逐项打勾，未知项当场核实回填。

## 1. 工作包清单与依赖顺序

### 1.1 第一版段 M0–M3（OneDrive + Google Drive，架构 §9）

| 包 | 目标与交付物 | 依赖 | 量 | 验收标准 | Mac 验证 |
|---|---|---|---|---|---|
| WP-01 协议与 schema 定稿 | §2 协议细则落成机器可读 schema，Go/Swift 两侧 DTO 由它生成；错误码表定稿 | 无 | S | schema 入库；两侧生成代码能编译；错误码表与 §2.2 一致 | 否 |
| WP-02 Go 数据层 | 迁移：`fp_domains`、`fp_items`、`change_log`、`change_consumers`、`fp_staging`（§3）；DAO + 单元测试 | WP-01 | M | 迁移可升可回滚测试过；代理 ID 发放/复用/回收、日志追加/修剪、offset 推进有单测 | 否 |
| WP-03 变更流分发层 | `internal/changefeed`：发现器框架 + OneDrive delta 发现器（M1）+ Drive changes 发现器（M2 子包）；消费者 offset；信号合并（debounce） | WP-02 | M | mock DeltaSource 驱动：变更入日志、双消费者互不吞、落后窗口回退信号正确（§11.1） | 否 |
| WP-04 统一文件操作服务层（抽取） | `internal/fileops`：列目录/下载/上传/改名/删除/冲突判断从 binds 与同步引擎抽出，界面与同步改调它 | 无（可与 WP-02 并行） | L | 现有界面/同步测试全过、行为不变；fileops 有独立单测；抽取分小步提交，每步可回滚 | 否（Mac 观感随下个正常版本验） |
| WP-05 fpapi 服务端 | `internal/fpapi`：§2 全部接口、鉴权、分页、暂存登记、进度查询；mock provider 契约测试 | WP-01、02、03、04 | L | §11.1 契约测试全流程过（枚举/下载/上传/改名/删除/冲突/错误码） | 否 |
| WP-06 Xcode 工程与扩展骨架 | `ZyDriveFileProvider/`：扩展 + 小助手两 target、entitlements、App Group、共享 Keychain（受限 entitlement 无付费账号可用性按架构 §8.3 回退阶梯验证）；骨架照 FreeMount（MIT，保留许可声明）逐文件读过再抄；FruitBasket 许可原文核实 | WP-01 | M | 工程能编出 `.appex` 与小助手；entitlements key 与 §12 对照表一致；干净 Mac 上扩展可被发现/加载（或阶梯落点明确） | 是（M0 会话，干净 Mac） |
| WP-07 Swift 扩展主体 | §5 全部模块：Enumerator、Item 映射、HTTP 客户端、描述符读取、进度、错误翻译 | WP-01、06 | L | Swift 单测过（§11.2）；对 mock daemon 能枚举/下载/上传 | 是（M0/M1 会话） |
| WP-08 小助手与 domain 管理 | 注册/注销/改名 domain、回环 token 生成轮换、描述符写入；Go 侧 `fpdomains.go` 调小助手 | WP-02、06 | M | 注册后 Finder 出现条目、注销后消失、改名行为有结论（架构 §4.4） | 是（M0 会话） |
| WP-09 打包脚本（第一版） | `scripts/package-macos.sh`：mygo build → xcodebuild → 注入 PlugIns → 自签证书签名（内层先签）→ 打 zip；不改 `make app` 默认行为（架构 §8.7）；自签证书生成与私钥备份流程一并落地（架构 §8.4） | WP-06 | S | 一条命令出含扩展的自签 `.app`；`codesign --verify --deep --strict` 过；干净 Mac 下载解压后按引导能放行打开 | 是（M0 会话，干净 Mac） |
| WP-10 设置页 FP 专页（第一版） | 挂载专页：OneDrive/Drive 每盘开关 + 状态词 + Pro 标记与升级引导 + 首次开启三步引导 + 在 Finder 中显示 + 删除本地副本 + 重置 FP 数据 + FUSE 组并存呈现与同盘双开拦截（架构 §9.6） | WP-08 | M | 两家开关能开/关；状态与 §6 状态机一致；未购 Pro 点开启走升级引导 | 是（M1 会话） |
| WP-11 OneDrive 接入（M1+M2） | delta 发现器接线、懒枚举、暂存下载、暂存上传、ETag 条件写新加（或兜底比对）、冲突副本、改名保 ID、路径/非法字符校验、个人 vs 工作/学校端点核实（§8.1） | WP-03、05、07、08、10 | L | 架构 §9.3 M1 三条 + M2 前两条验收全过；§11.5 OneDrive 用例全勾 | 是（M1、M2 会话） |
| WP-12 Google Drive 接入（M2+M3） | changes 发现器、ID 映射与同名共存、懒枚举、暂存下载、原生文档只读物化、上传/改名/删除、条件写核实（或 Stat+md5 兜底）、750 GB 限额错误映射（§8.2） | WP-11 | L | 架构 §9.3 M2 后两条 + M3 第一条验收全过；§11.5 Drive 用例全勾 | 是（M2、M3 会话） |
| WP-13 Token 写回修复（第一版内） | `TokenSource.OnRefreshed` 回调 + secrets 写回（架构 §7.2、Q9）；桌面与 Agent 两侧；OneDrive 真账号验刷新后重启 | 无（可提前，须在 M2 前完成） | M | 刷新后重启挂载仍可用（真账号）；单测覆盖写回与失败不丢旧 token | 是（随 M2） |
| WP-14 M3 收尾与结论文档 | 桌面退出/重授权行为、故障注入一轮（§11.3）、第一版结论文档（架构 §9.4 清单） | WP-12、13 | M | 结论文档交用户，含回环/XPC、条件写两家、Token 写回结论 | 是（M3 会话） |

M0 = WP-06、08、09 + WP-05 的 health 接口先行（其余接口可后补）。
**M0 第一件事是无付费账号验证**（架构 §8.3）：在干净 Mac（无
Xcode/开发证书、模拟用户下载）上按清单逐项验 Gatekeeper 放行、
扩展发现、addDomain、AMFI、App Group、共享 Keychain、更新保留；
回退阶梯落点在此定，阶梯全灭触发 M0 决策门（§13.3），不等 M3。
M0 验收就是架构 §9.3 的五条，集中在一次 Mac 会话里验完（§11.4）。

### 1.2 后续段 P1–P4（架构 §10.1）

| 包 | 目标与交付物 | 依赖 | 量 | 验收标准 | Mac 验证 |
|---|---|---|---|---|---|
| WP-15 Dropbox 接入（P1 首位） | longpoll 发现器、rev 条件写、content_hash 哈希跳过；大小写不敏感规则 | WP-14 决策门 | M | §7 清单 Dropbox 行全勾（§8 表更新） | 是（P1 会话） |
| WP-16 缩略图与自定义动作（P1） | thumbnail 接口接 SupportsThumbnail 的盘；Finder 右键「在 ZyDrive 中打开」 | WP-15 | M | 未下载图片有缩略图；右键动作跳回应用对应位置 | 是（P1 会话） |
| WP-17 逐家接入：S3/R2（P2） | 轮询发现器、永久删除警告 UI、空文件夹占位对象语义、ETag 条件写核实 | WP-15 | M | §7 清单 S3 行全勾；设置页有永久删除警告 | 是（P2 会话） |
| WP-18 逐家接入：Drime（P2） | 轮询发现器（克制：只轮询已访问目录、失败即停，架构 §5.2）、429 退避与 FP 优先级 | WP-15 | M | §7 清单 Drime 行全勾；轮询不触发 429（日志为证） | 是（P2 会话） |
| WP-19 逐家接入：Box/pCloud/MEGA/天翼（P2） | 各家发现器（Box Events、pCloud diff 先核实再决定）、无断点续传盘的整文件上传行为 | WP-15 | L | §7 清单四行全勾 | 是（P2 会话） |
| WP-20 多账号与同名 domain（P2） | 同厂商多账号各一 domain、显示名撞名加提供方短标签（架构 §4.1） | WP-15 | S | 两个同名盘 Finder 里可区分 | 是（P2 会话） |
| WP-21 同步基线联动（P3） | FP 上传刷新相关任务基线（架构 §6.6、Q8）：同事务、记来源、只刷覆盖路径的任务 | WP-19 | L | Finder 改文件后同步不误报冲突（场景测试 §10） | 是（P3 会话） |
| WP-22 持续同步迁变更日志（P3） | 同步任务改消费 change_log，合并同盘双轮询（架构 §5） | WP-03、21 | L | 同盘只剩一个发现器（日志为证）；持续同步行为不变 | 否（随正常版本验） |
| WP-23 常驻 helper（P3） | SMAppService 登录项跑 Go daemon、界面当客户端、数据库与凭证单写；退出窗口 FP 照常传 | WP-22 | L | 关窗口后 Finder 仍能下载/上传；界面重开状态一致 | 是（P3 会话） |
| WP-24 自签分发打磨（P4） | 打包脚本进 `make app` 默认出含扩展的自签包；Gatekeeper 放行引导（设置页/下载页/购买页）完善；更新流程实测口径落地（架构 §8.7）。无 Developer ID/公证（Q1 已定不开） | WP-09 | M | 干净 Mac 下载→放行→开启挂载全流程走通；更新一版后开关/domain/权限保留情况有实测结论 | 是（P4 会话，干净 Mac） |
| WP-25 FUSE 移除（P4 前后） | 删 `internal/mount`、设置页 FUSE 开关、缓存档位设置（§13.1 触发条件） | FP 全量验收 | M | 删后构建/测试全过；旧挂载缓存目录清理提示 | 否 |

### 1.3 依赖与并行说明

- 关键路径：WP-01 → 02 → 03 → 05 → 11 → 12 → 14。WP-04（fileops 抽取）
  是关键路径上最不确定的一包，允许先以「fpapi 直接调现有 binds 逻辑」
  的临时接法跑通第一版、P1 前再完成抽取，但要在 WP-14 结论文档里明说
  这笔债，不许默默欠着。
- WP-06/07/08（Swift 侧）与 WP-02/03/05（Go 侧）靠 WP-01 的 schema
  解耦，可并行；联调点只有 M0（health + 暂存）和 M1。
- WP-13（Token 写回）与 WP-11 并行，但必须在 M2 验收前合入：
  OneDrive 是第一家，重启 auth_expired 的风险不能带进第一版。
- Mac 验证会话共 7 次（M0 干净 Mac、M1、M2、M3、P1、P2、P3/P4 合并），
  每次清单见 §11.4；会话之间不要求用户做任何验证动作。
  M2 会话同时验 OneDrive 写入与 Drive 枚举下载（两家合并一次），
  M3 验 Drive 写入与收尾，避免为两家各跑一轮会话。

### 1.4 子任务清单（第一版包细化，后续包从简）

每子任务交付物与验收一句话；勾选状态实施时在本文件更新。

**WP-01 协议与 schema**：- [ ] fpapi 接口与错误码 schema 入库，验收：与 §2 逐项对照无缺项；- [ ] Go DTO 生成接线，验收：生成代码编译过且有防手改注释；- [ ] Swift DTO 生成接线，验收：同上；- [ ] schema 变更流程写进本文 §0，验收：改 schema 必须同批改两侧生成代码的规则明文。

**WP-02 Go 数据层**：- [ ] 迁移建五表（§3），验收：升/回滚测试过；- [ ] fp_items DAO（代理 ID 发放/匹配/回收），验收：同 stable_id 重复枚举不发新 ID；- [ ] change_log 追加/修剪/offset DAO，验收：双消费者互不吞单测过；- [ ] fp_staging 登记/清扫 DAO，验收：崩溃残留清扫单测过；- [ ] fp_domains DAO 与状态字段，验收：关开复用同一 domain UUID 单测过。

**WP-03 变更流分发层**：- [ ] 发现器框架（启停、退避、游标持久化、信号 debounce），验收：mock 发现器驱动全流程单测过；- [ ] OneDrive delta 发现器（deltaLink 分页、deleted facet、pathUnknown 处理），验收：mock Graph 响应入日志正确；- [ ] Drive changes 发现器（startPageToken、removed/trashed、父路径重建），验收：同上；- [ ] 消费者注册/offset/落后回退信号，验收：anchor_expired 路径单测过。

**WP-04 fileops 抽取**：- [ ] 接口草案定稿（§2.7），验收：界面/同步/fpapi 三方调用点清单齐；- [ ] 列目录/Stat 抽取，验收：浏览测试全过；- [ ] 下载/上传（含断点续传接线）抽取，验收：传输测试全过；- [ ] 改名/移动/删除/冲突判断抽取，验收：同步测试全过；- [ ] binds 与同步改调 fileops，验收：旧路径删除、行为不变说明入结论文档。

**WP-05 fpapi 服务端**：- [ ] 鉴权/请求 ID/错误信封中间件，验收：错误码逐个触发测试过；- [ ] children/item/changes/root/domains 接口，验收：分页 snapshotSeq 语义单测过；- [ ] download/upload 任务模型 + 幂等去重，验收：重复 POST 不重复传单测过；- [ ] mkdir/rename/delete/thumbnail/refresh/tasks 接口，验收：结果幂等单测过；- [ ] 暂存登记与路径校验（§4.4），验收：穿越/符号链接拒绝单测过；- [ ] mock provider 契约测试全流程，验收：§11.1 清单全勾。

**WP-06 Xcode 工程**：- [ ] 两 target 工程 + entitlements（key 核实回填），验收：编出 .appex 与小助手；- [ ] App Group + 共享 Keychain 配置，验收：干净 Mac 上扩展与小助手能读写同一描述符（架构 §8.3 清单第 5/6 项），不通则按回退阶梯 ①② 改落点并回填本文；- [ ] FreeMount 骨架逐文件读过再抄、许可声明保留，验收：抄入文件清单与许可头齐；- [ ] FruitBasket 许可原文核实，验收：结论回填架构 §10.5。

**WP-07 Swift 扩展**：- [ ] Descriptor 读取与无状态重读，验收：描述符缺失报 daemon_offline 单测过；- [ ] DaemonClient（鉴权/重试/错误翻译），验收：错误码映射全覆盖单测过；- [ ] Enumerator 三种枚举 + 分页透传，验收：对 mock daemon 枚举过；- [ ] Item 映射（capabilities/只读/同名后缀），验收：映射单测过；- [ ] fetch/modify/create/delete/evict 回调，验收：对 mock daemon 全流程过；- [ ] Staging 硬链接/复制 + ack，验收：linkMode 两种路径都测过；- [ ] Progress 轮询与取消，验收：取消后 daemon 任务放弃。

**WP-08 小助手与 domain**：- [ ] register/remove/rename 命令与 JSON 结果，验收：M0 真机注册/注销通；- [ ] token 生成/轮换 + Keychain 写入，验收：轮换后旧 token 被 daemon 拒；- [ ] 描述符写入与端口更新，验收：daemon 重启换端口后扩展自动跟上；- [ ] Go 侧 fpdomains.go 状态机接线（§6），验收：enabling 超时转 error 单测过。

**WP-09 打包脚本**：- [ ] 自签证书生成 + 私钥离线备份流程，验收：换机能用备份恢复签名身份；- [ ] mygo build → xcodebuild → 注入 → 自签证书签名（内层先签）→ 打 zip 一条命令，验收：codesign --verify --deep --strict 过；- [ ] 不改 make app 默认行为，验收：make app 产物与改前一致；- [ ] 脚本失败时报错指明哪一步，验收：故意断一步能定位；- [ ] 干净 Mac 下载解压放行全流程，验收：按引导三条路径至少一条通、提示原文记录回填架构 §8.7。

**WP-10 设置页 FP 专页**：- [ ] 两家开关 + 状态词 + 状态机呈现（§6.2），验收：各状态（含 Pro 过期只读）逐个可达且文案对；- [ ] Pro 标记与升级引导，验收：未购 Pro 点开启走引导不报错；- [ ] Gatekeeper 放行引导入口（首次打开/更新后），验收：文案与架构 §8.7 三条路径一致；- [ ] 首次开启三步引导，验收：新用户路径走通；- [ ] 在 Finder 中显示/删除本地副本/重置 FP 数据，验收：三动作真机有效；- [ ] FUSE 组并存 + 同盘双开拦截，验收：双开被拦且文案明说先关哪个；- [ ] 其余各盘不显示 FP 开关 + 顶部说明句，验收：截图核对。

**WP-11 OneDrive 接入**：子任务见 §8.1 清单逐项，另加：- [ ] delta 发现器真账号冒烟（新建/改名/删除远端各一次，60 秒内进 Finder）；- [ ] ETag 条件写真账号核实（个人/工作各一，缺哪类标未验）；- [ ] 路径 400 字符与非法字符拒绝文案真机验。

**WP-12 Google Drive 接入**：子任务见 §8.2 清单逐项，另加：- [ ] changes 发现器真账号冒烟；- [ ] 原生文档四类导出打开 + 保存只读报错真机验；- [ ] 同名文件双开区分真机验；- [ ] 共享盘不出现且文案明说（已定不做）；- [ ] 新建同名文件被拒且文案对（已定拒绝）。

**WP-13 Token 写回**：- [ ] TokenSource.OnRefreshed 回调，验收：刷新触发回调单测过；- [ ] 桌面侧写回 secrets（重加密），验收：写回失败不丢旧 token；- [ ] Agent 侧同款写回，验收：Agent 重启后任务不因 token 死；- [ ] OneDrive 真账号刷新后重启验证，验收：M2 会话勾选。

**WP-14 收尾**：- [ ] 桌面退出/重授权/故障注入 Mac 侧清单跑完；- [ ] 结论文档按架构 §9.4 清单写完交用户。

**WP-15～25**：每包开工时按 §7 模板展开子任务，不在此预拆；
WP-15 Dropbox 额外子任务：longpoll 发现器、rev 条件写、
content_hash 跳过、大小写不敏感显示后缀。

## 2. fpapi 协议细则

接口清单与 FPItem 模型见架构 §3.2，本节只补细则。

### 2.1 通用约定

| 项 | 约定 |
|---|---|
| 传输 | `127.0.0.1` 临时端口 HTTP/1.1，JSON；只绑回环，不绑 `0.0.0.0` |
| 鉴权 | `Authorization: Bearer <每 domain token>`；health 也要鉴权（防本机其他进程探活枚举） |
| 协议版本 | 路径带 `/fp/v1/`；health 返回 `{ok, version, protocol: 1, minProtocol: 1}`；扩展启动先比对，protocol 不兼容报「ZyDrive 版本不匹配，请更新应用」，不硬闯 |
| 请求 ID | 扩展每请求带 `X-Request-Id`（UUID）；daemon 日志与错误响应原样回带，诊断导出靠它串联（§11） |
| 超时 | 元数据类（children/item/changes/mkdir/rename/delete）daemon 侧 30s、扩展侧 35s；download/upload 是长任务，走 §2.4 的任务模型，不占一个 HTTP 请求等到底 |
| 并发上限 | 每 domain 元数据请求并发 ≤4、下载 ≤2、上传 ≤2（初值，M1 实测后调）；超限返回 `busy` 错误码，扩展退避重试，不排队堆积 |
| 响应信封 | 成功直接返回业务 JSON；失败统一 `{error: {code, message, retryable, requestId}}`，message 是人话（§11.3），不含 Token/预签名 URL/堆栈 |

### 2.2 错误码与 NSFileProviderError 映射

确切的 `NSFileProviderError` 枚举名以 M0 时 SDK 头文件为准核对，
下表先定语义对应关系，核对后回填本文。

| daemon code | HTTP | 语义 | 扩展映射（语义） | 可重试 | 用户可见文案要点 |
|---|---|---|---|---|---|
| `not_found` | 404 | 条目/父目录不存在 | noSuchItem | 否 | 文件已不存在 |
| `already_exists` | 409 | 同名冲突（新建/改名） | itemAlreadyExists | 否 | 已有同名文件 |
| `conflict` | 409 | 条件写失败、远端已变 | 触发冲突副本流程，不直接报错 | 否 | 已另存为冲突副本 |
| `auth_expired` | 401 | 授权失效需重授权 | notAuthenticated | 否 | 需要重新授权 |
| `daemon_offline` | —（连接失败） | daemon 不在 | serverUnreachable | 是（退避） | 请打开 ZyDrive 应用 |
| `rate_limited` | 429 | 云 API 限流 | serverUnreachable + 退避 | 是（按 retryAfter） | 操作太频繁，稍后重试 |
| `quota_exceeded` | 507 | 云空间不足 | insufficientQuota | 否 | 云盘空间不足 |
| `disk_full` | 507 | 本地磁盘不足（暂存预检） | insufficientQuota | 否 | 本地磁盘空间不足 |
| `too_large` | 413 | 超单文件上限 | cannotSynchronize 类 | 否 | 超过该网盘单文件上限 |
| `read_only_native` | 403 | Google 原生文档保存 | cannotSynchronize 类 | 否 | 原生文档不支持在 Finder 编辑 |
| `pro_expired` | 403 | Pro 过期后写操作（§6.4 只读降级） | cannotSynchronize 类 | 否（续费后自动恢复） | 订阅已过期，文件仍可查看和下载 |
| `invalid_name` | 400 | 文件名不合规（§8 规则） | invalidFilename 类 | 否 | 文件名含不允许的字符 |
| `anchor_expired` | 410 | anchor 落后于日志窗口 | syncAnchorExpired | 否（回退全量枚举） | 无（自动恢复） |
| `page_expired` | 410 | 分页 token 失效 | pageExpired | 否（重枚举该目录） | 无（自动恢复） |
| `busy` | 503 | 并发超限/同条目操作进行中 | serverUnreachable + 短退避 | 是 | 无（自动重试） |
| `internal` | 500 | daemon 内部错误 | cannotSynchronize 类 | 是（一次） | 操作失败，请重试 |

### 2.3 分页 token 格式

- `children` 与 `changes` 共用格式：不透明字符串，daemon 内部编码
  `v1.<base64url(JSON)>`，JSON 含 `{kind, domainId, parentId 或 anchor,
  offset, snapshotSeq, issuedAt}`；扩展只原样传回，不解析。
- `snapshotSeq` 钉住分页开始时的变更日志尾序号：分页期间新变更不进
  本轮分页，靠后续 changes 补齐，避免翻页时条目重复/漏失。
- token 有效期 10 分钟；过期或 snapshot 已被修剪 → `page_expired`，
  扩展重枚举该目录。单页上限 200 条（初值，M1 用大目录实测后调；
  架构 §10.2 的 2 万条断言教训是上限红线，不是目标值）。

### 2.4 长任务（download/upload）与幂等重试

- download/upload 采用任务模型：`POST` 立即返回 `{taskId, stagingPath?}`，
  扩展轮询 `GET /fp/v1/{domain}/tasks/{taskId}` 取
  `{state: running/done/failed, bytesDone, bytesTotal, error?}`；
  轮询间隔 500ms 起、退避到 2s。任务记录落 `fp_staging`（§3.3），
  daemon 重启后 running 任务标 failed（`internal`，可重试），不假装续跑。
- 幂等键：扩展每次用户动作生成 `Idempotency-Key`（UUID），重试复用。
  daemon 以 `(domainId, idempotencyKey)` 去重 24 小时：重复 POST 返回
  原任务/原结果，不重复上传、不重复建文件。
- mkdir/rename/delete 天然按结果幂等处理：目标已是期望状态（如删已删
  条目、改名到同名且为同一条目）返回成功，不报错。
- 扩展重试策略：仅 `retryable=true` 的错误重试，最多 3 次、指数退避
  （1s/4s/15s）；`rate_limited` 按响应 `retryAfterSec` 等待，不叠加
  自己的退避。daemon 侧不循环重试云调用（架构 §6.3 第 6 点）。

### 2.5 接口逐项细则

| 接口 | 幂等 | 关键语义 |
|---|---|---|
| `GET health` | 是 | 返回 protocol/minProtocol/daemon 版本；扩展每次启动先调 |
| `GET domains` | 是 | 只回本 token 对应 domain 的状态，不枚举其他 domain |
| `GET {domain}/root` | 是 | 根条目代理 ID 固定为 `root:<domainId>`，不入 fp_items |
| `GET children` | 是 | 懒枚举现列；浏览缓存命中直接回并标 `cached: true`，后台刷新后经变更日志补推 |
| `GET item` | 是 | 只读 fp_items；未知 ID 返回 `not_found`，不回源云端猜 |
| `GET changes` | 是 | 只推已知范围（§3.2）；anchor 推进到日志尾而非最后一条返回项 |
| `POST download` | 幂等键去重 | 同条目已有 running 下载任务时返回同一 taskId，不重复下 |
| `POST upload` | 幂等键去重 | 哈希跳过也算 done，响应标 `skipped: true` 供日志核对 |
| `POST mkdir` | 结果幂等 | 同名文件夹已存在返回已有条目；同名文件存在返回 `already_exists` |
| `POST rename` | 结果幂等 | 代理 ID 不变；目标父目录不在已知范围时先补枚举父链再执行 |
| `POST delete` | 结果幂等 | 已删返回成功；删文件夹默认递归语义以驱动为准，接入清单逐家核实 |
| `GET thumbnail` | 是 | 无缩略图能力返回 404，扩展不重试；响应带缓存头，系统自行缓存 |
| `POST refresh` | 是 | 触发发现器立即跑一轮；已有在途轮次时合并，不叠加打 API |
| `GET tasks/{id}` | 是 | 任务终态保留 24 小时可查（§3.3） |
| `POST tasks/{id}/ack` | 是 | 扩展确认物化完成，daemon 删暂存；重复 ack 返回成功 |

请求体字段校验在 fpapi 层完成：未知字段忽略（向前兼容），必填缺失
返回 `internal` 以外的参数错误码 `invalid_name` 同级的 `bad_request`
（400，不可重试）；`bad_request` 只应出现在开发期，生产出现即记
error 日志并进诊断导出。

### 2.6 请求/响应 JSON 示例（草案，实施时可调）

```json
// GET /fp/v1/{domain}/children?parentId=&pageToken=  →
{"items":[{"id":"9f2c…","parentId":"","name":"报告.docx","isDir":false,
  "size":12345,"modTime":"2026-12-17T08:00:00Z","hash":"…",
  "hashKind":"sha1","mime":"application/vnd.openxmlformats-…",
  "version":"etag-or-rev","readOnly":false,"deleted":false}],
 "nextPageToken":"v1.…","cached":false}
// POST /fp/v1/{domain}/download  {"id":"9f2c…"}  →
{"taskId":"…","state":"running","bytesTotal":12345}
// GET /fp/v1/{domain}/tasks/{taskId}  →
{"taskId":"…","state":"done","bytesDone":12345,"bytesTotal":12345,
 "stagingPath":"staging/<domainId>/<taskId>.done","skipped":false}
// POST /fp/v1/{domain}/upload
// {"id":"9f2c…","stagingPath":"staging/<domainId>/<taskId>.part",
//  "size":12345,"mtime":"2026-12-17T08:00:00Z","baseVersion":"…"}
// 失败统一：{"error":{"code":"auth_expired","message":"…",
//  "retryable":false,"requestId":"…"}}
```

字段约定：`id` 永远是代理 ID；`version` 是条件写依据（ETag/rev，
无则空）；`readOnly` 为原生文档等只读条目；时间一律 RFC3339 UTC；
未知字段忽略（向前兼容）。

### 2.7 Go / Swift 接口草案（签名级，实施时可调）

```go
// internal/fileops（草案）
type Service interface {
    List(ctx context.Context, mountID, parentRef string) ([]domain.Node, error)
    Stat(ctx context.Context, mountID, ref string) (domain.Node, error)
    Download(ctx context.Context, mountID, ref string, w io.Writer, progress func(done, total int64)) (domain.Node, error)
    Upload(ctx context.Context, mountID, parentRef, name string, src SeekableSource, opts UploadOpts) (domain.Node, error)
    Mkdir(ctx context.Context, mountID, parentRef, name string) (domain.Node, error)
    Rename(ctx context.Context, mountID, ref, newParentRef, newName string) (domain.Node, error)
    Delete(ctx context.Context, mountID, ref string) error
}
type UploadOpts struct { BaseVersion, BaseHash string; PreserveModTime time.Time }
// 条件写失败返回哨兵错误 ErrConflict，fpapi 映射 conflict 码。

// internal/changefeed（草案）
type Feed interface {
    Start(ctx context.Context, mountID string) error
    Stop(mountID string)
    Changes(ctx context.Context, mountID, consumerID string, afterSeq int64, limit int) ([]Change, int64, error)
    Ack(ctx context.Context, mountID, consumerID string, seq int64) error
    Signal(mountID string) // refresh 触发立即跑一轮
}
```

```swift
// Shared（草案）
protocol DaemonClient {
    func health() async throws -> Health
    func children(domain: String, parentId: String, pageToken: String?) async throws -> ChildrenPage
    func changes(domain: String, anchor: String?) async throws -> ChangesPage
    func startDownload(domain: String, id: String, idempotencyKey: String) async throws -> TaskInfo
    func startUpload(domain: String, req: UploadRequest, idempotencyKey: String) async throws -> TaskInfo
    func task(domain: String, taskId: String) async throws -> TaskInfo
}
```

草案只定形状不定细节：方法名、参数打包方式实施时按 Go/Swift
惯例调整，但「fileops 是唯一文件操作入口、changefeed 是唯一
变更入口、扩展只调 DaemonClient」三条边界不变。

## 3. 数据模型细则

表结构骨架见架构 §5.5，本节补齐其余表与字段语义。迁移号用实施时的
下一个（现状 v78，见文首出入说明），一个迁移建全部 FP 表。

### 3.1 change_log 与消费者 offset

```sql
CREATE TABLE change_log (
    mount_id   TEXT NOT NULL,
    seq        INTEGER NOT NULL,        -- 每 mount 单调递增，从 1 起
    item_id    TEXT NOT NULL DEFAULT '',-- 代理 ID；未知范围变更可为空，靠 ref 定位
    ref        TEXT NOT NULL DEFAULT '',
    parent_ref TEXT NOT NULL DEFAULT '',
    kind       TEXT NOT NULL,           -- upsert / delete / rename
    name       TEXT NOT NULL DEFAULT '',
    is_dir     INTEGER NOT NULL DEFAULT 0,
    size       INTEGER NOT NULL DEFAULT -1,
    mod_time   TEXT NOT NULL DEFAULT '',
    hash       TEXT NOT NULL DEFAULT '',
    hash_kind  TEXT NOT NULL DEFAULT '',
    version    TEXT NOT NULL DEFAULT '',
    origin     TEXT NOT NULL DEFAULT 'remote', -- remote / fp / sync / ui
    created_at TEXT NOT NULL,
    PRIMARY KEY (mount_id, seq)
);
CREATE TABLE change_consumers (
    mount_id    TEXT NOT NULL,
    consumer_id TEXT NOT NULL,  -- fp:<domainId> / sync:<jobId> / ui
    offset_seq  INTEGER NOT NULL DEFAULT 0,
    updated_at  TEXT NOT NULL,
    PRIMARY KEY (mount_id, consumer_id)
);
CREATE TABLE change_feed_state (
    mount_id   TEXT PRIMARY KEY,
    cursor     TEXT NOT NULL DEFAULT '',  -- 发现器私有游标，不外露
    last_ok_at TEXT NOT NULL DEFAULT '',
    last_err   TEXT NOT NULL DEFAULT ''
);
```

- seq 分配在写事务内完成（`MAX(seq)+1` 同事务），不靠自增列跨 mount
  混排；消费者只认本 mount 的 seq。
- 同一条目短时间多次变更不合并入日志（日志是事实记录），合并只发生在
  信号层（debounce 后一次 `signalEnumerator`，架构 §5.3）；changes
  接口可对同一 item_id 只回最后一条，anchor 仍推进到日志尾。
- 修剪：保留 `seq > min(所有消费者 offset) - 1000` 且不超过 30 天；
  无消费者的 mount 只留最近 1000 条。修剪任务每日跑一次，
  修剪后落后消费者走 `anchor_expired` 回退（§2.2）。
- 换凭证/删 Mount：该 mount 的 change_log、consumers、feed_state、
  fp_items、fp_domains 一并清（架构 §5.1 游标归属）。

### 3.2 fp_items 已知范围与 baseVersion

在架构 §5.5 表上补三列：

| 列 | 语义 |
|---|---|
| `known_scope` | `enumerated`（列过其父目录）/ `materialized`（系统下载过）/ `pinned`（固定保留）；working set 只回这三类，changes 只推这三类 |
| `base_version` | 最近一次物化/上传成功时远端的 version；上传条件写的依据。物化成功与上传成功都更新；远端变更被发现时**不**更新（那正是冲突信号） |
| `base_hash` | 同上时点的可信哈希（无可信哈希的盘为空）；哈希跳过比对的是暂存文件哈希 vs `base_hash`，不是 vs 当前远端哈希 |

- 已知范围只增不减（条目被删转 tombstone）；domain 关闭重开后
  known_scope 保留，避免重开后全量重枚举。
- 代理 ID 发放：懒枚举或变更发现首次见到 `(domain_id, stable_id)`
  或 `(domain_id, ref)` 时发 UUID 并落表；stable_id 非空时以它为
  匹配键（改名不换 ID），为空时以 ref 为键、改名时由 rename 接口
  显式更新 ref 保 ID。匹配不到又疑似同一文件（同父同名同大小）
  不自动合并，宁可发新 ID 也不错认。

### 3.3 暂存登记 fp_staging

```sql
CREATE TABLE fp_staging (
    task_id     TEXT PRIMARY KEY,
    domain_id   TEXT NOT NULL,
    item_id     TEXT NOT NULL DEFAULT '',
    direction   TEXT NOT NULL,      -- download / upload
    staging_path TEXT NOT NULL,     -- 共享容器内相对路径
    state       TEXT NOT NULL,      -- running / done / failed
    bytes_total INTEGER NOT NULL DEFAULT -1,
    bytes_done  INTEGER NOT NULL DEFAULT 0,
    idempotency_key TEXT NOT NULL DEFAULT '',
    created_at  TEXT NOT NULL,
    updated_at  TEXT NOT NULL
);
CREATE UNIQUE INDEX idx_fp_staging_idem
    ON fp_staging(domain_id, idempotency_key) WHERE idempotency_key <> '';
```

- daemon 启动清扫：state=running 的行标 failed 并删暂存文件；
  done/failed 超过 24 小时的行与文件一并删；登记表里没有的暂存
  目录孤儿文件超过 1 小时删（§4.3）。

## 4. 暂存区生命周期

### 4.1 命名与布局

```text
<App Group 容器>/staging/<domainId>/<taskId>.part   下载中/待上传
<App Group 容器>/staging/<domainId>/<taskId>.done   下载完成待系统物化
<App Group 容器>/descriptor.json                    描述符（架构 §2.5）
```

- 文件名只含 UUID，不含原文件名（避免非法字符与路径长度问题）；
  原名只出现在 fpapi 响应与登记表里。
- download 写 `.part`，写完校验 size（及可信哈希，若有）后原子改名
  `.done` 再通知扩展；扩展只把 `.done` 交给系统。

### 4.2 硬链接与回退

- upload：扩展先试硬链接本地副本到 `<taskId>.part`；失败（跨卷、
  沙箱拒绝）回退复制；两种方式都在响应里标明 `linkMode` 供日志与
  M0 结论统计。硬链接的暂存文件 daemon 只读不改，上传完删链接
  不影响本地副本。
- download 的 `.done` 交给系统后，daemon 不立即删：等扩展回调
  `POST /tasks/{id}/ack` 或 1 小时清扫兜底（系统物化是移动还是
  复制 **待核实**，M1 实测后定 ack 是否必需）。

### 4.3 空间预检与清理

- download 前预检：暂存卷剩余空间 ≥ 文件大小 + 256 MiB 余量，
  不够返回 `disk_full`，不开始下载。upload 复制回退时同理预检。
- 清理时机：upload 成功/失败终态立即删暂存；download 见 §4.2；
  daemon 启动清扫（§3.3）；设置页「重置 FP 数据」连暂存目录一起清。
- 暂存总量上限：单 domain 同时 running 任务受 §2.1 并发上限约束，
  不另设总量配额；磁盘紧张时靠预检与系统逐出，不自建 LRU
  （架构 §6.1）。

### 4.4 路径安全

- daemon 只接受登记表里存在的 staging_path，且必须落在
  `<App Group 容器>/staging/<domainId>/` 之内：先 `filepath.Clean`，
  再校验前缀，拒绝 `..`、绝对路径注入与符号链接（`Lstat` 确认是
  普通文件且不是链接；硬链接的 link count >1 是预期内的，不拒绝）。
- 扩展传来的路径一律不信任：taskId 必须是登记表里的 UUID，
  路径由 daemon 按 taskId 反查，不用扩展传的路径拼文件系统操作。

## 5. Swift 侧模块拆分

工程 `ZyDriveFileProvider/`，两 target（扩展 + 小助手）共享
`Shared/` 代码。DTO 由 WP-01 schema 生成，不手写两份。

| 模块 | 职责 | 关键接口（语义） |
|---|---|---|
| `Extension.swift` | `NSFileProviderReplicatedExtension` 主类：系统回调分发、生命周期 | create/modify/delete/fetch/evict 回调 → 转调 DaemonClient |
| `Enumerator.swift` | 三种枚举器：目录子项、working set、changes；分页与 anchor 原样传回 | `enumerateItems` / `enumerateChanges` → `GET children/changes` |
| `Item.swift` | FPItem DTO → `NSFileProviderItem` 映射：capabilities 按 Caps 与只读规则、版本/哈希字段填充 | `init(dto:)`；capabilities 映射表与 §8 清单对齐 |
| `DaemonClient.swift` | HTTP 客户端：鉴权头、请求 ID、超时、重试（§2.4）、错误码翻译 | `send(_:) async throws -> Response`；错误统一抛 `FPError(code)` |
| `Descriptor.swift` | 读 App Group 描述符 + Keychain token；每次调用前重读（无状态铁律，架构 §3.1） | `load() -> (port, domains, token)`；读不到 → `daemon_offline` |
| `Staging.swift` | 硬链接/复制进暂存、暂存 URL 交系统、ack 回调 | `stageIn(url:) -> stagingPath`；`handOff(path:)` |
| `Progress.swift` | 任务轮询 → `NSProgress` 报告；取消时通知 daemon 放弃任务 | `track(taskId:, progress:)` |
| `Helper/main.swift` | 小助手：addDomain/removeDomain/改名、token 生成轮换、描述符写入；被 Go 侧以命令行或 XPC 调用（M0 定形态） | `register/remove/rename --domain-id --display-name`，退出码 + JSON 结果 |
| `Shared/DTO.swift` | schema 生成的 DTO 与错误码枚举 | 与 Go 侧生成代码同源 |

- 扩展内禁止出现：云 API 地址、OAuth 逻辑、Token 字面量、文件内容
  解析。代码审查时按此清单查（架构 §3.1 铁律）。
- Swift 单测只测纯逻辑：Item 映射、错误翻译、描述符解析、分页
  token 透传；系统回调本身靠 Mac 真机清单（§11.4）。

## 6. Domain 生命周期状态机

### 6.1 状态与转换

| 状态 | 含义 | 进入条件 | 退出条件 |
|---|---|---|---|
| `off` 未开启 | 开关关，无 domain | 初始；用户关开关；删 Mount | 用户开开关 → `enabling` |
| `enabling` 开启中 | 小助手注册中/首次枚举中 | 开开关 | 注册成功 → `on`；失败 → `error` |
| `on` 已开启 | domain 正常，daemon 在线 | 注册成功且 health 通 | 授权失效 → `auth_expired`；daemon 退出 → `daemon_offline`；关开关 → `off` |
| `auth_expired` 授权过期 | domain 在，云凭证失效 | daemon 标 Mount auth_expired（架构 §7.3） | 重授权成功 → `on`；关开关 → `off` |
| `daemon_offline` | domain 在，daemon 不在（桌面退出） | health 不通且 domain 已注册 | daemon 回来 → `on`（或 `auth_expired`） |
| `error` 错误 | 注册失败/扩展未启用/版本不匹配 | addDomain 失败、系统开关未开、protocol 不兼容 | 用户重试开开关 → `enabling`；关开关 → `off` |
| `on_readonly` 已开启·只读 | domain 正常但 Pro 已过期（用户 2026-12-17 定保留只读） | `on` 状态下 Pro 资格失效 | 续费/资格恢复 → `on`（自动，不用重开开关）；关开关 → `off`；授权失效 → `auth_expired` |

- 状态真相在 daemon（fp_domains + Mount 状态 + health），设置页与
  侧栏只读展示；扩展不维护状态，daemon 不在时 Finder 侧靠系统
  本地副本 + `daemon_offline` 错误文案（§11.3）。
- `enabling` 超时 30 秒转 `error` 并给出可读原因，不无限转圈。

### 6.2 设置页呈现与文案

| 状态 | 开关 | 状态词（人话） | 可用动作 |
|---|---|---|---|
| off | 关 | 未开启 | 开启 |
| enabling | 开（禁用） | 正在开启… | 无 |
| on | 开 | 已开启 · 在 Finder 边栏「位置」里 | 在 Finder 中显示、关闭、删除本地副本 |
| auth_expired | 开 | 授权已过期，文件暂时打不开 | 重新授权、关闭 |
| daemon_offline | 开 | ZyDrive 未运行，打开应用后恢复 | 打开应用（本机即应用内，不显示）、关闭 |
| error | 开 | 开启失败：<原因> | 重试、查看引导、关闭 |
| on_readonly | 开 | 已开启 · 只读（Pro 已过期） | 续费、在 Finder 中显示、关闭、删除本地副本 |

- 首次开启引导三步（架构 §8.5）：应用放进 /Applications → 系统设置
  打开 ZyDrive 的 File Provider 开关 → 回来验证。检测不到系统开关
  状态时文案不假装已检测，只给跳转指引。
- S3/R2 的行在开启前多一句永久删除警告（架构 §6.5）：
  「这里删除文件是永久删除，不进回收站。」
- 关开关确认文案（Q5 已定保留副本）：「关闭后 Finder 里不再显示
  这个网盘，已下载到本机的文件会保留，可稍后手动删除。」

### 6.3 开关操作时序

开启（off → on）：

1. 设置页点开启 → daemon 校验 Mount 授权状态与 Pro 资格（暂定 Pro，
   架构 Q3；资格校验走现有 Pro 接线，不新造）。
2. 生成 domain UUID 与回环 token，写 fp_domains（state=enabling）、
   描述符、Keychain。
3. 调小助手 addDomain；失败回滚 fp_domains 行与 token，状态转 error
   并带原因。
4. 启动该盘变更发现器，消费者 offset 初始化为日志尾（不重放历史）。
5. health 自检 + 根目录预枚举一次，成功转 on，设置页状态词更新；
   失败转 error，已注册 domain 保留供重试，不反复注册新 UUID。

关闭（on → off）：停发现器 → 小助手 removeDomain（保留本地副本，
Q5）→ fp_domains 标 off（行保留，fp_items 与 known_scope 保留，
重开复用同一 domain UUID 与代理 ID）→ token 保留但 daemon 拒绝
该 domain 的 fpapi 请求。删 Mount 时才真正删行与全部 FP 数据。

重授权恢复（auth_expired → on）：Mount 凭证更新成功事件触发，
daemon 重启发现器并做一轮增量发现，状态自动转 on，不要求用户
再点开关；Finder 里已打开的占位符下次访问即恢复。

### 6.4 第一版发布呈现（与架构 §9.6 对齐）

- Pro：未购 Pro 时两家 FP 开关可见、带 Pro 标记，点开启走现有
  Pro 升级引导。
- **Pro 过期保留只读（用户 2026-12-17 定，架构 §9.6）**：已开启
  domain 转 `on_readonly`（§6.1），不关闭、不消失。能：枚举、
  下载打开、逐出、关开关、删本地副本。不能：上传保存、新建、
  改名、移动、删除云端——daemon 对写接口统一返回 `pro_expired`
  （§2.2），文案「挂载是 Pro 功能，订阅已过期，续费后自动
  恢复；文件仍可查看和下载」。过期期间本地副本改动只留本地、
  标未同步；续费后自动转回 `on` 并对积压改动走哈希/条件写/
  冲突副本全流程，不静默覆盖。过期判定与宽限期走现有 Pro 接线。
- 设置页专页第一版内容见 WP-10 子任务清单；其余各盘不显示开关。
- FUSE 组与 FP 组同页分开标注，同盘双开拦截（WP-10）。
- 官网功能表第一版标注「Finder 挂载：OneDrive、Google Drive
  （Pro）」，发布时同步，本文只标注不执行；下载页/购买页提前
  告知 Gatekeeper 放行步骤（架构 §8.7，付款前告知）。

## 7. 逐家接入清单模板

每家接入时复制此模板逐项打勾，未知项当场核实回填本文 §8 表格：

- [ ] 变更发现：delta 接口/游标语义/删除标记；或轮询范围与间隔
- [ ] 条件写：机制（rev/ETag/版本号）、冲突时错误形态、Caps 新字段
- [ ] 回收站：DeleteToTrash 真值、删除后恢复路径、永久删除警告需要否
- [ ] 哈希：算法、可信度（内容哈希还是 ID/ETag）、哈希跳过可用否
- [ ] 原生文档/无字节文件：只读规则与报错文案
- [ ] 单文件上限与超限错误形态；Caps.MaxFileSize 与代码一致
- [ ] 空文件夹：真文件夹还是占位对象；空目录删除/改名语义
- [ ] 文件名规则：非法字符、大小写、同名共存、长度上限（§8 策略套用）
- [ ] 断点续传：有无、会话过期行为、FP 上传接线
- [ ] 缩略图：SupportsThumbnail 真值、尺寸与格式
- [ ] 限流：429 形态、Retry-After 有无、轮询克制度
- [ ] 真账号冒烟：枚举/下载/上传/改名/删除/冲突各一次（Mac 清单）

## 8. 逐家已知项（2026-12-17 对照代码 Caps 与架构文档）

| 盘 | 变更 | 条件写 | 回收站 | 哈希 | 原生文档 | 单文件上限（Caps） | 空文件夹 | 接入 |
|---|---|---|---|---|---|---|---|---|
| Google Drive | delta（changes.list） | 待核实（驱动未解析 ETag/headRevisionId，未实现） | 是 | md5 可信 | 只读物化（已定） | 5 TiB | 真文件夹；**同名可共存**（§9 策略） | **第一版（后）** |
| OneDrive | delta | 待核实（驱动未解析 eTag，未实现 If-Match） | 是 | sha1 可信 | 无 | 250 GiB | 真文件夹 | **第一版（先）** |
| Dropbox | delta + longpoll | rev（WP-15 落地） | 是（无回收站列表） | content_hash 可信 | 无 | 2 TiB | 真文件夹；大小写不敏感 | P1 首位 |
| S3/R2 | 轮询已访问目录 | 待核实（ETag If-Match，R2 与 S3 可能不同） | **否，永久删除** | etag 非内容哈希（分片时） | 无 | 5 TiB | 占位对象（零字节 key） | P2 |
| Drime | 轮询（克制，429 惩罚重） | 待核实 | 是 | 非内容哈希（URL 安全 ID） | 无 | Caps 未声明（0）待核实 | 待核实 | P2 |
| Box | 轮询（Events API 待核实） | 待核实（ETag） | 是 | sha1 可信 | 无 | 50 GiB | 真文件夹 | P2 |
| pCloud | 轮询（diff 待核实） | 待核实 | 是 | 无 | 无 | Caps 未声明（0）待核实 | 真文件夹 | P2 |
| MEGA | 轮询（全树遍历慢） | 待核实（预计无） | 是 | 无 | 无 | Caps 未声明（0）待核实 | 真文件夹 | P2 |
| 天翼云盘 | 轮询 | 待核实 | 是（Caps） | md5 可信 | 无 | 2 GiB（Caps；免费账号另有日限额） | 待核实 | P2 |
| 本地 | 不参与 | — | — | — | — | — | — | 不建 domain |

补充已知项：断点续传 7 家（Drive/OneDrive/Dropbox/S3/Drime/Box/天翼），
pCloud/MEGA 无、整文件重传；缩略图 Drive/OneDrive/Dropbox/Drime/天翼
有，S3/Box/pCloud/MEGA 无；保留源 mtime 不支持 S3/R2、MEGA、天翼
（Caps.SupportsPreserveModTime），FP 上传后 Finder 显示时间以远端
回报为准，不承诺与本地一致。

### 8.1 OneDrive 硬问题细则（第一版，代码已核实项标注）

| 问题 | 现状（代码核实） | 第一版处理 | 验收 |
|---|---|---|---|
| delta 游标与分页 | `Delta` 已实现：空游标 `token=latest` 建基线，nextLink 分页到 deltaLink；deleted facet 标记删除；无父引用的活条目标 `pathUnknown`（onedrive.go:1896） | 发现器持 deltaLink 入变更日志；`pathUnknown` 条目不推 Finder、记日志并触发该目录重枚举 | 远端新建/改名/删除 60 秒内反映；分页大批量不丢不重（mock + 真账号） |
| ETag 条件写 | **未实现**：itemFields 不含 eTag/cTag，上传无 If-Match | itemFields 加 eTag；简单 PUT 与上传会话完成步带 If-Match（Graph 是否支持两类账号都待核实）；不支持则退回 Stat+sha1 比对并在结论文档明说 | 远端先改后本地保存 → 冲突副本；个人/工作账号各验一类 |
| 上传会话分片 | 已实现 ResumableUploader，分片 5 MiB，会话持久化可跨重启续传 | FP 上传走同一路径；会话过期重建不重复传已确认分片 | 大文件上传中断后重试续传（日志分片计数） |
| 路径总长约 400 字符 | Caps.MaxPathLen=400 已声明 | 新建/改名/移动前 daemon 按完整路径校验，超限 `invalid_name` 并说明总长 | 深路径新建被拒且文案明说 400 上限 |
| 非法字符与保留名 | Caps 已声明非法字符集与 CON/PRN 等保留名 | 按 §9 策略拒绝并指明字符；尾随点/空格一并拒绝 | 逐字符新建被拒、文案带字符 |
| 回收站语义 | DeleteToTrash=true；回收站列表走 drive-scoped 端点（已有教训） | Finder 删除进回收站；不做 FP 内回收站枚举 | 删除后网页回收站可恢复 |
| 个人 vs 工作/学校 | 图床与回收站已有两类账号分支先例；delta/上传端点差异未全核实 | 接入时两类账号各跑冒烟，差异回填本表；用户只有一类时另一类标未验 | §11.5 用例两类各勾或标未验 |
| refresh token 轮换不写回 | OnRefreshed 不存在（已核实），轮换新值只在内存 | WP-13 第一版内修：回调写回 secrets，桌面+Agent 两侧 | 刷新后重启桌面挂载仍可用 |

### 8.2 Google Drive 硬问题细则（第一版，代码已核实项标注）

| 问题 | 现状（代码核实） | 第一版处理 | 验收 |
|---|---|---|---|
| ID 型 ref 与代理 ID | IDBased=true；resolve 接受 ID/路径双形态（v0.72.71 修过混用事故） | fp_items 以 stable_id 为匹配键发代理 ID，ref 不出 daemon；resolve 双形态只在驱动内部 | 改名/移动后代理 ID 不变、本地副本不重下 |
| changes 游标与 removed | `Delta` 已实现：startPageToken 建基线，分页到 newStartPageToken，removed/trashed 标 `removed`，父路径重建（drive.go:1692） | 发现器持 pageToken 入变更日志；removed 转墓碑推已知范围 | 远端新建/改名/删除/移入回收站 60 秒内反映 |
| 原生文档只读 | exportMimes 四类：文档→docx、表格→xlsx、演示→pptx、绘图→png；其余 google-apps 类型无映射 | 显示导出名带扩展名；物化导出文件；保存报 `read_only_native`；无映射类型打开报不支持并明说类型 | 四类各打开一次能看、保存被拒文案对；表单类打开报错不崩 |
| 同名共存 | Drive 允许同目录同名；驱动以 ID 区分 | 已有同名：显示名后缀区分（§9），代理 ID 各自独立；**新建/改名/移动到同名一律拒绝（用户 2026-12-17 定）**，返回 `already_exists`，文案「已有同名文件，Google Drive 挂载里不能新建同名文件，请换个名字」，与 Finder 语义及其他盘一致 | 两个已有同名文件都在、分别打开内容不串；Finder 新建同名被拒且文案对 |
| 共享盘 Shared Drives | 驱动未接 supportsAllDrives（代码无此参数） | **第一版不做（用户 2026-12-17 定）**：共享盘不出现在 Finder，设置页 FP 专页与悬停说明写明「Google 共享盘暂不支持挂载，个人盘文件正常显示」 | 文案明说；共享盘文件不出现也不报错 |
| 750 GB/天限额 | 已知口径（官方限额）；驱动错误映射未专门处理 | 403/429 映射 rate_limited/quota 类错误 + 退避；悬停说明写明 750 GB/天与单文件 5 TiB | mock 403 触发文案与退避；悬停说明截图核对 |
| 条件写 | **未实现**：fileFields 无 ETag/headRevisionId，上传无条件头 | 先核实 Drive files.update 的 If-Match/ETag 支持；支持则新加，不支持退回 Stat+md5 比对并明说竞态窗口 | 远端先改后本地保存 → 冲突副本（两种路径都须过） |
| 上传分片 | ResumableUploader 已实现，分片 32 MiB | FP 上传走同一路径；原生文档不走上传 | 大文件中断续传日志为证 |

## 9. 文件名规则与统一策略

### 9.1 规则表（已知 + 待核实）

| 维度 | macOS/APFS 侧 | 云侧差异 | 策略 |
|---|---|---|---|
| 非法字符 | `/` 与 `:` 不能出现在 Finder 文件名 | OneDrive 另禁 `" * < > ? \ \|`（接入时核实清单）；其余各家待核实 | 新建/改名时 daemon 按目标盘规则校验，命中返回 `invalid_name` 并指明字符，不自动改名 |
| 大小写 | APFS 默认大小写不敏感、保留大小写 | Dropbox 大小写不敏感；S3 key 大小写敏感；Drive 同名可共存 | 同目录大小写仅差一字母的两个文件：枚举时后到者显示名加 ` (2)` 后缀并记日志，代理 ID 不变；上传新文件与已有仅大小写不同 → `already_exists` |
| Unicode 规范化 | APFS 规范化不敏感（NFC/NFD 视为同名） | 各云多为字节/码点敏感，待核实 | 枚举与新建都先 NFC 规范化再比对；远端已有 NFD 名显示为 NFC 形态，改名回写用 NFC |
| 尾随空格/点 | Finder 会修剪尾随空格；尾随点可存在但易混淆 | OneDrive 禁尾随点/空格（核实）；S3 允许 | 新建/改名拒绝尾随空格与尾随点（`invalid_name`），不静默修剪；远端已有此类名照常显示、打开，改名时才要求改掉 |
| 保留名 | `.`、`..`、以 `.` 开头为隐藏文件 | OneDrive 禁 CON/PRN/AUX/NUL 等（核实） | 目标盘保留名一律拒绝新建/改名并说明；隐藏文件照常枚举（Finder 自行决定显隐） |
| 长度 | 单段 255 字节（APFS） | OneDrive 路径总长约 400 字符（架构 §9.2）；其余待核实 | 超限返回 `invalid_name` 并说明是单段还是总长超限；不截断 |
| 同名共存 | 同目录不许同名 | Drive 允许同名文件共存 | 已有同名枚举时显示名加 ` (2)`/` (3)` 后缀区分，代理 ID 各自独立，后缀只是显示层；**新建/改名/移动到同名一律拒绝（用户 2026-12-17 定）**，不靠 Finder 制造新的同名共存 |

### 9.2 用户可见行为原则

- 拒绝优于静默改名：任何自动改名都会让用户找不到文件；唯一例外是
  冲突副本（架构 §6.4）与显示层后缀（上表），两者都明示。
- 错误文案带具体原因与字符（§11.3），不报裸错误码。

## 10. 并发冲突场景矩阵

| 场景 | 预期结果 |
|---|---|
| 本地编辑中，远端改名 | 上传按代理 ID 定位（stable_id/ref 已更新），内容传到新名文件；不产生旧名副本 |
| 本地编辑中，远端删除 | 上传发现目标已删：本地版本以冲突副本名在原目录重建，文案说明「原文件已被删除，你的版本已另存」；不静默丢弃 |
| 本地删除，远端同时编辑 | 删除按删除执行（进回收站的盘可恢复）；远端新版进回收站不丢；S3 永久删除场景设置页已预警告 |
| 改名 vs 改名（两边改不同名） | 先到者生效；后到者改名请求发现名字已变，返回 `conflict`，Finder 显示先到者的名字，本地副本内容不受影响 |
| 移动文件夹进自身子树 | daemon 校验祖先链，拒绝并返回 `invalid_name` 类错误，文案「不能把文件夹移到它自己里面」；不产生云端半成品 |
| 同名冲突（新建/移动到已有同名） | 返回 `already_exists`，由 Finder 弹替换/保留两者；选替换走条件写（baseVersion 为被替换文件当前版本），选保留两者由系统加后缀后重试 |
| 离线编辑后重连 | 本地副本照常改；重连后上传走哈希跳过/条件写/冲突副本全流程；离线期间远端也改了 → 冲突副本，不覆盖 |
| 离线删除后重连 | 重连后执行删除；期间远端编辑过的文件进回收站（可恢复盘），不做「删除 vs 编辑」弹窗打断 |
| 同步任务与 FP 同时改同一文件 | 原型/P1 期按架构 §6.6：FP 改云端、同步下一轮看到新版，另一边也改则同步报冲突保留双方；P3 基线联动后 FP 自产变更不误报 |
| 大文件上传中用户改名/删除本地副本 | 上传任务继续传完到原代理 ID；改名在上传完成后由变更日志同步；删除本地副本不取消已开始的上传，取消走 Finder 同步状态的停止动作（待核实系统行为） |

## 11. 测试计划

### 11.1 Go 契约测试（VM 内可跑，不占用户带宽）

- mock provider（内存实现 Provider + DeltaSource + ResumableUploader）
  驱动 fpapi 全流程：枚举分页、懒枚举不全扫、下载暂存、上传哈希
  跳过、条件写冲突转副本、改名保 ID、删除墓碑、错误码逐个触发。
- 变更日志消费者测试：双消费者互不吞、offset 持久化、修剪与
  `anchor_expired` 回退、信号合并计数。
- 暂存测试：路径穿越/符号链接拒绝、空间预检、崩溃清扫、幂等去重。
- 文件名规则测试：§9 表格逐行用例（大小写、NFC、尾随点、同名后缀）。
- 既有 `internal/storage/contracttest` 套件扩展 FP 相关能力断言
  （条件写、哈希可信度声明与行为一致）。

### 11.2 Swift 单元测试

Item 映射（capabilities/只读/大小写后缀显示）、错误码翻译表全覆盖、
描述符解析容错、分页 token 透传、重试退避时序（假时钟）。

### 11.3 故障注入（VM 内模拟 + Mac 清单各一份）

| 故障 | 预期 |
|---|---|
| daemon 被杀（上传/下载中） | 任务标 failed、暂存清扫、Finder 报 daemon 离线文案；重启后重试成功 |
| Token 过期 / refresh 失效 | 自动刷新一次；失效转 `auth_expired` 状态与文案，重授权后恢复 |
| 云 API 429 | 退避按 retryAfter；Drime 轮询失败即停不连环打 |
| 磁盘满 | 预检拒绝新下载；上传复制回退预检拒绝；已物化文件不受影响 |
| 睡眠唤醒 | 发现器游标续跑不丢变更；长轮询断开自动重连 |
| 断网重连 | 离线编辑/删除按 §10 矩阵收敛；不产生重复上传（幂等键） |
| 扩展被系统杀掉重启 | 无状态重读描述符，枚举 anchor 续上，不重复下载已物化文件 |
| fp_items 损坏/被清 | 重置入口可用；重置后重新枚举、代理 ID 全换的后果有警告文案 |

### 11.4 Mac 真机验收清单（按会话集中）

每会话一次打包、一次安装，用户按清单逐项勾，失败项截图 + 导出诊断
（§12.2）回传。清单条目以架构 §9.3/§10.1 验收标准为准，此处只排会话：

| 会话 | 内容 | 对应工作包 |
|---|---|---|
| M0（干净 Mac） | 无付费账号验证第一件事（架构 §8.3 清单七项）：下载放行、扩展出现在系统开关、addDomain、AMFI、App Group、共享 Keychain、更新保留；health 通、回环/XPC 结论、暂存硬链接结论、小助手注册/注销、/Applications 发现条件；回退阶梯落点定案 | WP-06、08、09 |
| M1 | OneDrive 文件树占位符、懒枚举不全扫、10 MB 下载与进度、远端新建 60 秒内出现、设置页开关与引导、个人/工作账号各一（如有） | WP-10、11 |
| M2 | OneDrive 新建/改名/删除、冲突副本、哈希跳过、改名不重下、Token 刷新后重启；Drive 文件树/下载、原生文档只读、同名双开 | WP-11、12、13 |
| M3 | Drive 新建/改名/删除/冲突、退出桌面行为、重授权恢复、故障注入 Mac 侧四项（杀 daemon、断网、睡眠、磁盘满模拟） | WP-12、14 |
| P1 | Dropbox 冒烟全流程、缩略图、右键动作 | WP-15、16 |
| P2 | 其余六家逐家冒烟（枚举/下载/上传/改名/删除各一次）、S3 永久删除警告、同名 domain | WP-17–20 |
| P3/P4 | 基线联动场景、关窗口照常传；干净 Mac 自签包下载→放行→开启挂载、更新一版后状态保留 | WP-21、23、24 |

### 11.5 第一版用例枚举（两家逐条，Mac 清单按此勾）

每条写操作与预期；VM 契约测试能覆盖的标 [VM]，必须真机的标 [Mac]。

**两家通用**（各跑一遍）：
1. [Mac] 开开关 → Finder 边栏出现该盘，根目录占位符齐全、未下载不占空间。
2. [Mac] 进深层目录 → 只列该层，日志无全树扫描。
3. [Mac] 双击 10 MB 文件 → 进度可见、打开内容正确。
4. [Mac] 远端网页新建文件 → 已打开目录 60 秒内出现。
5. [Mac] Finder 新建文件夹、拖入文件 → 网页端可见，内容一致。
6. [Mac] 改名已下载文件 → 网页端改名成功，本地不重新下载。
7. [Mac] 移动文件到子目录 → 两边位置一致，代理 ID 不变。
8. [Mac] 删除文件 → 网页回收站可恢复，Finder 占位符消失。
9. [Mac] 远端先改、本地再保存 → 冲突副本出现，原文件不被覆盖。
10. [Mac] 只碰 mtime 不改内容保存 → 无上传（日志 skipped）。
11. [Mac] 断网编辑、重连 → 自动上传；断网删除、重连 → 云端进回收站。
12. [Mac] 授权过期（吊销或改密模拟）→ 状态词与文案对，重授权后恢复。
13. [Mac] 大文件（≥500 MB）下载/上传 → 进度、完成校验一致；中断重试续传。
14. [VM] 非法文件名逐字符新建 → 全部被拒且文案带字符。
15. [Mac] 关开关 → Finder 条目消失、本地已下载文件保留；重开复用同一 domain。

**OneDrive 专属**：
16. [Mac] 个人与工作/学校账号各注册一 domain（如有），枚举/上传各一次。
17. [Mac] 深路径接近 400 字符新建 → 超限被拒文案明说上限。
18. [Mac] Token 刷新后重启桌面 → 挂载仍可用（WP-13 验收）。
19. [VM] delta 分页大批量（mock 多页）→ 变更不丢不重。
20. [Mac] ETag 条件写：远端改后本地保存 → 冲突副本（或兜底比对同结果）。

**Google Drive 专属**：
21. [Mac] 原生文档/表格/演示/绘图各打开一次 → 导出文件能看，保存报只读。
22. [Mac] 同目录两个同名文件 → 都显示、后缀区分、分别打开不串。
23. [Mac] 共享盘文件不出现、设置页文案明说（已定不做）。
27. [Mac] Drive 新建/改名到已有同名 → 被拒，文案明说不能新建同名（已定拒绝）。
28. [Mac] Pro 过期模拟 → domain 保留只读：能下载打开，保存/新建/删除被拒文案对；续费后自动恢复、过期期间本地改动走冲突流程不覆盖。
29. [Mac·干净机] 下载自签包 → Gatekeeper 放行 → 开启挂载全流程；更新一版后开关/domain/权限保留情况记录。
24. [VM] changes removed/trashed → 墓碑推送，已知范围外不打扰。
25. [VM] 403 限额 mock → rate_limited 文案与退避，不连环重试。
26. [Mac] 条件写或 Stat+md5 兜底：远端改后本地保存 → 冲突副本。

## 12. 可观测性与安全

### 12.1 日志与诊断

- daemon FP 日志落现有日志体系，结构化字段：`domainId`、`itemId`、
  `requestId`、`op`、`code`、耗时；不记文件名全路径（只记代理 ID，
  文件名可能含隐私），不记任何 Token。
- 扩展日志走 `os_log`，subsystem 用 bundle id；只记错误码与请求 ID。
- 诊断导出（设置页按钮）：打包最近日志、domain 状态、变更日志尾部
  序号与各消费者 offset、暂存登记、版本与协议号；导出前脱敏
  （无 Token、无文件名清单），用户确认后才生成文件。

### 12.2 用户可见错误文案表

| 场景 | 文案 |
|---|---|
| daemon 离线 | 无法连接 ZyDrive，请打开 ZyDrive 应用后重试 |
| 授权过期 | <网盘名> 授权已过期，请在 ZyDrive 设置里重新授权 |
| 冲突副本 | <文件名> 在其他设备上也被修改，你的版本已另存为「<冲突副本名>」 |
| 原生文档只读 | 这是 Google 原生文档，只能查看；如需编辑请在浏览器中打开 |
| 永久删除警告（S3 开启前） | 这里删除文件是永久删除，不进回收站，删了找不回来 |
| 空间不足（云） | <网盘名> 空间不足，文件没有上传 |
| 空间不足（本地） | 本地磁盘空间不足，无法下载这个文件 |
| 文件名不合规 | 文件名不能包含「<字符>」，请改名后重试 |
| 限流 | <网盘名> 操作太频繁，稍后会自动重试 |
| 版本不匹配 | ZyDrive 应用与挂载组件版本不匹配，请更新应用 |
| Pro 过期写操作 | 挂载是 Pro 功能，订阅已过期，续费后自动恢复；文件仍可查看和下载 |
| Drive 新建同名 | 已有同名文件，Google Drive 挂载里不能新建同名文件，请换个名字 |
| 共享盘不显示（设置页说明） | Google 共享盘暂不支持挂载，个人盘文件正常显示 |
| Gatekeeper 首次打开（引导文案） | macOS 提示「无法验证开发者」是正常现象：右键点 ZyDrive 选「打开」，或在系统设置「隐私与安全性」里点「仍要打开」 |

### 12.3 安全细则

- 描述符文件：首选 App Group 容器内（回退阶梯 ② 时在扩展自身
  沙箱容器，架构 §8.3），权限 0600，内容为端口、domain 映射与
  token 的 Keychain 标识（阶梯 ① 时含 token 本身）；daemon 每次
  启动重写，端口变化即更新，扩展重读。
- 回环 token：每 domain 一个、32 字节随机、首选存共享 Keychain；
  无付费账号时共享 Keychain 不可用则按回退阶梯 ① 改放描述符
  文件（0600，架构 §8.3），描述符随之按秘密文件管理（权限、
  清理、诊断导出脱敏都按含 token 处理）。domain 重注册或用户点
  「重置 FP 数据」时轮换，旧 token 立即失效；daemon 校验 token
  与 domain 对应关系，跨 domain 用 token 拒绝。
- 暂存路径校验见 §4.4；fpapi 只绑回环、只接受本机连接，
  请求体大小上限 1 MiB（控制面无大 body，超限直接拒绝）。
- 扩展沙箱边界复述：扩展只读描述符、Keychain 里的回环 token、
  共享容器暂存区与系统给的本地副本；读不到桌面数据库与 master.key，
  拿不到云凭证（架构 §7.1）。小助手同理，只做 domain 管理。

## 13. 迁移、回滚与决策门

### 13.1 FUSE 移除

- 触发条件：FP 原型 M3 决策门通过且 P1 准出（Drive 单盘跑通）后，
  才排 WP-25；第一版未过不删 FUSE（架构 §1.3）。
- 步骤：设置页先下 FUSE 开关（保留一版提示文案）→ 删 `internal/mount`
  与挂载缓存设置 → 启动时检测旧挂载缓存目录并提示可删 → 文档与
  官网功能表同步。macFUSE 驱动本身不替用户卸载，只提示可自行移除。

### 13.2 FP 数据重置与降级

- 「重置 FP 数据」入口（设置 → 挂载专页）：注销全部 domain、清
  fp_items/change_log/fp_staging/暂存目录、轮换回环 token；
  执行前警告：本地已下载副本保留但与云端脱钩，重新开启后重新枚举、
  文件可能重新下载。云端文件不受影响。
- 降级到无 FP 的旧版本：domain 与本地副本由系统保留，Finder 里
  条目打不开（扩展随应用降级消失）；升回含 FP 版本后 domain 自动
  恢复（fp_domains 还在）；若 fp_domains 已被重置，按新开启流程走。
  发布说明里写明这一条，不假装无缝。

### 13.3 决策门

| 时点 | 用户拍板什么 | go 标准 | no-go 后果 |
|---|---|---|---|
| M0 结束 | 回环 HTTP 还是 XPC broker；暂存硬链接还是复制；**无付费账号回退阶梯落在哪一级** | 干净 Mac 上扩展可发现/加载、domain 可注册、链路至少一条通且有日志证据 | 阶梯全灭 → 当场再议付费账号（架构 §8.3 阶梯 ④）：不开则第一版挂载无法分发、只能本机自用，FP 投入止损或维持 FUSE；开则打包口径翻案加 Developer ID+公证 |
| M3 结束 | 全量做不做、P1–P4 顺序是否调整 | 架构 §9.4 四条全满足、结论文档齐 | 不做 → 原型代码封存，FUSE 维持现状 |
| P1 准出 | Drive 只读物化体验是否可接受 | 原生文档打开/保存报错符合预期 | 调整为浏览器快捷方式形态（架构 §6.2 备选）再验 |
| P2 准出 | 是否进 P3 联动与常驻 helper | 六家冒烟全过、无 429 事故 | 先修接入问题，P3 顺延 |
| WP-25 前 | FUSE 正式移除 | FP 全量验收 + 用户日常已切 FP | FUSE 继续冻结保留 |

Q1 已定（2026-12-17，用户决定不开 Apple Developer Program，
架构 §8.2）：无 Developer ID/公证/上架，自签分发 + 手动放行。
原「M3/P4 再定」作废；唯一翻案点是 M0 决策门回退阶梯全灭
（上表第一行）。

## 附录：待核实清单汇总（按核实点归集）

| # | 待核实项 | 核实时点 | 结论回填位置 |
|---|---|---|---|
| 1 | 回环 HTTP 沙箱下是否通 | M0 | 架构 §2.4、本文 §13.3 |
| 2 | 暂存硬链接沙箱下是否可用 | M0 | §4.2 |
| 0 | 无付费账号时受限 entitlement（App Group/共享 Keychain/FP 能力）干净 Mac 可用性、扩展发现/加载、AMFI、更新后状态保留（架构 §8.3 清单七项） | **M0 第一件事** | 架构 §8.3/§8.7、本文 §1.3/§13.3 |
| 3 | 扩展发现条件（/Applications、APFS、系统开关检测手段） | M0 | 架构 §8.5、§6.2 |
| 4 | entitlements 确切 key、App Group 与 Keychain 组命名 | WP-06 | §12.3 |
| 5 | NSFileProviderError 枚举名与 §2.2 映射 | WP-07 | §2.2 |
| 6 | 系统物化是移动还是复制、ack 是否必需 | M1 | §4.2 |
| 7 | domain 改名与本地副本保留 | M0/P1 | 架构 §4.1 |
| 8 | FruitBasket 示例许可原文 | WP-06 抄代码前 | 架构 §10.5 |
| 9 | OneDrive ETag If-Match、Drive 条件写机制（驱动现状均未实现） | WP-11/12 真账号 | §8.1/§8.2 |
| 9b | 其余各家条件写机制 | 各家接入时 | §8 表格 |
| 10 | Box Events、pCloud diff 能否接 DeltaSource | WP-19 | §8 表格 |
| 11 | Drime/pCloud/MEGA 单文件上限与空文件夹语义 | 各家接入时 | §8 表格 |
| 12 | 各家文件名非法字符与长度上限清单 | 各家接入时 | §9.1 |
| 13 | OneDrive refresh token 写回后重启可用性；Box/Drime 同款 | WP-13 真账号（Box/Drime 接入时） | 架构 §7.2 |
| 14 | 大文件上传中取消的系统行为 | M2 | §10 矩阵末行 |
| 15 | 分页单批上限与并发上限初值是否合适 | M1 实测 | §2.1、§2.3 |
