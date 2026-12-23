# 天翼云盘（189）接入 ZyDrive 实施计划

> **状态：实施中（本地，未推送）** · 基线版本 v0.56.0 · 撰写日期 2026-12-02 · **2026-12-02 修订** · **2026-12-02 Phase 0 已完成（基线冻结 + 决策记录；可达性 spike 已跑，结论可用，Phase 1 已放行）** · **2026-12-02 Phase 1 已完成（驱动骨架 + 三路登录/刷新 + G1 字段链 + scheme B 写回；见 §5 Phase 1 完成记录）** · **2026-12-02 Phase 2 已完成（读路径 List/Stat/OpenRead + Quota/Thumbnail/DirectURL；见 §5 Phase 2 完成记录；G9/G11 三项实测须真账号，已转为 Phase 6 书面探针）** · **2026-12-02 Phase 3 已完成（写路径 Mkdir/Rename/Delete/Upload/Copier + G10/G12 答案 + 文件夹删除递归 mock 验证；见 §5 Phase 3 完成记录）** · **2026-12-02 Phase 4 已完成（CAS 秒传 + 断点续传 + 手写 bencode torrent；见 §5 Phase 4 完成记录；`getUploadFileStatus` 对 multipart 会话的语义须真账号，已转为 Phase 6 书面探针）** · **2026-12-02 Phase 5 已完成（扫码向导 + 密码备用页签 + 图标 + 文档五处同步；见 §5 Phase 5 完成记录；真账号流程与图标肉眼确认待 Phase 6；D6 已确认（2026-12-02，用户自己手机号绑定的 189 账号，扫码登录，目前免费、待会充值金牌/白金；免费期每天上传 2 GB、单文件 2 GB 的限制在充值前仍适用，上传类探针等充值后再跑）· **2026-12-02 Phase 6 发版准备已完成（v0.57.0：六处版本号一致，`make build` 通过，主 JS 646,519 B；`make lint` 0 issues；`go test ./internal/...` 26 包 0 FAIL；GitHub head 推前 `6fc0dcdb`；未推，待用户确认）**）**
> 本文档只做研究与规划，不包含生产代码。2026-12-02 修订已逐行读完 OpenList 189pc
> 全部源码（快照见 §0），端点、签名、登录、上传、批量任务的细节均已核实落表，
> 不再是“实施时确认”——只有明确标出的“待实测”项仍须真账号验证。
> **2026-12-02 第三轮（完整性审计）**：按 §0.6 的缺口登记表补了 14 项缺口
> （MUST 5 / SHOULD 6 / NICE 3），覆盖凭证字段链、桌面↔Agent token 分叉、
> 驱动生命周期（无 Close）、Agent 侧美国服务器可达性、账号风险与下线预案、
> 扫码会话交接、图标、错误文案归属、完成标准与 Phase 7 逐项范围；工作量
> 由 10–15 天调整为 11–16 天（仍为 L，见 §10）。
> 实施开始前仍须按 §5 Phase 0 重新核对参考实现快照，因为 189 没有官方开放 API，
> 服务端与 PC 客户端行为会变。

## 0. 关键更正（先读）

- **PC 客户端 appId 已变**：此前调研记录的 `8025431004` 是旧值。官方 PC 客户端（v7.2.4.0，
  OpenList #3105，2026-10-03 对齐官方客户端的修复）现用 **`9317140619`**，
  密码登录 clientType 仍为 `10020`，扫码轮询 clientType 为 `1`。实现时必须以实施当日的
  官方客户端 / OpenList 最新代码为准重新核对，禁止把本文件的常量当作长期有效值。
  **已核实（2026-12-02 修订）**：快照为 OpenList main `ef02ff04f740cbf2811d25698e5442d9ddf8d105`
  （2026-12-02 05:41 UTC 克隆，`drivers/189pc` 全 9 个文件 + `drivers/189` 全 7 个文件已逐行读完），
  其中 `APP_ID = "9317140619"` 与快照一致；appId 变更提交为 `4c39bbe9c228680e2a6f78555175f7f2063d452c`
  （#3105，2026-10-03，作者 naiy_），提交说明逐条对得上本节所述（扫码 clientType=1、密码 10020、
  -133 短信二次校验、DEVICEID 持久化、refreshToken.do 的 HTTP 200 假成功）。189pc 最近一次相关提交为
  `b8ab7609`（#3341，2026-11-06，CAS 秒传分片规则 + 每日流量错误定型）——说明该驱动在 2026-11 仍在
  大改，Phase 0 的快照冻结与 Phase 7 的登录健康监控不是走过场。
- **行为参考只有一个可信源**：OpenList 的 `drivers/189pc`（PC 客户端协议，积极维护）。
  旧版 `drivers/189`（网页协议）功能更少、无扫码、无家庭云，**没有 189pc 缺的东西**，
  不必再参考它做功能补齐（见 §2.11）。
- **许可证红线**：OpenList 是 AGPL-3.0，ZyDrive 核心是 MPL-2.0。**只可按观察到的行为
  重新实现，禁止复制 OpenList 代码、禁止把 189pc 驱动作为依赖引入**（与 go-mega 的
  处理方式不同：go-mega 是独立的 MIT/Apache 类库依赖；189pc 是 AGPL 项目内代码，不可依赖）。
- **第二参考**：`github.com/gowsp/cloud189`（独立 Go 客户端，`pkg/invoker` 提供
  `PwdLogin`/`QrLogin`，`pkg/web` 含 `req_search.go` 等）。只作行为对照；引入为依赖前
  须先核对它的许可证；默认方案是不引入，全部用标准库手写。

## 0.5 路线总览（先看这张表）

### 阶段总表

| 阶段 | 里程碑 | 工作量 | 退出标准（全部满足才算做完） | 前置 |
|---|---|---|---|---|
| Phase 0 准备 | 参考快照冻结，D1–D4、D9–D10 定 ✅ 2026-12-02 已完成 | 0.5 天 | 常量表更新到实施当日值；D1–D4、D9 有结论，D10 有默认退路；**可达性 spike 有书面结果**（§4.5，不通不进 Phase 1）；`docs/189-integration-plan.md` 状态改为“实施中”——**2026-12-02：基线冻结与决策记录已完成；可达性 spike 已跑，结论可用（2026-12-02 14:11，见 §4.5），D10 已定（Agent 可直接跑），Phase 1 已放行** | D1–D4、D9–D10（§9） |
| Phase 1 认证 | 驱动骨架 + 扫码/密码/刷新三路 | 3–4 天 | mock 下扫码五态、密码登录、-133 短信分支、刷新假成功回归全通；签名/AES/RSA 已知向量通过；驱动可注册（`List` 等仍返回 `ErrNotImplemented`）；Token 写回回调已定（方案 A 或 B，§4.2）；**字段链六处改动全通（G1）**；**按需刷新方案已定、无定时器（G3）** | Phase 0；D1、D7 | **✅ 2026-12-02 已完成：方案 B 已定并落地（§4.2 决策记录）；驱动 29 个 mock 测试 + 应用层 6 个测试全绿；`make lint` 0 issues；向导 UI 仍是 Phase 5，Add/TestMount 的探针须等 Phase 2 的 `List`（见 Phase 1 完成记录的偏差清单）** |
| Phase 2 读路径 | 浏览、下载、容量可用 | 2–3 天 | `contracttest.Run` 读路径部分 mock 全绿；`idMap` 路径↔id 解析可用；真账号小文件下载与网页版一致；容量数字与网页版一致 | Phase 1 | **✅ 2026-12-02 已完成：`List`/`Stat`/`OpenRead` + `QuotaSource`/`Thumber`/`DirectURLer` 全部落地（见 §5 Phase 2 完成记录）；`Caps.SupportsThumbnail` 已翻 true；Add/TestMount 保存探针已打通（mock 验证）；`contracttest.Run` 全量须等 Phase 3 写路径，读路径半份已跑；G9/G11 三项实测与 `getFileInfo` spike 须真账号，已转为 Phase 6 书面探针（§7.2 新增），不阻塞 Phase 3** |
| Phase 3 写路径 | 建/改/删/传可用 | 2–3 天 | `contracttest.Run` 全量 mock 全绿；批量任务状态机（初始化→执行中→冲突→完成/失败）全覆盖；0 字节文件行为已定性（§2.7）；`Caps.SupportsServerSideCopy=true` 与 `Copier` 已钉死 | Phase 2 | **✅ 2026-12-02 已完成：`Mkdir`/`Rename`/`Delete`/`Upload`/`Copier` 全部落地（见 §5 Phase 3 完成记录）；`contracttest.Run` 全量 mock 全绿；G10 mock 级答案（改名用响应 id，移动沿用原 id）与 G12 方案 (a)（不可重试标记）均已定并落地；文件夹删除 mock 验证为服务端递归；0 字节两路 mock 探针全通，真账号接受/拒绝仍待 Phase 6** |
| Phase 4 秒传+续传 | CAS 秒传 + 断点续传 | 2–3 天 | 秒传命中/未命中/回落三路 mock 全通；中断后续传只补缺片（mock 服务端记已收分片）；`MinPartSize` 已设为 10 MiB；`SupportsResumableUpload` 改 true 且 `AssertCapsMatchInterfaces` 通过 | Phase 3；D4 | **✅ 2026-12-02 已完成：CAS 秒传（`checkTransSecond` → 命中 commit，未命中同一 `uploadFileId` 续传分片）+ `ResumableUploader`（`ResumeState` 查服务端已传字节、`UploadResumable` 只补缺片、SQLite 会话表 + 指纹）+ 手写最小 bencode torrent（`GenerateTorrent` ↔ `ExtractCASFromTorrent` 往返）全部落地（见 §5 Phase 4 完成记录）；`MinPartSize` 10 MiB、`SupportsResumableUpload` true；`getUploadFileStatus` 对 multipart `uploadFileId` 的语义须真账号，已转为 Phase 6 书面探针（§7.2 新增），不阻塞 Phase 5** |
| Phase 5 向导 UI | 扫码向导 + 文档三处同步 | 2 天 | Demo v8 对照通过；扫码全流程真账号走通（含过期重取、取消无残留）；**扫码会话交接 id 全流程走通、token 不出后端（G5）**；**图标两处肉眼确认（G8）**；能力矩阵/验证矩阵/Mac 清单三处同步 + roadmap-next.md 十家 | Phase 2（向导依赖读路径）；D1、D8 | **✅ 2026-12-02 已完成（代码部分）：扫码向导（自动取码 + 五态 + 过期重取 + 取消无残留）+ 密码备用页签（-133 短信分支）+ `BrandLogo` cloud189 分支 + `friendlyErrorOrNull` 三条模式 + 能力矩阵/验证矩阵/Mac 清单/roadmap/provider-guide 五处同步（见 §5 Phase 5 完成记录）；`make lint` 0 issues，`go test ./internal/...` 26 包 0 FAIL，前端 build 通过。真账号流程（过期重取/取消无残留）与图标两处肉眼确认须 D6 测试账号 + 真机，移交 Phase 6** |
| Phase 6 收尾发版 | 真账号验证 + Agent 验证 + 发版 | 2–3 天（不含等用户验证的天数） | §7.2 清单逐项打勾进验证矩阵（✅ 只给真账号跑通的格子）；**§7.4 完成标准“必过”全绿**；Agent 刷新后次日任务仍可用；**闲置 24 小时探针通过（§4.4）**；发版说明写明“逆向协议，官方客户端更新可能导致登录失效” | Phase 5；D6、D9 | **2026-12-02 发版准备已完成：版本号六处一致升 0.57.0，`make build` 通过（主 JS 646,519 B），`make lint` 0 issues，`go test ./internal/...` 26 包 0 FAIL，CLI 自报 0.57.0；GitHub head 推前为 `6fc0dcdb`（v0.56.0）；未生成推送清单、未推送，待用户确认后推。D6 已确认（用户自己手机号绑定的 189 账号，扫码登录，目前免费、待会充值金牌/白金）。** |
| Phase 7 补齐 | 搜索/分享/回收站/家庭云/增量 | 另排期 | 各子项单独立项验收（搜索先验网页端点能否用 PC 会话调用；家庭云以第二 Mount 做） | Phase 6；D2、D5 |

### Go / No-Go 点

- **Phase 0 → 1**：D1–D4 无结论不进 Phase 1（D7 不同意则整个项目不开工）；
  可达性 spike 结论为“不通”且 D10 无退路时同样不进 Phase 1。
- **Phase 1 → 2**：mock 下三路登录/刷新有一路不通，不进读路径——认证是地基，读路径救不了。
- **Phase 4 → 5**：续传 mock 不通不进 UI——UI 阶段不返工驱动语义。
- **Phase 6 发版**：§7.2 清单未全勾不发版；免费账号的测试拆天排期（见下）未走完不发版。

### 日历排期（2–4 周，11–16 个有效工作日）

```
第 1 周：Phase 0（0.5d）→ Phase 1（3–4d）→ Phase 2 开始
第 2 周：Phase 2 收尾 → Phase 3（2–3d）→ Phase 4 开始
第 3 周：Phase 4 收尾 → Phase 5（2d）→ Phase 6 真账号验证（拆天，见 §7.3）
第 4 周（缓冲）：Phase 6 收尾 + 发版 v0.57.0；Phase 7 立项
```

- **串行**：Phase 0→1→2→3→4 严格串行（后一阶段依赖前一阶段的接口与语义）；真账号验证
  只能串行等用户，且大文件测试必须拆天（免费号每天 2 GB 上传预算）。
- **并行**：文档（能力矩阵/验证矩阵/Mac 清单）随各阶段同步写，不单独占档期；
  Phase 5 的向导 UI 可在 Phase 3 后半段提前开（只依赖 Phase 2 的读路径，不依赖 Phase 4）。
- **日历风险**：D1–D10 回复慢一天，日历顺延一天；真账号验证是最大变量（§7.3 的拆天表
  按免费账号排了 4 天，金牌/白金账号可压到 2 天）；可达性 spike 须用户在服务器上跑，
  等用户操作的天数不计入 11–16 天开发量，但计入日历。

---

## 0.6 完整性审计（2026-12-02 第三轮）

本轮把计划逐项对照 ZyDrive 真实代码（`internal/storage/provider.go`、
`internal/domain/mount.go`、`internal/app/accounts.go`、`internal/app/mountload.go`、
`internal/app/bundle.go`、`internal/agentrun/runner.go`、`internal/sync/compare.go`、
`internal/storage/http/client.go`、`frontend/src/components/AddMountDialog.tsx`、
`frontend/src/components/icons.tsx`、`frontend/src/lib/i18n.ts`、
`frontend/src/api/client.ts`、`docs/provider-capability-matrix.md` §4）
与 OpenList 快照 `ef02ff04`（`/tmp/OpenList`，已核实与计划引用一致）
重审一遍，找出下面 14 项缺口。每项带严重度：**MUST**（不补会错、会漏凭证、
会泄漏 goroutine 或卡住 Phase 1）、**SHOULD**（发版前必须补）、**NICE**
（Phase 7 或随手补）。正文各节已同步改动，本表是总登记。

| 编号 | 严重度 | 缺口（旧计划缺什么） | 证据 | 补法（已写入正文的位置） | 归属阶段 |
|---|---|---|---|---|---|
| G1 | MUST | 凭证字段链没写全：sessionKey/sessionSecret/DEVICEID/user-finger 存哪、经哪几个结构体、到 Agent 的包里怎么走，旧计划只写“另存 Extra 加密字段”——而 mounts 表的 `config_json` 是明文，Extra 绝不能直接当加密存储 | `internal/app/accounts.go:86-98`（`mountCredentials` 无 189 字段）；`internal/agentapi/bundle.go:61-72`（`BundleCredentials` 同样无）；`internal/app/bundle.go:115-125, 267-277`（两处按字段逐个复制进包）；`internal/app/bundle.go:445-446, 465` 与 `internal/app/mountload.go:233-234`（`ImportBundlePlain` 与 `loadPersistedMount` 按字段把 blob 内容映射进 `cfg.Extra`，MEGA 的 `mega_session_id` 就是这么走的） | §4.1 重写：新增字段清单与映射链；§3.2 SessionExporter 行的措辞已更正 | Phase 1 |
| G2 | MUST | 桌面↔Agent 的 refreshToken 分叉：刷新会换新 refreshToken（快照 `utils.go:957-960` 每次刷新都保存新值，失败时清空旧值），桌面与 Agent 各持一份拷贝，先刷新的一方会让另一方的拷贝失效；旧计划只写“Agent 刷新验证”，没说分叉后怎么办 | 快照 `refreshTokenWithRetry`（`utils.go:906-963`）；`internal/app/bundle.go`（包是一次性快照，无回写通道）；`internal/agentrun/runner.go`（Agent 独立运行） | §4.2a 新增：分叉模型、刷新两次探针、事后补救（重推包 / 桌面重登）；Phase 6 验收加一项 | Phase 1（设计）+ Phase 6（验证） |
| G3 | MUST | 驱动生命周期没法定：旧计划写“keepAlive 定时器……`Close()` 时停”，但 ZyDrive 的 `Provider` 接口没有 `Close`，`setHandle`（`internal/app/app.go:326`）只换 map 条目、从不关闭旧驱动；定时器在 `New()` 里启动会在重授权/删盘时泄漏，还会拿旧 token 副本继续刷新 | `internal/storage/provider.go:79`（接口无 `Close`）；`internal/app/app.go:183-186, 323-328`（`MountHandle` 无关闭路径）；快照 `driver.go:109-110`（`cron.Do(keepAlive)`）与 `driver.go` 的 `Drop`（停 cron）——OpenList 有 `Drop`，ZyDrive 没有等价物 | §4.4 新增：v1 定为按需刷新、不跑驱动内定时器；闲置会话探针进 Phase 6；若实测证明必须保活，再走应用层 ticker（须新接口，不在 v1 做） | Phase 1（定方案） |
| G4 | MUST | Agent 侧网络可达性没验：Agent 跑在美国凤凰城服务器（161.153.90.122）上，189 是中国服务，旧计划默认“Agent 能直连 189”，没排验证；若美国机房到 `api.cloud.189.cn` 不通或很慢，Agent 侧的 189 同步整条路都不成立 | 部署事实（MEMORY：Agent 在 161.153.90.122）；计划 §4.3 只写了 per-mount 代理，没写 Agent 出站可达性 | §4.5 新增：Phase 0 spike（精确 curl 命令与判定门槛、三种退路：国内 Agent / 仅桌面执行 / per-mount 代理）；D10 新增 | Phase 0（spike） |
| G5 | MUST | 扫码会话交接没设计：旧计划只说“已确认时返回 token 摘要，不直接返明文”，没说 AddMount 怎么拿到 token——token 若经前端回传会进前端内存与日志，若不回传则后端须有交接物；密码登录的 AddMountInput 字段也没列 | `frontend/src/mygo.ts:14-80`（`AddMountInput` 只有 `megaEmail/megaPassword/megaTwoFactor` 等字段，无 189 字段）；`internal/app/accounts.go:160`（`AddMountWithCredentials`）与 `:1036`（`TestMountConfig`，向导第 3 步探活用） | §5 Phase 5 重写：`cloud189LoginID` 单次交接 id（后端内存持有会话，10 分钟过期）+ 密码登录走专用调用 `BeginCloud189PasswordLogin` / `SubmitCloud189SMSCode`（-133 待决登录以 `PasswordLogin` 对象留内存，同一套参数复用；密码不进 `AddMountInput`，`AddMountInput` 只带 `Cloud189LoginID` + `Cloud189Account`）；`UpdateMountCredentials` 的 189 分支 | Phase 1（定形状，已落地，见 §5 Phase 1 完成记录偏差 3）+ Phase 5（落地） |
| G6 | SHOULD | 账号风险与下线预案缺失：借用官方 PC appId 是所有 ZyDrive 用户共用一个身份，一旦被封/被吊销是全员同时断线；旧计划 R2 只写“登录参数漂移”，没写 ToS/封号风险、没写向导里的披露文案、没写坏了之后怎么下线 | 快照：appId 是官方 PC 客户端的固定值（`utils.go:48`），无 per-user appId 可言；计划 §6/Phase 6 只有发版说明一句话 | §4.6 新增：共享 appId 单点故障、ToS 风险分级、向导披露文案、下线三档预案（常量修复 → 向导隐藏 → 存量挂载失败语义）；R16 新增 | Phase 0（文案定稿）+ Phase 6（预案演练进清单） |
| G7 | SHOULD | 错误文案归属没定：旧计划只说“用人话报错”，没说翻译落在哪一层——向导是把后端错误原样展示的（`mountConfig` 注释：验证错误是 plain-language，shown verbatim），前端 `friendlyErrorOrNull`（`frontend/src/api/client.ts:54-81`）只认几类固定模式，其余 fallback 原文；189 的新错误（额度/扫码过期/-133）若两边都不认，用户会看到裸英文 | `internal/app/accounts.go:289-292`（注释）；`frontend/src/api/client.ts:39-45`（fallback 原文） | §5 Phase 1/5 新增：189 驱动直接出中文人话错误（源头翻译）+ 前端 `friendlyErrorOrNull` 补三条模式（额度/扫码过期/会话过期） | Phase 1（驱动）+ Phase 5（前端） |
| G8 | SHOULD | 图标没排：新增网盘在向导选厂商页与侧栏都走 `BrandLogo`（`frontend/src/components/icons.tsx:655`），无条目时 fallback 是通用文件夹图标；旧计划 §5 Phase 5 没提 `icons.tsx` | `frontend/src/components/icons.tsx:587-685`（`BRAND` 表 + `drime`/`pcloud` 专属分支）；`AddMountDialog.tsx:1621`（选厂商卡片用 `<BrandLogo provider={p.kind} size={32} />`） | §5 Phase 5 新增：`BRAND` 加 `cloud189` 条目（颜色 + SVG 路径 + label），或走 `drime` 式专属分支；验收：向导卡片与侧栏行都不是文件夹图标 | Phase 5 |
| G9 | SHOULD | 下载直链寿命没验：直链有时效但 OpenList 把取过期时间的代码注释掉了（快照 `driver.go:206-215` 的 `/* */` 块），ZyDrive 的 `DirectURLer` 也报不出过期时间；长下载中途过期会断在半路，旧计划只写“每次预览现取” | 快照 `driver.go:158-217`（`Link`：302 跟一次、只配 `User-Agent`、过期解析被注释）；`internal/app/preview.go:96-97`（DirectURL 失败回落 loopback 代理） | §2.6 新增：直链寿命实测项（取直链后隔一段时间再 GET，看几小时失效；大文件下载中途过期行为）；`DirectURLer` 行补“失败回落 loopback 代理已存在” | Phase 2（实测）→ **2026-12-02 Phase 2 结论：须真账号，mock 给不出；驱动已按最保守假设实现（每次现取不缓存），探针移入 Phase 6（§7.2 新增三项）** |
| G10 | SHOULD | 重命名/移动后 id 是否稳定没验：`RenameResp.toFile` 用响应里的 id（快照 `types.go:519-527`），`Move` 直接返回原对象（快照 `driver.go:251-277`，假定 id 不变）；若服务端改名/移动换 id，`idMap` 与 `StableID`（收藏/最近文件重锚定）全错 | 快照 `types.go:502-541`（`RenameResp` 含 `id`）、`driver.go:279-324`（Rename 用响应 id 重建对象） | §2.6/§2.8 与 §7.2 新增：改名/移动前后比对 id 的验证项；若 id 会变，驱动须用响应 id 更新 `idMap`（改名）与移动后重解析（移动）。**Phase 3 mock 级已定（2026-12-02）：改名用响应 id 更新 `idMap`（测试以分裂 id 证明：响应 id 与列表 id 不同时，驱动缓存响应 id；后续 Stat 经重走自愈）；移动沿用原 id（与快照一致，移动+改名时再走一次改名）；真账号稳定性仍待 §7.2 探针** | Phase 3（验证） |
| G11 | SHOULD | 列表 md5 与缩略图档位没验：`md5` 与 `icon` 四档直接取自列表 JSON（快照 `types.go:229-256`），但服务端是否对所有文件都填 `md5`、以及 `iconOption=5` 下是否返回 `largeUrl/max600`，源码看不出来；md5 为空会让校验值比较静默回落到大小+时间，缩略图档位为空会让预览降级 | 快照 `utils.go:246-283`（`iconOption: "5"`）；`types.go:240-249`（`max600/mediumUrl` 注释为 iconOption 10） | §2.6/§2.9 与 §7.2 新增：两项 Phase 2 实测（列一批新老文件看 md5 是否有空；看 `iconOption=5` 下四档哪些有值） | Phase 2（实测）→ **2026-12-02 Phase 2 结论：须真账号，mock 给不出；驱动已按最保守假设实现（空 md5 时 Hash 留空、引擎回落大小+时间；Thumbnail 逐档降级），探针移入 Phase 6（§7.2 新增三项）** |
| G12 | SHOULD | 额度错误的重试没定：Agent 失败后无条件 10 分钟后重试一次（`internal/agentrun/runner.go:38, 500-530`），没有“不可重试”标记；额度耗尽也会被重试一次，白白多一次失败记录；旧计划 §3.5 只说“不得反复重试”，没给机制 | `internal/agentrun/runner.go:334, 500-530`（`fail()` 无条件 arm 重试）；无 `NonRetryable` 标记（grep 无结果） | §3.5 与 Phase 3 新增：二选一——(a) 加不可重试标记（推荐，小改动，顺带惠及以后所有额度类错误）或 (b) 接受一次空重试、但运行记录须写明是额度原因；Phase 3 定方案。**Phase 3 已定方案 (a) 并落地（2026-12-02）：`storage.ErrNonRetryable` + `IsNonRetryable`；`errDailyQuota` 挂标记；`agentrun.fail()` 装重试前经 `shouldRetry` 检查；驱动级与 runner 级单元测试覆盖；端到端（真挂载 → 预览失败 → 无重试）待 Phase 6 前补（须 app 层测试搭 runner，见 §7.2）** | Phase 3 |
| G13 | NICE | 完成标准没成文：§7.2 是验证清单，不是“做到什么程度算做完”；发版门（§0.5）引用的清单没说哪些项是必过、哪些可延后 | §7.2 已有逐项清单；§0.5 Go/No-Go 只说“§7.2 清单未全勾不发版” | §7.4 新增：DoD（挂载/浏览/上传下载/双向同步/Agent 定时/矩阵/Mac 清单六块 + 明确可延后项） | Phase 6 |
| G14 | NICE | Phase 7 只有名字：搜索/分享/回收站/版本/家庭云/增量/健康监控各一两行，没写范围与前置，排期时无法估算 | Phase 7 现状（§5） | §5 Phase 7 重写：每项一段范围说明（含搜索是范围搜索、分享可能需网页版会话并存、回收站彻底删除的语义、家庭云第二 Mount 的完整面、增量的两条候选线索、健康监控的观察点与告警动作） | Phase 7 立项时 |

---

## 1. 目标与范围

### 1.1 目标

把天翼云盘（中国电信个人云盘，189）接成 ZyDrive 第 10 个网盘，与现有 9 家
（S3、Dropbox、Google Drive、OneDrive、Drime、Box、pCloud、MEGA、本地文件夹）一样：
浏览、下载、上传、同步、Agent 定时任务都能用，能力缺失的项按 Caps 规则隐藏、不灰显。

### 1.2 v1 范围（个人云）

- 登录：扫码为主、密码为辅；Token 持久化 + 自动刷新 + 换新写回。
- 读：列表、详情、下载直链、缩略图、容量。
- 写：建文件夹、重命名、移动、复制（服务端）、删除到回收站、上传（分片 + CAS 秒传）。
- 同步可用：作为同步源与目标参与单向/双向任务；断点续传接 `ResumableUploader`。
- 向导 UI：扫码登录全流程；免费额度文案。

### 1.3 明确不做（v1 之后再议，见 Phase 7）

- 分享链接创建/管理（OpenList 两版驱动都没有；须另行研究网页版分享接口）。
- 服务端搜索（189pc 没有；gowsp 网页版有搜索端点，但与 PC 会话的兼容性未验证）。
- 回收站列表/还原/彻底删除（OpenList 只有“移入回收站”和“彻底删除”两个动作，
  无列表接口；须另行研究网页版回收站接口）。
- 版本历史（未发现版本接口）。
- 家庭云（v1 只做个人云；家庭云作为第二个 Mount，见决策 D2）。

### 1.4 前置共识

- 189 **没有可供第三方桌面应用直接用的官方开放 API**（开放平台是 B2B 商务合作入口，
  无自助文档/OAuth）。唯一可用路径是逆向 PC 客户端协议，与 MEGA（go-mega 同样是
  逆向协议）属同一类先例，用户已接受该模式。
- 驱动命名：`kind = "cloud189"`（不用 `"189"`，避免以数字开头的 kind 值在各处
  代码生成/标识符拼接时出问题）；目录 `internal/storage/providers/cloud189/`；
  常量 `domain.ProviderCloud189`；前端显示名“天翼云盘”。

---

## 2. 189 API 全貌（行为参考：OpenList 189pc）

> 以下端点、字段、流程均来自 2026-12-02 对 OpenList 189pc 源码的逐行阅读
> （快照 main `ef02ff04`，`drivers/189pc` 全 9 个文件：`driver.go`、`utils.go`、
> `types.go`、`help.go`、`meta.go`、`torrent.go`、`seed_rapid.go` 及两个测试文件；
> 分片规则另引 `pkg/torrent/torrent.go` 的 `CASSliceSize` 与
> `pkg/torrent/hash_writer.go` 的 `SliceMD5FromPieces`）。
> 本节不再有“实施时确认”的端点——只剩明确标出的“待实测”项（须真账号验证，
> 主要是服务端对边界输入的实际反应）。凡引 OpenList 的实现细节，均只描述行为，
> 不复制代码（AGPL 红线，见 §0）。

### 2.1 域名与客户端身份

| 用途 | 地址/常量 |
|---|---|
| 网页 | `https://cloud.189.cn` |
| 登录 | `https://open.e.189.cn` |
| API | `https://api.cloud.189.cn` |
| 上传 | `https://upload.cloud.189.cn` |
| 登录回调 | `https://m.cloud.189.cn/zhuanti/2020/loginErrorPc/index.html` |
| appId（官方 PC 客户端 v7.2.4.0） | `9317140619` |
| 密码登录 clientType | `10020` |
| 扫码轮询 clientType | `1` |
| 客户端版本 | `7.2.4.0` |
| accountType | `02` |
| channel | `web_cloud.189.cn` |
| 设备 Cookie 名 | `DEVICEID` |
| 保活 | `GET {API}/keepUserSession.action`，每 5 分钟一次（OpenList 用 cron；失败则调刷新） |
| 登录状态探针 | `GET {API}/getUserInfo.action`，成功即已登录（向导“测试”步骤可用它，不必为探活用列表） |

> **2026-12-02 Phase 0 核对**：快照 main `ef02ff04`（当日 `git ls-remote` 查 main 未动，无需重 pin；本地快照 `~/workspace/research_notes/OpenList`，sparse checkout `drivers/189pc` + `drivers/189` + `pkg/torrent`），上表常量逐项核对全部一致，无漂移（APP_ID `9317140619`、CLIENT_TYPE `10020`、QR_CLIENT_TYPE `1`、VERSION `7.2.4.0`、ACCOUNT_TYPE `02`、CHANNEL_ID `web_cloud.189.cn`、DEVICEID、五域名；CAS 分片规则 `CASSliceSize` 与 §2.7 一致）。

要点：**登录、生成二维码、换取 session 全程必须用同一个 appId**，混用旧 appId 会失败
（#3105 提交说明原文：Tokens, sessions and QR sessions are all scoped to an appId）。

### 2.2 登录

#### 2.2.1 密码登录

端点全表（均已按源码核实，`AUTH = https://open.e.189.cn`，`WEB = https://cloud.189.cn`）：

| 步骤 | 请求 | 入参（已核实） | 出参/分支 |
|---|---|---|---|
| 1. 取登录页 | `GET {WEB}/api/portal/unifyLoginForPC.action` | `appId=9317140619`、`clientType=10020`、`returnURL={RETURN_URL}`、`timeStamp=<毫秒>` | 跟随跳转到 logbox 页 |
| 2a. 解析参数（新页） | 从跳转 URL 的 query 取 | `lt`、`reqId`（无 `paramId` 时走 2b）；该 URL 即后续请求的 `Referer` | `BaseLoginParam{Lt, ReqId, Referer}` |
| 2b. 解析参数（旧页，兼容） | 从页面正文正则取 | `lt = "..."`、`reqId = "..."`、`paramId = "..."`、`'captchaToken' value='...'`、`encryptUrl = "..."`；`Referer` 由 `AUTH/api/logbox/separate/web/index.html?appId& lt&reqId[&encryptUrl]` 拼出 | 同上（含 `CaptchaToken`、`ParamId`） |
| 2c. 取 paramId（新页无内嵌时） | `POST {AUTH}/api/logbox/oauth2/appConf.do` | 表单 `version=2.0`、`appKey=9317140619`；请求头带 `REQID`/`lt` | `AppConfResp.data.paramId`；`result` 可能是数字或字符串，`0`/`""`/空都算成功 |
| 3. 取加密配置 | `POST {AUTH}/api/logbox/config/encryptConf.do` | 表单 `appId=9317140619` | `EncryptConfResp.data{upSmsOn, pre, preDomain, pubKey}`；`pre` 如 `{NRP}`，是 RSA 密文前缀 |
| 4. 加密 | 本地 | 用户名/密码各做 `pre + RSA(PKCS1v15, 公钥, 明文)`，转大写十六进制 | `RsaUsername`、`RsaPassword` |
| 5. 是否需图形验证码 | `POST {AUTH}/api/logbox/oauth2/needcaptcha.do` | 表单 `appKey`、`accountType=02`、`userName=RsaUsername`；请求头同步骤 6 | 返回体 `"0"` = 不需要；否则取验证码图 |
| 5b. 取验证码图 | `GET {AUTH}/api/logbox/oauth2/picCaptcha.do` | `token={CaptchaToken}`、`REQID`、`rnd=<毫秒>` | 图片字节；OpenList 有 OCR 配置时走 OCR，否则把图抛回前端——**ZyDrive v1 不做验证码输入界面**，走到这一步即提示“请改用扫码登录”（见 §6） |
| 6. 提交登录 | `POST {AUTH}/api/logbox/oauth2/loginSubmit.do` | 见下表 | `LoginResp{result, msg, toUrl, mobile}` |

步骤 6 的完整表单（缺一不可，顺序不重要）与请求头：

- 表单：`version=v2.0`、`apToken=""`、`appKey=9317140619`、`pageKey=normal`、
  `accountType=02`、`userName=RsaUsername`、`password=RsaPassword`、`epd=RsaPassword`
  （注意：`epd` 装的也是加密后的密码）、`validateCode={图形验证码，无则空}`、
  `captchaToken`、`returnUrl={RETURN_URL}`、`dynamicCheck=FALSE`、`clientType=10020`、
  `cb_SaveName=1`、`isOauth2=false`、`state=""`、`paramId`。
- 请求头：`REQID=<ReqId>`、`lt=<Lt>`、`user-finger=<设备指纹>`、`Referer=<logbox 页地址>`。
  **缺 `user-finger` 或 `Referer` 会被判定为陌生设备**，直接影响是否触发 -133。
- 设备指纹 `user-finger`：每个 Mount 生成一次并持久化（OpenList 用 10 位随机整数
  `1e9 + rand(9e9)`）；`clientSn`/`jgOpenId` 只有用户从官方客户端抓到并填写时才发送，
  没有也能登录，不要编造。
- 返回分支：
  - 成功 → `toUrl` 非空，跟随它换取会话（§2.3）。
  - `result == -133` → **设备二次校验**（见下）。
  - `toUrl` 为空 → 登录失败，看 `msg` 给人话提示。

**设备二次校验（-133）**，两步，都是 `AUTH` 下的接口：

1. 发短信：`POST {AUTH}/api/logbox/oauth2/sendSmsCodeForSecondAuth.do`，
   表单 `mobile=<服务端返回的加密手机号>`、`appKey=9317140619`；成功（`result==0`）
   后保留整套登录参数、等用户回填短信码（向导须保持登录参数在内存里，不得销毁重建）。
2. 提交短信码：`POST {AUTH}/api/logbox/oauth2/submitForSecondAuth.do`，
   表单 `mobile`、`appKey`、`userName=RsaUsername`、`epd=<pre + RSA(短信码)>`
   （**注意：这个接口没有独立的短信码字段，短信码加密后放在 `epd` 里**；
   登录时 `epd` 装的是密码）、`accountType=02`、`returnUrl`、`isOauth2=false`、
   `cb_SaveName=1`、`state=""`、`paramId`。成功后服务端下发 `DEVICEID` Cookie，
   **必须持久化**，之后登录带上可免重复校验（Cookie 作用域 `e.189.cn`，`/` 路径）。
   失败（`result != 0` 或无 `toUrl`）看 `msg` 提示用户重试。

密码登录的收尾：登录成功后销毁登录参数与验证码（`VCode` 清空）；遇错误且未走 -133
分支时重新初始化登录参数（刷新验证码）。

#### 2.2.2 扫码登录（主推）

端点全表（均已按源码核实）：

| 步骤 | 请求 | 入参（已核实） | 出参/分支 |
|---|---|---|---|
| 0. 取登录页参数 | 同 §2.2.1 步骤 1–2（`initBaseParams`，扫码与密码共用） | `lt`/`reqId`/`paramId`/`Referer` | `BaseLoginParam` |
| 1. 取二维码 | `POST {AUTH}/api/logbox/oauth2/getUUID.do` | 表单 `appId=9317140619`；请求头同密码登录 | `QRLoginParam{uuid, encodeuuid, encryuuid}`；`uuid` 为空即失败 |
| 2. 展示二维码 | 本地生成 | 二维码内容就是 **`uuid` 本身**（OpenList 用 `qrcode.Encode(uuid, Medium, 256)` 生成 PNG）；向导展示该二维码图片 | 用户用天翼云盘 App 扫码 |
| 3. 轮询状态 | `POST {AUTH}/api/logbox/oauth2/qrcodeLoginState.do`，每 2 秒一次，每轮上限 20 秒 | 表单 `appId`、`clientType=1`、`returnUrl`、`paramId`、`uuid`、`encryuuid`、`cb_SaveName=3`、`isOauth2=false`、`state=""`、`date=<"YYYY-MM-DDHH:mm:ssSSS" 格式，如 2026-12-02 13:40:05.123，注意日期与小时之间无空格>`、`timeStamp=<毫秒>`；请求头同密码登录 | 状态码见下表 |
| 4. 成功换会话 | 同 §2.3 | `redirectUrl`（状态返回里带的） | `AppSessionResp` |

轮询状态码（`qrCodeState{status, redirectUrl, msg}`）：

| 状态 | 含义 | 处理 |
|---|---|---|
| `0` | 登录成功 | 销毁二维码参数，用 `redirectUrl` 走 §2.3 换会话 |
| `-106` | 等待扫描 | 继续轮询 |
| `-11002` | 已扫描，等待手机上确认 | 继续轮询；本轮 20 秒超时后向导提示“已扫码，请在手机上确认登录”，而不是“未扫码” |
| `-11001` | 二维码过期 | 销毁二维码参数，重新取二维码（步骤 1），不得用旧 `uuid` 继续轮询 |
| 其他 | 错误 | 销毁二维码参数，`status + msg` 给人话提示 |

轮询的超时语义（OpenList 的做法，桌面端照搬）：后端每轮只 poll 20 秒（约 10 次，
每次间隔 2 秒），超时后把二维码交回前端重新展示、重新轮询，避免单个请求被反向
代理掐断。**ZyDrive 的实现注意**：

- 不要照搬 OpenList“把二维码包进错误字符串抛回前端”的做法（它用 `fmt.Errorf("need verify: \n%s", html)`，
  HTML 里嵌 base64 PNG）。ZyDrive 须走正经绑定：后端返回二维码图片数据（base64 或字节流）
  + 当前状态，前端按状态渲染（待扫码 / 已扫码待确认 / 已确认 / 过期 / 已取消）。
- 取消扫码要调后端取消轮询，不得留后台 goroutine 空转；轮询失败（网络闪断）给一次重试，
  连续失败才报错（见 §6）。
- 轮询参数须与官方 PC 端一致（上表全量字段），否则服务端不会返回授权结果。

扫码的优势：不存密码、不触发短信二次校验、规避图形验证码。**向导默认扫码，密码登录
作为备用入口**（决策 D1）。

### 2.3 会话与 Token

#### 换取会话（登录成功后，扫码与密码共用）

`POST {API}/getSessionForPC.action`，query 参数：`clientSuffix`（见 §2.4）+
`returnType=JSON` + 可选的 `clientSn`/`jgOpenId`（有才发）+ `redirectURL=<toUrl 或
redirectUrl>`；请求头 `X-Request-ID=<uuid>`。返回 `AppSessionResp`：

- `accessToken` / `refreshToken`：长期凭证，可持久化、可刷新；**换取成功后立即写回
  存储**（OpenList 是 `op.MustSaveDriverStorage`，ZyDrive 是 §4 的 secrets blob）。
- `UserSessionResp`：`sessionKey` / `sessionSecret`（个人云）、
  `familySessionKey` / `familySessionSecret`（家庭云）、`loginName`、
  `keepAlive`、`getFileDiffSpan`、`getUserInfoSpan`。
- `res_code != 0` 即失败，看 `res_message`。

#### 刷新会话（sessionKey/secret 续期，不换 token）

`GET {API}/getSessionForPC.action`，query 参数：`clientSuffix` + `appId=9317140619` +
`accessToken=<当前 accessToken>` + `returnType=JSON` + 可选 `clientSn`/`jgOpenId`；
请求头 `X-Request-ID`。返回 `UserSessionResp`，`res_code` 须为 0；
其 `ResCode` 为字符串 `"UserInvalidOpenToken"` 时，说明 accessToken 已失效，
转走下面的刷新 token。

#### 刷新 token（换新 accessToken + refreshToken）

`POST {AUTH}/api/oauth2/refreshToken.do`，表单：`clientId=9317140619`、
`refreshToken`、`grantType=refresh_token`、`format=json`。返回
`RefreshTokenResp{accessToken, refreshToken, expiresIn, result, msg}`。
**失败时 HTTP 仍是 200，只看 `result`/`msg` 字段判断**（`HasError` 当且仅当
`result != 0 || accessToken == ""`），不检查就会造成“假成功”（OpenList 曾因此
出现“params is null”的误导报错）。成功后：保存新 token → 再调一次刷新会话
（拿新的 sessionKey/secret）。重试上限 3 次；失败时**清空已存的 refreshToken**
（避免下次启动拿死 token 反复失败），然后按登录类型分流：扫码登录报“会话已过期，
请重新扫码”；密码登录且有账号密码时回退到完整密码登录；无账号密码时直接返回
刷新失败的原因。

#### 请求失败时的自动重试（驱动 `request()` 层，照搬）

业务请求返回体包含 `userSessionBO is null` 或 `InvalidSessionKey` 子串时，
先调刷新会话，成功后**原请求重发一次**（只重发一次）。这个重试是 189pc 驱动的
内置行为，ZyDrive 驱动照搬，不要让每个调用方自己处理。

> **2026-12-04 真账号更正（v0.65.0，信封形态不刷新）：**服务端对死 sessionKey 回的是 HTTP 200 + 错误信封
> （`errorCode`/`res_code` 形态），旧实现里 `doOnce` 先把信封映射成 `ProviderError` 返回，
> `bodySessionInvalid` 检查排在它后面成死代码——刷新一次没跑，挂载落在通用 error 而不是会话过期
> （12-02 扫码登录的挂载 159，12-04 启动时首次 probe 直接报 `InvalidSessionKey`）。
> 修法：`doBase`（`internal/storage/providers/cloud189/http.go`）先查 body marker 再返回错误，
> 命中则刷新一次、重放一次；刷新失败以 `ErrSessionExpired` 冒泡标 `MountAuthExpired`，
> 设置页按钮文案改“重新扫码”。旧 mock 只覆盖 marker 在成功体里的形态
> （`res_code` 0 + `res_message`），信封形态已补测
> （`TestSessionInvalidEnvelopeRefreshAndReplay`、`TestSessionInvalidEnvelopeDeadRefreshToken`、
> `TestCloud189ListSessionInvalidEnvelopeRefresh`）；真账号待重验（挂载 159 闲置后首次操作应自动恢复）。

#### 保活

`GET {API}/keepUserSession.action`，每 5 分钟一次；失败时调刷新会话。
ZyDrive 驱动须在挂载存活期间跑这个定时器（OpenList 用 cron），`Close()` 时停掉；
桌面与 Agent 两端都要有（Agent 上的挂载同样长期存活）。

`GetFileDiffSpan` 暗示服务端存在文件差异接口（增量同步的可能线索），v1 不用，
Phase 7 再调查（`DeltaSource` 候选）。

### 2.4 请求签名与加密（已按源码核实，可直接照着写）

每一次业务请求（列表、下载、上传初始化、批量任务等）都带三样东西，
缺一不可；实现时按本节逐项对照，不得凭记忆改动拼接顺序。

**1. 公共 query 参数（`clientSuffix`，每个请求都带）**

| 参数 | 值 |
|---|---|
| `clientType` | `TELEPC`（注意：不是登录用的 `10020`，这是另一个维度的客户端标识） |
| `version` | `7.2.4.0` |
| `channelId` | `web_cloud.189.cn` |
| `rand` | `<0–99999 随机整数>_<0–9999999999 随机整数>`（如 `48321_8392018472`，每次请求现生成） |

**2. 业务参数加密（`EncryptParams`）**

- 业务参数先按 key 排序，用 `k=v` 以 `&` 连接成一个字符串
  （如 `folderId=-11&orderBy=filename`，空参数表则为空串）。
- 用 **AES-ECB** 加密，key 取 `sessionSecret` 的**前 16 个字符**（家庭云取
  `familySessionSecret` 前 16 字符），**PKCS7 填充**，密文转**大写十六进制**。
- 加密结果作为 query 参数 `params` 发出；无业务参数时不发 `params`。
- 密码/RSA：标准库 `crypto/rsa` + `crypto/x509` 即可；AES：标准库 `crypto/aes`。
  无需新增加密依赖（`golang.org/x/crypto` 已在 go.mod 中，如需）。

**3. 请求头签名（`SignatureHeader`）**

| 请求头 | 值 |
|---|---|
| `Date` | 当前 GMT 时间，HTTP 规范格式（`http.TimeFormat`，如 `Tue, 02 Dec 2026 05:41:00 GMT`） |
| `SessionKey` | 当前 `sessionKey`（家庭云用 `familySessionKey`） |
| `X-Request-ID` | 新生成的 UUID（每次请求不同） |
| `Signature` | 见下 |

签名值 = `HMAC-SHA1(key=sessionSecret, 消息)` 的**大写十六进制**，消息拼接顺序固定：

```
SessionKey=<sessionKey>&Operate=<HTTP 方法>&RequestURI=<URL 路径>&Date=<Date 头的值>[&params=<加密后的 params>]
```

- `Operate` 就是 HTTP 方法（`GET`/`POST`/`PUT`，大写）。
- `RequestURI` 是 URL 的**路径部分**，不含域名、不含 query（OpenList 用正则
  `://[^/]+((/[^/\s?#]+)*)` 从完整 URL 里取第 1 组）。例如
  `https://api.cloud.189.cn/listFiles.action` 取 `/listFiles.action`。
- `&params=...` 只有在发了加密 `params` 时才拼接；无业务参数的请求不拼这一段。
- 家庭云用 `familySessionKey`/`familySessionSecret` 做同一套计算。

**4. RSA 加密用户名/密码/短信码**

- 公钥来自 `encryptConf.do` 的 `pubKey` 字段，拼成 PEM
  （`-----BEGIN PUBLIC KEY-----\n<pubKey>\n-----END PUBLIC KEY-----`），
  解析为 PKIX 公钥后用 **RSA PKCS#1 v1.5** 加密，密文转大写十六进制，
  前面再拼服务端下发的 `pre` 前缀（如 `{NRP}`）。
- 同一套加密用于：用户名、密码（登录时 `epd` 装的也是加密后的密码）、
  短信验证码（二次校验时 `epd` 装加密后的短信码）。

**5. 旧版 189 驱动的签名不要混进来**：旧版用的是另一套（随机 16 字符 AES key +
以该 key 做 HMAC-SHA1 + RSA 加密该 key 放 `EncryptionText` 头 + `PkId` 头，
见 §2.11）。189pc 的签名是本节这一套，两者**不能混用**。

### 2.5 错误形态（`RespErr`，已按源码核实）

服务端有**四种返回形态**，错误解析必须四种都覆盖；判定逻辑（`HasError`）按
以下顺序，缺一不可：

1. `res_code` 是 int 时：`!= 0` 即错；是 string 时：非空即错
   （`res_code` 可能是 int 也可能是 string，`RenameResp.res_code` 同样双形态）；
2. 否则 `code` 非空且不等于 `"SUCCESS"` 即错（`msg` 或 `message` 二选一作错误文本）；
3. 否则 `errorCode` 非空即错（配 `errorMsg`）；
4. 否则 `error` 字段非空即错。

另有 XML 形态（旧上传提交返回 `OldCommitUploadFileResp` 是 XML，
`<error><code>/<message>` 结构，解析须同时兼容 JSON 与 XML）。

驱动须设 `ProviderError{Op, Provider}` 包装，敏感字段（token、直链 URL）不得进错误文本；
会话失效映射到 `storage.ErrSessionExpired`（且仅当服务端明确拒会话时；
网络超时等瞬时失败不得标成过期，否则会误导用户去重新登录）；
明确不存在映射到 `storage.ErrNotFound`（供单文件同步做“目标缺失→复制”判断）。

**另外两个须单独处理的业务错误码**（都在 HTTP 200 的响应体里，只能按文本识别）：

| 错误信号 | 含义 | 驱动处理 |
|---|---|---|
| 响应体含 `userSessionBO is null` 或 `InvalidSessionKey` | 会话失效 | `request()` 层自动刷新会话后原请求重发一次（见 §2.3）；重发仍失败才报错 |
| `code`/`msg`/`message`/`errorMsg`/`res_message` 任一含 `UserDayFlowOverLimited` 或 `flow is out`（大小写不敏感） | **当日上传流量用尽**（账号级状态） | 映射为专用的“每日流量已用完”错误（OpenList 是 `errs.DailyFlowLimitExceeded`），ZyDrive 侧须让 UI 能识别并显示“今日上传额度已用完，明天再试或换账号/会员”，**不得重试**（再试只会再报同样的错；秒传路径同样会触这个错，见 §2.7） |
| 重命名返回 `res_code` 字符串 `"FileAlreadyExists"` | 目标已存在同名文件 | 映射为“已存在”错误（供同步引擎按冲突处理，不得擅自覆盖） |

### 2.6 文件操作（端点已按源码核实）

所有业务请求都经过 §2.4 的三件套（`clientSuffix` query 参数 + 加密 `params` +
`SignatureHeader`）；下表只列业务层面的方法、路径与参数。

- **列表**：`GET {API}[/family/file]/listFiles.action`。固定参数：
  `folderId`、`fileType=0`、`mediaAttr=0`、`iconOption=5`、`pageNum`、`pageSize`。
  个人云另加 `recursive=0`、`orderBy`（`filename`/`filesize`/`lastOpTime`）、
  `descending`（`true`/`false`）；家庭云另加 `familyId`、`orderBy` 映射为
  `1`/`2`/`3`、`descending` 同样 `true`/`false`。返回
  `fileListAO{count, fileList[], folderList[]}`，文件与文件夹分开两个数组；
  文件带 `id`、`name`、`size`、`md5`、`lastOpTime`、`createDate`、`icon{smallUrl,
  largeUrl, max600, mediumUrl}`；文件夹带 `id`、`parentId`、`name`、`lastOpTime`、
  `createDate`。**分页**：每页 `pageSize=1000`，循环取页直到某页 `count==0`
  或本页条数 `< pageSize` 为止；文件夹在前、文件在后；文件的 `parentId`
  由驱动在合并时填上（服务端不返回）。个人云根目录 id 为 **`-11`**；
  家庭云根目录 id 为空串（OpenList 的 `Init` 里家庭云 `RootFolderID` 置空）。
  ZyDrive 侧 `List` 须在驱动内消费分页（接口约定：调用方永远拿到完整列表）。
  按名查找单个文件（`findFileByName`）没有专用接口：用 `pageSize=10`、
  `orderBy=filename`、`descending=false` 逐页列出后按名精确匹配，找不到报不存在。
- **详情（单文件）**：**189pc 没有按 id 取单个文件详情的端点**。ZyDrive 的 `Stat`
  只能走“父目录 List 后按 id 匹配”（见 §3.1）；父目录 id 未知时（重启后首次
  `Stat` 深层 id）须从根沿逻辑路径逐级解析（见 §3.0 的 `resolve`）。
  候选补充：旧版网页协议的 `GET https://cloud.189.cn/api/portal/getFileInfo.action?fileId=`
  返回单文件信息（含下载地址），Phase 2 用 0.5 天做个 spike 验证它能否用 PC 会话
  调用——能用则 `Stat` 直调它，不能用就维持 List 匹配方案，不得为此拖 Phase 2。
- **下载直链**：`GET {API}[/family/file]/getFileDownloadUrl.action`，参数 `fileId`；
  家庭云另加 `familyId`，个人云另加 `dt=3`、`flag=1`。返回 `DownResp{fileDownloadUrl}`。
  直链处理三步（照搬）：① 把 `&amp;` 还原为 `&`、开头的 `http://` 换成 `https://`；
  ② 用不跟随跳转的客户端 GET 该直链；③ 若返回 302，取 `Location` 头作为最终地址。
  最终直链只配一个 `User-Agent` 请求头即可下载，用于 `OpenRead` 与 `DirectURLer`
  （见 §3）。注意：直链本身有时效（OpenList 的取过期时间代码被注释掉了，未启用），
  ZyDrive 不得假装它长期有效——`DirectURLer` 约定每次预览现取，不得缓存复用。
  **直链寿命待实测（G9，Phase 2）**：源码给不出有效期——取过期时间的正则
  解析在快照里是被注释掉的整块（`driver.go:206-215` 的 `/* */`，原意是从 URL 里
  的 `expire` 参数算剩余秒数）；`DirectURLer` 因此报不出过期时间，UI 不得显示
  “有效期未知”之外的任何数字。实测方法：取一条直链，立即 GET 一次确认可用，
  之后每隔 1 小时再 GET（不下载正文，只取头），记录第几次开始 403/失效，
  由此定寿命量级（小时级还是天级）；另测一个大文件（100 MB+）从取直链到下完
  全程耗时是否在寿命内——若寿命短于大文件下载时长，`OpenRead` 须在中途失效
  时重新取直链续读（不是从头重下），否则大文件下载会在 Agent 上稳定失败。
  预览侧已有兜底：`DirectURL` 失败时回落 loopback 预览代理（`internal/app/preview.go:96-97`），
  预览不会因直链失效直接白屏。
- **建文件夹**：`POST {API}[/family/file]/createFolder.action`，参数 `folderName`、
  `relativePath=""`；家庭云另加 `familyId` + `parentId`，个人云另加 `parentFolderId`。
- **重命名**：文件 `renameFile.action`（`fileId` + `destFileName`），文件夹
  `renameFolder.action`（`folderId` + `destFolderName`）；个人云用 POST，
  家庭云用 GET（另加 `familyId`）。返回 `RenameResp`（含 `res_code`/`res_message`/
  `id`/`parentId`/`rev`/`md5` 等）。`res_code` 为字符串 `"FileAlreadyExists"`
  时映射为已存在错误（见 §2.5）。
- **删除**：没有直接的“删除文件”接口，走批量任务（见 §2.8）：`DELETE` 类型
  = **移入回收站**；`CLEAR_RECYCLE` 类型 = **彻底删除**（OpenList 只在清理
  家庭云中转文件夹和永久删除时用）。ZyDrive 核心接口只有一个 `Delete`，
  v1 映射到 `DELETE`（进回收站），`Caps.DeleteToTrash = true`；彻底删除只在
  将来 `TrashLister` 落地后由回收站 UI 调用。**文件夹删除递归性（§3.6 新增验证，
  Phase 3 mock 结论，2026-12-02）：快照的 `Remove` 只发一个 `DELETE`（`isFolder`
  标志），从不展开文件夹；mock 按此建模（单任务删整棵子树），驱动同样只发一个
  任务，测试删含文件的文件夹断言子项全灭且只建了一个批量任务。真账号是否递归
  仍待 Phase 6 探针（§7.2）；若不递归，驱动须先 List 展开再逐项删。**
- **复制/移动**：走批量任务接口（见 §2.8），服务端执行。

### 2.7 上传（三路 + CAS 秒传，端点已按源码核实）

#### 先纠正一个错误：分片大小不是固定的 10 MB

旧版计划写“分片固定 10 MB”是错的。**分片大小只由文件大小决定**，规则
（`pkg/torrent.CASSliceSize`，189pc 的 `partSize` 直接委托给它，上传、秒传、
种子生成三处必须用同一个值，否则算出的 `sliceMd5` 与云端摘要对不上）：

| 文件大小 | 分片大小 |
|---|---|
| ≤ 10 MiB × 999（约 9.75 GiB） | **10 MiB** |
| ≤ 10 MiB × 2 × 999（约 19.5 GiB） | **20 MiB** |
| 更大 | `max(ceil(文件大小 ÷ 1999 ÷ 10 MiB), 5) × 10 MiB`（即 50/60/70/80 MiB……，保证分片数 ≤ 1999；100 GiB 文件对应 60 MiB） |

分片数 = `size <= sliceSize ? 1 : ceil(size / sliceSize)`。

**`sliceMd5` 的算法**（`SliceMD5FromPieces`，秒传判重真正比较的值）：

- 0 或 1 个分片 → 就是整文件 MD5（大写十六进制）；
- 2 个及以上分片 → 对逐片 MD5（大写十六进制）以 `"\n"` 连接后取 MD5，再转大写。
- 所有 MD5 一律大写十六进制；逐片 MD5 在取分片 URL 时还要有 base64 形态：
  `partInfo = "<分片号>-<分片 MD5 原始字节的 base64>"`（如 `3-AbCd...==`）。

#### 三路上传

| 方式 | 适用 | 说明 |
|---|---|---|
| StreamUpload（普通分片上传，默认） | 常规文件（流式源、大小已知或未知） | 见下。**0 字节文件不支持此路**（源码注释原话），`Put` 遇 `size==0` 改走 FastUpload。上传线程默认 3（`upload_thread`，1–32），每分片失败重试 3 次、间隔 1 秒退避。 |
| FastUpload（快传，带秒传预检 + 断点续存） | 大文件、可随机读的源 | 见下。先算哈希再决定秒传还是分片传；中断后可从已传分片继续（OpenList 用内存里的上传进度缓存，ZyDrive Phase 4 改存 SQLite，见 §3.2）。 |
| RapidUpload（旧版秒传） | 已有整文件 MD5 且文件已在云端 | `OldUploadCreate` → `fileDataExists==1` → `OldUploadCommit`；不存在则直接报错，不自动转分片上传。 |
| rapidUploadByCAS（CAS 秒传） | 有整文件 MD5 + 分片 MD5 时的首选秒传 | 见下。 |
| OldUpload（旧版上传） | 兜底 | 见下。**家庭云不支持覆盖**；0 字节文件同样不支持。 |

上传域名为 `upload.cloud.189.cn`（个人云 `/person`，家庭云 `/family`），与 API 域名分离；
分片 PUT 的 URL 与 Header 由服务端逐分片下发，PUT 本身**不带签名**（`sign=false`），
只带服务端下发的请求头（`requestHeader` 字符串按 `&` 切分、`=` 切键值后逐项设为请求头）。

**StreamUpload（普通分片上传）**：

1. `GET {UPLOAD}/person|family/initMultiUpload`，加密参数：
   `parentFolderId`、`fileName`（URL 转义后）、`fileSize`、`sliceSize`、
   `lazyCheck=1`（家庭云另加 `familyId`）。返回
   `InitMultiUploadResp.data{uploadType, uploadHost, uploadFileId, fileDataExists}`。
2. 每分片：`GET {UPLOAD}/person|family/getMultiUploadUrls`，加密参数
   `uploadFileId`、`partInfo`（单分片，格式见上）。返回
   `UploadUrlsResp.data`，key 为 `partNumber_<N>`，值为 `{requestURL, requestHeader}`。
   **注意**：OpenList 是每分片单独取一次 URL；一次请求塞太多 `partInfo` 会因 HTTP body
   大小限制出错，不得把全部分片信息拼进一个请求。
3. `PUT requestURL` 传分片字节，带服务端下发的请求头，不签名。
4. `GET {UPLOAD}/person|family/commitMultiUploadFile`，加密参数：
   `uploadFileId`、`fileMd5`（整文件 MD5）、`sliceMd5`（按上节算法）、
   `lazyCheck=1`、`isLog=0`、`opertype`（`3` 覆盖 / `1` 不覆盖）。返回文件对象。

**FastUpload（快传）**：

1. 先把流读一遍算哈希（整文件 MD5 + 逐片 MD5；源不可随机读时先落临时文件再算，
   临时文件用完即删）。分片大小同样按上节规则。
2. `GET initMultiUpload`，加密参数比 StreamUpload 多 `fileMd5` 与 `sliceMd5`。
   若返回 `fileDataExists==1`，跳过上传直接提交（这就是“秒传命中”）。
3. 否则按分片取 URL + PUT（与 StreamUpload 相同，并发默认 3，重试 3 次）。
   中断时把未完成的分片信息存下来（OpenList 存内存，key 为
   `sessionKey + fileMD5 + 文件扩展名`；ZyDrive Phase 4 存 SQLite 会话表），
   下次同文件续传时只补未完成的分片。
4. 提交：`GET commitMultiUploadFile`，加密参数只有 `uploadFileId`、`isLog=0`、
   `opertype`（**不带 `fileMd5`/`sliceMd5`，因为初始化时已传过**——与 StreamUpload
   的提交参数不同，别抄错）。

**rapidUploadByCAS（CAS 秒传，三步，全部是 GET + 加密参数）**：

1. `initMultiUpload`（只传 `parentFolderId`、`fileName`、`fileSize`、`sliceSize`、
   `lazyCheck=1`，**不传任何 MD5**）。
2. `checkTransSecond`（`fileMd5` 大写 + `sliceMd5` + `uploadFileId`），
   返回 `data.fileDataExists` 必须为 `1`，否则秒传失败。
3. `commitMultiUploadFile`（`uploadFileId` + `fileMd5` + `sliceMd5` + `lazyCheck=1` +
   `opertype`）。
- `sliceMd5` 的取值优先级：调用方显式给的最终摘要（大写）优先；没有才用逐片列表
  按 `SliceMD5FromPieces` 推算。
- 调用顺序（`RapidUploadByHashes`）：有 `sliceMd5` 或逐片列表时先走 CAS；
  CAS 失败且错误是每日流量用尽时**直接报，不再回落**；其他失败回落到旧版秒传
  （`RapidUpload`，整文件 MD5 查 `fileDataExists`）；两路都失败时报 CAS 的错
  （更具体）。

**OldUpload（旧版上传，兜底 + 断点续传的另一条路）**：

1. `POST {API}/createUploadFile.action`（个人云，表单：
   `parentFolderId`、`fileName`、`size`、`md5`、`opertype=3`、`flag=1`、
   `resumePolicy=1`、`isLog=0`）或 `POST {API}/family/file/createFamilyFile.action`
   （家庭云，query：`familyId`、`parentId`、`fileMd5`、`fileName`、`fileSize`、
   `resumePolicy=1`）。返回 `CreateUploadFileResp{uploadFileId, fileUploadUrl,
   fileCommitUrl, fileDataExists}`；`fileDataExists==1` 即秒传命中，直接提交。
2. 循环 PUT 到 `fileUploadUrl`，请求头：`ResumePolicy=1`、`Expect=100-continue`，
   个人云另加 `Edrive-UploadFileId`，家庭云另加 `FamilyId` + `UploadFileId`；
   **这次 PUT 要签名**（`sign=true`，与分片 PUT 不同）。
   每轮 PUT 后查断点：`GET {API}/getUploadFileStatus.action`
   （家庭云：`GET {API}/family/file/getFamilyFileStatus.action`），参数
   `uploadFileId` + `resumePolicy=1`，返回 `GetUploadFileStatusResp{dataSize, size, ...}`；
   已上传字节数 = `dataSize + size`（以返回结构为准，Phase 4 以实测响应核对字段含义），
   游标移到该位置继续。循环直到已传字节数 ≥ 文件大小或 `fileDataExists==1`。
   PUT 返回的 `RespErr` 中 `code == "InputStreamReadError"` 可忽略（继续查状态），
   其他错误直接返回。
3. `POST fileCommitUrl` 提交：个人云表单 `opertype`（3/1）、`resumePolicy=1`、
   `uploadFileId`、`isLog=0`；家庭云请求头 `ResumePolicy=1`、`UploadFileId`、
   `FamilyId`。返回 XML 的 `OldCommitUploadFileResp`（见 §2.5 的 XML 形态）。

**0 字节文件**：StreamUpload 与 OldUpload 均不支持；`Put` 遇 `size==0` 改走
FastUpload（OpenList 就是这么路由的）。FastUpload 的 0 字节路径是否真能被服务端
接受（0 字节分片 PUT 会不会被拒），**仍须 Phase 3 实测定性**：探针为直接传一个
0 字节文件，记录服务端返回值；若被拒，驱动对 0 字节文件返回友好报错
“天翼云盘不支持上传空文件”（不得静默丢文件）。**Phase 3 mock 探针（2026-12-02）：
两路全通——接受路：init（带空文件 MD5）→ 无 md5 的 commit，文件以 size 0 落盘；
拒绝路：init 业务错误 → 驱动返回友好报错且不落盘。真账号接受/拒绝仍待 Phase 6
探针（§7.2 Day 2）。**

**`.cas.torrent` 伴生文件**：OpenList 有个可选功能——上传后异步生成带 CAS 扩展的
torrent 文件（`<文件名>.cas.torrent`，bencode 编码，含 `x-cas{file_md5, slice_md5,
slice_md5s, slice_size, cloud:"189"}` + 每分片 SHA-1 拼接），上传到同一目录，
并在复制/移动/重命名时异步跟随处理。**ZyDrive v1 不做这个伴生文件**（它是 OpenList
种子分享功能的附属物，不是 189 协议的要求；同步引擎不需要它）。需要秒传时直接用
`rapidUploadByCAS`，不经过 torrent 容器。bencode 只在将来要做“从 torrent 秒传”
时才需要，届时再评估手写最小实现（见 Phase 0）。

### 2.8 批量任务（移动 / 复制 / 删除的服务端执行方式，端点已按源码核实）

移动、复制、删除走异步批量任务，全部是 `POST {API}/batch/*.action` + 表单：

| 步骤 | 端点 | 表单参数 | 返回 |
|---|---|---|---|
| 1. 创建任务 | `/batch/createBatchTask.action` | `type`（`MOVE`/`COPY`/`DELETE`/`CLEAR_RECYCLE`）、`taskInfos`（JSON 数组，每项 `{fileId, fileName, isFolder: 0/1, srcParentId?, dealWay?, isConflict?}`）、可选 `targetFolderId`、可选 `familyId`、其余 `other` 参数 | `CreateBatchTaskResp{taskId}` |
| 2. 查状态 | `/batch/checkBatchTask.action` | `type`、`taskId` | `BatchTaskStateResp{taskStatus, process, failedCount, successedCount, skipCount, subTaskCount, successedFileIdList}` |
| 3. 取冲突信息 | `/batch/getConflictTaskInfo.action` | `type`、`taskId` | `BatchTaskConflictTaskInfoResp{sessionKey, targetFolderId, taskId, taskInfos[], taskType}` |
| 4. 处理冲突 | `/batch/manageBatchTask.action` | `targetFolderId`、`type`、`taskId`、`taskInfos`（JSON 数组，含 `dealWay`） | 无 |

`taskStatus`：1 初始化 / 2 存在冲突 / 3 执行中 / 4 完成。`dealWay`：
1 跳过 / 2 保留（改名保留双方）/ 3 覆盖。

**轮询间隔**（OpenList 的值，照搬）：MOVE 每 400 毫秒查一次，COPY 每 1 秒，
DELETE 每 200 毫秒。**但 OpenList 的 `WaitBatchTask` 是无限循环**（只在状态 2
时报冲突错、状态 4 时返回），ZyDrive **不得照搬无限等**：驱动内必须加超时
（建议与同步引擎的单次操作超时对齐，见 §3.5），超时后报错、不得无限等；
调用方取消（`ctx` 取消）时立即返回。

**冲突的默认处理**：状态 2 时 OpenList 直接返回 `ErrIsConflict`（不等用户选）。
ZyDrive 照搬这个语义：驱动层默认“目标已存在即报错”，不擅自覆盖
（覆盖只在用户明确选择时由上层传入——接口上无覆盖参数时，驱动一律不覆盖，
报错回引擎）。例外只有一个：家庭云文件转存个人云（`SaveFamilyFileToPersonCloud`）
时，冲突走 `ManageBatchTask`，`dealWay` 按调用方给的 overwrite 决定
（覆盖=3，保留=2）。

**删除的两种类型**：`DELETE` = 移入回收站；`CLEAR_RECYCLE` = 彻底删除。
OpenList 的 `Remove`（移入回收站）只发 `DELETE`；彻底删除（`Delete`）是
`DELETE` + `CLEAR_RECYCLE` 两步。ZyDrive v1 的核心 `Delete` 只发 `DELETE`。

**Phase 3 落地记录（2026-12-02）**：`WaitBatchTask` 超时定为 5 分钟（`batchTaskTimeout`，
可测试覆盖；轮询间隔沿用 MOVE 400ms / COPY 1s / DELETE 200ms）；完成态
`failedCount > 0` 视为失败（Phase 3 的任务全是单项）；`Copy` 的新 id 取自完成态
的 `successedFileIdList[0]`——列表本身分不清复制件与源文件（同名同目录时，
如冲突副本），取不到时回落为“同名且非源 id 的子项”；`ManageBatchTask` /
`getConflictTaskInfo` 未落地——v1 冲突一律报错回上层，没有调用方，留待冲突
解决 UI 需要时再加；`StreamUpload` 与快照的偏差：快照忽略 init 的
`fileDataExists`（总上传全部分片），ZyDrive 检查它——为 1 时跳过分片、按
FastUpload 的无 md5 形式直接 commit（已在云端的文件不再烧 2 GB/天额度）。

**家庭云转存个人云**（Phase 7 才用，v1 不实现，这里先记下来）：
`COPY` 批量任务 + `other={groupId:"null", copyType:"2", shareId:"null"}`，
轮询时状态 2 走 `ManageBatchTask` 处理冲突，状态 4 完成。家庭云中转文件夹的
创建与清理另见 §2.9。

### 2.9 容量 / 缩略图 / 家庭云（端点已按源码核实）

- **容量**：`GET {API}/portal/getUserSizeInfo.action`，返回 `CapacityResp`：
  `cloudCapacityInfo{freeSize, mail189UsedSize, totalSize, usedSize}`（个人云）+
  `familyCapacityInfo{freeSize, totalSize, usedSize}`（家庭云）+ `totalSize`。
  `QuotaSource` 直接映射；家庭云容量只在家庭云 Mount 上展示。
  （旧版 189 驱动用同一个端点，域名是 `cloud.189.cn/api/portal/getUserSizeInfo.action`，
  189pc 用的是 `api.cloud.189.cn/portal/getUserSizeInfo.action`——别抄错域名。）
- **缩略图**：文件 `icon` 自带 4 档 URL（small/large/max600/medium），
  `Thumber` 直接映射，无需另行请求。列表场景用 `smallUrl`（OpenList 的
  `Thumb()` 就是 `smallUrl`），预览场景用 `largeUrl`/`max600`。
  **档位实测（G11，Phase 2）**：`icon` 结构体里 `max600`/`mediumUrl`
  注释为 iconOption 10 的档位（快照 `types.go:240-249`），而列表请求发的是
  `iconOption=5`（快照 `utils.go:263`）——`largeUrl`/`max600` 在 iconOption=5
  下是否真的有值，源码看不出来。实测：列一批图片文件，看四档 URL 哪些非空；
  若 `max600` 为空，预览改用 `largeUrl`，不得为此多发一次 iconOption=10 的列表请求。
  同理 **`md5` 是否总有值待实测（G11，Phase 2）**：`md5` 直接取自列表 JSON
  （快照 `types.go:234`），但服务端是否对所有文件都填（老文件、大文件、秒传
  入库的文件）无从得知。实测：列一批新老文件，记录 `md5` 为空的比例；
  为空时 `Node.Hash` 留空——校验值比较会按引擎规则静默回落到大小+时间
  （`internal/sync/compare.go:71-80`），不得拿空哈希当“相等”或当“不等”；
  上传侧不受影响（秒传用的 MD5 是驱动自己算的）。
- **家庭云**：独立空间、独立会话密钥、独立容量；`type=personal/family` +
  `family_id` 区分；家庭云根目录 id 为空串（见 §2.6）。取家庭云 ID：
  `GET {API}/family/manage/getFamilyList.action` → `FamilyInfoListResp`，
  选 `remarkName` 被当前 `loginName` 包含的那一个，没有则取列表第一个；
  一个都没有时报错“请手动填写 family_id”。v1 不做，见决策 D2。
  家庭云转存个人云的中转文件夹（Phase 7 才用）：`POST {API}/family/file/createFolder.action`
  建 `FamilyTransferFolder`，上传时用临时名 `0<uuid><扩展名>`（无扩展名时用 `.transfer`），
  转存后删源文件并清回收站；中转文件夹的清理每 1 分钟节流一次。

### 2.10 限制与边界（影响产品与测试）

- 免费账号：**每天上传总量 2 GB、单文件上限 2 GB**。依据：① 多个独立中文来源一致
  （2026-09-17 的 189 使用说明：免费账号单日上传总上限 2G、单个文件最大 2G，
  黄金会员 200 GB/天、白金不限量；掘金的 Mac 客户端 FAQ：免费用户单文件最大为 2G，
  会员后 PC/移动客户端上传无大小限制；2020 年的网盘横评：天翼云盘单日流量 2GB、
  最大文件 2GB）；② 代码内证据：189pc 驱动有专门的每日流量用尽错误
  （`UserDayFlowOverLimited`，见 §2.5），且 #3341 提交说明写明 CAS 秒传路径
   first 触到的真实拒绝就是这个错——**秒传同样会触每日额度**，不要以为秒传
  不计上传量就可以反复测（旧版计划 §7.3 的“秒传可反复测”是错的，已更正）。
  写进 UI 文案时须标注“以天翼云盘官方为准”。新注册账号另有 30 GB 个人云 +
  30 GB 家庭云空间（第三方来源，同样以官方为准）。
- `Caps.MaxFileSize` 保守取 **2 GiB**（免费账号口径；金牌/白金更高，但 Caps 拿不到
  会员等级时不得虚标；如实施时发现详情接口返回会员等级，再按等级区分）。
- 0 字节文件：StreamUpload 与 OldUpload 均不支持，`Put` 改走 FastUpload；
  服务端是否接受 0 字节分片 PUT 仍须 Phase 3 实测定性（见 §2.7）。
- 账号 3 年不登录会被冻结（第三方来源：冻结后收回签到/活动得来的额外空间，
  只保留基础容量，原始数据保留；写进文档即可，不影响实现）。
- 官方客户端约每 2 个月发版，登录参数（appId、版本号、paramId 获取方式）有过
  变更先例（#3105）。须有快速跟进通道（见 §8）。2026-11-06 的 #3341 又改了
  CAS 分片规则与每日流量错误的定型，说明该驱动仍在活跃演进，Phase 0 冻结快照
  时必须同时记录 189pc 的最新提交。

### 2.11 旧版 189 驱动对照结论（已按源码核实）

旧版 `drivers/189`（网页协议）的方法只有：`Copy`、`Drop`、`GetDetails`、`Init`、
`Link`、`List`、`MakeDir`、`Move`、`Put`、`RapidUploadFromTorrent`、`Remove`、`Rename`。
无扫码登录、无家庭云、无批量任务状态轮询、无彻底删除、无分片状态查询。
**189pc 是其严格超集；旧版没有任何 189pc 缺的功能点。** 结论：只参考 189pc；
搜索/分享/回收站三项两版都没有，须另行研究网页版接口（Phase 7）。

核实到的具体差异（写下来是为防止实施时抄错协议——两版域名与签名完全不同）：

| 维度 | 旧版 189（网页协议） | 189pc（PC 客户端协议） |
|---|---|---|
| API 域名 | `cloud.189.cn/api/open/*`、`cloud.189.cn/api/portal/*` | `api.cloud.189.cn/*` |
| 上传域名 | `upload.cloud.189.cn`（同域名，但签名不同） | `upload.cloud.189.cn/person\|family/*` |
| 请求签名 | 随机 16 字符 AES key + 以该 key 做 HMAC-SHA1 + RSA 加密该 key 放 `EncryptionText` 头 + `PkId` 头 | §2.4 的三件套（`clientSuffix` + AES-ECB 加密 `params` + HMAC-SHA1 请求头签名） |
| 登录 | 密码登录 only，`appKey` 从跳转 URL 动态取，`clientType` 从 `AppConf` 动态取 | 密码 + 扫码，`appId` 固定 `9317140619`，`clientType` 固定 `10020`/`1` |
| 列表 | `pageSize=60`，`orderBy=lastOpTime` 固定降序 | `pageSize=1000`，排序可配（`filename`/`filesize`/`lastOpTime` + 升/降序） |
| 下载直链 | `GET cloud.189.cn/api/portal/getFileInfo.action?fileId=`，302 跟两次 | `GET api.cloud.189.cn[/family/file]/getFileDownloadUrl.action`，302 跟一次 |
| 移动/复制/删除 | 批量任务**只创建不等待**（fire-and-forget，无状态轮询） | 创建 + `WaitBatchTask` 轮询到完成/冲突 |
| 分片大小 | 固定 10 MiB | 按文件大小取 10/20/50+ MiB（见 §2.7） |
| 断点续传 | 无状态查询（旧版上传是另一条 multipart 表单路径） | `getUploadFileStatus.action` 查已传字节 |

**一个旧版留下的有用线索**：旧版 `Link` 用的
`GET https://cloud.189.cn/api/portal/getFileInfo.action?fileId=` 是按 id 取单文件
信息的端点（含下载地址），189pc 没有对应端点。ZyDrive `Stat` 的首选仍是
“父目录 List 后按 id 匹配”，但 Phase 2 可用 0.5 天验证该端点能否用 PC 会话调用
（见 §2.6）——能用则 `Stat` 直调它，不能用就维持 List 匹配方案。

### 2.12 第二参考 gowsp/cloud189（对照用，许可证已核实）

- **许可证已核实：Apache-2.0**（GitHub 仓库页明示，`LICENSE` 文件在根目录，
  当前提交 `cb51d6ae`，122 stars）。Apache-2.0 与 ZyDrive 核心 MPL-2.0 兼容，
  **可以作为依赖引入**（须带许可证声明）。但默认方案仍是不引入、全部手写，
  原因：① 它是**网页版协议**客户端，与 189pc 的 PC 客户端协议是两套不同的
  会话/签名体系，混用会把两套协议搅在一起；② 它的价值在“行为对照”而不在代码复用。
  只有 Phase 7 研究网页版接口（搜索/分享/回收站）时，才重新评估是否引入。
- `pkg/invoker`：`NewInvoker(apiUrl, refresh, conf)`、`PwdLogin`、`QrLogin`、
  `Get`/`Post`/`Fetch`、`Do`（带重试），是比 OpenList 更小的独立实现，
  适合对照登录流程的步骤顺序。
- `pkg/web`：`req_search.go`（搜索）、`req_space.go`（容量）、`req_task.go`、
  `req_login_qr.go`、`uploader.go`——证明**网页版协议存在搜索端点**，
  是 Phase 7 研究搜索/分享/回收站的起点。**核实说明**：`pkg/web/req_search.go`
  在 pkg.go.dev（v0.6.4）可查，`DriveApi` 接口确有
  `Search(parent File, fileType FileType, name string)`；但 2026-12-02 查
  GitHub main 的 contents API 时 `pkg/web` 路径返回 404，疑似 v0.7.0 重组了布局——
  Phase 7 入口须以当日布局为准，不得把本节的路径当作既定前提。
  另注意：它的搜索是**限定父目录 + 文件类型 + 名称**的范围搜索，不是全盘关键词搜索，
  Phase 7 接 `Searcher` 时须按这个语义如实实现，不得谎称全局搜索。
- `pkg/app` v0.7.0：`Families()`、`Sign()`（签到）、`Login()`；另有
  `Api.Detail(id)`（按 id 取单文件详情，网页版协议）——与 §2.11 的
  `getFileInfo.action` 是同一类线索，`Stat` 的 spike 二选一验证即可。
- CLI 的 `up fast://<MD5>:<sliceMD5>:<大小>/<文件名>` 是手动秒传形态，
  印证了 CAS 秒传“整文件 MD5 + sliceMd5 + 大小 + 文件名”四要素。

---

## 3. 映射到 ZyDrive 接口

接口定义：`internal/storage/provider.go`；能力表：`internal/domain/caps.go`；
节点模型：`internal/domain/node.go`；注册：`internal/storage/registry.go`。
Caps 规则：**UI 只读 Caps，没有的能力隐藏、不灰显**（见 `docs/provider-capability-matrix.md` §4）。

### 3.0 Ref 语义（先定，再写驱动）——本节是 2026-12-02 修订新增，旧版计划此处有错

**旧版计划 §3.1 写“`ref` 为 189 文件夹 id”是错的。** ZyDrive 的 `Provider`
接口边界上传递的 ref 是**逻辑路径**，不是 189 的数字 id。证据：

- `contracttest.Run`（`internal/storage/contracttest/contract.go`）用逻辑路径调驱动：
  `List("")`、`Mkdir("contract-test")`、`Upload("contract-test/hello.txt", …)`、
  `Rename("contract-test/hello.txt", "contract-test/hello2.txt")`、
  `Stat`/`Delete` 同样传逻辑路径。189 驱动必须通过该测试，别无他法。
- Google Drive 驱动（同为 ID 制）就是这么做的：`ref` 是逻辑路径，驱动内用
  `idMap[逻辑路径] = 文件 id` 缓存 + `resolve()` 逐级解析；`List` 时把子项
  写进 `idMap`，`Upload` 时 `path.Base/Dire` 拆出父目录与文件名再解析。

189 驱动照搬 Drive 的模式：

| 概念 | 189 侧做法 |
|---|---|
| `List(ref)` | `ref` 为逻辑路径（`""` 或 `"/"` 为根）；`resolve()` 得 189 文件夹 id（根为 `-11`，家庭云根为空串）；调 `listFiles.action`；返回的 `Node.Ref` 填**子项的逻辑路径**（父路径 + `/` + 名字），同时把 `逻辑路径 → id` 写进 `idMap` |
| `Stat(ref)` / `OpenRead` / `Delete` / `Rename(src, dst)` / `Upload` | 先 `resolve(ref)` 得 id 再调接口；`Upload` 按 Drive 的做法拆 `parentRef + name`，先解析父目录 id |
| `resolve(ref)` | 查 `idMap` 命中即返回；未命中则从根沿路径逐级 `List` 解析并回填 `idMap`；某一级不存在即 `ErrNotFound` |
| `Node.Ref` | 逻辑路径（供操作用，永不展示） |
| `Node.StableID` | 189 数字 id（字符串形态；重命名后不变，供收藏/最近文件重锚定） |
| `Node.Path` | 逻辑路径（展示用，如 `/照片/2026/`） |
| 缓存失效 | `idMap` 是内存缓存：改名/移动/删除成功后同步更新对应条目；外部改动（网页版改名）
  导致缓存过期时，`resolve` 失败后**逐级重解析一次**再报错，不得直接把缓存失效报成“不存在” |
| 挂载根 | `Mount.RootRef` 为 `""`（个人云根即 `-11`，家庭云根即空串），与 Drive/Dropbox 的“空串即厂商根”一致 |

### 3.1 核心 8 方法（`storage.Provider`，全部必须实现）

| ZyDrive 方法 | 189 侧实现 | 备注 |
|---|---|---|
| `List(ctx, ref)` | `ref` 为逻辑路径（§3.0），`resolve` 得文件夹 id 后调 `listFiles.action`（`fileList` + `folderList` 双数组合并） | 根 `""` → `-11`；驱动内消费分页；排序默认 filename/asc（与 OpenList `Addition` 默认值一致）；返回 `[]domain.Node`，`Ref` 为逻辑路径 |
| `Stat(ctx, ref)` | **无单文件详情端点**：`resolve(ref)` 得父目录 id + 文件名，父目录 `List` 后按 id 匹配（候选：旧版 `getFileInfo.action` spike，见 §2.6） | 不存在 → `ErrNotFound`；`id` 可能是数字或字符串形态，解析须兼容两种 |
| `OpenRead(ctx, ref)` | `resolve` 得文件 id → `Link` 取 `fileDownloadUrl` 后 GET（302 跟随，见 §2.6） | 直链是否需要附带会话头、是否 302 跳转，实施时实测；参考 Drime v0.45.0/v0.46.0 的教训（302 后不带 Bearer、下载不用总超时客户端）；返回 `io.ReadCloser` |
| `Upload(ctx, ref, r, size)` | `ref` 为逻辑路径（目标文件夹 + 文件名，见 §3.0）；StreamUpload（分片） | `size == -1`（未知大小）时不能秒传、不能预分片，走流式上传；`size == 0` 走 FastUpload（见 §2.7）；成功后把新文件写进 `idMap` |
| `Mkdir(ctx, ref)` | `ref` 为逻辑路径（父目录 + 新名）；`resolve` 得父 id 后调建文件夹接口 | 成功后把新文件夹写进 `idMap` |
| `Rename(ctx, src, dst)` | `src`/`dst` 均为逻辑路径；同目录改名走单接口，跨目录走批量任务并 `WaitBatchTask` 到完成 | ZyDrive 的 `Rename` 语义是同盘内移动/改名；冲突不覆盖，报错回上层；成功后更新 `idMap`（旧路径条目删除、新路径条目写入） |
| `Delete(ctx, ref)` | `resolve` 得 id → 批量任务 `DELETE`（移入回收站） | `Caps.DeleteToTrash = true`；彻底删除不在核心接口里；成功后删 `idMap` 条目 |
| `Caps()` | 见 §3.3 | 静态表，诚实填写 |

### 3.2 可选接口（类型断言探测，不实现即隐藏）

| ZyDrive 可选接口 | 189 侧 | v1 结论 |
|---|---|---|
| `Searcher` | 189pc 无；网页版有搜索端点（gowsp `req_search.go`） | **v1 不实现**（`SupportsSearch=false`）。Phase 7 验证网页搜索端点能否用 PC 会话调用，通过后再接 |
| `DeltaSource` | `getFileDiffSpan` 暗示有差异接口 | **v1 不实现**。Phase 7 调查 |
| `Sharer` / `ShareRevoker` / `ShareLister` | 两版 OpenList 驱动均无 | **v1 不实现**。Phase 7 研究网页版分享接口 |
| `TrashLister` | 两版驱动均无列表接口（只有移入/彻底删除动作） | **v1 不实现**。Phase 7 研究网页版回收站接口 |
| `IDStatter` | 189 是 ID 制（文件/文件夹均为数字 id），但 **189pc 没有按 id 取详情的端点**；`StatByID` 只能靠驱动内 id→父目录缓存 + 父目录 List 匹配实现 | **v1 不实现**。后果须写明：收藏/最近文件在 189 上重命名后可能无法重锚定（与 Drive/OneDrive 不同）。Phase 7 在 `id→父目录` 缓存落地后评估是否补（不卡 v1） |
| `Presigner` | 不适用 | 不实现。下载直链本身就是带签名的临时 URL，走 `DirectURLer` |
| `Copier` | 批量任务复制，服务端执行 | **v1 实现**（`Copy(src, dst)`，同盘内服务端复制；跨 Mount 不走此接口） |
| `Versioner` | 未发现版本接口 | 不实现（`SupportsVersions=false`） |
| `Thumber` | `icon{small/large/max600/medium}` | **v1 实现**（`Thumbnail` 返回合适的档位 URL；`SupportsThumbnail=true`；列表用 `smallUrl`，预览用 `largeUrl`/`max600`） |
| `QuotaSource` | `CapacityResp` 个人云容量 | **v1 实现**（`Quota` 返回 used/total；`total<=0` 时不虚构总量，按接口约定处理） |
| `ResumableUploader` | `GetUploadFileStatusResp.dataSize` 可查已传字节 | **Phase 4 实现**（`ResumeState` + `UploadResumable`，复用 `Config.ResumeStore` SQLite 会话表；须 seekable 源，见 Drime `resume.go` 模式）。`ResumeState` 的实现方式：按 `ref` 查会话表得 `uploadFileId`，再调 `getUploadFileStatus.action` 取已传字节（不是只读本地会话表） |
| `DirectURLer` | `Link` 返回 302 跟随后的最终直链 | **v1 实现**（供视频/图片/iframe 预览直用；OpenList 的 `Link` 只给直链配一个 `User-Agent` 头，URL 本身无头可用；`DirectURLer` 约定每次预览现取，不得缓存复用；失败时预览层回落 loopback 代理，见 §2.6） |
| `SessionExporter` | accessToken + refreshToken + sessionKey/secret 均可持久化 | **v1 实现**（照 MEGA `ExportSession` 模式：`sessionID` = accessToken，`secret` = refreshToken；sessionKey/secret/DEVICEID/user-finger **不走 `cfg.Extra`**——`Extra` 经 `nonSecretConfig` 进 mounts 表明文 `config_json`，签名密钥放进去等于明文落盘；它们进新增的 `mountCredentials` 字段（加密 blob），只在建驱动时注入 `cfg.Extra`，见 §4.1 字段链） |

### 3.3 Caps 建议值（v1，`domain.Caps`）

```go
CanMkdir: true, CanRename: true, CanDelete: true, DeleteToTrash: true,
SupportsServerSideCopy: true,   // Copier：批量任务服务端复制
SupportsVersions:      false,
SupportsShare:         false,   // v1 无分享
SupportsRevokeShare:   false,
SupportsShareList:     false,
SupportsTrashList:     false,   // v1 无回收站列表
SupportsSearch:        false,   // v1 无服务端搜索
SupportsDelta:         false,   // v1 无增量接口
SupportsThumbnail:     true,    // icon 四档 URL
SupportsResumableUpload: false, // Phase 4 改为 true
SupportsEncryption:    false,
SupportsStorageClass:  false,
SupportsPresignedURL:  false,   // 直链走 DirectURLer，不是 Presigner
SupportsFileProvider:  false,   // Finder 挂载仅 OneDrive/Google Drive/Dropbox 三家
                                 //（internal/domain/caps.go 注释）；MEGA/Drime/Box/pCloud
                                 // 均为 false，189 同样 false，FP 扩盘时再议
IDBased:               true,    // 数字 id；StableID 即 id（见 §3.0）
MaxFileSize:           2 << 30, // 2 GiB，免费账号口径（§2.10）
MinPartSize:           0,       // v1 为 0；Phase 4 接 ResumableUploader 时改为 10<<20
                                 //（contracttest 要求：声明可续传则 MinPartSize 必须 > 0；
                                 // 189 分片最小档就是 10 MiB，见 §2.7）
MaxPathLen:            0,       // 189 文件名长度限制未确认（OpenList 不校验），
                                 // Phase 2 实测后填实测值，未确认前留 0（不虚构）
IllegalChars:          "",      // 同上；服务端大概率拒 Windows 保留字符，
                                 // Phase 2 用非法名实测后填，未确认前留空
ReservedNames:         nil,
```

校验：`contracttest.AssertCapsMatchInterfaces` 会把 Caps 与实际实现的接口钉死
（Versioner/Copier/Sharer/ShareRevoker/ShareLister/TrashLister/Presigner/
ResumableUploader），Caps 不得超前声明——Phase 4 才把 `SupportsResumableUpload`
改为 true。

### 3.4 domain.Node 映射

| Node 字段 | 189 来源 |
|---|---|
| `Ref` / `StableID` | `Ref` = 逻辑路径（§3.0），`StableID` = 文件/文件夹 id（字符串；`Cloud189File.ID` 是 `String` 类型，可为数字或字符串，解析须兼容两种形态） |
| `Path` | 逻辑路径（驱动维护，见 §3.0 的 `idMap` + `resolve`） |
| `Name` | `name`；**须做 `\'` → `'` 的还原**（OpenList 的 `normalizeCloud189Name`，服务端返回的名字里单引号会被转义） |
| `IsDir` | 文件夹数组 vs 文件数组 |
| `Size` | `size`；目录为 -1（按 Node 约定，目录 Size 永为 -1，不拿 0 冒充空文件） |
| `ModTime` | `lastOpTime`（`Time` 类型，解析须兼容多种时间格式——见下） |
| `CreatedAt` | `createDate`；**注意 `domain.Node.CreatedAt` 是 RFC3339 字符串，不是 `time.Time`**，驱动内须格式化后填 |
| `Hash` / `HashKind` | `md5` / `"md5"`（能力矩阵要求注明哈希方言；跨云比较时不同算法不互比，见 §10 同步语义） |
| `ThumbURL` | 列表场景 `icon.smallUrl`，预览场景 `icon.largeUrl`/`icon.max600`（见 §2.9） |
| `Mime` | 189 未返回 MIME：按扩展名推断或留空（不得编造） |
| `Shared` | 列表不带分享标记 → 留 false（按 Node 注释，false 表示“未知”而非“未分享”） |
| `Extra` | 可放 `rev` 等 189 专有字段，仅驱动内读 |

**时间解析（已按源码 + 测试向量核实）**：`lastOpTime`/`createDate` 可能是三种形态——
`"2026-08-11 10:37:18"`、`"Aug 11, 2026 10:37:18 PM"`、`"Aug 11, 2026, 10:37:18 PM +08"`；
AM/PM 前可能有 U+202F 窄不换行空格或 U+00A0 不换行空格，须先统一替换为普通空格；
无时区时按 +08（亚洲/上海）解析。OpenList 的 `Time` 类型就是这么实现的，
测试向量覆盖了 2026-08-11 与 2026-09-04 的多形态时间串，ZyDrive 照搬这套解析
（写进 `errors.go` 或单独的 `time.go`，测试用同一批向量）。

### 3.5 与同步引擎的配合点（须在实现时逐项过）

- **比较口径**：189 的 `lastOpTime` 是服务端时间，跨云“大小+修改时间”比较会
  永远误判（与 R2→OneDrive 的 67 MB iso 教训同类）；用户侧默认比较策略建议
  “仅大小”，驱动不背这个锅，但文档与 UI 文案须写明。
- **哈希口径**：189 给 MD5；同步“校验值”比较仅在两边同算法时有效。
- **删除安全闸**：189 作为同步目标时同样受引擎层删除开关 + >20 个或 >10%
  安全闸约束；驱动只负责诚实执行，不自造保护。
- **0 字节文件**：同步源出现空文件时，上传路径须有明确行为（成功/友好报错二选一，
  不得静默丢文件）。
- **批量任务是异步的**：同步引擎调 `Rename`/`Copy` 期待同步返回；驱动内
  `WaitBatchTask` 必须有超时（OpenList 的是无限循环，ZyDrive 不得照搬；
  建议与引擎的单次操作超时对齐，超时后报错、不得无限等）。
- **`idMap` 缓存过期**：网页版/手机端改名后，驱动内存里的路径→id 映射会过期；
  `resolve` 失败时先逐级重解析一次再报错（见 §3.0），不得把缓存失效报成
  “目标不存在”导致同步误删。
- **每日流量错误要能被引擎识别**：`UserDayFlowOverLimited` 须映射为专用错误
  （见 §2.5），同步引擎遇到它应停下当次任务并报“今日额度已用完”，不得当成
  普通失败反复重试（重试只会再撞额度，还会把失败数刷上去）。
  **机制缺口（G12，Phase 3 定方案）**：Agent 的失败重试是无条件的
  （`internal/agentrun/runner.go:38, 500-530`：失败后 10 分钟重试一次，`fail()`
  里没有任何“不可重试”标记位），额度错误今天也会被重试一次。Phase 3 二选一：
  (a) 加不可重试标记（推荐：`ProviderError` 或运行错误上挂一个哨兵，
  `fail()` 装重试前检查，顺带惠及以后所有额度类错误，约 0.5 天）；
  (b) 接受一次空重试，但运行记录须写明是额度原因、不得显示成两次独立失败。
  桌面端无自动重试，不受影响。
  **已定（2026-12-02，Phase 3）：方案 (a) 落地**——`internal/storage/provider.go`
  新增 `ErrNonRetryable` + `IsNonRetryable`；`errDailyQuota` 挂标记（`%w`）；
  `internal/agentrun/runner.go` 的 `fail()` 装重试前经 `shouldRetry(err,
  retryable, isRetry)` 检查（不可重试、重试本身、retryable=false 三者任一
  即不重试）；驱动级测试（额度错误含标记）+ runner 级测试（含 `%w` 包装后
  仍识别）覆盖。端到端（真挂载 → 预览失败 → 无重试）待 Phase 6 前补，见 §7.2。
- **改名/移动后 id 稳定性待验（G10，Phase 3）**：`RenameResp` 带回一个 id，
  驱动用它重建对象（快照 `types.go:519-527` 的 `toFile`）；`Move` 直接返回
  原对象、假定 id 不变（快照 `driver.go:251-277`）。若服务端改名/移动会换 id，
  `idMap` 与 `StableID`（收藏/最近文件重锚定）会指向旧 id。验证：改名前后、
  移动前后各比对一次 id；若会变——改名时用响应 id 更新 `idMap`，移动后对目标
  父目录重解析一次取新 id，不得沿用旧 id。验证结果写进能力矩阵表 E 的
  “重命名/移动语义登记”（§4.1 要求：是否原子、是否服务端递归、是否 Copy+Delete；
  批量 MOVE 的原子性与文件夹递归性同样是本次验证项，源码看不出来）。
  **mock 级结果（2026-12-02，Phase 3）**：改名用响应 id 更新 `idMap` 已落地
  （测试以分裂 id 证明：响应 id 与列表 id 不同时驱动缓存响应 id；后续 Stat
  经失效重走自愈，仍能找到文件）；移动沿用原 id（与快照一致），移动+改名时
  改名一步再取响应 id。真账号稳定性仍待 §7.2 探针，结论回填能力矩阵表 E。

### 3.6 能力矩阵逐项对照（2026-12-02 第四轮，用户追加要求）

按 `docs/provider-capability-matrix.md` §4（新盘接入清单）逐项过 §1 的
A–G 各表与 §4.1/§4.2/§4.3，结论分三类：**做**（已在计划内，注明 Phase）、
**补**（计划漏了，本轮补进对应 Phase）、**v1 不做**（写清原因）。
对照后新增进范围的只有两项（见本节末尾），其余均为“已覆盖，逐项确认”
或“v1 不做，原因已写清”——没有一项是在 Phase 1 新增代码（Phase 1
范围不变：驱动骨架 + 认证 + mock 测试）。

#### §4.1 必须做的（逐项）

| 能力矩阵项 | 189 结论 | 备注 |
|---|---|---|
| 核心 8 方法 | 做：List/Stat/OpenRead Phase 2；Upload/Mkdir/Rename/Delete Phase 3；Caps Phase 1 | §3.1 |
| Caps 只写已实现项 | 做：§3.3 v1 值；`AssertCapsMatchInterfaces` 钉死；Phase 4 才把 `SupportsResumableUpload`/`MinPartSize` 改 true/10 MiB | §3.3 |
| Node 映射表（表 F 加 189 列） | 做：§3.4 全字段已映射；矩阵表 F 的 189 列由 Phase 5 补 | §3.4、Phase 5 |
| 校验值方言登记 | 做：md5（列表 JSON 的 `md5`，内容哈希）；跨云仅同算法可比；md5 是否总有值待 Phase 2 实测（G11） | §3.4、§3.5 |
| 删除语义登记 | 做：批量任务 `DELETE` = 移入回收站（`DeleteToTrash=true`）；**补：文件夹删除是否服务端递归，Phase 3 实测**（见本节末尾新增项 ①） | §2.6、§2.8 |
| Ref 语义登记 | 做：逻辑路径形；`IDBased=true`（有服务端 ID，但 Ref 是路径，见矩阵表 E 说明） | §3.0、§3.3 |
| Limits 填实测值 | 做：`MaxFileSize` 2 GiB；分片 10/20/50+ MiB 按文件大小（§2.7），`MinPartSize` 0→Phase 4 设 10 MiB；`MaxPathLen`/`IllegalChars` Phase 2 实测后填，未确认前留 0/空 | §3.3 |
| 认证方式登记 | 做：扫码为主/密码备用（D1）；无 OAuth、无一键授权、无内置应用、无 Client ID（一键授权概念不适用）；凭证形态见 §4.1 | §2.2 |
| 真账号跑通 | 做：Phase 6 按 §7.2 清单逐项打勾进验证矩阵 | §7.2 |
| 凭证形态与持久化登记 | 做：§4.1/§4.2；refreshToken 每次刷新换新并写回（方案 B，§4.2）；accessToken 有效期服务端未明示，按需刷新兜底 | §4.1、§4.2 |
| 接入前置登记 | 做：无前置（无 scope、无工作区选择、无区域探测；扫码/密码直接登录） | — |
| 重命名/移动语义登记 | 做：Phase 3 验证原子性、文件夹递归性、是否 Copy+Delete（§3.5） | §3.5 |
| 文件夹可分享登记 | v1 不做：无分享接口（D5，Phase 7 研究网页版）；矩阵表 C 行待 Phase 7 补 | §1.3 |
| 分享过期时间报告登记 | v1 不做：同上（无 `Sharer`，`ShareInfo` 无从返回） | §1.3 |
| 分享过期/密码设置确认 | 不适用：`Sharer` 接口无此参数；v1 无分享 | §3.2 |
| 加密与存储类型登记 | 做：无服务端加密参数、无存储分层；`SupportsEncryption=false`、`SupportsStorageClass=false` | §3.3 |
| 同步角色确认 | 做：copy/mirror/bidirectional 三方向全开，无按提供商限制（§1.2）；本地侧限制不适用（189 是云盘） | §1.2 |
| 同步规则确认 | 做：§3.5（比较口径、哈希口径、删除安全闸、0 字节、批量异步、idMap 过期、额度错误识别） | §3.5 |
| Extra 键登记 | 做：§4.1 六个 `cloud189_*` 键 + `cloud189_login_name` | §4.1 |
| 跨盘移动/复制确认 | 做：应用层通用逻辑（OpenRead→Upload 流式；复制成功后删源，失败绝不删源）；189 的 Upload（Phase 3）+ Delete（进回收站）语义可支撑 | §3.1 |

#### §4.2 按需接口（逐项）

| 能力矩阵项 | 189 结论 | Phase |
|---|---|---|
| `Searcher` 服务端搜索 | v1 不做（D5；Phase 7：网页版范围搜索，限定父目录+类型+名称，非全局） | Phase 7 |
| `DeltaSource` 增量变更 | v1 不做（Phase 7；持续同步/Finder 挂载变更流消费，同步引擎不用，见 Phase 7 增量项） | Phase 7 |
| `Sharer` / `ShareRevoker` / `ShareLister` 分享 | v1 不做（D5；Phase 7 研究网页版分享接口） | Phase 7 |
| `Presigner` 预签名直链 | 不做：直链走 `DirectURLer`，不冒充 `Presigner`（矩阵 §4.3 的坑） | — |
| `Copier` 服务端复制 | 做：批量任务服务端复制，同盘 | Phase 3 |
| `Versioner` 历史版本 | 不做：未发现版本接口（§1.3） | — |
| `Thumber` 缩略图 | 做：icon 四档 URL | Phase 2 |
| `ResumableUploader` 断点续传 | 做：`getUploadFileStatus` 查已传字节，SQLite 会话表 | Phase 4 |
| `QuotaSource` 容量 | 做：`getUserSizeInfo.action` | Phase 2 |
| `DirectURLer` 预览直链 | 做：每次预览现取，不缓存 | Phase 2 |
| `SessionExporter` 会话导出 | 做：Phase 1（存 accessToken + refreshToken；sessionKey/secret/DEVICEID 走 blob 字段，不走 `Extra`） | Phase 1 |
| `SupportsFileProvider` 挂载 | false：Finder 挂载仅 OneDrive/Google Drive/Dropbox 三家；进挂载名单是产品决定，v1 不做 | — |

#### §4.3 不要做的（逐项确认已遵守）

- 不给 `QuotaSource` / `DirectURLer` / `SessionExporter` 发明 Caps 键——§3.3 未发明。
- 不把客户端遍历标 `SupportsSearch=true`——189 v1 无搜索，`SupportsSearch=false`。
- 不把预览内部链接冒充 `Presigner`——`DirectURLer` 与 `Presigner` 分明（§3.2）。
- 不在 `Share` 里加过期/密码参数——v1 无 `Share`。
- 不同步引擎接 `DeltaSource`——Phase 7 增量项已写明由持续同步/Finder 挂载变更流消费。
- 不把 `hash` 字段当内容哈希——189 列表字段就叫 `md5`，是内容 MD5（G11 实测是否总有值）。

#### 表 F 未接入项（记录，不做）

- 官方链接 webUrl：列表不返回，未接入 Node。
- 拥有者/创建者：文件级无此字段，未接入。
- MIME：189 不返回，按扩展名推断或留空（§3.4）。
- Shared：列表无分享标记，留 false（“未知”，按 Node 注释）。

#### 对照后新增进范围的功能项（共 2 项）

1. **文件夹删除服务端递归性验证 → Phase 3**：删一个含文件的文件夹，
   确认服务端是否递归删除；若不递归，驱动内先 List 展开再逐项删
   （照能力矩阵 §5.1 的 S3 缺口修法，须补测试）。已写入 Phase 3 验收。
2. **Phase 5 文档同步明确化**：能力矩阵表 A–G 加 189 列（表 A 认证行、
   表 B 核心操作行、表 C 分享行记 v1 不做、表 D 版本/续传/搜索/容量/
   直链/缩略图行、表 E Ref/校验值行、表 F Node 字段列、表 G 上限行），
   验证矩阵同步加 189 列。已写入 Phase 5 文档节。

#### 明确记为 v1 不做的项及原因（汇总）

分享三件套（`Sharer`/`ShareRevoker`/`ShareLister`，两版 OpenList 驱动均无
分享接口，Phase 7 研究网页版）；服务端搜索（189pc 无，Phase 7）；
`DeltaSource`（Phase 7）；版本历史（未发现版本接口）；回收站列表/还原
（无列表接口，Phase 7）；家庭云（D2，Phase 7 第二 Mount）；
`Presigner`（直链走 `DirectURLer`，不冒充）；`SupportsFileProvider`（Finder 挂载
仅三家，产品决定）。

---

## 4. 凭证与 Token 模型

### 4.1 存储分层（照 MEGA 与 Drime 的既定模式）

| 内容 | 放哪 | 说明 |
|---|---|---|
| accessToken / refreshToken | secrets blob（AES-256-GCM 加密） | 长期凭证；refreshToken 会轮换，见 §4.2 |
| sessionKey / sessionSecret（个人云） | secrets blob（新增 `mountCredentials` 字段，见下） | API 请求签名用；随 accessToken 刷新而更新；**绝不能进 `nonSecretConfig`/mounts 表 `config_json`（明文）** |
| DEVICEID Cookie、user-finger | secrets blob（新增 `mountCredentials` 字段，见下） | DEVICEID 是防二次校验的关键；user-finger 每 Mount 生成一次；两者都按 Mount 隔离，不得跨 Mount 共用 |
| 用户名（仅密码登录时） | mounts 表非敏感配置 | 密码**永不落盘**（MEGA 同款规则：密码只在登录当时进内存）；用户名照 `mega_email` 模式存，供重授权对话框预填 |
| 扫码登录 | 不存任何账号密码 | 只存换得的 token |
| familySessionKey/secret、family_id | 家庭云 Mount 的 secrets/配置 | v1 不做，字段先预留 |

**字段链（G1，Phase 1 必须按此清单改，缺一处 Agent 侧就拿不到会话）**。
旧计划只写“另存 Extra 加密字段”，没点名要改的六处——`cfg.Extra` 是内存态
配置，`nonSecretConfig` 才是进 mounts 表的东西，两者不可混淆。
新增字段名（与 MEGA 的 `MegaSession`/`MegaMasterKey` 同一风格）：

| 字段（`mountCredentials`，`internal/app/accounts.go:86`） | 对应 `BundleCredentials`（`internal/agentapi/bundle.go:61`） | 注入 `cfg.Extra` 的键（仅内存，建驱动时） |
|---|---|---|
| `Cloud189AccessToken` / `Cloud189RefreshToken` | 已有 `AccessToken`/`RefreshToken`，复用 | `token` / `refresh_token`（照 OAuth 分支既有键） |
| `Cloud189SessionKey` / `Cloud189SessionSecret` | `Cloud189SessionKey` / `Cloud189SessionSecret` | `cloud189_session_key` / `cloud189_session_secret` |
| `Cloud189DeviceID` | `Cloud189DeviceID` | `cloud189_device_id` |
| `Cloud189UserFinger` | `Cloud189UserFinger` | `cloud189_user_finger` |
| `Cloud189LoginName`（用户名，非敏感，可放 `nonSecretConfig`） | —（经 `Config` 明文进包，照 `mega_email` 模式） | `cloud189_login_name` |

六处改动点（缺一不可）：① `mountCredentials` 加字段；
② `agentapi.BundleCredentials` 加同名字段；③ 两处包构建点逐字段复制
（`internal/app/bundle.go:115-125` 全量导出与 `:267-277` 单任务导出）；
④ `ImportBundlePlain` 的映射（`internal/app/bundle.go:445-446, 465` 附近，
照 `mega_session_id` 的写法把 blob 字段映射进 `cfg.Extra`，并回填
`mountCredentials`）；⑤ `loadPersistedMount` 的映射
（`internal/app/mountload.go:233-234` 附近，桌面与 Agent 启动都走这里）；
⑥ `exportCloud189Session`（照 `exportMegaSession`，`internal/app/accounts.go:408`）：
探通后把会话写进 blob，失败则不保存挂载。**不新增 DB 迁移**：mounts 表
存 provider 字符串 + `config_json`，新 kind 不需要改表结构；新字段只进
加密 blob（已有表）与内存态 `Extra`。

**DEVICEID 的发送方式**：Go 的 `http.Client` 默认无 Cookie jar，不会自动存取
Cookie；驱动须每个请求显式带 `Cookie: DEVICEID=<值>` 请求头（值来自
`cfg.Extra["cloud189_device_id"]`），不得用全局共享 jar——两个 189 账号
（两个 Mount）各有自己的 DEVICEID，共享 jar 会串号。登录成功下发新 DEVICEID
时立即写回 blob（与 token 写回同一回调，见 §4.2）。

**Extra 键登记（能力矩阵 §4.1 要求）**：上表六个 `cloud189_*` 键即 189 的
Extra 键登记；另有 `cloud189_login_name`（非敏感）。通用代码不许读这些键，
只有 189 驱动读。

`internal/app/accounts.go` 的 `mountConfig` 须加 `cloud189` 分支（照 MEGA 分支
的模式：内存态字段进 `cfg.Extra`，密码类字段只在登录当时进内存）：
扫码登录走 `cloud189LoginID` 交接 id（见 §5 Phase 5，不经账号密码字段）；
密码登录走 `cloud189Account` / `cloud189Password` / `cloud189SmsCode`
（照 `mega_password` 模式，探通后 `exportCloud189Session` 把会话写进 blob，
密码不进磁盘）；`nonSecretConfig` 加 `cloud189` 分支，只存
`cloud189_login_name`（用户名，供重授权预填）。

### 4.2 Token 刷新与写回（必须随本次修掉的已知缺口）

背景：`internal/storage/oauth/token.go` 的 `TokenSource` **没有 `OnRefreshed`
回调**，OneDrive/Box/Drime-OAuth 轮换 refresh token 后不写回，是已知缺口
（FP 文档 §7 Q9）。189 刷新会换 refreshToken，**若不写回，下次重启后旧
refreshToken 失效，挂载直接掉线**。因此本次必须二选一：

- **A（推荐）**：给 `TokenSource` 加通用 `OnRefreshed` 回调，189 驱动第一个用上；
  同时惠及 OneDrive/Box/Drime-OAuth（回归面：三家的刷新路径须补测）。
- **B（最小改动）**：189 驱动不用 `oauth.TokenSource`，自带刷新逻辑 + 显式写回
  回调（驱动持有 `onTokenRefreshed func(access, refresh string, expiry time.Time)`，
  由 `accounts.go` 在建驱动时注入，写回 secrets blob）。

补充一个已核实的存在点：`TokenSource` 已有 `Current()` 方法——“返回当前 token
而不刷新，供在别处刷新后持久化（如 Agent）”。也就是说读回当前 token 的口子
是现成的，缺的只是“刷新后有人把它写回磁盘”这一环；方案 A 的回调可以在
`Token()` 成功刷新后直接调，方案 B 的驱动内刷新同样可以在换 token 后调注入的
回调。两种方案都不需要改 `Token` 结构本身。

选 A 还是 B 由实施者定，但**不修写回就上线 189 是不接受的**——这是本次接入的
硬性条件。Agent 分包同样：分包里放长期有效的 refresh token，Agent 侧刷新后
同样需要写回（Agent 的 TokenSource 刷新后目前也不写回——与桌面同一缺口，
N2/N3 配对流程中须覆盖 189 的 Agent 刷新验证）。

**✅ 2026-12-02 决策：选方案 B（驱动内刷新 + 注入回调），已落地。** 理由：
① 189 的刷新是自定义 form POST + 自定义响应形态（不是标准 OAuth2 token
JSON），`oauth.TokenSource` / `FormRefresher` 解析不了，方案 A 须为 189 单独
写解析，收益只剩“通用回调”一名；② 轮换的状态超出 OAuth token 范围
（sessionKey/sessionSecret + DEVICEID 也要一起写回），方案 A 的
`OnRefreshed(access, refresh, expiry)` 签名装不下；③ 方案 A 要动 OneDrive /
Box / Drime-OAuth 的共享刷新路径，回归面大而 189 用不上。落地形态：
`storage.Config.OnSessionUpdated func(SessionUpdate)`（`SessionUpdate` 为
`map[string]string`，key 与驱动的 `cfg.Extra` 键一致，另加 `access_token`；
空值 = 清掉该存储值），回调由应用层在 `mountRuntime`（建驱动的唯一收口）
里安装——驱动轮换后调回调，应用层两条路写回：行已存在时直接重写加密 blob，
行不存在时（Add 探针期间）先记内存，Add / Update / installBundle 在落盘前
合并进 `creds`（覆盖探针期刷新的竞态）。`SessionExporter` 也同时实现
（返回 accessToken + refreshToken，供通用导出路径；应用层持久化走
`ExportCloud189Session` 拿全量会话）。

### 4.2a 桌面↔Agent 的 token 分叉（G2：刷新会换新 refreshToken，两份拷贝只能活一份）

刷新不是只换 accessToken：每次 `refreshToken.do` 成功都返回**新的 refreshToken
并保存**（快照 `utils.go:957-960`），失败时清空已存的 refreshToken
（快照 `utils.go:912-918, 935-940`）。服务端是否让旧 refreshToken 立即失效，
源码看不出来，但 OpenList 的行为（新值立即保存、失败即清空）是按“旧值作废”
来写的。ZyDrive 里桌面与 Agent 各持一份拷贝（包是一次性快照，**没有回写通道**：
Agent 刷新后桌面那份不会自动更新，反之亦然），所以：

- 桌面与 Agent **不得同时跑同一个 189 账号的定时任务**：谁先刷新，谁就让
  另一方的拷贝失效；失效方下次操作会报刷新失败、挂载掉线，只能重新扫码/登录。
  产品规则写死：一个 189 Mount 同一时间只在一个执行端上跑任务（桌面或某一个
  Agent），向导与任务编辑器在选执行端时若检测到冲突要提示（实现时在任务保存处
  校验，不在驱动里）。
- **刷新两次探针（Phase 1，mock 测不了，必须真账号）**：拿当前 refreshToken
  刷新一次得新 token B，再拿**旧 token A**刷新一次——若第二次失败，确认旧值
  单次有效，分叉模型按上条处理；若第二次也成功（旧值可复用），分叉风险解除，
  本节降级为“建议不同时跑”，不再强制。探针结果写进能力矩阵表 A 的
  “refresh token 轮换与否、轮换后写不写回”一行。
- 事后补救（分叉已发生时）：桌面端重推一次包（把桌面当前有效的 token 重新
  快照给 Agent）或桌面端重新扫码登录（把 Agent 当前有效的 token 反向同步
  回来没有通道，只能桌面重登）；两种都是手动操作，须在挂载掉线的报错文案里
  写清（“该账号在另一端刷新过，请重新扫码登录或重新推送任务包”，不得只写
  “授权已过期”）。

### 4.3 代理

驱动经 `Config.Proxy`（每 Mount 代理）发请求；189 的 API/上传/登录三类域名
都要走同一代理配置（登录域名 `open.e.189.cn` 不要漏配）。

### 4.4 驱动生命周期与保活（G3：Provider 没有 Close，定时器无处停）

OpenList 的保活是驱动内的 cron：`Init` 里 `cron.Do(keepAlive)` 每 5 分钟一次，
`Drop` 里 `cron.Stop()`（快照 `driver.go:109-110` 与 `Drop`）。ZyDrive 没有
等价物：`Provider` 接口没有 `Close`/`Drop`（`internal/storage/provider.go:79`），
`setHandle` 只换 map 条目、从不关闭被换掉的旧驱动（`internal/app/app.go:323-328`），
删盘与重授权也不会调驱动的任何清理方法。**因此 v1 不得在驱动 `New()` 里启动
保活定时器**——重授权或删盘后，旧驱动实例的定时器会泄漏，还会拿旧 token 副本
继续刷新（与 §4.2a 的分叉叠加，双份刷新抢 token）。

v1 定案：**按需刷新，不跑驱动内定时器**。会话失效的信号本来就有
（响应体含 `userSessionBO is null` / `InvalidSessionKey` 时 `request()` 层
自动刷新会话后重发一次，见 §2.3），桌面挂载闲置几小时后第一次操作多付一次
刷新即可，不需要每 5 分钟叫醒一次。代价是“闲置后首次操作慢一次”，可接受。
**闲置会话探针（Phase 6）**：挂载闲置 24 小时后直接 List——必须靠按需刷新
成功，不得弹重新登录；若连续两次探针都证明闲置会话连 accessToken 一起死了
（即按需刷新救不回来），再立项做应用层保活（新方案：应用层按 Mount 起 ticker，
挂载移除时停；须新增可选 `io.Closer` 接口 + `setHandle`/删盘路径调它——
这是跨驱动的通用改动，不在 v1 做）。

### 4.5 Agent 侧网络可达性（G4：美国服务器到 189 的路，Phase 0 必须先探）

Agent 跑在美国凤凰城服务器 161.153.90.122 上，189 的三个域名全在中国。
本计划之前默认“Agent 能直连 189”，没有任何依据。**Phase 0 必须先探路，
探不通不进 Phase 1**（探路命令须用户批准后在服务器上跑，本轮不代跑）。
在服务器上执行（每条记下耗时与结果）：

```bash
# 1. DNS 与连通性（三个域名都要）
for h in api.cloud.189.cn upload.cloud.189.cn open.e.189.cn; do
  echo "== $h"; getent hosts $h | head -2
  curl -sS -o /dev/null -w "HTTP %{http_code}  total %{time_total}s  connect %{time_connect}s\n" \
    --max-time 15 "https://$h/" || echo "CURL FAILED rc=$?"
done
# 2. API 延迟量级（未登录也应返回业务错误而非超时；只看通不通，不看业务结果）
curl -sS -o /dev/null -w "API %{http_code} total %{time_total}s\n" --max-time 15 \
  "https://api.cloud.189.cn/portal/getUserSizeInfo.action"
# 3. 上传域名延迟（只建连，不传文件）
curl -sS -o /dev/null -w "UPLOAD %{http_code} total %{time_total}s\n" --max-time 15 \
  -X POST "https://upload.cloud.189.cn/person/initMultiUpload"
```

判定门：① 任一域名 DNS 解析失败或 curl 超时/连接被拒 → **不通**；
② 三个域名都通但 `time_total` 持续 > 5 秒 → **通但太慢**（大文件同步会超时，
且每 5 分钟保活/每次列表都拖慢）；③ 三个域名都通且 < 2 秒 → **可用**。
退路（按顺序）：(a) 不通/太慢 → 189 任务默认仅桌面执行（`RunOn=local`），
Agent 侧 189 Mount 在向导与任务编辑器里标“该 Agent 连不上天翼云盘”，
不报错、不重试；(b) 用户有国内服务器 → 在国内机上另布一个 Agent 专跑 189
（Agent 是按任务分包的，189 任务指到国内 Agent 即可，桌面不用改）；
(c) per-mount 代理指到国内出口（§4.3 的代理配置，Agent 侧同样生效），
再探一次，通了就用代理跑。探路结果写进 §7.2 的 Agent 验证项与能力矩阵表 A。

**探路结果（2026-12-02 14:11，在 161.153.90.122 上实测，用户批准）**：结论 **可用**。三域名 DNS 均解析（IPv6），TCP 建连 0.19–0.44 秒；`api.cloud.189.cn` 根 HTTP 400（未登录的业务错误，1.03 秒，复测 1.77 秒）、`upload.cloud.189.cn` 根 HTTP 404（1.13 秒）、`open.e.189.cn` 根 HTTP 200（首次 2.16 秒，复测 0.77/0.97 秒，首次偏高为一次性冷启动）；业务端点 `getUserSizeInfo.action` HTTP 400、0.64 秒，`initMultiUpload` POST HTTP 403、0.54 秒——未登录返回业务错误即算通。全部耗时 < 2 秒（复测），远低于 5 秒“通但太慢”线。D10 结论：Agent 可直接跑 189 任务，无需退路；Phase 1 放行。

### 4.6 账号风险、披露与下线预案（G6：借用的 appId 是全员共用的单点）

`9317140619` 是官方 PC 客户端的 appId，不是 ZyDrive 自己的应用——全世界
所有 ZyDrive 用户共用这一个身份。风险分级：① 189 改登录参数（已有先例，
#3105）→ 登录失效，可修（常量级修复走快速发版，见 §8 R2）；② 189 识别并
封禁该 appId 的非官方调用 → **全员同时断线**，无替代 appId 可换（换 appId
等于换官方客户端身份，没有第二个）；③ 账号级风控（异地/频繁登录触发验证）→
单个账号掉线，可修（重扫码）。② 无法从技术上消除，只能做到：早发现
（Phase 7 登录健康监控：定期拨测 + 跟踪 OpenList 189pc 提交）、快修复
（常量级改动单独发版，不等常规版本）、先告知（见下）。

向导披露文案（Phase 5 落地，写进扫码页下方，不得藏进设置页深处）：
“天翼云盘暂无官方开放接口，ZyDrive 使用天翼云盘 PC 客户端的登录方式接入；
官方客户端更新可能导致登录暂时失效，届时会跟进修复。登录凭证只保存在本机。”
发版说明同样写一句（Phase 6 已有，见 §5 Phase 6）。

下线预案（三档，按严重程度升序）：① 常量级漂移 → 快速修复版（只改常量，
单独发版，如 v0.57.1）；② 登录大改、短期修不好 → **向导隐藏**：`PROVIDERS`
里 `cloud189` 的 `available` 置 false（向导不再出现新入口，一行改动），
存量挂载保留，操作时按会话过期走重登提示，不得静默失败；③ appId 被封、
长期无解 → 发版说明 + 应用内通知告知用户，存量挂载保持可见（`MountAuthExpired`
状态 + 重登入口），同步任务遇到它时在计划阶段即报“天翼云盘登录已失效，
请重新扫码或等待修复”，**不得让任务在执行中途才失败**，更不得因此误删
目标端文件（删除安全闸与计划校验仍在）。启动行为兜底：失效的 189 挂载在
启动加载时走正常失败路径（每盘 30 秒、总计 120 秒预算，见 §4.7），
状态记 `error`/`auth_expired`，永不拖垮启动。

### 4.7 启动行为（桌面与 Agent）

桌面：`LoadMountsAsync` 后台加载，窗口先开；每盘 30 秒、总计 120 秒预算
（`internal/app/mountload.go:37-38`）；189 挂载的启动构建 = 从 blob 恢复
会话 + `getUserInfo.action` 探活（§2.1 的登录状态探针），超时或失败时该盘
记 `error`/`auth_expired` 状态并留在侧栏（永不静默丢弃），用户从设置页
点“重试”或重新扫码。**189 登录在启动时不得做完整密码登录/扫码轮询**
（那是向导里的交互流程，启动加载里没有地方放二维码），只能探活 + 刷新；
刷新失败即记过期，等用户交互。Agent：`LoadMounts` 是同步的
（`cmd/agent/main.go`），同样受 30 秒/每盘与 120 秒/总量预算约束；
一个死掉的 189 会话最多占 30 秒，不得拖过总预算；Agent 无界面，
过期的 189 挂载意味着引用它的定时任务失败，直到用户重推新包
（见 §4.2a）。

---

## 5. 分阶段实施计划

> 每个阶段结束都是一个可验证、可合入的状态；版本号按“每次修改都换版本号”
> 的纪律走（前后端分开：`VERSION` / `internal/version/version.go` /
> `frontend/src/version.ts` / `frontend/package.json` / `package-lock.json` 仅第 3、9 行 /
> `mygo.json` 六处同步）。每阶段末尾跑 `make lint`（PATH 须同时含 `~/go/bin`
> 与 `~/tools/go/bin` 的 golangci-lint）+ 相关测试。
>
> **发版形态（D9）**：189 整个功能随 **v0.57.0** 一次发（当前基线 v0.56.0，
> 下一个版本号即 v0.57.0）；不拆 auth-only 预览版——向导 + 驱动是一个
> 用户可见功能，拆开发没有意义；若 Phase 6 延期，砍范围不砍版本号
> （可砍项见 §7.4）。

### Phase 0 — 准备（0.5 天）

目标：冻结参考基线，定决策，不写驱动代码。

- 记录 OpenList 189pc 当日 commit hash 与官方 PC 客户端最新版本号（appId、
  version、clientType 三值逐项核对，写入驱动文件头注释与本文档 §2.1）。
  本次修订的基线（已核实，2026-12-02 05:41 UTC 克隆）：main
  `ef02ff04f740cbf2811d25698e5442d9ddf8d105`；189pc 最近相关提交 `b8ab7609`
  （#3341，2026-11-06）；appId 变更提交 `4c39bbe9`（#3105，2026-10-03）。
  实施开始时只须确认这三点未变：① `APP_ID` 仍为 `9317140619`；
  ② `VERSION` 仍为 `7.2.4.0`；③ `drivers/189pc` 自 `b8ab7609` 之后无登录/
  上传相关提交。确认方式：`git ls-remote` 或 GitHub API 查最新提交，
  不必重新克隆整个仓库（sparse checkout `drivers/189pc` 即可）。
- 确认决策 D1–D4（§9），无结论不进 Phase 1；同时定 D9（发版形态）与 D10
  （Agent 连不上 189 时的退路，见 §4.5——D10 的结论取决于本阶段的探路结果，
  探路前可先定默认退路为“仅桌面执行”）。
- **Agent 可达性 spike（G4，须用户批准后在服务器上跑，不代跑）**：
  按 §4.5 的三条 curl 命令在 161.153.90.122 上实测三个域名，记下判定结果
  （可用 / 通但太慢 / 不通）与退路；结果写进本计划 §4.5 与能力矩阵表 A。
  探路不通不进 Phase 1——Agent 侧的 189 同步整条路都不成立，先定退路再开工。
- 向导披露文案定稿（§4.6 的两句话），写进 Phase 5 的扫码页与发版说明草稿。
- 建驱动骨架目录 `internal/storage/providers/cloud189/`（只放 `_template` 式空壳
  + `doc.go` 写明 AGPL 边界：行为参考 OpenList 189pc，代码全部手写）。
- 检查 `go.mod`：确认无 bencode/torrent 依赖。CAS 秒传本身不需要 bencode
  （`rapidUploadByCAS` 只用 MD5，不经过 torrent 容器）；只有将来要做
  “从 `.cas.torrent` 文件秒传”时才需要 bencode 编解码，届时**优先手写最小
  bencode（约 100 行，只覆盖本场景用到的 dict/list/string/int）**，不为这
  一个功能引入新依赖；如评估后认为手写风险高，改选 MIT/Apache 协议的
  bencode 库并记录。v1 不生成 `.cas.torrent` 伴生文件（见 §2.7），
  Phase 0 不必为此预留依赖。

验收：§2.1 常量表更新到实施当日值；D1–D4、D9 有结论，D10 有默认退路；
可达性 spike 有书面结果；本节的三点基线检查有书面记录。

### Phase 1 — 驱动骨架 + 认证（核心，最难）

新增文件：

| 文件 | 内容 |
|---|---|
| `internal/storage/providers/cloud189/cloud189.go` | `Provider` 结构、`New(cfg)`（从 `cfg.Token` + `Extra` 恢复会话）、`Caps()`（§3.3 的 v1 值）、`Config()`；**`idMap`（逻辑路径→189 id）+ `resolve()`（§3.0）放这里或单独的 `resolve.go`**；**无保活定时器**（§4.4：按需刷新，v1 不跑驱动内 timer——`Provider` 没有 `Close`，定时器无处停） |
| `internal/storage/providers/cloud189/auth.go` | 登录参数准备（`unifyLoginForPC.action` 取 `lt`/`reqId`、两种解析、`appConf.do` 取 paramId、加密配置取 RSA 公钥）、密码登录（§2.2.1 全表）、扫码登录（二维码生成 + 轮询状态机，§2.2.2 全表）、二次校验短信流程（-133）、`refreshToken.do` 刷新 + `refreshSession`（§2.3 全表）、会话换取（`AppSessionResp` → sessionKey/secret）、`DEVICEID`/`user-finger` 管理（DEVICEID 每请求显式带 `Cookie` 头，不得用共享 jar，见 §4.1） |
| `internal/storage/providers/cloud189/sign.go` | `EncryptParams`（AES-ECB + PKCS7，key 取 sessionSecret 前 16 字符）、`SignatureHeader`（HMAC-SHA1，消息拼接见 §2.4）、`RsaEncrypt`（用户名/密码/`epd`，`pre` 前缀）、`clientSuffix`（`TELEPC`/`7.2.4.0`/`web_cloud.189.cn`/`rand`） |
| `internal/storage/providers/cloud189/types.go` | 全部响应结构（`AppConfResp`、`EncryptConfResp`、`LoginResp`、`AppSessionResp`、`UserSessionResp`、`RefreshTokenResp`、`RespErr`、`CapacityResp`、`Cloud189File/Folder/FilesResp`、`BatchTask*`、`CreateUploadFileResp`、`InitMultiUploadResp`、`GetUploadFileStatusResp`、`UploadUrlsResp` 等） |
| `internal/storage/providers/cloud189/errors.go` | 四形态错误解析 → `ProviderError`；`ErrSessionExpired` / `ErrNotFound` 映射；`res_code` int/string 双形态兼容；时间 `Time` 类型多格式解析（§3.4 的三种格式 + U+202F/U+00A0 处理 + `+08` 默认时区）；每日流量错误（`UserDayFlowOverLimited` / `flow is out`）的专用映射；`FileAlreadyExists` 映射 |
| `internal/storage/providers/cloud189/http.go` | **两个客户端，分工写死**：① API 调用复用 `internal/storage/http` 的共享层（`DefaultPolicy`：网络错最多 3 次指数退避 500ms→30s；429 等 60 秒只重试 1 次，`internal/storage/http/client.go:60-70`——直接用默认值，不得另写数字；`OnAuthExpired` 钩子接 token 刷新），代理走 `Config.Proxy`；② **下载正文不用共享层**：共享层经 `netproxy.NewClientFor(proxy, 120)`，`http.Client.Timeout` 是 120 秒**总超时**，大文件下载会被掐断——照 Drime v0.46.0 的做法，`OpenRead` 的正文下载用无总超时客户端（只保留 ctx 取消）。另注意：189pc 参考实现本身没有任何 429 处理（快照 grep 无 429），限流阈值未知，默认即共享层默认值，不主动调高并发；`request()` 层的会话失效自动重试（体含 `userSessionBO is null` / `InvalidSessionKey` 时刷新后重发一次，见 §2.3） |

修改文件：

- `internal/domain/mount.go`：加 `ProviderCloud189 ProviderKind = "cloud189"` + `Label()`（返回“天翼云盘”）。
- `cmd/desktop/main.go:82-90`、`cmd/agent/main.go:131-139`：各加一行
  `registry.Register(domain.ProviderCloud189, cloud189.New)`（行号已核实：桌面端
  注册块在 82–90 行，Agent 端在 131–139 行；现有顺序是
  `s3/dropbox/drive/drime/onedrive/box/pcloud/mega/local`，新行插在
  `drive` 之后即可，保持块内顺序）。
- `internal/storage/oauth/token.go`（或驱动内自带刷新，见 §4.2）：落实写回回调。
- **凭证字段链（G1）**：`mountCredentials` 加 §4.1 的五个新字段；
  `agentapi.BundleCredentials` 加同名字段；两处包构建点逐字段复制
  （`internal/app/bundle.go:115-125, 267-277`）；`ImportBundlePlain` 映射
  （`bundle.go:445-446, 465` 附近）；`loadPersistedMount` 映射
  （`internal/app/mountload.go:233-234` 附近）；`exportCloud189Session`
  （照 `exportMegaSession`）。
- `internal/app/accounts.go`：`mountConfig` 加 `cloud189` 分支 +
  `exportCloud189Session`；`nonSecretConfig` 加 `cloud189` 分支
  （只存 `cloud189_login_name`）；`UpdateMountCredentials` 加 189 分支
  （重授权走同一套扫码/密码流程，探通后导出会话覆盖 blob）。
- 向导绑定（Phase 5 落地，Phase 1 先定接口形状，见 §5 Phase 5）：扫码登录需要
  3 个新绑定（按 `DesktopService` 既有模式，如 `TestMountConfig`/`BeginOAuth`）——
  请求二维码、轮询一轮（20 秒上限）、取消轮询；密码登录复用既有的
  `TestMountConfig` + `AddMountInput` 字段扩展（账号/密码/短信码，见 §5 Phase 5）。
  绑定落在 `internal/app/bind.go`（`DesktopService`，mygo.Bind 目标）+
  新文件 `internal/app/cloud189.go`（处理器逻辑，照 `oauth.go` 的分工）。

测试（mock 优先，`httptest` 挡掉真实 189 服务）：

- `auth_test.go`：扫码轮询状态机（未扫码/已扫码待确认/已确认/过期/取消五态）；
  密码登录参数加密向量（RSA 加密结果不可比固定值，改为“解密后还原”断言）；
  -133 二次校验分支；`refreshToken.do` 返回 HTTP 200 + `result != 0` 时必须
  判失败（回归 OpenList 的假成功教训）；`DEVICEID` 持久化与复用。
- `sign_test.go`：AES-ECB + PKCS7 已知向量；签名输入拼接的固定向量。
- `errors_test.go`：四形态错误各一例；`res_code` int 与 string 双形态；
  **人话错误断言（G7）**：额度耗尽、会话过期、扫码过期、-133 短信错四条
  必须是中文人话（断言错误文本含“今日上传额度已用完”“请重新扫码”
  等字样，不得是裸英文或裸错误码）——向导原样展示后端错误，驱动是
  翻译的第一责任人。
- **字段链 mock 验证（G1）**：blob→`cfg.Extra`→驱动恢复会话→包导出→
  包导入，全程六个字段不丢（`Cloud189SessionKey/Secret/DeviceID/UserFinger`
  + token 对）；包导入后驱动能用导入的会话探活（mock）。

验收：mock 下扫码/密码/刷新三路全通；`TestExitDirtyState` 之外的既有测试全绿；
驱动可注册、但 `List` 等方法仍返回 `ErrNotImplemented`（Phase 2 再填）；
字段链与人话错误断言全绿；§4.4 的“按需刷新、不跑定时器”已写入驱动头注释，
不留待以后再定的尾巴。

**✅ 完成记录（2026-12-02）：**

- **驱动**（`internal/storage/providers/cloud189/`，新建）：`cloud189.go`
  （`Provider`/`New`/`Caps`/`ExportCloud189Session`/`ExportSession` +
  `refreshOnce` 单飞 + `notifySessionUpdated`）、`auth.go`（`Session`、
  `LoginClient`、`QRLogin`/`PasswordLogin`、三路登录与刷新链）、`sign.go`
  （HMAC-SHA1、AES-ECB、`RsaEncrypt`、`clientSuffix`）、`types.go`、`errors.go`
  （四形态解析 + 中文人话 + 额度专用错）、`http.go`（每 attempt 重签名的
  `signingTransport` + `signedClient` + 无总超时下载客户端）。`List` 等核心
  方法仍返回 `ErrNotImplemented`。
- **应用层**（新建 `internal/app/cloud189.go`）：登录管理器（QR
  Begin/Poll/Cancel、密码 Begin/SubmitSMS、held 会话单次取用 10 分钟过期、
  scheme B 的 hook + stash + merge）；`accounts.go`（`mountConfig` 加 ctx
  参数与 189 分支、`mountCredentials` 加 4 字段、`nonSecretConfig` 只存
  `cloud189_login_name`、Add/Update 的导出 + 合并、`mountRuntime` 加 provider
  参数装 hook）、`bundle.go`（两处导出点 + `installBundle` 映射与合并）、
  `mountload.go`（加载映射）、`agentapi/bundle.go`（`BundleCredentials` 加
  4 字段）、`bind.go`（5 个 `DesktopService` 方法）+ `mygo generate` 已跑，
  `frontend/src/mygo.ts` 含新绑定与 `"cloud189"`。
- **测试**：驱动 29 个（签名/AES/RSA 已知向量、QR 五态、密码登录、-133 短信
  分支、刷新假成功回归、重试上限、会话恢复 + 探针、契约 `Caps` 断言）；
  应用层 6 个（G1 字段链全程、`mountConfig` 无登录报错、包往返、held
  会话单次取用与过期、merge 规则、stash 合并）。受影响包全量
  `go test ./internal/storage/... ./internal/agentapi/ ./internal/app/` 465
  个全绿；`make lint`（gofmt + vet + golangci-lint + 前端 `tsc -b`）0 issues；
  `go build ./...` 通过。版本未动（仍 0.56.0），未推送，未 SSH，未用真实
  账号登录。
- **偏差清单（计划原文与落地的出入，逐项记清）：**
  1. Token 写回选 **方案 B**（§4.2 已记决策与理由），不是推荐的方案 A。
  2. 扫码登录 Phase 1 **只返回 uuid，不出 PNG**：`go.mod` 与
     `frontend/package.json` 均无二维码库；`BeginCloud189QRCode` 返回
     `{loginID, uuid}`，前端在 Phase 5 画码。
  3. **密码登录不走 `AddMountInput` 字段**：G5 行原写
     “`cloud189Account/Password/SmsCode` 三字段进 `AddMountInput`”，落地改为
     专用调用 `BeginCloud189PasswordLogin` / `SubmitCloud189SMSCode`（-133
     待决登录以 `PasswordLogin` 对象留在内存里，同一套 lt/reqId/paramId/RSA
     key 复用，符合 §2.2.1“不得销毁重建”）；`AddMountInput` 只带
     `Cloud189LoginID`（取 held 会话）+ `Cloud189Account`（登录名预填）。
     密码从不进保存路径。§0.6 G5 行已同步更正。
  4. `Caps()` 的 `SupportsServerSideCopy` / `SupportsThumbnail` 在 Phase 1
     暂为 **false**（§3.3 的 v1 值是终态）：契约测试钉死 Caps 不得宣称未实现
     的可选接口；前者在 Phase 3（`Copier.Copy` 落地时）翻 true，后者在
     Phase 2（`Thumber.Thumbnail` 落地时）翻 true。其余按 §3.3。
  5. `idMap` + `resolve()` 与 `signedClient.post` **延后到 Phase 2**（随
     `List` 一起落地）：Phase 1 无读路径调用方，留空字段会被 lint
     `unused` 拦下，故先不建。
  6. **Add / TestMount / Update 的保存探针目前过不了 189**：`probeRoot` 调
     `List`，Phase 1 的 `List` 返回 `ErrNotImplemented`——这是 Phase 1 的
     已知边界，不是 bug；Phase 2 实现 `List` 后三条路自动打通。驱动自身的
     `New` 探针（`getUserInfo.action`）已通，包导入（`installBundle` 不调
     `probeRoot`）已通。
  7. **刷新语义核实**：`getSessionForPC.action` 只换 sessionKey/Secret，
     **不换 accessToken/refreshToken**（快照 `UserSessionResp` 本来就没有
     这两个字段，`accessToken` 只在登录响应 `AppSessionResp` 里）；token 对
     只在 `refreshToken.do` 路径轮换。驱动照此实现，应用层测试已按此断言
     （初版测试曾误断言 AT-2/RT-2，已更正）。
  8. `SessionUpdate` 的 access token 键定为 **`access_token`**（与凭证
     blob / bundle 的命名一致；初版驱动曾用 `token`，已统一）。
  9. `mountCredentials` 实际新增 **4 字段**
     （`Cloud189SessionKey/Secret/DeviceID/UserFinger`），accessToken /
     refreshToken 复用既有字段；G1 清单的“六个字段”指含 token 对的总数。

### Phase 2 — 读路径（浏览与下载可用）

新增/修改：`cloud189.go` 内实现 `List` / `Stat` / `OpenRead`；
`quota.go`（`QuotaSource`）；`thumb.go`（`Thumber`）；`link.go`（`DirectURLer`）。

- `List`：`ref` 为逻辑路径（§3.0），`resolve` 得文件夹 id，根 `""` → `-11`；
  合并 `fileList` + `folderList`；驱动内消费分页（`pageSize=1000`，见 §2.6）；
  排序默认 filename/asc；`idMap` 回填（子项逻辑路径 → id）；
  `domain.Node` 映射按 §3.4（含 `\'` → `'` 还原与时间多格式解析）。
- `Stat`：无单文件详情端点，`resolve(ref)` 得父目录 id + 文件名，父目录 `List`
  后按 id 匹配；**Phase 2 前 0.5 天做 spike**：验证旧版
  `getFileInfo.action?fileId=` 能否用 PC 会话调用（见 §2.6），能用则 `Stat`
  直调它（省一次列表往返），不能用就维持 List 匹配，不得为此拖 Phase 2。
- `OpenRead`：`Link` 取直链后 GET；处理 302（参考 Drime v0.45.0/v0.46.0：
  跳转后不带 Bearer、下载用无总超时客户端）；直链是否需要会话头实测后定。
  另：`MaxPathLen`/`IllegalChars` 在 Phase 2 用非法名与超长名实测后填
  （见 §3.3），不要凭猜测填。
- `QuotaSource.Quota`：`CapacityResp.cloudCapacityInfo`（used/total）。
- `Thumber.Thumbnail`：列表 `icon` 取档（列表已带 URL 时直接用，不另发请求）。
- `DirectURLer.DirectURL`：`Link` 直链（每次预览现取，不得缓存复用）。

测试：`contracttest.Run`（空列表、建/传/读/改名/删除往返、Caps 自洽）
先以 mock 跑通读路径部分；`cloud189_test.go`（mock 列表分页合并、双形态 id、
时间多格式、`ErrNotFound` 映射）。

验收：向导加挂载后能进根目录浏览、能下载小文件、容量数字与网页版一致；
**Phase 2 实测三项（G9/G11）有书面结果**：① 直链寿命量级（§2.6 的方法）；
② 列表 `md5` 为空的比例（§2.9）；③ `iconOption=5` 下四档缩略图哪些有值（§2.9）。
任一项结果与计划假设不符时，回填 §2.6/§2.9/§3.4，不得带着错误假设进 Phase 3。

**✅ 完成记录（2026-12-02）：**

- **驱动**（`internal/storage/providers/cloud189/`）：`cloud189.go`
  内实现 `List` / `Stat` / `OpenRead` + `idMap` / `resolve()` /
  `resolveNode()`（Drive 式逐级解析，根 `""` → `-11`；缓存命中直接返回，
  业务错误时失效重走一次——见偏差 4）+ `listFolder`（驱动内消费分页，
  `pageSize=1000`，`count==0` 或本页条数 `< pageSize` 任一即停，与快照
  `getFiles` 完全一致；文件夹在前、文件在后；子项逻辑路径 → id 回填
  `idMap`；文件 `parentId` 由驱动补填）+ `fileNode`/`folderNode`（§3.4
  映射：`\'` → `'` 还原、三格式时间解析、目录 Size -1、空 md5 时 Hash 留空、
  列表档 `smallUrl` 进 `ThumbURL`、预览档 `largeUrl`/`max600` 进
  `Node.Extra`）；`quota.go`（`QuotaSource`，`cloudCapacityInfo`
  used/total）；`thumb.go`（`Thumber`，无额外请求，`max600` →
  `largeUrl` → `smallUrl` 逐档降级）；`link.go`（`DirectURLer` +
  `getDownloadURL`：`dt=3`/`flag=1`、`&amp;` 还原、`http://` → `https://`、
  不跟随跳转客户端探一次 302 取 `Location`）；`http.go`（`downloadClient`
  加 `probe` 客户端：不跟随跳转、30 秒超时；正文下载仍走无总超时客户端）。
  `Caps.SupportsThumbnail` 已翻 true；`Upload`/`Mkdir`/`Rename`/`Delete`
  仍返回 `ErrNotImplemented`（Phase 3）。
- **应用层**：`internal/app/accounts.go`（`mountConfig` 的 189 分支接受
  `in.APIBase` 作四域名覆盖——见偏差 7；`AddMountInput.APIBase` 注释已同步）。
- **测试**：驱动 42 个（Phase 1 的 29 个 + 新增 13 个读路径测试，见
  `read_test.go`：mock 内存文件系统——根列表合并与排序、双形态 id、
  `\'` 还原、三格式时间（含 U+202F 窄空格）、空 md5、1005 文件两页分页、
  空文件夹、Stat 走查与缓存命中按 id 校验、OpenRead 内容往返与 302 直链、
  DirectURL 的 `&amp;` 还原、Quota、Thumbnail 三档降级、会话失效刷新重放、
  缓存过期失效重走、读路径契约半份）；应用层 7 个（Phase 1 的 6 个 +
  新增 `TestCloud189TestMountConfigProbesList`：保存探针走通 + 列表失败时
  探针报错）。受影响包全量 `go test ./internal/storage/... ./internal/agentapi/ ./internal/app/` 480 个全绿；`go test ./internal/...` 全绿；
  `make lint`（gofmt + vet + golangci-lint + 前端 `tsc -b`）0 issues；
  `go build ./...` 通过。版本未动（仍 0.56.0），未推送，未 SSH，未用真实
  账号登录。
- **偏差清单（计划原文与落地的出入，逐项记清）：**
  1. **`getFileInfo.action` spike 未做**：须真账号（D6 待定），Phase 2 无
     账号可用；`Stat` 维持父目录 List + 按 id 匹配（§3.1 的主方案）；
     spike 移入 Phase 6（§7.2 新增探针），不阻塞 Phase 3。
  2. **G9/G11 三项实测未出结果**：直链寿命、列表 md5 为空比例、
     `iconOption=5` 下四档哪些有值——全部须真账号，mock 给不出；驱动侧已
     按最保守假设实现并测通（直链每次现取不缓存；md5 为空时 Hash 留空、引擎
     回落大小+时间；Thumbnail 按 `max600` → `largeUrl` → `smallUrl` 逐档
     降级，全空才报错）；三项转为 Phase 6 书面探针（§7.2 新增），不阻塞
     Phase 3；若实测与假设不符，回填 §2.6/§2.9/§3.4。
  3. **`MaxPathLen`/`IllegalChars` 仍为 0/空**：同上，须真账号用非法名与
     超长名实测；探针进 §7.2。
  4. **失效重走的落地点**：计划 §3.0 写“`resolve` 失败后逐级重解析一次再
     报错”——落地为两层：`resolveNode` 内某级列表在缓存父 id 上失败时，
     丢该父级重解一次再列；`List`/`Stat`/`OpenRead`/`DirectURL` 在缓存 id
     上拿到业务错误时，丢本级重走一次再报。重试只针对业务错误
     （`*storage.ProviderError`）：会话过期与传输失败不重走（前者已由签
     名层刷新重放一次，后者共享客户端已重试）。
  5. **直链 `http://` → `https://` 升级加回环豁免**：快照照搬是无条件升级；
     落地时回环地址（`127.0.0.1`/`::1`/`localhost`）不升级——本地测试夹具
     无 TLS，真实 189 CDN 直链永不是回环；`normalizeDownloadURL` 有单测
     覆盖（CDN 升级、回环不变、`&amp;` 还原、空串）。
  6. **时间解析保持严格**：`Time.UnmarshalJSON` 仍在坏时间串上报错
     （Phase 1 测试钉死“garbage must fail to parse”）；单个坏时间戳会使
     整页 List 失败并报“响应解析失败”，而不是静默落零时间——与快照行为一
     致，同步引擎宁可明错也不静默错数据。
  7. **`mountConfig` 接受 `APIBase` 作 189 四域名覆盖**：`AddMountInput.APIBase`
     原注“Dropbox/Drive（测试/代理部署）”，现扩展到 cloud189——
     `TestMountConfig` 的探针测试须把驱动指到 mock；生产向导不填此字段，
     行为无变化。
  8. **`Stat` 的实现细节**：计划写“`resolve` 得父目录 id + 文件名，父目录
     `List` 后按 id 匹配”——落地为 `resolveNode`：walk 末级直接返回节点
     （省一次往返）；仅当 id 来自缓存时才另列父目录按 id 校验，失配则失效
     重走一次。行为与计划一致，往返更少。
  9. **`contracttest.Run` 全量未跑**：须 `Mkdir`/`Upload`/`Rename`/`Delete`
     （Phase 3）；Phase 2 跑了读路径半份（`TestCloud189ContractReadPath`：
     空根、列表、`Stat`/`OpenRead` 往返、Caps 自洽）+
     `AssertCapsMatchInterfaces`；全量 `Run` 是 Phase 3 的门。
  10. **直链是否需要会话头**：已定——不需要。直链本身带签名，正文 GET 只
      配一个 `User-Agent` 头（快照 `Link` 的做法）；`downloadClient` 不经过
      `signingTransport`，302 后不带任何 189 头。待 Phase 6 真账号下载验证。

### Phase 3 — 写路径（建/改/删/传）

新增/修改：`cloud189.go` 内实现 `Mkdir` / `Rename` / `Delete`；
`upload.go`（StreamUpload：`initMultiUpload` → 分批取分片 URL → 分片 PUT →
`commitMultiUploadFile`；`fileDataExists==1` 提前返回秒传命中）；
`batch.go`（`CreateBatchTask` / `CheckBatchTask` / `ManageBatchTask` /
`WaitBatchTask` / 冲突 `dealWay` 映射）；`copy.go`（`Copier.Copy`，
批量任务服务端复制）。

- `Mkdir` / 单文件重命名：单接口直调。
- `Rename` 跨目录、`Copy`：批量任务 + `WaitBatchTask` 阻塞到完成（**须加超时，
  不得照搬 OpenList 的无限循环**，见 §2.8）；
  冲突默认不覆盖、报错回上层（§2.8）。
- `Delete`：批量任务 `DELETE`（移入回收站），`Caps.DeleteToTrash=true`。
- `Upload`：分片大小按 §2.7 的规则（10/20/50+ MiB，由文件大小决定，
  不是固定 10 MB）；分片 URL 每分片单独取（§2.7 的 body 大小限制）；
  并发默认 3，重试 3 次、间隔 1 秒退避；`size==-1` 走流式（不秒传、不预分片）；
  **0 字节文件**：`Put` 遇 `size==0` 改走 FastUpload（OpenList 的路由），
  Phase 3 用 0 字节文件做探针，记录服务端返回值——接受则行为定为“成功”，
  拒绝则驱动返回友好报错“天翼云盘不支持上传空文件”（二选一，不得静默丢文件；
  探针结果写进 §2.7 与验证矩阵备注）。

测试：mock 下批量任务全状态机（初始化→执行中→冲突→处理→完成；失败分支；
`WaitBatchTask` 超时分支）；上传分片 URL 分批逻辑；`contracttest.Run` 全量通过。

验收：mock 全通；真账号小规模验证（§7 清单前半部分）；
**id 稳定性验证（G10）有书面结果**：改名/移动前后各比对一次 id，
结论（稳定/会变）回填 §2.6/§2.8 与能力矩阵表 E；
**文件夹删除递归性验证（§3.6 新增）**：删一个含文件的文件夹，确认服务端
是否递归删除；若不递归，驱动内先 List 展开再逐项删（照能力矩阵 §5.1 的
S3 缺口修法，须补测试），结论回填 §2.6 与能力矩阵表 B/G；
**额度重试方案已定（G12）**：不可重试标记 (a) 或接受空重试 (b) 二选一，
写进 §3.5，不得留到 Phase 6 再定。

**✅ 完成记录（2026-12-02）：**
- **驱动**（`internal/storage/providers/cloud189/`）：`cloud189.go` 内实现
  `Mkdir`（`POST /createFolder.action`，query 参数、无 body；失败时重查，
  文件夹已存在则幂等返回 nil，照 Drime 模式）/ `Rename`（同目录单接口
  `renameFile`/`renameFolder`，跨目录 MOVE 批量任务 + 改名；响应 id 进
  `idMap`，空响应 id 时重列目标父目录）/ `Delete`（单 `DELETE` 批量任务，
  进回收站）+ `renameByID`/`renameSameDir`/`findChildID` 共享 helper；
  `batch.go`（新建：`createBatchTask` / `checkBatchTask` /
  `waitBatchTask`——轮询间隔 MOVE 400ms / COPY 1s / DELETE 200ms，超时 5
  分钟，状态 2 冲突报错不自动处理，完成态 `failedCount > 0` 视为失败，
  返回终态供 `Copy` 取新 id）；`upload.go`（新建：`Upload` +
  `streamUpload` + `uploadEmpty` + `spoolForUpload` + `hashParts` +
  `initMultiUpload` / `getPartUploadURL` / `putPart` / `commitMultiUpload`——
  分片按 `casSliceSize`（10/20/50+ MiB），一遍哈希算整文件 MD5 + 逐片 MD5，
  并发 3、每分片重试 3 次间隔 1 秒、分片 URL 每尝试现取；`size==-1` 先落盘
  再传；`size==0` 走 FastUpload 路由，init 带空文件 MD5、commit 无 md5、
  无分片）；`copy.go`（新建：`Copier.Copy`——COPY 批量任务 + 目标名不同时
  再改名；新 id 取自终态 `successedFileIdList[0]`，取不到时回落“同名且非源
  id 的子项”）；`http.go`（`postForm` 表单 POST、`postQuery` 空 body 的
  POST、`uploadDo` 走 uploadBase、`newPutClient` 无签名无总超时的分片 PUT
  客户端；`do()` 的 POST replay 缺陷已修：请求体只读一次，两次尝试共用
  同一份字节）；`errors.go`（`errDailyQuota` 挂 `storage.ErrNonRetryable`
  标记，新增 `errEmptyFileUnsupported` 与 `errBatchConflict`）。
  `Caps.SupportsServerSideCopy` 已翻 true。
- **G12 落地**：`internal/storage/provider.go` 新增 `ErrNonRetryable` +
  `IsNonRetryable`；`internal/agentrun/runner.go` 的 `fail()` 装重试前经
  `shouldRetry` 检查（方案 (a)，见 §3.5 决策记录）。
- **测试**：驱动新增 27 个（`write_test.go`：Mkdir/改名同目录/改名冲突/
  G10 分裂 id/跨目录移动/移动+改名/删文件/删文件夹递归/复制同名/复制改名/
  复制文件夹/上传小文件/多分片/未知大小/0 字节接受/0 字节拒绝/秒传命中/
  额度不可重试/批量冲突/批量超时/分片规则三组单元测试 + `contracttest.Run`
  全量）；Phase 1 的 Caps 钉死测试与 `TestNewSessionRestoreAndProbe` 的写路径
  断言已同步翻为 Phase 3（Caps 须 claim 复制、写路径须可用）；`internal/agentrun`
  新增 `TestRunnerNonRetryableSkipsRetry`。驱动 69 个全绿；受影响包
  `go test ./internal/storage/... ./internal/agentapi/ ./internal/app/
  ./internal/agentrun/` 全绿；`go test ./internal/...` 全绿；
  `make lint`（gofmt + vet + golangci-lint + 前端 `tsc -b`）0 issues；
  `go build ./...` 通过。版本未动（仍 0.56.0），未推送，未 SSH，未用真实
  账号登录。
- **偏差清单（计划原文与落地的出入，逐项记清）：**
  1. **`StreamUpload` 的 `fileDataExists` 检查**：计划 §2.7 写
     StreamUpload“`fileDataExists==1` 提前返回秒传命中”——快照的
     StreamUpload 实际**忽略**该标志（总上传全部分片，只有 FastUpload
     检查）。ZyDrive 仍检查：为 1 时跳过分片、按 FastUpload 的无 md5 形式
     直接 commit（已在云端的文件不再烧 2 GB/天额度）。回填 §2.8。
  2. **`ManageBatchTask` / `getConflictTaskInfo` 未落地**：v1 冲突一律报错
     回上层，没有调用方（家庭云转存的冲突处理是 Phase 7）；留待冲突解决
     UI 需要时再加，端点形状已在 §2.8 记清。
  3. **`Copy` 的新 id 来源**：计划未写复制件 id 怎么取——落地为终态
     `successedFileIdList[0]`，取不到时回落“同名且非源 id 的子项”。此
     处的同名同目录歧义是实现中发现的真问题（复制 `/photos` →
     `/photos-copy` 时，按名查找会误中源文件夹并把它改名）；真账号上
     `successedFileIdList` 是否填复制件 id 须 Phase 6 探针（§7.2 新增），
     若为空则回落分支兜底。
  4. **POST replay 缺陷**：`do()` 原先两次尝试各读一次请求体——第二次读
     到的是已耗尽的流。已修为只读一次、两次尝试共用同一份字节（Phase 1/2
     无 POST 业务调用，此缺陷此前未暴露）。
  5. **0 字节 commit 形式**：FastUpload 的 commit 不带 md5；0 字节路由的
     init 带空文件 MD5、commit 不带（与快照一致）。mock 两路探针全通；
     真账号接受/拒绝仍待 Phase 6（§7.2 Day 2）。
  6. **文件夹删除递归性（§3.6 新增验证）**：mock 按快照建模为服务端递归
     （单 `DELETE` 删整棵子树），测试断言子项全灭且只建了一个批量任务；
     真账号是否递归仍待 Phase 6 探针（§7.2 新增），若不递归驱动须先 List
     展开再逐项删。
  7. **G12 端到端未补**：`shouldRetry` 的单元测试 + 驱动级标记测试已覆盖
     机制；真挂载 → 预览失败 → 无重试的端到端须 app 层测试搭 runner，
     跨包取不到未导出成员，留到 Phase 6 前补（§7.2 新增）。
  8. **`casSliceSize` 边界**：`1999×10MiB` 已越过 `2×999×10MiB` 的大档
     线，取 50 MiB（档位下限）而非 20 MiB——测试用例初版期望写错已更正，
     驱动实现与快照 `CASSliceSize` 一致。

### Phase 4 — 秒传 + 断点续传

新增/修改：`rapid.go`（CAS 秒传：整文件 MD5 + 10 MB 分片 MD5 + piece SHA-1 →
`GenerateTorrent`（手写最小 bencode）→ `initMultiUpload` →
`checkTransSecond` → `commitMultiUploadFile`；`RapidUploadByHashes` 形态）；
`resume.go`（`ResumableUploader`：`ResumeState` 查 `GetUploadFileStatus.dataSize`，
`UploadResumable` 只补缺片；会话存 `Config.ResumeStore` SQLite，照 Drime
`resume.go` 模式，key 含 MountID）。

- 秒传触发条件：源可完整读出（能算 MD5；`size==-1` 的流式源不触发）；
  秒传未命中 → 自动落回普通分片上传（同一 `uploadFileId` 续传，不重建会话）。
- `Upload` 内部分流：小文件直传 / 大文件分片 / 可算哈希时先试秒传；
  `UploadResumable` 仅在 seekable 源时由同步引擎调用。
- `Caps.SupportsResumableUpload` 改为 true，同时 `Caps.MinPartSize` 设为
  `10 << 20`（contracttest 要求声明可续传则 `MinPartSize > 0`；189 分片最小档
  就是 10 MiB），`AssertCapsMatchInterfaces` 同步更新。
- 断点续传的会话 key：按 `ref + size + 源 mtime`（照 Drime `resume.go` 的模式，
  key 含 MountID）存 `uploadFileId` + 已完成分片号；`ResumeState` 按 key 查会话
  表得 `uploadFileId` 后调 `getUploadFileStatus.action` 取服务端已传字节
  （以服务端为准，不只信本地表）。

测试：mock 下秒传命中/未命中/回落三路；断点续传“中途杀掉→恢复只补缺片”
（mock 服务端记录已收分片）；`resume_test.go`（新增：`ResumeState` 查服务端
已传字节、`UploadResumable` 只补缺片、会话过期重建、改过内容 MD5 发现——
`contracttest.Run` 只断言 Caps 与 `ResumableUploader` 的对应关系，不跑续传
流程，续传行为须由本文件覆盖）；torrent 生成/解析往返（`GenerateTorrent` ↔
`ExtractCASFromTorrent` 字段一致）。

验收：已在云端存在的文件秒传 0 字节上传完成；中断续传不从头来。

**✅ 完成记录（2026-12-02）：**
- **驱动**（`internal/storage/providers/cloud189/`）：`rapid.go`（新建：CAS 秒传
  `checkTransSecond`（`fileMd5` 大写 + `sliceMd5` + `uploadFileId`）→ 命中直接
  `commitMultiUploadFile`，未命中同一 `uploadFileId` 续传分片（不重建会话）；
  额度错误直接报、不回落（G12），会话过期直接报，其余检查失败当未命中回落
  （检查只是优化，不得让一次瞬时失败葬送本可完成的分片上传）；
  `GenerateTorrent` / `ExtractCASFromTorrent`（手写最小 bencode：`x-cas` 字典
  在 `info` 外，`cloud/file_md5/slice_md5/slice_md5s/slice_size` 五键；
  解码有 4 MiB 输入上限与 32 层嵌套上限））；
  `resume.go`（新建：`ResumableUploader`——`ResumeState` 按 key 查会话表得
  `uploadFileId` 后调 `getUploadFileStatus.action` 取服务端已传字节（整分片
  才算数）；`UploadResumable` 只补缺片（逐个分片顺序传，分片 MD5 先记后传、
  每成功一片存一次会话；会话过期重建、改过内容指纹不符丢弃重建、逐片 MD5
  校验；成功删会话行，失败留行续传）；会话存 `Config.ResumeStore` SQLite，
  key 为 `ref + size + 源 mtime` 指纹（`upload.ComputeFingerprint`，Drive
  模式：Stat 取 mtime，取不到退化为大小 + 首 1 MiB 哈希）+ `uploadFileId` +
  已完成分片号 + commit 用 MD5（Meta）；`MinPartSize` 以下（单分片）与无
  store/无 MountID 时回落普通 `Upload`）；`upload.go`（`streamUpload` 重构
  为 `uploadWithRapid` + `uploadParts`：init → init 的 `fileDataExists` 命中
  commit → CAS 检查 → 未命中分片池上传 → commit）；`cloud189.go`（Provider
  加 `mountID` / `store` / `resumeLocks`，`New` 从 `cfg` 接线；
  `Caps.SupportsResumableUpload` 翻 true、`MinPartSize` 设 `10 << 20`）。
- **测试**：驱动新增 15 个（`rapid_test.go` 5 个：torrent 生成/解析往返
  （含单分片、无 `x-cas`、坏输入、超长输入四档错误）/ 秒传命中 0 分片 /
  秒传未命中回落（1 分片 + 内容往返）/ 额度检查不回落（0 分片）；
  `resume_test.go` 10 个：`ResumeState` 无会话 / 中断后续传只补缺片
  （25 MiB 文件 3 分片：第一次 part 2 失败——1 次 + 3 次重试共 4 次 PUT，
  `ResumeState` 10 MiB；第二次只传 part 2、3 共 2 次 PUT，内容完整，成功后
  会话行删除）/ 会话跨重启存活（关库重开同一 SQLite 文件，`ResumeState`
  仍为 10 MiB，续传只补 2 片）/ 会话过期重建（假 `uploadFileId` → 业务错
  误判会话已死，删行重建，3 片全传）/ 改过内容：尾部改（指纹不变，逐片
  MD5 发现，提交前重算整文件 MD5，内容为新字节）与头部改（指纹不符，整
  个会话丢弃重建，3 片全传）/ 无 store 回落普通上传 / 小文件回落 /
  状态查询瞬时故障（截断 JSON：`ResumeState` 回落本地记录不报错，
  `UploadResumable` 失败但留行，重试成功）/ Caps 断言）。驱动 84 个全绿
  （69 + 15）；受影响包 `go test ./internal/storage/... ./internal/agentapi/
  ./internal/app/ ./internal/agentrun/` 全绿；`go test ./internal/...`
  26 个包 ok、0 FAIL；`make lint`（gofmt + vet + golangci-lint + 前端
  `tsc -b`）0 issues；`go build ./...` 通过。版本未动（仍 0.56.0），未推送，
  未 SSH，未用真实账号登录。
- **mock 抓到的一个真问题**：`GetUploadFileStatusResp` 原先内嵌
  `CreateUploadFileResp`，其 `UploadFileID` 是 int64（旧版
  `createUploadFile` 的数字 id），但 multipart 的 `uploadFileId` 是字符串
  ——解码时报 `cannot unmarshal string ... of type int64`。已改：状态响
  应不再内嵌旧版结构，`uploadFileId` 用 `Str`（字符串/数字双形态），驱动
  只读 `dataSize + size`。真账号上该端点对 multipart 会话到底返回什么，
  仍待 Phase 6 探针（§7.2 新增）。
- **偏差清单（计划原文与落地的出入，逐项记清）：**
  1. **秒传不经过 torrent 编解码往返**：计划 Phase 4 的链条写
     “哈希 → `GenerateTorrent` → `initMultiUpload` → `checkTransSecond`
     → commit”。落地：`GenerateTorrent` / `ExtractCASFromTorrent` 已实
     现并通过往返测试，作为 CAS 便携载体（为将来“从 `.cas.torrent` 秒传”
     入口准备）；本次 `Upload` / `UploadResumable` 的秒传直接用内存中的
     哈希调 `checkTransSecond`，不经过 bencode 编解码往返（无意义的开销）。
     v1 不上传 `.cas.torrent` 伴生文件（§2.7 不变）。
  2. **`size==-1` 的流式源仍可秒传**：计划写“`size==-1` 的流式源不触发”——
     Phase 3 的 `Upload` 已先把未知大小的流落盘（spool）再算哈希，到哈希
     时大小已知、MD5 可算，秒传照常触发；“不触发”只适用于无法物化的源，
     本驱动不存在这种源。
  3. **检查失败的回落规则**：计划 §2.7 写 CAS 失败“其他失败回落到旧版秒
     传”——落地为：额度错误与会话过期直接返回，其余检查失败（传输失败、
     业务错误、500 空体）当未命中回落分片上传。旧版秒传（`OldUpload`）
     未引入：分片上传本身就是回落，分片提交仍带同样的 MD5，失败会在提
     交处如实报错。
  4. **指纹的 mtime 来源**：计划写会话 key 是“`ref + size + 源 mtime`”——
     落地照 Drive 模式：`UploadResumable` 内经 `Stat` 取源 mtime（同步引
     擎的 counting source 会转发 spool 的源 mtime；取不到时退化为大小 +
     首 1 MiB 哈希）；`ResumeState` 没有源文件可读，跳过指纹比对，改过内
     容的发现由 `UploadResumable` 的指纹 + 逐片 MD5 双重兜底。
  5. **`getUploadFileStatus` 的 mock 语义**：快照里该端点属于旧版上传流，
     multipart 会话是否认它、以及 `dataSize`/`size` 各自的含义，均无真账
     号实测。mock 按快照的 `GetSize() = dataSize + size` 建模：`dataSize`
     为已收分片的连续前缀字节数，`size` 为 0；未知 `uploadFileId` 答业务
     错误（驱动判会话已死）。真账号语义待 Phase 6 探针（§7.2 新增），若
     该端点不认 multipart 会话，`ResumeState` / `UploadResumable` 须改
     为只信本地分片记录。
  6. **续传提交前重算哈希**：计划未写——落地：已续传的会话在提交前重算
     整文件 MD5 + `sliceMd5`（一次整读）：逐片 MD5 校验只能看到服务端已
     确认的分片，未确认分片若在两次尝试之间被改过，Meta 里存的旧 MD5 会
     让提交校验失败；重算后提交总与当前字节一致。新会话沿用尝试开始时
     的哈希（中途改文件会在提交处以 MD5 不符安全失败，不会静默损坏）。
  7. **`ResumeState` 不做逐片 MD5 校验**：只做服务端字节数 → 整分片数
     的换算（最佳努力的进度种子）；校验属于 `UploadResumable` 的和解步
     骤。瞬时查询失败时返回本地已确认字节数，不报错。
  8. **G11/G13 无变动**：G11（列表 md5/缩略图档位）是 Phase 2 已结案项
     （须真账号，探针在 §7.2），秒传用的是现算的 MD5，不依赖列表 md5；
     G13（DoD）是 Phase 6 的事，Phase 4 只贡献验收项“秒传 0 字节完成 /
     中断续传不从头来”，已在 §7.2 写清单里逐项打勾。

### Phase 5 — 向导 UI（扫码 + 文档同步）

前端（`frontend/src/components/AddMountDialog.tsx`，已核实结构：
`PROVIDERS` 在约第 85 行、`local` 在第 89 行；`isOAuthProvider` 在第 97 行，
覆盖 `dropbox|drive|onedrive|box|pcloud`；`isKeyProvider` 在第 100 行，
覆盖 `s3|drime|local|mega`；`totalSteps` 为 key 类 2 步、OAuth 类 3 步；
第 2 步表单分 key（约 1648 行）与 OAuth（约 1900 行）两个分支；
重授权标题在约 1590 行，按 `isOAuthProvider` 取“重新授权”或“重新填写凭证”）：

- `PROVIDERS`（约第 85 行）加 `cloud189`（“天翼云盘”）。
- 新增登录形态：既非 `isOAuthProvider` 也非 `isKeyProvider`——**扫码登录是第三种
  向导流**：步骤为“选厂商 → 扫码（二维码 + 轮询 + 过期重取 + 取消）→ 测试并保存”。
  须新增 `isQRProvider` 分支，不得把扫码硬塞进现有两类分支。
  `totalSteps` 对扫码类取 3 步（选厂商 / 扫码 / 测试并保存），与 OAuth 类同为 3 步
  但第 2 步内容完全不同；重授权标题须加第三种文案“重新扫码”（约 1590 行的三元
  判断要改成三分支）。
- 扫码绑定的接口形状（后端 `DesktopService` 新增，Phase 1 定形状、Phase 5 落地）：
  `BeginCloud189QRCode`（返回二维码图片 base64 + `loginID`，不含敏感字段）→
  `PollCloud189QRCode(loginID)`（一轮 20 秒上限，返回状态：待扫码/已扫码待确认/
  已确认/过期/错误；已确认时**只返回状态**，不返 token——token 不出后端）→
  `CancelCloud189QRCode(loginID)`（取消轮询，清后台 goroutine）。
  **会话交接（G5）**：后端在内存里持有已确认的会话（`cloud189LoginID` →
  导出会话，单次有效、10 分钟过期、超时或取用后删除）；向导第 3 步
  `TestMountConfig`/`AddMountWithCredentials` 传 `cloud189LoginID`，
  后端凭 id 取会话、探活（`getUserInfo.action`）后 `exportCloud189Session`
  写 blob；id 不存在/已过期时报“扫码会话已过期，请重新扫码”，不得让前端
  传 token 明文。前端按状态循环调下一轮，直到成功或用户取消。
  **不要照搬 OpenList 把二维码包进错误字符串的做法**。
- 图标（G8）：`frontend/src/components/icons.tsx` 的 `BRAND` 表加 `cloud189`
  条目（颜色 + SVG 路径 + label“天翼云盘”，或走 `drime` 式专属分支）——
  选厂商卡片（`AddMountDialog.tsx:1621` 的 `<BrandLogo size={32} />`）与
  侧栏挂载行都走 `BrandLogo`，无条目时 fallback 是通用文件夹图标；
  验收须肉眼确认两处都不是文件夹图标。
- 密码登录为备用页签：账号 + 密码 +（-133 时的）短信验证码输入框；
  图形验证码不做输入界面，遇验证码时提示“请改用扫码登录”。
- 家庭云不在 v1 向导出现（D2 定为第二 Mount 后，Phase 7 再加“添加家庭云”入口）。
- 免费额度文案：向导页与挂载成功页写明“免费账号每天上传上限 2 GB、单文件上限 2 GB
  （以天翼云盘官方说明为准）”；同步失败遇额度耗尽时用人话报错（不得贴裸错误码）。

后端/绑定：

- `frontend/src/mygo.ts`：`ProviderKind` 联合类型加 `"cloud189"`（`mygo.json`
  生成，改后跑 `mygo generate`；已核实 `ProviderKind` 在 `mygo.ts` 约第 944 行，
  现有值为 `s3|dropbox|drive|onedrive|drime|box|pcloud|mega|local|facebook|instagram`）；
  `AddMountInput`（约第 14 行）加四个字段：`cloud189LoginID?`（扫码交接 id，
  见上）、`cloud189Account?` / `cloud189Password?` / `cloud189SmsCode?`
  （密码登录三字段，仅内存、不落盘，照 `mega_password` 模式；
  扫码登录不经过账号密码字段）。
- `frontend/src/lib/format.ts`：`providerLabel` 加 `cloud189 → 天翼云盘`
  （与后端 `internal/domain/mount.go` 的 `Label()` 保持同步，两处都要改）。
- `internal/domain/mount.go`：`ProviderCloud189 ProviderKind = "cloud189"` +
  `Label()` 加 `case ProviderCloud189: return "天翼云盘"`。
- `internal/app/accounts.go`：`mountConfig` 的 `cloud189` 分支、
  `nonSecretConfig`（只存 `cloud189_login_name`）、`UpdateMountCredentials`
  的 189 分支（重授权走同一套扫码/密码流程，探通后导出会话覆盖 blob）。
  已核实 `mountConfig` 的结构：OAuth 类共用一个分支（`cfg.Token` +
  `Extra["refresh_token"]` + `client_id`/`client_secret`），MEGA 单独一个分支
  （`Extra["mega_email"/"mega_password"]` 内存态 + 探通后 `exportMegaSession`
  把会话存进 secrets blob，密码不落盘）。189 的分支照 MEGA 的模式。
- i18n（无新增工作，写明即可）：`frontend/src/lib/i18n.ts` 只翻应用外壳
  （导航、标题、设置页骨架），文件浏览、同步编辑器与对话框保持中文——
  189 向导文案直接写中文，不进 i18n 字典。
- 错误文案前端侧（G7）：`frontend/src/api/client.ts` 的 `friendlyErrorOrNull`
  补三条模式——额度耗尽（匹配“每日.*额度|流量已用完”→“今日上传额度已用完，
  明天再试或换账号/会员”）、扫码过期（→“扫码已过期，请重新获取二维码”）、
  会话过期（已有 `session expired` 模式，确认 189 的中文文案能命中，
  命中不了就以后端中文文案为准，不硬凑）。

文档：

- `docs/provider-capability-matrix.md`：加 189 列（§3.6 的对照表即登记底稿；
  表 A 认证行、表 B 核心操作行、表 C 分享行记 v1 不做、表 D 版本/续传/搜索/
  容量/直链/缩略图行、表 E Ref/校验值行、表 F Node 字段列、表 G 上限行，
  逐表补齐，不得只改一处；§4.1 必填项逐项判：核心 8 方法、诚实 Caps、
  Node 映射表 F、哈希方言 MD5、删除语义进回收站、Ref 语义 id 制、
  真实限制 2 GB、认证与凭证持久化、真账号走通记录；§0 的“核心接口
  （9 家 + 本地全实现）”改为 10 家；表 A 补 refreshToken 轮换规则与
  Phase 0 可达性 spike 结果；表 E 补重命名/移动语义登记与同步角色确认——
  copy/mirror/bidirectional 三个方向全开，删除进回收站，与引擎通用规则一致）。
- `docs/verification-matrix.md`：加 189 列（9→10 盘 × 19 项，初始全标待验；
  §1 的“行 = 9 个盘”改为 10 个盘）。
- `docs/mac-verification-checklist.md`：加 `## v0.57.0 天翼云盘` 一节。
- `docs/roadmap-next.md`：第 30 行左右的“九家全部原生真实现”改为十家
  并加天翼云盘；能力矩阵 §4 是新盘接入的判定清单，roadmap 只记结论，
  不重复登记。
- `docs/provider-guide.md`：**已过期**（仍写“接入第六家云”、V0.1，只列了
  Dropbox/Drive/本地三家；第 5 步“向导自动出现，不改向导代码”对 189
  不成立——扫码是第三种向导流）。Phase 5 只做一件事：在文件头标注
  “已由 `docs/provider-capability-matrix.md` §4 接替，新盘接入以矩阵为准”，
  不重写全文。
- 本计划文档状态改为“已实施 vX.Y.Z”，并记录实施当日核对的常量快照。

验收：前端改完对照 Demo v8 逐项对比（ZyDrive 前端工作规则）；扫码全流程
真账号走通；矩阵文档三处同步更新；图标两处肉眼确认；`friendlyErrorOrNull`
三条模式有单测或手动验证记录。

**✅ 完成记录（2026-12-02）：**
- **向导**（`frontend/src/components/AddMountDialog.tsx`）：`PROVIDERS` 加
  `cloud189`（“天翼云盘”，扫码登录添加）；新增 `isQRProvider` 第三分支，
  与 OAuth/key 两类完全分开；`totalSteps` 扫码类取 3 步；重授权标题加第三
  种文案“重新扫码”；第 2 步为扫码页签（默认）/ 账号密码页签（备用），页签
  用仓库已有的 `Segmented` 组件（Settings/同步编辑器同款，不新造）。
  扫码：进入第 2 步自动取码（`api.beginCloud189QRCode`），前端用 `qrcode`
  包（1.5.4 + `@types/qrcode` 1.5.6，新依赖，`npm install` 已进
  `package.json`/`package-lock.json`；`make build` 的 `npm install` 会带上，
  用户 Mac 构建无需另装）把 uuid 画成二维码（纠错 M、256px、白底容器，
  深色模式也能扫）；轮询按后端状态循环下一轮（每轮 20 秒），五态齐全：
  待扫码 / 已扫码待确认 / 已确认 / 过期（点刷新重取）/ 已取消（调后端
  `cancelCloud189QRCode`）；网络闪断给一次重试，连续失败才报错；30 轮
  （10 分钟）封顶；代次校验防迟到的旧轮次覆盖新码状态；对话框关闭/卸载
  时停轮询并调后端取消，不留后台轮询。密码：`beginCloud189PasswordLogin`
  + `submitCloud189SMSCode`，-133 时留短信码输入框，验证码错了不销毁待决
  登录（可重试）；图形验证码不做输入界面，遇验证码提示改用扫码。
  **无单独“测试连接”按钮**：`TestMountConfig` 也会经 `mountConfig` 耗掉
  单次会话，所以第 2 步保存直接调 `addMount`/`updateMountCredentials`
  （`skipProbe` 不传，即 false），探针（根目录 List）在同一个后端调用里
  完成；保存失败 = 会话已耗掉，留在第 2 步重新登录，不要让用户对着
  死 loginID 点“重试保存”。uuid 只进内存画图，绝不写日志；token 不出后端。
  （v0.58.0 用户反馈：第 3 步确认页重复，第 2 步就可以保存——189 向导
  改为 2 步，第 2 步登录成功后直接保存；OAuth 仍是 3 步。）
- **图标**（`frontend/src/components/icons.tsx`）：`BrandLogo` 加 `cloud189`
  专属分支，走 pCloud 手绘近似先例（Simple Icons v12/v16 无 China Telecom
  slug，`cdn.simpleicons.org/chinatelecom` 404；天翼云是另一产品，不能借用）：
  Material 云形 + 中国电信蓝 #02489D + 白色“189”字样，注释写明是近似、
  有可用官方 mark 时替换。`BRAND` 表本身未动（pCloud/Drime 的专属分支也不
  在 `BRAND` 表里）。
- **接线**（`frontend/src/api/client.ts` / `frontend/src/lib/format.ts`）：
  `api` 加 5 个 189 方法（begin/poll/cancel QR、begin 密码、submit 短信码，
  null 返回按 bug 处理）；`friendlyErrorOrNull` 补三条 189 模式（额度→“今日
  上传额度已用完，明天再试或换账号/会员”；扫码过期→“扫码已过期，请重新获取
  二维码”；会话过期→“会话已过期，请重新扫码登录”，先于扫码过期判，避免
  “重新扫码”四字误判）；`providerLabel` 加 `cloud189 → 天翼云盘`。
- **免费额度与披露**（D8 + §4.6）：第 2 步写“免费账号每天上传上限 2 GB、
  单文件上限 2 GB（以天翼云盘官方说明为准）”（v0.58.0 前第 3 步确认页也
  写一份，v0.58.0 向导改 2 步后只剩第 2 步这一份）；第 2 步另有
  §4.6 披露 notice-box（暂无官方开放接口，走 PC 客户端登录方式；官方更新
  可能导致登录暂时失效；凭证只保存在本机）。“挂载成功页”无独立页面
  （保存成功即关对话框、父级 Toast）。
- **visual-check**：`scripts/visual-check/check.mjs` 的网盘卡片数断言 9→10。
- **文档同步**：能力矩阵表 A–G 加 189 列（底稿即 §3.6 对照表；§0“核心接口
  （9 家 + 本地全实现）”→10 家、“9 家驱动”→10 家；表 A 补 refreshToken
  轮换规则与 Phase 0 可达性 spike 结果；表 E 补重命名/移动语义与同步角色
  确认——三方向全开、删除进回收站；§5.1 的 `IDBased` 错配集合加天翼云盘）；
  验证矩阵加 189 列（9→10 盘 × 19 项，共 190 格：✅ 34、⚠️ 76、❌ 28、—
  52；189 列初始无 ✅，12 格 ⚠️（有 mock 测试）、1 格 ❌（同步端到端）、
  6 格 —；§1“行 = 9 个盘”→10 个盘）；Mac 清单加 `## v0.57.0 天翼云盘`
  一节（16 项，含 D6 测试账号前置说明）；roadmap-next.md 第 30 行“九家”
  →“十家”并加天翼云盘（注明“暂无官方开放接口，走 PC 客户端登录方式逆向
  接入”，不冒充官方 API）；provider-guide.md 文件头加接替标注（只加一
  行，不重写全文）。
- **测试 / lint**：`make lint`（gofmt + vet + golangci-lint + 前端 `tsc -b`）
  0 issues；`go test -count=1 ./internal/...` 26 个包 0 FAIL（无 Go 改动，
  复核）；前端 `npm run build` 通过，主 JS 646.52 kB（v0.55.0 时 608,553 B，
  增量主要是 `qrcode` + 向导代码）；`qrcode.toDataURL(uuid, {width:256,
  margin:2, errorCorrectionLevel:'M'})` 单独验证出 PNG data URL。版本未动
  （仍 0.56.0，六处一致），未推送，未 SSH，未用真实账号登录。
- **Demo v8 对照**（原型 `~/workspace/ts-spaces/duo-wang-pan-guan-jia-zhuo-mian-ban-ui-demo/index.html`，
  Add Mount 弹窗为 provider grid + form + footer，无 QR 流程）：符合的——
  第 1 步仍是 `.pickgrid` 两列大 logo 卡、整卡可点、选中绿边 + 淡绿底；
  弹窗/步骤条/底部栏沿用对话框现有结构（与 OAuth 流一致）；名字/分组/
  代理用现有 `.input` + `.field`；按钮用 `.btn`/`.btn-primary`；提示用
  `.notice-box`、失败用 `.error-box` 行内呈现；第 3 步确认页与 OAuth 第 3 步
  同型。偏差（修不掉 / 无原型对应，按规则列出）：① QR 屏原型里没有，按
  弹窗/输入/按钮的约定新做，白底二维码卡是深色模式可扫码的功能要求；
  ② 页签控件原型里没有，复用仓库 `Segmented`（Settings/同步编辑器同款），
  未新造；③ 原型 Add Mount 是单页（grid + form +“授权并添加”），真实对话
  框是 3 步向导（OAuth 早已如此，QR 跟随向导，不为原型改回单页）；
  ④ 原型 `.pick .pn` 为 600 字重，仓库规则是 400——既有偏差，Phase 5 未动
  卡片渲染。图标两处肉眼确认（向导卡片 + 侧栏行）与 `check.mjs` 实跑待
  用户 Mac 上验（本机无 live browser；`check.mjs` 的 allHaveLogo 断言会
  覆盖“卡片有 SVG”这一项）。
  （v0.58.0 用户反馈修：① 扫码/密码登录成功的状态色丢了——成功消息走
  `tone: 'info'` → 灰色 notice-box，`qrMsg`/`pwMsg` 补 `'success'` tone
  走绿色 `success-box`（与 OAuth“连接测试通过”同款），且成功消息只在
  盒子里出现一次，扫码状态行在已确认时留空；② 189 向导改 2 步，见上。）
- **偏差清单（计划原文与落地的出入，逐项说清）：**
  1. **二维码来源**：本节原文写 `BeginCloud189QRCode`“返回二维码图片
     base64 + `loginID`”——已按 Phase 1 偏差 2 执行：后端只返 uuid，前端
     用 `qrcode` 包画码；base64 描述是旧写法。
  2. **密码登录字段**：本节原文写 `AddMountInput` 加四个字段（含
     `cloud189Password?`/`cloud189SmsCode?`）——已按 Phase 1 偏差 3 执行：
     密码登录走专用调用，不进 `AddMountInput`；`AddMountInput` 只带
     `cloud189LoginId?` + `cloud189Account?`（后者仅密码登录时填账号名，
     扫码时由后端从会话补 `cloud189_login_name`）。
  3. **第 2 步保存探活**：本节原文写第 3 步“`TestMountConfig`/`AddMountWithCredentials`
     传 `cloud189LoginID`，后端凭 id 取会话、探活后写 blob”——落地：不单独调
     `TestMountConfig`（会耗掉单次会话），探针在保存调用内完成（根目录
     List，`skipProbe` 不传）；“探活”与“保存探针”是同一个后端调用，结论一致。
     v0.58.0：向导改 2 步，保存就在第 2 步（第 3 步已删）。
  4. **后端/绑定**：本节列的 `mygo.ts`（`ProviderKind` + 绑定）、
     `mount.go`（`Label()`）、`accounts.go`（`mountConfig` 分支、
     `nonSecretConfig`、`UpdateMountCredentials` 分支）全部是 Phase 1 已落
     地的，Phase 5 无后端改动、无需跑 `mygo generate`。
  5. **表 E“Ref 语义 id 制”**：文档节原文的简称易误读——按 §3.6 对照表登
     记为准：189 的 Ref 是逻辑路径形，`IDBased=true` 仅表示有服务端 ID
     （与 OneDrive/Drime/Box/MEGA 同款说明），不是“Ref 是 ID”。
  6. **计划状态**：文档节要求“本计划文档状态改为‘已实施 vX.Y.Z’”——暂不改：
     v0.57.0 尚未发版（待 Phase 6 + 发版），状态保持“实施中（本地，未推送）”，
     发版后再改。
  7. **真账号验收未做**：本节验收的“扫码全流程真账号走通（含过期重取、
     取消无残留）”与“图标两处肉眼确认”须真账号/真机，D6 测试账号仍待定，
     移交 Phase 6；Phase 5 的验收只做到代码 + mock + Demo v8 对照。
- **已知缺口（不拦 Phase 5，记下来）：** ① 重授权时密码页签不预填账号名
  （对话框未收到 login-name 入参；MEGA 的邮箱同款缺口，非 Phase 5 回归）；
  ② 重新取码时上一轮 loginID 的后端会话不主动取消（`CancelCloud189QRCode`
  只清扫码 map，已持有会话清不掉），靠 10 分钟自过期；③ 保存失败后的
  错误提示走 `formError`，与向导原有的 `error` 状态分开（189 已无第 3 步，
  `error` 框对 189 永不出现，是刻意为之，不是漏接线）。

### Phase 6 — 测试收尾 + 真账号验证

- mock 测试补齐到与 MEGA/Drime 同等覆盖（`cloud189_test.go`、`auth_test.go`、
  `sign_test.go`、`errors_test.go`、`upload` 相关测试；`contracttest.Run` 全绿）。
  注意 `contracttest.Run` 的前提（已核实）：工厂返回的 provider 必须扎根在
  **空测试目录**，且全程用**逻辑路径**调驱动（`List("")`、`Mkdir("contract-test")`、
  `Upload("contract-test/hello.txt", …)`、重命名、删除、再 `Stat` 验不存在）——
  mock 后端须按这个约定搭，不得用 189 id 当 ref 走捷径；`Caps` 须通过
  `AssertCapsMatchInterfaces`（8 组接口↔Caps 钉死，见 §3.3），且声明可续传时
  `MinPartSize` 必须 > 0。
- 真账号验证按 §7 清单逐项打勾，逐项记录结果进 `docs/verification-matrix.md`
 （✅ 只给真账号跑通的格子，mock 只能标 ⚠️）。
- Agent 侧验证：189 任务分包推送 → Agent 上跑一次同步 → Agent 刷新 token
  后任务仍可用（§4.2 写回在 Agent 侧的验证）；**刷新两次探针结果**（§4.2a）
  与 **Phase 0 可达性 spike 结果**（§4.5）一并写入能力矩阵表 A；
  若可达性 spike 结论是“不通/太慢”，Agent 侧 189 任务按 D10 的退路执行，
  不得在 Phase 6 才发现 Agent 跑不了。
- **闲置会话探针（§4.4）**：挂载闲置 24 小时后直接 List，必须靠按需刷新
  成功，不得弹重新登录；连续两次探针失败才立项做应用层保活。
- 发版：走正常版本号纪律与推送流程（推前推后双重核对 head；发布说明写明
  “天翼云盘为逆向协议实现，官方客户端更新可能导致登录失效，将跟进修复”）；
  发版门是 §7.4 的完成标准，不是“代码写完了”。
- **2026-12-04（v0.66.0，Phase 6 探针工具 + 三件小事，已交付、真账号待跑）**：
  探针工具 `internal/storage/providers/cloud189/probe_test.go`（环境门控
  `CLOUD189_PROBE=1`，凭证读 Mac 桌面自己的 `~/.config/zy-drive/master.key` +
  `app.db` 加密 secret，先拷贝 DB 到临时目录再打开、不写 live DB；用户不用在
  聊天里贴密钥；输出不打印密钥与完整直链）；跑手册
  `docs/189-phase6-probe-manual.md`（13 条自动探针 P01–P11 + 4 条手动探针
  M01–M04，Day 1–4 排期）。三件小事：① Upload/UploadResumable 入口加
  >2 GB 事前拒绝（人话报错，mock 4 测试）；② 列表排序三档接出
  （`ListSorted`，filename/filesize/lastOpTime × 升/降，mock 3 测试）；
  ③ `getFileInfo.action` spike 结论是**不接**（见 §7.2 该项）。探针全程约
  11 MB 额度；大文件类探针（100 MB+ 上传/续传/秒传真命中、G12 大流量）待
  充值确认后跑，充值状态仍未确认（用户 12-02 说待会充，至今无确认）。

### Phase 7 — 能力补齐（v1 之后，另排期；每项先写范围再估算，G14）

- **服务端搜索**：范围是接 `Searcher`，但语义先对齐——gowsp `pkg/web/req_search.go`
  的搜索是**限定父目录 + 文件类型 + 名称**的范围搜索
  （`Search(parent, fileType, name)`），不是全盘关键词搜索；且 GitHub main 的
  `pkg/web` 路径在 2026-12-02 返回 404（疑似 v0.7.0 重组），Phase 7 入口须以
  当日布局为准。前置验证只有一项：网页版搜索端点能否用 PC 会话调用
  （PC 会话与网页版会话是两套签名体系，见 §2.12）；能用则按范围搜索语义
  如实实现（跨盘搜索里该盘标“仅当前文件夹内搜索”，不得谎称全局搜索），
  不能用则该项关闭、搜索保持本地索引 + 全树遍历的现状。工作量须待验证
  结论出来再估，不得先报数字。
  - **2026-12-04 结论（已探，定走本地索引）**：PC 协议无全局服务端搜索端点
    （`listFiles.action` 参数无 keyword；全驱动唯一相关方法是单文件夹精确名
    查找 `findFileByName`）；网页版 `FileSearch` 是“某文件夹下按关键词过滤”
    （须带父目录 `FileId`，走网页版 `WebLoginToken` 会话，与 PC 会话不互通），
    且 2023 年被公开报过 404（`https://cloud.189.cn/portal/v2/listFiles.action`），
    之后是否恢复公开资料无答案。用户 2026-12-04 拍板：先查再定，现定走本地索引——
    189 已接通用本地索引引擎（`Browse` 后 `UpsertNodes`、`SearchAll` 对非
    `Searcher` 挂载走 `cache.DB.SearchLocal` 并标 `Source: "local"`），零代码改动；
    局限：只含浏览/扫描过的目录，只搜文件名。重开条件（三条须同时满足，见
    `docs/189-search-trash-probe.md` §1.4）：端点当前可用 + 证实全局 + 会话问题解决；
    满足则新建 `search.go` + `Caps().SupportsSearch` 改 true（工作量 S，另建网页版
    登录再加 M）。探针手册 §3（S1–S3，Mac 抓包确认）留待真账号确认。
- **分享**：范围是研究网页版分享链接创建/管理接口 → 接 `Sharer` /
  `ShareRevoker` / `ShareLister`。前置验证两项：① 分享接口是否需要网页版
  会话（与 PC 会话并存问题：两个会话体系能否同持一个 Mount，还是要为分享
  单独建一个网页版会话）；② 分享链接是否带过期时间/密码设置（能力矩阵
  §4.1 的表 C 登记项：`Share` 是否返回真实 `expires_at`，不返回时 UI 显示
  “有效期未知”）。任一验证失败则分享项关闭，不硬上。
- **回收站**：范围是研究网页版回收站列表/还原接口 → 接 `TrashLister`；
  彻底删除由回收站 UI 调用既有 `Delete` 的彻底删除形态（批量任务
  `CLEAR_RECYCLE`，见 §2.8）。注意 v1 的 `Delete` 已是“移入回收站”，
  接 `TrashLister` 时 `Delete` 的语义不变，只多出列表/还原/彻底删除三个
  入口；还原时原父目录已不存在的处理照 `TrashLister` 接口约定
  （恢复到根并报告 `restoredToRoot`）。
  - **2026-12-04 结论（已探，停做）**：PC 协议无列表/还原端点（189pc 全驱动
    grep `recycle|trash` 仅两处 `CLEAR_RECYCLE` 批量任务，`Restore` 零命中）；
    网页版有完整 API 表面（`RecycleList` / `RecycleRestore` /
    `RecycleDelete` / `RecycleClear`），但 HTTP 方法/路径/参数在公开资料里
    查不到（pkg.go.dev 只给签名），且走网页版会话，端点路径不可猜，所以不接。
    用户 2026-12-04 拍板：先查 API，没有就不做——现按“没有”停做。重开条件：
    Mac 抓包拿到列表/还原/清空端点形状（探针手册 `docs/189-search-trash-probe.md`
    §3 的 T1–T5）；满足则新建 `trash.go` + `Caps().SupportsTrashList` 改 true +
    `batch.go` 加 `batchTaskRestore = "RESTORE"`（工作量 S–M，另建网页版会话再加 M）。
- **版本历史**：范围先是“确认有没有”——两版 OpenList 驱动与本次调研均未发现
  版本接口，Phase 7 第一件事是翻网页版接口找版本端点；找不到则该项关闭，
  `SupportsVersions` 保持 false，不为它造假数据。
- **家庭云**：范围是第二 Mount（`type=family` + `family_id` 选择器；容量取
  `familyCapacityInfo`；家庭云根 id 为空串，见 §2.6；转存用
  `SaveFamilyFileToPersonCloud` 的 COPY 批量任务 + 中转文件夹，见 §2.8/§2.9）。
  须单独立项验收：家庭云 Mount 列表/上传/容量 + 家庭云文件转存个人云全流程；
  家庭云上传不支持覆盖的差异要进测试（快照 `driver.go:60-65` 的
  `NoOverwriteUpload`）；家庭云与个人云是两个 Mount、两个会话、两套容量，
  不得共用一个 Mount 的 token。
  - **2026-12-04 用户拍板：做，免费功能**（不是 Pro 卖点）。实施向 v0.67.0；
    类型层已解析 `familySessionKey`/`familySecret`/`familyCapacityInfo`。
    前置检查：测试账号到底有没有家庭云空间——VM 上无法确认，Mac 验证清单
    第 0 步就是先确认空间存在，若没有则真机验证无法进行（实现本身按 mock
    测试全覆盖）。
  - **2026-12-04（v0.67.0，已落地，mock 已验、真账号待验）**：形态为独立的
    第二 Mount（kind 仍是 `cloud189`，非 secret 配置
    `cloud189_cloud_type=family` + `cloud189_family_id` +
    `cloud189_personal_mount_id`；决策理由见 `docs/189-family-cloud.md` §1）。
    三条路完成：家庭会话（登录响应里一起下发，不用重新登录；刷新时只在非空时
    覆盖家庭密钥）、家庭容量（`familyCapacityInfo`）、转存（家庭云→个人云
    COPY 批量任务 + `copyType:"2"`，冲突默认保留双方）。**个人云→家庭云无
    服务端直转端点，走同步引擎/“复制到…”下载再上传**（诚实写明，不假装有直转）。
    免费功能。入口：侧栏 189 个人挂载右键“添加家庭云”（确认弹窗，不填凭证、
    不重新登录）；文件右键“转存到个人云…”（复用 `UploadTargetDialog`）。
    驱动 15 测 + App 2 测 + 前端菜单 3 测全过；验证矩阵加家庭云一行（⚠️ mock）；
    Mac 验证步骤见 `docs/189-family-cloud.md` §5（第 0 步确认家庭空间存在 +
    11 项）。已知缺口：真账号证据为 0；一个账号只建一个家庭云挂载（多家庭
    暂不支持）；家庭云无回收站/分享/服务端搜索端点（搜索走本地索引）。
- **增量（`DeltaSource`）**：范围是调查 `getFileDiffSpan` 背后的差异接口。
  两条候选线索：① 会话响应里的 `getFileDiffSpan` 字段（快照 `types.go` 的
  `UserSessionResp`，v1 不用）；② 旧版 `getFileInfo.action` 一类端点是否
  能拼出变更流。注意能力矩阵 §4.2 已写明：同步引擎**不用** Delta，
  Delta 服务持续同步监听、Finder 挂载变更流与文件夹任务增量预览——
  接 Delta 的收益在预览与挂载，不在同步，不要为同步做 Delta。
- **`StatByID`**：在 `id→父目录` 缓存落地后评估是否补（`Stat` 的父目录匹配
  需要父 id，`StatByID` 同理；见 §3.2 的 v1 不实现及后果）。
  前置是 G10 的验证结论：若改名/移动会换 id，`StatByID` 的设计须先解决
  id 变更的通知问题，否则补了也是错的。
- **登录健康监控**：范围是定期用 OpenList 189pc 的提交动态 + 真账号拨测发现
  appId/参数漂移；漂移时走快速修复通道（常量级改动单独发版）。监控的
  观察点：`APP_ID`、`VERSION`、`drivers/189pc` 自上次冻结后的提交
  （本次基线：`b8ab7609`，2026-11-06）。告警动作分两档：参数漂移
  （appId/版本号/paramId 获取方式）→ 触发快速修复版；驱动行为大改
  （如 #3341 的 CAS 规则重构）→ 评估是否影响 ZyDrive 的对应实现，
  影响则排期跟进，不影响则只更新基线记录。监控本身不自动改代码，
  只出报告；频率由实施者定（建议每周一次看提交，每月一次真账号拨测）。

---

## 6. 向导 UI 设计（要点）

```
选厂商（天翼云盘）
  → [扫码登录]（默认）          [账号密码登录]（备用）
       二维码图片                    手机号/账号 + 密码
       状态：待扫码 / 已扫码待确认 / 已确认 / 二维码过期（点刷新重取）/ 已取消
       后端每轮 poll 20 秒，前端循环调下一轮        → -133 时出短信验证码输入框
       成功 → 测试并保存                               → 成功 → 测试并保存
```

- 二维码须由后端生成（`QRLoginParam` 的 uuid/encodeuuid/encryuuid 不出前端日志）。
- 轮询失败（网络闪断）不直接判失败：给一次重试，连续失败才报错。
- 取消扫码要调后端取消轮询，不得留后台 goroutine 空转。
- 登录成功页写免费额度提示（§5 Phase 5）；登录失败文案用人话
  （如“扫码已过期，请重新获取二维码”“短信验证码错误，请重试”，不得贴裸错误码）。
- Demo v8 对照规则适用：前端改完逐项对比，通过了才推。

---

## 7. 测试计划

### 7.1 Mock 测试（零真账号测试的现状下先行，见能力矩阵）

| 测试文件 | 覆盖 |
|---|---|
| `auth_test.go` | 扫码五态、密码登录、-133 短信分支、刷新假成功回归、DEVICEID 复用 |
| `sign_test.go` | AES-ECB/PKCS7 向量、签名拼接向量 |
| `errors_test.go` | 四形态错误、res_code 双形态 |
| `cloud189_test.go` | 列表分页合并、双形态 id、时间多格式、ErrNotFound、容量解析 |
| `upload_test.go` / `rapid_test.go` | 分片 URL 分批、秒传命中/未命中/回落、torrent 往返 |
| `batch_test.go` | 批量任务状态机、冲突处理、超时 |
| `contracttest` | `Run` 全量 + `AssertCapsMatchInterfaces` |

### 7.2 真账号验证清单（逐项打勾，填 verification-matrix）

**认证**

- [x] 扫码登录成功（2026-12-02 真账号：挂载 159 已保存，根目录 21 项 / 41.3 GB，容量 9.9 TB / 30.1 TB；二维码过期重取、取消无残留仍待验）
- [ ] 密码登录成功；新设备触发 -133 短信验证全流程；DEVICEID 持久化后二次登录免验证
- [ ] 重启桌面后挂载仍可用（refreshToken 换新已写回，旧 token 失效不影响）
- [ ] 会话过期后操作触发重登录提示（不得静默失败、不得当成普通网络错）；**2026-12-04 真账号先暴露（v0.65.0 已修，待重验）：12-02 扫码登录的挂载 159 在 12-04 启动时首次 probe 直接报 `InvalidSessionKey`，旧驱动因信封形态不刷新、挂载落在通用 error；修后应先刷新+重放一次自动恢复，刷新失败才标会话过期、设置页按钮“重新扫码”**

**读**

- [ ] 根目录 `-11` 列表与网页版一致（2026-12-02 真账号：根目录 21 项 / 41.3 GB 已列出）；分页目录完整无遗漏；排序 filename/filesize/lastOpTime 三档（v0.66.0 已接出 `ListSorted`，mock 三档 × 升/降全过，真机待 P10 探针）；**子文件夹列表失败 2026-12-02：`/我的备份` List 报 `res_code: FileNotFound`（`parentId=223961239530788512`），根因 `Str` 经 float64 解码 18 位 id 精度丢失（v0.59.0 修：原样保留数字字面量）——“我的音乐”能列出 13 项是运气（其 id 恰好能被 float64 精确表示），不是子文件夹都通**
- [ ] 详情/下载：小文件（<5 MB）与大文件（100 MB+）下载正确；视频预览直链可用
- [ ] 容量数字与网页版一致；缩略图四档 URL 能出图

**Phase 2 遗留探针（须真账号，D6 账号到位后做；结论回填 §2.6/§2.9/§3.4）：**

- [ ] **G9 直链寿命**：取一条直链，立即 GET 一次确认可用，之后每隔 1 小时再 GET（只取头不下载正文），记录第几次开始 403/失效，定寿命量级（小时级还是天级）；另测一个大文件（100 MB+）从取直链到下完全程耗时是否在寿命内——若寿命短于大文件下载时长，`OpenRead` 须在中途失效时重新取直链续读（不是从头重下）
- [ ] **G11 md5 为空比例**：列一批新老文件（新传的、老文件、秒传入库的、大文件），记录 `md5` 为空的比例；为空时 `Node.Hash` 留空（驱动已如此实现），校验值比较按引擎规则静默回落大小+时间
- [ ] **G11 缩略图档位**：列一批图片文件，看 `iconOption=5` 下四档 URL（small/large/max600/medium）哪些非空；若 `max600` 为空，预览改用 `largeUrl`（驱动已按此降级，不得为此多发一次 iconOption=10 的列表请求）
- [ ] **`getFileInfo.action` spike（2026-12-04 已探，结论：不接）**：端点真实存在，但它是旧版网页协议的 `GET https://cloud.189.cn/api/portal/getFileInfo.action?fileId=`，只返回 `{res_code, res_message, downloadUrl}`——没有 name/size/md5/modtime，填不满 Stat 的 Node；且它走 `cloud.189.cn` 的网页 Cookie 会话，与 PC 客户端的 `api.cloud.189.cn` 签名会话是两套体系，PC 会话调它没有登录态；驱动已有同等下载地址来源（`getFileDownloadUrl.action`）。因此 `Stat` 维持父目录 List 匹配，不接此端点（mock 钉住：`TestCloud189StatDoesNotUseGetFileInfo`，全程 `getFileInfoCalls == 0`）
- [ ] **`MaxPathLen`/`IllegalChars`**：用非法名（Windows 保留字符）与超长名实测后填实测值，未确认前保持 0/空

**写**

- [ ] 建文件夹 / 重命名（同目录）/ 跨目录移动 / 服务端复制 / 删除进回收站
- [ ] 上传小文件；上传 100 MB 分片上传；**秒传已存在文件 0 字节完成**
- [ ] 中途断网/杀进程后续传只补缺片（不断点续传的验收：字节数从断点附近继续，不归零）
- [ ] 0 字节文件：按 Phase 3 定下的行为验证
- [ ] >2 GB 文件：友好拒绝（不得传一半才失败；v0.66.0 已在 Upload/UploadResumable 入口加事前拒绝，mock 4 测试全过，真机待 P11 探针）

**Phase 3 遗留探针（须真账号，D6 账号到位后做；结论回填 §2.6/§2.8/§3.5 与能力矩阵表 E）：**

- [ ] **G10 改名/移动后 id 是否稳定**：同一文件改名前后、移动前后各比对一次 id（列表 id 与改名响应 id 是否一致）；若改名换 id，驱动已用响应 id 更新 `idMap`，验证 Stat/收藏锚定仍对；若移动换 id，驱动须改走“移动后重解析目标父目录取新 id”，不得沿用旧 id
- [ ] **文件夹删除是否服务端递归**：删一个含文件的文件夹，确认子项是否随之消失；若不递归，驱动须先 List 展开再逐项删（§3.6 的修法）
- [ ] **`successedFileIdList` 是否填复制件 id**：服务端复制后查任务终态，看列表里是不是新复制件的 id；若为空，驱动的回落分支（同名且非源 id 的子项）是否仍能定位复制件
- [ ] **0 字节文件真接受/拒绝**：直接传一个 0 字节文件，记录服务端返回值；接受则行为定为“成功”，拒绝则驱动的友好报错已覆盖（mock 两路已通，只差真账号定性）
- [ ] **G12 端到端**：额度耗尽的同步任务在 Agent 上跑一次，确认 10 分钟后**没有**重试记录（mock 级已覆盖机制，真挂载级待 app 层测试搭 runner 补）
- [ ] 2 GB/天额度耗尽：友好报错（不得贴裸错误码）；次日恢复

**Phase 4 遗留探针（须真账号，D6 账号到位后做；结论回填 §2.7/§3.5）：**

- [ ] **`getUploadFileStatus` 是否认 multipart 会话**：传一个大文件，中途杀掉，再调 `GET {API}/getUploadFileStatus.action?uploadFileId=<multipart 的 id>&resumePolicy=1`，看是否返回已传字节；若不认（业务错误/空值），驱动须改走“只信本地分片记录”模式（`ResumeState` 读本地行，`UploadResumable` 跳过服务端查询）
- [ ] **`dataSize`/`size` 字段含义**：同一会话在传完 part 1、part 2 后各查一次，记录 `dataSize` 与 `size` 各自的变化，核对“已传字节 = dataSize + size”是否成立；另核对响应里 `uploadFileId` 是字符串还是数字（mock 已按字符串建模，`GetUploadFileStatusResp` 的 int64 字段问题见 §5 Phase 4 完成记录）
- [ ] **秒传真命中**：传一个已在云端的文件（同名同内容与改名后两种），确认 0 字节上传完成、服务端不重复计流量；再传一个同名不同内容的文件，确认不误判命中
- [ ] **中断续传真机验证**：100 MB+ 文件传到一半断网/杀进程，重试后确认只补缺片（Agent 运行记录里的已传字节从断点附近继续，不归零）；另测一次“改过内容后重试”（同名同大小、改过中间字节），确认不混入旧分片、最终内容为新字节

**同步与 Agent**

- [ ] 189 → 本地单向同步；本地 → 189 单向同步；双向同步一轮（含冲突文件）
- [ ] 189 作同步源的大文件（>100 MB）不断点续传
- [ ] 任务推送到 Agent 并跑一次定时任务；Agent 刷新 token 后次日任务仍可用

**家庭云（Phase 7）**：家庭云 Mount 列表/上传/容量；家庭云文件转存个人云。

### 7.3 免费账号 2 GB/天测试预算

- 每次上传测试用小文件（<10 MB）为主；大文件测试集中排期，**秒传同样会触每日
  额度**（§2.10：#3341 的 CAS 路径 first 触到的真实拒绝就是 `UserDayFlowOverLimited`），
  不得把秒传当成不限量的测试手段；>2 GB 单文件测试**只做拒绝分支**，不真传。
- 如有金牌/白金账号，上传密集型测试（断点续传反复杀进程、大文件同步）
  优先用它跑；没有则把大文件测试拆到多天。
- 每次真账号验证前记录当日已用上传量，避免测到一半撞额度导致结果误判。

**拆天表（免费账号，无金牌/白金时按此排；有则压到 2 天）**

| 天 | 内容 | 上传量预算 |
|---|---|---|
| Day 1 | 认证（扫码/密码/-133/DEVICEID 复用/重启后仍可用）+ 列表/容量/小文件上传下载（<10 MB）+ 建/改名/移动/复制/删除 | < 200 MB |
| Day 2 | 100 MB 分片上传 + 100 MB 秒传（先传一份再秒传同一份）+ 0 字节文件探针 | < 300 MB |
| Day 3 | 断点续传：100 MB 文件传一半杀进程，次日（或当日额度有余时）续传只补缺片；同步任务端到端一轮 | < 300 MB |
| Day 4 | 189 → 本地 / 本地 → 189 单向同步 + 双向一轮（含冲突文件）+ Agent 推送与定时任务 | < 500 MB |

四天合计 < 1.3 GB，留 700 MB 余量给重试与返工。任何一天撞额度，
当天的剩余项顺延一天，不得为赶进度改用“先传一半”的取巧测法。

### 7.4 完成标准（Definition of Done，G13）

189 做到什么程度算“做完”、可以发 v0.57.0：

| 块 | 必过（缺一不可） | 可延后（发版后补，不卡 v0.57.0） |
|---|---|---|
| 挂载 | 扫码与密码两路登录真账号走通；重启后挂载仍可用（刷新写回已验证）；会话过期报重登提示 | 家庭云 Mount（Phase 7）；图形验证码输入界面（永不做，遇验证码转扫码） |
| 浏览与下载 | 根目录列表与网页版一致；分页目录无遗漏；小文件与 100 MB+ 大文件下载正确；容量与网页版一致；缩略图出图 | 直链寿命超过 24 小时的精确值（只须量级结论，不须精确到小时） |
| 上传与写 | 建/改名/移动/复制/删除进回收站全通；100 MB 分片上传；秒传命中 0 字节完成；0 字节文件行为已定性；>2 GB 友好拒绝；额度耗尽友好报错 | 0 字节文件若服务端拒绝，友好报错即算做完（不强求“成功上传空文件”） |
| 同步 | 189→本地、本地→189 单向各一轮；双向一轮（含冲突文件）；大文件不断点续传（中断后续传只补缺片）；额度错误不触发无意义重试（G12 方案已落地） | 189 作同步源的超大文件（>500 MB）整轮（可随后续版本补测，须在验证矩阵里标 ❌ 而不是 ✅） |
| Agent | 任务推送到 Agent 跑一次定时任务；Agent 刷新后次日任务仍可用；可达性 spike 结论已记录（不通则按 D10 退路执行，桌面-only 即算做完） | 国内 Agent 专跑 189（只在可达性 spike 结论为“不通”且用户要 Agent 跑时才立项） |
| 文档与矩阵 | 能力矩阵 189 行逐项判完；验证矩阵 189 列只给真账号跑通的格子标 ✅；Mac 清单 v0.57.0 一节逐项打勾；roadmap-next.md 十家已更新 | provider-guide.md 全文重写（只标过期即可，不卡发版） |

发版门：上表“必过”全绿 + §0.5 的 Go/No-Go 点全过；“可延后”项在验证矩阵
里如实标 ❌/⚠️，不得为凑齐而虚标 ✅。

---

## 8. 风险

| # | 风险 | 影响 | 缓解 |
|---|---|---|---|
| R1 | AGPL 边界踩线（复制 OpenList 代码或依赖 189pc） | 许可证污染，MPL-2.0 核心被迫开源传染 | 只按行为重写；代码审查时逐文件过；驱动头注释写明来源与边界；不引入 189pc 依赖 |
| R2 | 无官方 API，PC 客户端约每 2 个月发版，登录参数漂移（appId、paramId 获取方式已有先例） | 登录突然失效 | Phase 0 冻结常量快照；Phase 7 登录健康监控；常量级修复走快速发版通道；发版说明预先告知用户 |
| R3 | 扫码轮询/二维码过期/前端循环调用 | 向导卡住或 goroutine 泄漏 | 后端每轮 20 秒上限 + 前端循环；取消必调后端取消；测试覆盖五态 |
| R4 | 短信二次校验（-133）与图形验证码 | 密码登录在新设备/异常 IP 下多一步甚至走不通 | 主推扫码；密码登录遇验证码引导转扫码；DEVICEID 持久化减少触发 |
| R5 | 刷新换新 refreshToken 不写回 | 重启后挂载掉线（已知缺口，OneDrive/Box/Drime-OAuth 同病） | §4.2 硬性条件：本次修掉（方案 A 通用回调或 B 驱动内回调） |
| R6 | 免费 2 GB/天、单文件 2 GB；**秒传同样会触每日额度**（#3341 的 CAS 路径 first 触到的就是 `UserDayFlowOverLimited`） | 同步大文件/多文件任务中途撞额度，用户以为是 bug；测试排期被额度打断 | 向导写明额度；额度耗尽用人话报错（专用错误，不重试，见 §2.5）；同步预览可提示当日剩余额度（有容量接口就能做）；测试按 §7.3 拆天表排 |
| R7 | 批量任务异步 + 冲突 | 同步引擎期待同步返回；冲突处理不当会丢文件或误覆盖 | 驱动内 WaitBatchTask 阻塞 + 超时（**不得照搬 OpenList 的无限循环**，见 §2.8）；冲突默认不覆盖；测试覆盖状态机 |
| R8 | 0 字节文件上传无路 | 同步源有空文件时丢文件或报错 | Phase 3 实测定性，二选一并写进文档 |
| R9 | 分片 URL 一次性下发有 body 大小限制 | 大文件上传失败 | 分批取分片 URL（OpenList 注释已提醒）；本计划定为每分片单独取一次 |
| R10 | 错误形态四种 + res_code 双形态 + XML 混杂 | 错误解析漏形态导致误判（假成功/假不存在） | errors.go 全形态测试；刷新假成功回归测试 |
| R11 | 服务端限流/风控阈值未知 | 同步并发高时触发验证 | 上传线程默认 3；重试 1 次、间隔 60 秒（Drime 纪律）；不主动调高并发 |
| R12 | 分享/搜索/回收站 v1 缺失 | 用户从其他盘切过来觉得功能少 | Caps 诚实隐藏 + 文档写明 Phase 7 计划；不在 UI 上画不存在的入口 |
| R13 | `idMap`（逻辑路径→189 id）缓存过期 | 网页版/手机端改名后，驱动拿旧 id 调接口，`Stat`/`Rename`/`Delete` 报错或错指文件 | `resolve` 失败时逐级重解析一次再报错（见 §3.0）；改名/移动/删除成功后同步更新缓存条目；测试覆盖“外部改名后重解析” |
| R14 | 参考实现本身在变（2026-11-06 的 #3341 刚重构了 CAS 分片规则与每日流量错误） | Phase 0 冻结的快照在实施中途过期，分片规则或登录参数漂移 | Phase 0 冻结时记三点基线（见 §5 Phase 0）；Phase 7 登录健康监控；常量级漂移走快速修复通道 |
| R15 | 桌面↔Agent token 分叉（G2）：刷新换新 refreshToken，两份拷贝只能活一份 | 一端刷新后另一端挂载掉线，用户以为是 bug；Agent 定时任务半夜掉线 | §4.2a：同一账号同一时间只在一个执行端跑任务（任务保存处校验）；刷新两次探针定性；掉线文案写清补救（重推包/重登） |
| R16 | 共享 appId 单点故障 + ToS 风险（G6）：全员共用官方 PC appId，无替代身份 | appId 被封则全员同时断线，无技术解法；账号级风控导致单个账号掉线 | §4.6：向导与发版说明先行披露；登录健康监控早发现；下线三档预案（常量修复 → 向导隐藏 → 存量挂载失败语义） |
| R17 | Agent 侧美国服务器到 189 不通/太慢（G4） | Agent 侧 189 同步整条路不成立，Phase 6 才发现就返工 | Phase 0 spike 先行（§4.5）；不通不进 Phase 1；退路三选一（仅桌面执行 / 国内 Agent / per-mount 代理），D10 定 |
| R18 | 驱动无生命周期（G3）：Provider 没有 Close，定时器/后台 goroutine 无处停 | 保活定时器泄漏、旧驱动拿旧 token 副本继续刷新（与 R15 叠加） | v1 不跑驱动内定时器（§4.4：按需刷新）；闲置会话探针进 Phase 6；应用层保活另立项，不在 v1 做 |
| R19 | 下载直链寿命未知（G9）：过期解析代码被注释，`DirectURLer` 报不出过期时间 | 大文件下载中途过期断在半路；Agent 上长下载稳定失败 | Phase 2 实测寿命量级；`OpenRead` 中途失效重取直链续读（不从头重下）；预览失败回落 loopback 代理 |

---

## 9. 待决策（请用户定）

| 编号 | 问题 | 建议 | 选另一项的后果 | 卡住哪个阶段 |
|---|---|---|---|---|
| D1 | 登录主推扫码还是密码？ | **扫码为主、密码备用** | 密码为主：须做图形验证码输入界面 + 短信分支常态化，Phase 1 +1–2 天，Phase 5 多一页；且新设备/异常 IP 下密码登录更容易触发 -133 与验证码 | Phase 1、Phase 5 |
| D2 | 家庭云怎么做？ | **v1 不做；Phase 7 以“第二个 Mount”做**（type=family + family_id） | v1 就做：Phase 1 须加家庭云会话 + Phase 2 列表双分支 + 向导加家庭云选择器，+2–3 天；且家庭云上传不支持覆盖的差异要进测试 | Phase 1、Phase 2、Phase 5 |
| D3 | kind 字符串 | **`cloud189`** | 用 `"189"`：数字开头 kind 在代码生成/标识符拼接处须逐一排查，风险未知；显示名仍是“天翼云盘”，用户侧无差别 | Phase 0（须先定，否则注册与绑定全返工） |
| D4 | 秒传范围 | 同步上传与手动上传**都走同一秒传路径** | 只手动上传走秒传：同步大文件重复传，代码分两路维护；且断点续传与秒传的共用逻辑要拆 | Phase 4 |
| D5 | 搜索/分享/回收站 | **v1 不做，Phase 7 研究网页版接口** | v1 就要有：Phase 1 前加网页版接口调研（+1–2 天），且分享/回收站接口与 PC 会话的兼容性未验证，可能做不成；搜索是范围搜索而非全局搜索（见 §2.12），须先与用户对齐语义 | Phase 0、Phase 1 |
| D6 | 测试账号 | 免费账号测功能，**大文件/续传密集测试最好有金牌/白金账号**，没有就拆多天 | 没有：大文件测试按 §7.3 拆 4 天，日历 +1 周（相对金牌/白金压到 2 天） | Phase 6 |
| D7 | AGPL 边界 | 确认“只按行为重写、不复制、不依赖” | 不同意：不能开工（本次接入的前提）；若要引入 OpenList 代码或依赖，须先改 ZyDrive 核心的许可证方案 | Phase 0（不开工） |
| D8 | 免费额度文案 | 向导 + 额度耗尽报错都写明 2 GB/天（标注以官方为准） | 不写：用户把额度耗尽当 bug 报上来；文案随时可补，不卡开发 | Phase 5（只卡文案，不卡代码） |
| D9 | 发版形态 | **随 v0.57.0 一次发**（不拆 auth-only 预览版） | 拆两版：v0.57.0 只发登录+浏览、v0.58.0 再发上传同步——多一次发版与验证，用户也早一天用不上完整功能；延期时砍范围（可砍项见 §7.4），不砍版本号 | Phase 6（发版） |
| D10 | Agent 连不上 189 时的退路（取决于 Phase 0 可达性 spike，G4） | 默认退路：**189 任务仅桌面执行**（`RunOn=local`），Agent 侧标“连不上”不报错 | 国内 Agent：须用户有国内服务器并另布 Agent，189 任务指过去；per-mount 代理：须用户有国内出口代理，Agent 侧同样生效；两个备选都要用户侧资源，默认退路不需要 | Phase 0（spike 定结论） |

### 决策记录（2026-12-02，用户“按计划开工”）

用户 2026-12-02 拍板“按计划开工”，即按上表建议值执行；结论如下：

| 编号 | 结论 | 备注 |
|---|---|---|
| D1 | 扫码为主、密码备用 | 按建议 |
| D2 | 家庭云 v1 不做，Phase 7 以第二个 Mount 做 | 按建议 |
| D3 | kind = `cloud189` | 按建议 |
| D4 | 秒传同步与手动上传共用同一路径 | 按建议 |
| D5 | 搜索/分享/回收站 v1 不做，Phase 7 研究网页版接口 | 按建议 |
| D6 | **已确认（2026-12-02）**：用户自己手机号绑定的 189 账号，扫码登录；目前免费，待会充值金牌/白金；充值前免费额度（每天上传 2 GB、单文件 2 GB）仍适用，上传类探针等充值后再跑；大文件/续传密集测试按 §7.3 拆天排期 | 用户已确认 |
| D7 | 确认“只按行为重写、不复制、不依赖”（AGPL 边界） | 按建议；本次开工的前提 |
| D8 | 向导 + 额度耗尽报错都写明 2 GB/天（标注以官方为准） | 按建议 |
| D9 | 随 v0.57.0 一次发（不拆 auth-only 预览版） | 按建议 |
| D10 | **已定（2026-12-02 14:11）**：spike 结论**可用**（§4.5），Agent 可直接跑 189 任务，无需退路；默认退路（仅桌面执行）不启用 | spike 实测见 §4.5 |

---

## 10. 工作量估算

**L（大）**，约 **11–16 个有效工作日**（不含等用户验证与多天拆分的真账号测试；
日历跨度约 2–4 周，取决于 D1–D10 的回复速度与真账号测试排期）。
**第三轮结论：级别仍为 L，但下限 +1 天。** 2026-12-02 修订补上了全部端点与签名细节，
去掉了“逐字段对照调试”的不确定性，但同时确认了三块新增范围
（`idMap` + `resolve` 路径解析层、扫码向导的三个新绑定、5 分钟保活定时器），
两者大致相抵。**本轮新增的净工作量约 +1–1.5 天**：凭证字段链六处改动
（G1，约 0.5 天，含包导出/导入的往返测试）、扫码会话交接 id 与密码登录三字段
（G5，约 0.5 天）、直链/md5/图标/id 稳定性四项实测与回填
（G9/G10/G11，约 0.5 天，分散在 Phase 2/3）；抵掉的部分：保活定时器不做了
（G3，按需刷新省约 0.5 天）、图标与文档是小改动。下限 10→11 天，
上限 15→16 天（多出的 1 天是额度重试标记与可达性 spike 的缓冲）；日历仍为 2–4 周。

理由：

- 认证是最重的一块：两路登录 + 短信二次校验 + 扫码轮询状态机 + 会话换取 +
  刷新写回（还牵出 TokenSource 通用缺口），没有现成 OAuth 流程可复用
  （Drime/Box/OneDrive 都是标准 OAuth，189 全是手写）。但签名与登录参数
  现已逐项核实（§2.2–§2.4 全表），不再是“对照着猜”，调试回合比旧估算少。
- 密码学三件套全手写：RSA 登录加密、AES-ECB 参数加密、HMAC-SHA1 请求签名，
  拼接顺序与参与字段已按源码写死（§2.4），已知向量测试可一次写对。
- 上传三路 + CAS 秒传（torrent + bencode + 10 MB 分片 MD5 + piece SHA-1）
  + 断点续传，相当于把 Drime 的上传复杂度再做一遍，还多一个秒传分支。
  更正：分片不是固定 10 MB，是按文件大小取 10/20/50+ MiB（§2.7），
  且 torrent 伴生文件 v1 不做（省掉 bencode 与 `.cas.torrent` 跟随逻辑）。
- 批量任务是异步状态机（创建→轮询→冲突→处理→完成），同步引擎要的是同步语义，
  中间要包一层阻塞 + 超时 + 冲突映射；且 OpenList 的无限等待不能照搬，
  超时语义要自己定（§2.8）。
- 逆向协议无文档：每个端点都要对照参考实现 + 真账号实测双重确认，
  参考实现本身也在变（#3105 就是三个月前的登录大改，#3341 又改了 CAS 规则）。
- 向导要新增第三种登录流（扫码），不是现有两类分支的简单扩展；
  三个新绑定（请求二维码/轮询一轮/取消）的接口形状已在 Phase 5 定死。
- 对照：MEGA 驱动（同类逆向协议）约 549 行 + 适配器 277 行 + 多轮修复才稳定；
  189 预计驱动本体 1500–2000 行 Go + 向导 + 测试，体量约为 MEGA 的 2–3 倍。
  另有约 200 行是新增的 `resolve` 路径解析层（Drive 同款模式，见 §3.0）。

---

## 附录：参考资料

- OpenList 189pc（行为参考，AGPL-3.0，只读行为、不复制）：
  `https://github.com/OpenListTeam/OpenList/tree/main/drivers/189pc`
  （2026-12-02 修订：已逐行读完快照 main `ef02ff04f740cbf2811d25698e5442d9ddf8d105`
  的 `drivers/189pc` 全 9 个文件；appId 变更提交 `4c39bbe9c228680e2a6f78555175f7f2063d452c`
  （#3105，2026-10-03，作者 naiy_）；189pc 最近相关提交 `b8ab7609`
  （#3341，2026-11-06，CAS 分片规则 + 每日流量错误定型）；分片规则另引
  `pkg/torrent/torrent.go` 的 `CASSliceSize` 与 `pkg/torrent/hash_writer.go` 的
  `SliceMD5FromPieces`）
- OpenList 旧版 189（网页协议，仅作对照，结论：无 189pc 缺的功能；但签名体系
  与分片规则完全不同，不得混抄；`getFileInfo.action` 是 `Stat` 的候选）：
  `https://pkg.go.dev/github.com/OpenListTeam/OpenList/v4/drivers/189`
- gowsp/cloud189（第二参考，含网页版搜索端点；**许可证已核实为 Apache-2.0，
  可作依赖，但默认不引入**）：
  `https://pkg.go.dev/github.com/gowsp/cloud189/pkg/invoker`
  （`pkg/web/req_search.go` 在 pkg.go.dev v0.6.4 可查；GitHub main 的 `pkg/web`
  路径在 2026-12-02 返回 404，疑似 v0.7.0 重组，Phase 7 入口以当日布局为准）
- 免费额度第三方来源（UI 文案仍以官方为准）：2026-09-17 的 189 使用说明
  （免费账号单日上传总上限 2G、单文件最大 2G，黄金 200 GB/天、白金不限量；
  新注册 30 GB 个人云 + 30 GB 家庭云；3 年不登录冻结）；
  掘金 Mac 客户端 FAQ（免费用户单文件最大为 2G）；2020 年网盘横评
  （天翼云盘单日流量 2GB、最大文件 2GB）
- ZyDrive 能力矩阵（新盘接入检查清单）：`docs/provider-capability-matrix.md`
- ZyDrive 验证矩阵（真账号验证记分板）：`docs/verification-matrix.md`
- MEGA 驱动（最近的逆向协议先例）：`internal/storage/providers/mega/mega.go`、
  `internal/storage/providers/mega/adapter_mega.go`
- Drime 驱动（自定义 REST + 分片上传 + 断点续传模式）：
  `internal/storage/providers/drime/drime.go`、`internal/storage/providers/drime/resume.go`
- 驱动模板：`internal/storage/providers/_template/template.go`
- 契约测试：`internal/storage/contracttest/contract.go`

## 修订记录

- 2026-12-02（初稿）：调研与规划；端点级细节标“实施时确认”（未逐行读到 189pc 方法体）。
- 2026-12-02（修订，本次）：逐行读完快照 main `ef02ff04` 的 `drivers/189pc`
  全 9 个文件 + `drivers/189` 全 7 个文件 + `pkg/torrent` 分片规则；
  核实 appId（`9317140619`，提交 `4c39bbe9`，#3105）、gowsp 许可证（Apache-2.0）、
  免费额度（多来源一致 + 驱动内 `UserDayFlowOverLimited` 佐证）、ZyDrive 侧
  接口定义（`internal/storage/provider.go`、`internal/domain/caps.go`、
  `internal/domain/mount.go`、`internal/storage/contracttest/contract.go`、
  `internal/app/accounts.go`、`frontend/src/components/AddMountDialog.tsx`、
  `frontend/src/mygo.ts`）。更正三处错误：① 分片不是固定 10 MB，
  按文件大小取 10/20/50+ MiB；② Provider 边界 ref 是逻辑路径不是 189 id，
  须加 `idMap` + `resolve` 层；③ `SupportsFileProvider` 应为 false（Finder 挂载仅三家）。
  新增：§0.5 路线总览（阶段总表 + Go/No-Go + 日历排期）、§3.0 Ref 语义、
  §7.3 拆天表、D 表“选另一项的后果 / 卡住哪个阶段”两列。
  仍待实测（不得凭本文档臆断）：0 字节文件服务端是否接受；`getFileInfo.action`
  能否用 PC 会话调用；直链是否需会话头；`MaxPathLen`/`IllegalChars` 实测值；
  `getUploadFileStatus.action` 返回的 `size` 字段确切含义。
- 2026-12-02（Phase 2，已完成，见 §5 Phase 2 完成记录）：读路径
  `List`/`Stat`/`OpenRead` + `idMap`/`resolve()` + `QuotaSource`/`Thumber`/
  `DirectURLer` 全部落地并测通（驱动 42 个 mock 测试 + 应用层 7 个测试；
  受影响包全量 480 个全绿，`go test ./internal/...` 全绿；`make lint` 0
  issues）。`Caps.SupportsThumbnail` 已翻 true；Add/TestMount 保存探针已打通。
  偏差 10 项已记进 §5（`getFileInfo` spike 未做；G9/G11 三项实测未出结果；
  `MaxPathLen`/`IllegalChars` 仍空；失效重走两层落地点；直链升级加回环豁免；
  时间解析保持严格；`mountConfig` 接受 `APIBase` 覆盖；`Stat` 末级直返节点；
  `contracttest.Run` 全量未跑；直链不需要会话头已定）。G9/G11 三项实测与
  `getFileInfo` spike、`MaxPathLen`/`IllegalChars` 探针须真账号，已转为
  Phase 6 书面探针（§7.2 新增），不阻塞 Phase 3；若实测与假设不符，回填
  §2.6/§2.9/§3.4。阶段总表 Phase 2 行已标完成；页头状态已更新。未动：版本
  仍 0.56.0，未推送，未 SSH，未用真实账号登录（D6 测试账号仍待 Phase 6 前确认）。
- 2026-12-02（第四轮，能力矩阵逐项对照，用户追加要求）：按
  `docs/provider-capability-matrix.md` §4（新盘接入清单）逐项过 §1 的
  A–G 各表与 §4.1/§4.2/§4.3，对照结果写入 §3.6（能力矩阵逐项对照表）。
  对照后新增进范围的只有两项：① 文件夹删除服务端递归性验证进 Phase 3
  验收（若不递归，驱动内先 List 展开再逐项删，照矩阵 §5.1 的 S3 缺口修法）；
  ② Phase 5 文档同步明确化为能力矩阵表 A–G 加 189 列 + 验证矩阵加 189 列。
  其余逐项确认已覆盖或明确记为 v1 不做：分享三件套/服务端搜索/Delta/
  版本/回收站列表/家庭云/`Presigner`/`SupportsFileProvider`（原因见 §3.6 末尾汇总）。
  Phase 1 自身范围不变（无新增代码）。
- 2026-12-02（Phase 3，已完成，见 §5 Phase 3 完成记录）：写路径
  `Mkdir`/`Rename`/`Delete`/`Upload`/`Copier` 全部落地并测通（驱动新增 27 个
  mock 测试 + `contracttest.Run` 全量 + runner 级 G12 测试；驱动 69 个全绿，
  受影响包全绿，`go test ./internal/...` 全绿；`make lint` 0 issues）。
  `Caps.SupportsServerSideCopy` 已翻 true。G10 mock 级答案：改名用响应 id
  更新 `idMap`（分裂 id 测试证明），移动沿用原 id；G12 定方案 (a) 并落地
  （`storage.ErrNonRetryable` + `fail()` 前 `shouldRetry` 检查）。文件夹删除
  mock 验证为服务端递归；0 字节两路 mock 探针全通。偏差 8 项已记进 §5
  （StreamUpload 的 `fileDataExists` 检查与快照相反、ManageBatchTask 未落地、
  Copy 新 id 取自 `successedFileIdList`、POST replay 缺陷已修、0 字节 commit
  形式、文件夹删除递归性、G12 端到端未补、`casSliceSize` 边界测试期望更正）。
  真账号探针 5 项进 §7.2（G10 稳定性、文件夹删除递归、`successedFileIdList`
  填充、0 字节接受/拒绝、G12 端到端）。阶段总表 Phase 3 行已标完成；页头状态
  已更新。未动：版本仍 0.56.0，未推送，未 SSH，未用真实账号登录（D6 测试账号
  仍待 Phase 6 前确认）。
- 2026-12-02（Phase 4，已完成，见 §5 Phase 4 完成记录）：CAS 秒传
  （`checkTransSecond` → 命中 commit，未命中同一 `uploadFileId` 续传分片）
  + 断点续传（`ResumableUploader`：`ResumeState` 查服务端已传字节、
  `UploadResumable` 只补缺片、SQLite 会话表 + 指纹 + 逐片 MD5 校验）+
  手写最小 bencode torrent（`GenerateTorrent` ↔ `ExtractCASFromTorrent`
  往返）全部落地并测通（驱动新增 15 个 mock 测试；驱动 84 个全绿，受影响
  包全绿，`go test ./internal/...` 26 个包 ok、0 FAIL；`make lint` 0
  issues）。`Caps.SupportsResumableUpload` 已翻 true、`MinPartSize` 设
  `10 << 20`。mock 抓到一个真问题：`GetUploadFileStatusResp` 内嵌的旧版
  `CreateUploadFileResp.UploadFileID` 是 int64，multipart 的 `uploadFileId`
  是字符串，解码失败——已改 `Str` 双形态。偏差 8 项已记进 §5（秒传不经过
  torrent 编解码往返、`size==-1` 流式源仍可秒传、检查失败的回落规则、指纹
  mtime 来源、`getUploadFileStatus` 的 mock 语义、续传提交前重算哈希、
  `ResumeState` 不做逐片校验、G11/G13 无变动）。真账号探针 4 项进 §7.2
  （`getUploadFileStatus` 是否认 multipart 会话、`dataSize`/`size` 字段含
  义、秒传真命中、中断续传真机验证）。阶段总表 Phase 4 行已标完成；页头
  状态已更新。未动：版本仍 0.56.0，未推送，未 SSH，未用真实账号登录（D6
  测试账号仍待 Phase 6 前确认）。
- 2026-12-02（Phase 1，已完成，见 §5 Phase 1 完成记录）：驱动骨架 +
  扫码/密码/刷新三路 + G1 字段链 + scheme B 写回全部落地并测通（驱动 29 个
  mock 测试 + 应用层 6 个测试；受影响包全量 465 个全绿；`make lint` 0
  issues）。决策：Token 写回选方案 B（§4.2 已记理由：189 刷新非标准
  OAuth2 JSON 且轮换状态超出 token 范围，方案 A 回归面大而无收益）。
  偏差 9 项已记进 §5（QR 只返 uuid 不出 PNG；密码登录走专用调用不进
  `AddMountInput`；两面 Caps 旗 Phase 2/3 再翻 true；`idMap`/`resolve`/
  `post` 延后到 Phase 2；保存探针须等 Phase 2 的 `List`；`getSessionForPC`
  只换签名密钥不换 token 对；`SessionUpdate` 键定为 `access_token`；
  `mountCredentials` 实际新增 4 字段）。§0.6 G5 行已同步更正密码登录形态。
  阶段总表 Phase 1 行已标完成；页头状态已更新。未动：版本仍 0.56.0，未推送，
  未 SSH，未用真实账号登录（D6 测试账号仍待 Phase 6 前确认）。
- 2026-12-02（第三轮，完整性审计）：把计划逐项对照真实代码与快照 `ef02ff04`
  重审，补 14 项缺口（§0.6 登记表 G1–G14：MUST 5 / SHOULD 6 / NICE 3）。
  更正两处错误：① §3.2 旧文案“sessionKey/secret 另存 Extra 加密字段”是错的——
  `Extra` 经 `nonSecretConfig` 进 mounts 表 `config_json` 是明文，签名密钥须进
  新增的 `mountCredentials` 字段（加密 blob），只在建驱动时注入内存态 `Extra`
  （§4.1 字段链，六处改动点已列全）；② Phase 1 旧文案“keepAlive 定时器……
  `Close()` 时停”不可实现——`Provider` 没有 `Close`，`setHandle` 从不关闭旧驱动，
  v1 改为按需刷新、不跑驱动内定时器（§4.4）。新增：§4.2a token 分叉、
  §4.5 Agent 可达性 spike、§4.6 账号风险与下线预案、§4.7 启动行为、
  §7.4 完成标准、D9/D10、风险 R15–R19；工作量 10–15 天 → 11–16 天（仍为 L）。
  本轮新增的待实测/spike：Agent 三域名可达性（服务器上跑，须用户批准）；
  刷新两次探针（旧 refreshToken 是否单次有效）；直链寿命量级；列表 md5
  是否总有值；iconOption=5 下四档缩略图哪些有值；改名/移动后 id 是否稳定；
  闲置 24 小时后按需刷新是否救得回来。
- 2026-12-02（Phase 0，已完成基线冻结与决策记录）：用户拍板“按计划开工”。
  快照：`git ls-remote` 查 main 未动，仍为 `ef02ff04f740cbf2811d25698e5442d9ddf8d105`，
  无需重 pin；本地快照 `~/workspace/research_notes/OpenList`（sparse checkout
  `drivers/189pc` + `drivers/189` + `pkg/torrent`；旧的 `/tmp/OpenList` 同为该
  commit，/tmp 易被回收故以 research_notes 为准）。常量逐项核对无漂移（§2.1
  已注）：APP_ID `9317140619`、CLIENT_TYPE `10020`、QR_CLIENT_TYPE `1`、
  VERSION `7.2.4.0`、ACCOUNT_TYPE `02`、CHANNEL_ID `web_cloud.189.cn`、
  DEVICEID、五域名、CAS 分片规则 `CASSliceSize` 均与计划一致；`go.mod`
  确认无 bencode/torrent 依赖。决策 D1–D5、D7–D9 按建议值定（见 §9 决策记录），
  D6 待 Phase 6 前确认、D10 待可达性 spike 结果。版本确认：六处版本文件一致为
  0.56.0，下一版为 v0.57.0（D9：189 随 v0.57.0 一次发）。未完成项：① 可达性
  spike 须用户批准后在服务器 161.153.90.122 上跑三条只读 curl（§4.5），
  不通不进 Phase 1；② 驱动骨架目录 `internal/storage/providers/cloud189/`
  延后到 Phase 1 开始时随驱动代码一起建（Phase 0 不写生产代码）。
- 2026-12-02（Phase 6 发版准备）：D6 已确认——用户自己手机号绑定的 189
  账号，扫码登录，目前免费、待会充值金牌/白金；充值前免费额度（每天上传
  2 GB、单文件 2 GB）仍适用，上传类探针等充值后再跑，大文件/续传密集测试
  按 §7.3 拆天排期。版本号六处一致升 0.57.0（VERSION、version.go、
  version.ts、package.json、package-lock.json 第 3/9 行、mygo.json），六处
  无 0.56.0 残留；`make build` 通过（主 JS 646,519 B，与 Phase 5 持平），
  `make lint` 0 issues，`go test ./internal/...` 26 包 0 FAIL，CLI 自报
  0.57.0；189 驱动 21 个文件、向导 cloud189 接入、qrcode 依赖、能力矩阵/
  验证矩阵 189 列、Mac 清单 v0.57.0 一节均已核实；GitHub head 推前为
  `6fc0dcdb`（v0.56.0）。未生成推送清单、未推送，待用户确认后推。
- 2026-12-04（v0.59.0，真账号驱动修复①：子文件夹 FileNotFound 精度 bug）：真账号先暴露——
  2026-12-02 挂载 159 根目录 21 项能列，`/我的备份` List 报 `res_code: FileNotFound`
  （`parentId=223961239530788512`）；根因是 189 的 `Str.UnmarshalJSON` 把 18 位数字 id
  走 float64 + `%.0f`，超出 2^53 精确整数范围被四舍五入到 32 的倍数（送出的 parentId
  恰好是 32 的倍数就是指纹），服务端查无此文件夹；“我的音乐”能列出 13 项只是其 id
  恰好能被 float64 精确表示，不是子文件夹都通。修法：`Str` 原样保留数字字面量
  （字符串/数字/null 三态，数字不走 float64；`internal/storage/providers/cloud189/errors.go:137`），
  只影响 `Str` 这一处；mock 补测（`TestStrUnmarshal`，18 位真 id 的解码测试）。
  真账号待重验（挂载 159 里点进“我的备份”应能列出）。§7.2 读清单已记该失败与修法。
- 2026-12-04（v0.65.0，真账号驱动修复②：信封形态 InvalidSessionKey 不刷新）：真账号先暴露——
  12-02 扫码登录的挂载 159 在 12-04 启动时首次 probe 直接报 `InvalidSessionKey`，旧驱动
  没跑刷新，挂载落在通用 error 而不是会话过期；根因是服务端对死 sessionKey 回 HTTP 200 +
  错误信封，`doOnce` 见错直接返回，`bodySessionInvalid` 检查在它后面成死代码（OpenList
  参照是先查 body marker 再判错；旧 mock 只覆盖 `res_code` 0 + `res_message` 形态）。
  修法：信封形态也刷新+重放一次（`http.go` 的 `doBase` 先查 marker 再返回错误），刷新失败
  以 `ErrSessionExpired` 冒泡标 `MountAuthExpired`，设置页按钮文案改“重新扫码”
  （`frontend/src/pages/Settings.tsx:1932`）；没加 keepalive 定时器（G3 决议不变）。
  mock 补测（信封形态三测试：`TestSessionInvalidEnvelopeRefreshAndReplay`、
  `TestSessionInvalidEnvelopeDeadRefreshToken`、`TestCloud189ListSessionInvalidEnvelopeRefresh`；
  回退对照：临时改回旧代码，新测试全挂）。真账号待重验（挂载 159 闲置后首次操作应自动恢复；
  验证前不要先重扫码）。§2.3 自动重试段与 §7.2 会话过期检查项已同步更正。
- 2026-12-04（v0.66.0，Phase 6 探针工具 + 三件小事 + 搜索/回收站定案）：用户 2026-12-04 16:38
  拍板五件事的一批交付。探针工具与手册见 Phase 6 段新增（`probe_test.go` +
  `docs/189-phase6-probe-manual.md`，P01–P11 + M01–M04；真账号待 Mac 跑，VM 无凭证；
  大文件类探针待充值确认，充值状态仍未确认）。三件小事：>2 GB 事前拒绝、列表排序三档
  接出、getFileInfo.action spike 结论不接（旧版网页协议，只回下载地址，填不满 Stat，
  且会话体系不通）。搜索定走本地索引（PC 协议无全局服务端搜索端点；189 已接通用本地
  索引，零代码；重开条件见 Phase 7 搜索项）。回收站停做（PC 协议无列表/还原端点，
  网页版端点路径查不到不可猜；重开条件见 Phase 7 回收站项）。家庭云用户定做、免费功能，
  实施向 v0.67.0（账号有无家庭云空间 VM 上无法确认，Mac 清单第 0 步先确认）。
  另三处文档顺手修了：验证矩阵 §2 按正表重数（✅ 35/⚠️ 72/❌ 31/— 52）+ 容量格按
  2026-12-02 真账号证据升档 ✅（36/71/31/52，天翼云盘 ✅ 2）；能力矩阵 §5.1 拆行
  （同步上传已修 v0.49.0、挂载写回仍未修）；本计划稿补记 v0.59.0/v0.65.0 两次真账号修复。
  版本六处一致升 0.66.0；`make lint` 0 issues、`tsc -b` 0 错误、构建通过、
  `go test ./...` 全过。未推送，待用户确认后推。
