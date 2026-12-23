# 去 mygo：Swift 壳 + Go 核心计划

> 2026-12-23 用户批准做计划并开始。状态：原型阶段（本批交付计划 + 真跑通的最小原型），
> 现有 mygo 桌面生产路径不动、不升版本、不推送。

## 1. 背景与目标

- 桌面现用 mygo v0.10.0。Go 侧只有一个文件 import mygo（`cmd/desktop/mygo.go`，373 行），
  前端用 `mygo-runtime` + 生成的 `frontend/src/mygo.ts`，`DesktopService` 现有 **205 个方法**
  （`internal/app/bind.go`，2026-12-23 实测 `grep -c`）。
- 桌面已四次同签名 SIGTRAP 崩溃（故障线程 JSC Heap Collector，根因推测 Go runtime 与
  JavaScriptCore 信号机制相互作用，未证）。Go 与 WKWebView 同进程是嫌疑面；拆进程后
  Go 核心不再与 JSC 共处一个进程，该类崩溃在结构上消失（壳崩溃不丢核心状态，核心崩溃壳可拉起）。
- File Provider 已是「Swift 扩展 + Go daemon」模式，Agent 已是 Go HTTP 服务，
  本计划把桌面也收敛到同一模式：**Swift 壳（窗口/WKWebView/托盘/菜单/对话框/拖拽）
  + Go 核心进程（本地 HTTP 接口）**。
- 同一前端、同一接口以后可部署网页版：核心上服务器、浏览器访问；挂载/本地文件夹/托盘等
  本地功能网页版降级隐藏（§8 只设计不实现）。

命名（本批已落地）：

| 件 | 路径 | 说明 |
|---|---|---|
| Go 核心入口 | `cmd/core/`（二进制 `zydrive-core`） | 无窗口组装 + 本地接口服务 |
| 接口层 | `internal/coreserver/` | RPC 反射分发、SSE 事件、静态前端、预览代理、鉴权 |
| Swift 壳 | `ZyDriveShell/`（`main.swift` + `build.sh`） | 独立构建目标，不进现有打包链 |
| 计划 | `docs/swift-shell-plan.md`（本文） | |

## 2. 现状盘点：mygo 用到的全部能力 → Swift 实现方式

`cmd/desktop/mygo.go` 实际用到的 mygo 能力逐项对应：

| # | mygo 能力（现状） | Swift 壳实现 | 原型 |
|---|---|---|---|
| 1 | `SetFrontend` + `mygo://localhost/` 托管 dist | 核心 HTTP 托管 dist，壳加载 `http://127.0.0.1:<port>/` | ✅ |
| 2 | `Bind(DesktopService)` + 生成 `mygo.ts`（205 方法） | 核心反射 RPC `POST /api/rpc`；壳注入 `globalThis.mygo` 桥，前端零改动 | ✅ |
| 3 | 事件 `zydrive:app-event`（EventBus 转发） | 核心 SSE `GET /api/events`，桥分发给 `on()` 监听者 | ✅ |
| 4 | 事件 `zydrive:exit-request`（退出确认） | 壳关窗/退出时 `POST /api/shell-event`，核心经 SSE 广播同名事件 | ✅ 通道；退出确认完整流程阶段 2 |
| 5 | 窗口（1280×800、min 960×600、StateKey 记位置） | `NSWindow` + `setFrameAutosaveName` | ✅（尺寸/位置记忆） |
| 6 | 红叉拦截 `OnClose` + `OnBeforeQuit` | `windowShouldClose` 拦截隐藏窗口；`applicationShouldTerminate` 阶段 2 接退出确认 | ✅ 关窗不退 |
| 7 | 菜单（App/文件/编辑/视图/窗口，含 reload/devtools/缩放/全屏 role） | `NSMenu` 手写；编辑菜单走 responder chain；缩放调 `webView.pageZoom`；devtools 开 `developerExtrasEnabled`（仅调试构建） | ⚠️ 原型只有 App 菜单最小版，完整菜单阶段 2 |
| 8 | 托盘（图标 only、菜单 显示主窗口/退出） | `NSStatusItem` + `NSMenu` | ✅ |
| 9 | Dock 图标 `Dock.SetIcon` | app bundle `AppIcon.icns`（打包期），运行时 `NSApp.applicationIconImage` 兜底 | ⚠️ 原型裸二进制无 bundle，阶段 3 |
| 10 | 开机自启 `OpenAtLogin/SetOpenAtLogin` | LaunchAgent plist（与 fpdaemon 同路线，ad-hoc 可用；SMAppService 自签不可靠不用） | 阶段 2 |
| 11 | 文件/文件夹选择 `Dialog.Open`（PickFiles/PickFolders hook） | 核心→壳反向回调：SSE `shell:pick` + 壳 `NSOpenPanel` + `POST /api/shell-result` | 阶段 2（通道设计见 §4.4） |
| 12 | 自定义协议 `zydrive-preview://` 预览代理 | `WKURLSchemeHandler` 转发到核心 `GET /api/preview/...` | ✅ |
| 13 | 文件拖放 `onFileDrop`（真实本地路径） | `WKWebView` 子类 `performDragOperation` 取 file URL + 坐标，桥派发 `mygo:file-drop` | ✅ 基础版 |
| 14 | `isMyGo()` 守卫（拖拽/本地功能可用性判断） | 桥存在即 true，语义不变；网页版无桥自动降级 | ✅ |
| 15 | `currentWindow`（minimize/maximize/close/setTitle 等） | 桥 `window.*` 转 `webkit.messageHandlers.shell` | ⚠️ 原型实现 close/minimize/zoom/title，余阶段 2 |
| 16 | `locale/dir/preferences/windowActive` 及变更事件 | 桥注入静态值 + `NSApp` 激活通知派发 `mygo:window-active` | ⚠️ 原型静态值 |
| 17 | `Channel`（流式通道） | 前端未用（实测无引用）；需要时用 WebSocket 或分块 SSE | 不做 |
| 18 | `WebViewAvailable` + dev shell 回退 | 核心本身就是 HTTP 服务，浏览器打开即 dev shell，不再需要回退分支 | ✅ 结构消失 |
| 19 | `MYGO_GENERATE` 生成 TS 客户端 | 不再生成：`mygo.ts` 类型保留手写维护或由 Go 类型反射生成（阶段 2 定，见 §4.1） | 阶段 2 |
| 20 | 退出清理（mpv/挂载刷盘/缓存清理在 main 尾部） | 核心收 SIGTERM 自行清理；壳退出先发 `POST /api/shutdown` 等核心落盘再退 | ⚠️ 原型 SIGTERM，完整握手阶段 2 |

前端对 mygo 的直接依赖面（实测）：`mygo.ts`（生成）+ 84 处 import（多为生成的
`DesktopService`），直接 import `mygo-runtime` 的只有 `isMyGo/onFileDrop/event`
（FileBrowser/App/AddMountDialog/DualPane/toolbar）。桥保持 `globalThis.mygo`
同名同形，这 84 处一行不用改。

## 3. 进程模型

```
┌─ ZyDrive.app ─────────────────────────────────────────────┐
│ Swift 壳 (Contents/MacOS/ZyDrive)                          │
│   NSWindow+WKWebView ──注入桥──▶ globalThis.mygo           │
│   NSStatusItem 托盘 / NSMenu / NSOpenPanel / 拖拽          │
│        │ 拉起/守护                    ▲ SSE 事件            │
│        ▼                              │                    │
│ Go 核心 zydrive-core (Contents/Helpers/)                   │
│   127.0.0.1:<随机端口>  /api/rpc /api/events /api/preview  │
│   DesktopService(205) + EventBus + 传输 worker + 同步引擎   │
│        │ 同配置目录 ~/.config/zy-drive (SQLite WAL)         │
│ fpdaemon (LaunchAgent, 现有) ── File Provider 扩展 (appex) │
└────────────────────────────────────────────────────────────┘
```

- **壳拉起核心**：壳生成随机 token，经环境变量 `ZYDRIVE_CORE_TOKEN` 传给核心；
  核心绑定 `127.0.0.1:0` 随机端口，stdout 打一行 `ZYCORE_READY {"addr":...}`，
  壳读到后加载页面。token 不落盘、不进 argv（argv 全机可见）。
- **守护与崩溃恢复**：壳监听核心进程退出；非主动退出时自动拉起（退避 1s→30s，
  连续失败停拉并弹窗报错，不无限循环），页面自动重连 SSE/RPC（前端现有轮询兜底）。
  核心崩溃不丢数据：状态全在 SQLite，传输/同步有中断恢复（现有机制）。
- **关窗不退**：红叉隐藏窗口，托盘/Dock 点击重开；真正退出走托盘「退出」/Cmd+Q，
  先经退出确认流程（§2 #4/#6），再通知核心落盘退出。
- **与 fpdaemon 关系**：**不合并**。fpdaemon 是登录项常驻（桌面关了挂载照常），
  核心是壳的子进程（随壳生死）；两者同库 WAL 并发、token 写回跨进程锁已有。
  核心内的 `InitFileProvider` 维持现状逻辑：helper 在跑则不启内嵌，只读状态。
  远期若核心也常驻化，再评估合并，本计划不预支。
- **单实例**：壳启动时查已有实例（bundle id / 锁文件），有则激活旧窗口退出新进程，
  避免双核心同库写。原型阶段用锁文件，阶段 3 随 bundle 用
  `NSRunningApplication` 按 bundle id 判断。

## 4. 接口层设计

### 4.1 RPC：205 方法转 HTTP

不逐个手写端点。`internal/coreserver` 用反射分发 `DesktopService` 全部导出方法：

```
POST /api/rpc
Authorization: Bearer <token>
{"method":"DesktopService.ListMounts","args":[...]}
→ 200 {"result": <JSON>}          // 无返回值方法 result=null
→ 200 {"error":"<人类文案>"}       // 方法返回 error 时（与 mygo bind 抛错语义一致）
→ 400/401/404 协议层错误
```

- 方法名与 mygo bind 完全一致（`DesktopService.Xxx`），参数为位置参数数组，
  与生成客户端 `bind(method, (...a)=>[args])` 的形状对齐，前端零改动。
- `context.Context` 首参由分发器注入请求 ctx（取消随 HTTP 连接断开传播）；
  其余参数 JSON 解码到方法签名类型；返回值 `(T, error)` / `(error)` / `(T)` / `()`
  四种形状全覆盖（205 方法实测均属此列，原型单测枚举验证）。
- 桥侧 `callWith(method, args)` = `fetch('/api/rpc')`，error 时抛 `Error`
  （`name='CallError'`，与 mygo-runtime `isCallError` 语义一致）。
- 类型客户端：`frontend/src/mygo.ts` 的类型部分保留；绑定部分改为手写薄封装
  （或脚本从 Go 签名生成，与现生成物同形）。阶段 2 定生成方式，在此之前
  mygo 版与壳版共用同一份 `mygo.ts`（桥兼容），不分叉。
- 大参数/大返回（如文本预览、base64 图）走 JSON 与现状一致；真正的字节流
  （文件下载、预览媒体）不走 RPC，走 §4.3 专用通道。

### 4.2 事件推送：SSE（不用 WebSocket）

`GET /api/events`（`Authorization` 头；`EventSource` 不能带头，桥用
`fetch` 流式读或 token 查询参——原型用查询参 + 回环限定，阶段 2 换 fetch 流）：

```
event: zydrive:app-event
data: {"type":"browse.refreshed",...}

event: zydrive:exit-request
data: {}
```

- EventBus 每订阅者一通道，慢消费者丢弃（现有语义不变）。
- 选 SSE 不选 WebSocket：单向推送足够、断线自动重连、与 Agent 现有 SSE 一致、
  网页版过反代友好。双向需求只有壳回调（§4.4），用普通 POST 解决。
- 心跳注释行 25s 防中间层断连；桥断线指数退避重连。

### 4.3 特殊通道

| 通道 | 设计 |
|---|---|
| 预览媒体 | `zydrive-preview://` scheme handler（壳）转发核心 `/api/preview/*`（现有 `PreviewHandler` 原样挂载）；网页版改写为相对路径 `/api/preview/*`（前端 PreviewURL 结果在核心侧按部署模式生成） |
| 文件下载到本地 | 现状走 Go 侧写盘（Download 方法），不变；网页版需浏览器下载通道（`GET /api/download?...` 流式 + Content-Disposition），阶段 4 设计 |
| 上传（本地路径） | 桌面版传路径数组给核心读盘（现状 UploadFiles），不变；网页版浏览器选文件走 multipart `POST /api/upload`，阶段 4 |
| 拖拽进 | 壳原生拖放取真实路径派发 `mygo:file-drop {paths,x,y}`（与 mygo 同形） |
| 拖拽出（拖到 Finder） | 现状前端未实现；需要时壳 `NSDraggingSession` + 文件 promise，阶段 3 评估 |
| 剪贴板 | WKWebView DOM clipboard 基本可用；图片/文件剪贴板需壳桥 `shell:clipboard`，出现需求再加 |
| 打开外部链接/系统应用 | 现状 Go 侧 `open` 命令类方法不变；壳拦截 `target=_blank` 导航转 `NSWorkspace.open` |

### 4.4 核心→壳反向回调（对话框等）

核心需要壳做原生 UI 时（PickFiles/PickFolders、未来通知/徽标）：

1. 核心经 SSE 发 `event: shell:pick-files` `data: {"id":"<uuid>","multiple":true}`；
2. 壳弹 `NSOpenPanel`，结果 `POST /api/shell-result {"id":...,"paths":[...]}`；
3. 核心侧 hook 阻塞等结果（带 ctx 取消与超时）。

原型未接（PickFiles 在原型核心返回明确错误文案），阶段 2 落地。
网页版无壳：这些方法返回「网页版不支持，请用桌面版」或走浏览器文件选择降级。

### 4.5 鉴权（本地）

- 仅绑 `127.0.0.1` 随机端口；每启动随机 256-bit token，壳经环境变量传核心、
  经桥注入页面（页面同源，token 不进 URL、不落盘）。
- `/api/*` 全查 `Authorization: Bearer`（SSE 查询参为原型例外，见 §4.2）；
  静态 dist 不查（无敏感内容），但页面内 token 只有壳注入的那份。
- 防 DNS rebinding：校验 `Host` 为 `127.0.0.1:<port>`；不设 CORS 头（同源不需要），
  跨源请求浏览器侧自然被拦。
- 这套只防本机其他进程/网页顺手打接口，不防同用户恶意进程（与 fpapi 现有模型一致）。

## 5. 打包签名链路

- 目标形态：`ZyDrive.app/Contents/MacOS/ZyDrive`（Swift 壳主程序）+
  `Contents/Helpers/zydrive-core` + `Contents/Helpers/zydrive-fpdaemon` +
  `Contents/PlugIns/*.appex` + `Contents/Resources/frontend/dist` + 图标。
  壳与 appex 同 Xcode 工程（`ZyDriveFileProvider.xcodeproj` 扩 target）或
  swiftc 脚本组装（原型路线）；无付费账号、ad-hoc/自签路线不变。
- 签名顺序内层先：appex（entitlements）→ fpdaemon → core → 壳 → app，
  **禁止只 `codesign --deep`**（会丢 appex entitlements，2026-12-17 教训），
  `scripts/package-macos.sh` 改造时保留分层签名与校验。
- 壳 entitlements：app-sandbox **不开**（要拉起核心子进程、读用户文件路径、
  与现桌面一致）；hardened runtime 开（ad-hoc 下不强制，留公证后路）。
- 更新：现有 GitHub Release 整包替换路线不变；核心/壳/fpdaemon 版本同包同版，
  壳启动校验核心 `--version` 与自身一致，不一致拒绝拉起并报错（防半更新）。
- 原型期：裸二进制 + 脚本组装最小 .app（Info.plist + 图标），不进正式打包链。

## 6. 分阶段里程碑与验收

| 阶段 | 内容 | 验收 |
|---|---|---|
| **0 原型（本批）** | 计划本文；`cmd/core` + `internal/coreserver`（RPC/SSE/静态/预览/鉴权）；Swift 壳（窗口/托盘/桥/拖放/scheme）；编译机真跑 | 前端渲染真实数据（挂载列表等 ≥3 接口）、托盘菜单可用、关窗不退托盘重开、日志/接口证据 |
| 1 接口补全 | 205 方法全量回归（反射分发单测枚举 + 前端逐页点验清单）；`mygo.ts` 生成方式定版；SSE 鉴权换 fetch 流 | 前端每页功能与 mygo 版一致，清单逐项过 |
| 2 壳补全 | 完整菜单、退出确认全流程、PickFiles/PickFolders 回调、开机自启 LaunchAgent、单实例、核心守护拉起+退避、关机/登出放行 | 与 mygo 版行为对照表逐项过；杀核心自动恢复；退出确认不丢脏文件 |
| 3 打包切换 | package-macos.sh 换壳组装、分层签名、图标/bundle、升级半更新防护；编译机+使用机（macOS 26）双机验证；Gatekeeper 放行流程不变 | 整包安装、挂载扩展注册不丢、Finder 三盘在、冷启动到可交互计时不劣于 mygo 版 |
| 4 网页版（可选，另行批准） | §8 设计落地：多用户鉴权、浏览器上传/下载通道、本地功能降级 | 自部署单用户先行，对外服务另议 |
| 5 退役 mygo | 删 `cmd/desktop/mygo.go`、mygo 依赖与生成链；dev shell 由核心 HTTP 替代 | `go.mod` 无 mygo；全量测试过 |

每阶段独立可停：阶段 0–2 期间 mygo 版始终是生产路径，壳版并行验证；
阶段 3 切换后 mygo 版保留一个大版本周期可切回（§7）。

## 7. 风险与回滚

| 风险 | 应对 |
|---|---|
| WKWebView 细节差异（拖拽坐标、下载、剪贴板、字体渲染） | 阶段 1/2 逐页点验清单；桥保持 mygo 同形，差异收敛在壳 |
| RPC 反射分发性能/类型边角（大 JSON、nil 切片语义） | 单测枚举 205 方法签名形状；nil→`null` 与 mygo 现状一致，前端已适应 |
| 双进程同库（核心+fpdaemon）写竞争 | WAL+busy_timeout+token 跨进程锁已有；核心不启内嵌 FP（helper 在跑时） |
| 核心被杀/崩溃页面假死 | 壳守护拉起+退避；桥 RPC 失败抛错走现有 Toast，不静默 |
| ad-hoc 签名下壳拉起子进程被 Gatekeeper/隔离属性拦 | 阶段 3 使用机干净验证；脚本安装路线（无 quarantine）不变 |
| 崩溃根因未证，换壳后仍崩 | 结构上 Go 与 JSC 已分进程；壳若仍崩则问题在 WebKit 本身，证据面更干净；仪器化保留 |
| 回滚 | 阶段 3 前随时停，生产不受影响；切换后保留 mygo 版构建目标一个大版本，配置/DB 格式不变，切回零迁移 |

## 8. 网页版预留（只设计，不实现）

- 形态：核心部署服务器（Docker/二进制），反代 HTTPS，浏览器访问同一前端；
  接口即 `/api/rpc` + `/api/events`，前端靠 `isMyGo()` 无桥自动隐藏本地功能
  （拖拽上传文案、挂载开关、本地文件夹、托盘相关设置）。
- 必须新增：浏览器上传（multipart 分片）、浏览器下载（流式）、预览 URL 相对化。
- **多用户鉴权与 token 托管信任边界（单独成节，重点）**：
  - 桌面版信任模型：token 在用户自己机器、加密存本地，主密钥不出机。
  - 网页版若对外提供服务：用户全部网盘 refresh token 托管在运营者服务器，
    服务器被攻破 = 全部用户全部网盘失守；且运营者技术上可读用户文件。
    这是与桌面版完全不同的信任等级，必须：每用户独立主密钥（口令派生、
    服务端不存明文）、会话鉴权（OIDC/密码+2FA）、审计日志、数据驻留与
    隐私政策、删除账号真删 token。**自部署单用户**（自己服务器自己用）
    风险等同 Agent 现状，可先行；**对外多用户服务须用户另行拍板**，本计划不预支。
  - Agent 已是「服务器持有 token」的先例，但那是用户自有服务器；
    网页版对外是运营者服务器，性质不同，不可类推。

## 9. 本批原型完成度与偏差（2026-12-23）

已落地：本文计划；`cmd/core` + `internal/coreserver`（反射 RPC 覆盖全部
205 方法、SSE、静态 dist、预览代理、回环 token 鉴权，单测枚举方法形状）；
`ZyDriveShell/` Swift 壳（窗口/托盘/桥/原生拖放/preview scheme/关窗隐藏）。
编译机实测（真实配置副本 + `--no-fp --no-mount-restore`，不跑同步）：
壳拉起核心、页面加载渲染真实导航，页内探针 `isMyGo=true`、
ListMounts/AgentStatus/ListSyncJobs 三接口真实数据返回，托盘已安装。
原型刻意未做：完整菜单、退出确认全流程、PickFiles 回调、开机自启、
单实例、正式 bundle 打包、核心崩溃自动拉起（§6 阶段 1–3）。
偏差：SSE token 走查询参（§4.2 已注明阶段 2 换 fetch 流）；
`cmd/core` 只带 public 版 pro stub，pro 构建接线阶段 3 补。

## 10. 阶段 1+2 状态（2026-12-23）

阶段 1 接口补全：
- 205 方法逐页点验清单：`docs/swift-shell-checklist.md`（27 节逐页、
  附录全量索引）。脚本化核对：Go 205 = mygo.ts 205，差集双向 0、
  参数个数逐一一致；api 层覆盖 203/205，前端实际调用 198/205，
  未用 7 个已列明。只读 71 / 写 127 / 特殊通道 7。
- 契约单测锁方法集：`TestMethodSetMatchesGeneratedClient`
  （Go 方法集 vs mygo.ts 条目集相等），加既有签名形状枚举单测。
- mygo.ts 生成方式定版：阶段 1-4 保留 `mygo generate` 生成物
  （类型 + bind），壳桥满足其运行时（globalThis.mygo 同形），
  前端 84 处 import 零改动；阶段 5 退役 mygo 时把 bind/event
  换本地薄封装、类型部分保留。取舍：现在手写 3808 行类型是
  纯风险，生成物与 Go 签名同源且有契约单测防漂移。
- SSE token 查询参已去掉：桥改 fetch-stream + Authorization 头，
  核心鉴权只认头（`TestQueryTokenRejected` 锁）。
- 特殊通道落地：PickFiles/PickFolders/OpenAtLogin 走核心
  shell broker（SSE `shell:*` → 桥 → NSOpenPanel/LaunchAgent →
  POST /api/shell-result，`internal/coreserver/shell.go`）；
  拖放路径、预览 scheme（含 Range 转发）、剪贴板
  （navigator.clipboard 失败回退 NSPasteboard）壳侧已接；
  上传/下载仍走既有 RPC 路径方法，不变。
- 本地核心冒烟（空配置）：12 个只读探针方法真实返回、
  /api/exit-state 形状正确、查询参 token 401。

阶段 2 壳补全（ZyDriveShell/main.swift 重写，839 行）：
- 完整菜单（App/文件/编辑/视图/窗口/帮助）、视图缩放/全屏、
  外链转系统浏览器、帮助打开日志文件夹。
- 退出确认全流程：Cmd+Q/托盘/系统登出 → 页面脏文件对话框
  （既有）→ 决策经 shell:exit-decision 回壳；5 秒无决策走
  原生兜底弹窗，数据来自 /api/exit-state（脏/打开文件 +
  运行中同步任务 + 活跃传输，`App.ExitSummary`）。
- 开机自启：LaunchAgent `com.luckzk.zy-drive.shell`
  （与 fpdaemon 同路线），设置页开关经 broker 真读写。
- 单实例：flock 锁文件 + 分布式通知激活旧窗口。
- 核心守护：崩溃退避 1s→30s 自动拉起，连续 5 次失败弹窗；
  拉起成功重置计数，页面随新端口重载。
- 关窗隐藏/托盘/Dock 重开；托盘彩色云朵非模板；Dock 图标
  只用包内 icns，运行时不设置。
- 关于页/关于弹窗显示「Swift 壳 + 版本」构建标识
  （桥注入 __zyShell，mygo 版不显示）。
- 组装脚本 `ZyDriveShell/package.sh`：以现有包为底换壳+core、
  分层签名（appex entitlements 保留）、禁只 --deep。

编译机完整包实测（2026-12-23，用户放行后）：
- 组装：以生产包为底换壳+core+新 dist，分层签名
  `codesign --verify --deep --strict` 过，appex
  entitlements（app-sandbox/application-groups/
  network.client）保留；pluginkit 生产扩展注册在
  （0.73.0，启用），CloudStorage 三盘条目在。
  产物留编译机 `~/zydrive-fp-build/shell-stage2/ZyDriveShell.app`
  供用户 GUI 点验，未装进 /Applications。
- 真实配置副本（--no-fp --no-mount-restore，不跑同步）：
  页面渲染真实数据，探针 isMyGo/壳标识/ListMounts/
  AgentStatus（2 台在线）/ListSyncJobs/GetVersions 通；
  安全只读探针 53 个全跑 50 OK、3 业务报错形状通
  （见清单）；/api/exit-state 全零形状正确；
  开机自启开关经 broker 真读写 LaunchAgent 并恢复原状。
- 单实例：第二实例立即退出并通知旧实例显示窗口。
  核心强杀（kill -9）：1s 退避自动拉起、页面重载探针通。
  与 fpdaemon 不双跑（生产 fpdaemon 单实例，壳版 core
  只管界面接口），挂载三盘不受影响。
- 退出耗时：修复前 core（SSE 长连接堵 Shutdown）退出
  16.4s（5s 页面决策兜底 + 10s 关停超时）；换修复版
  core 后仍 5.8s——核心已干净退出但壳 quitWaitingDecision
  状态下把干净退出当崩溃重启了一次、等满 5s 兜底。
  壳侧已修（等待决策时 core status=0 退出即终止壳），
  重测退出 0.4s 干净完成。
- 冷启动：壳版真实配置副本启动到页面探针通 1.1–2.1s
  （含 3 个 RPC 真实返回，盘列表异步加载中），空配置
  0.5s；mygo 版空配置进程起+日志初始化 0.5s（无页面
  探针钩子，窗口渲染未仪器化，两者口径不同只作参考，
  壳版不劣于 mygo 版的结论待阶段 3 同口径复测）。
- 未验：关窗隐藏/托盘/Dock 重开与菜单点击（SSH 无辅助
  访问权限，代码路径+日志证据，用户 GUI 点验）；
  写操作 127 个按清单留用户逐页点验。
- 清理：测试配置副本、原型 config-copy、中转临时服务
  已删；生产 fpdaemon/扩展/三盘条目/LaunchAgent 恢复
  确认（生产桌面测前测后均未运行）。

阶段 3 前置：package-macos.sh 正式换壳、pro 构建接线
（cmd/core 现 public stub）、双机（macOS 14/26）验证、
Gatekeeper 放行流程、冷启动同口径对照、appex 版本
与 app 版本对齐（现继承生产包 0.73.0）。

## 11. 阶段 3 代码侧状态（2026-12-23，编译机不在）

代码侧已落地，双机验证待编译机/使用机：

- **打包换壳**：`scripts/package-macos.sh` 默认 `--shell=swift`
  （Swift 壳 + zydrive-core + fpdaemon + appex），`--shell=mygo`
  切回旧包；扩展/小助手/桥改 swiftc 直编（与 CI 同路线，不再
  依赖 Xcode scheme）；分层签名内层先签；`--dry-run` Linux 可
  校验参数/文件/图标并打印计划。CI `release-macos.yml` 组装步
  统一走该脚本，手动触发可选 `shell=swift` 试打包，tag 触发
  默认仍 mygo——双机验证过后改默认。
- **版本同包校验**：打包时核 app/appex Info.plist、core、
  fpdaemon 版本全等于 VERSION（appex 不再继承旧版）；壳运行时
  核 core 版本，不一致弹窗拒绝加载（防半更新）。
- **pro 接线**：`cmd/core/pro_license.go`（build tag `pro`）与
  桌面同口径适配私有 license 客户端；打包 `--pro` 给 core/
  desktop 带 `-tags pro`。本地以 replace 指向
  `~/workspace/zy-drive-pro` 验证 core pro 版 Linux+darwin/arm64
  编译过、--version 正常；私有仓库 CI 仍打 mygo 桌面，换壳后
  需同步改其 workflow（未推送私有仓库，待用户/下批）。
  fpdaemon 仍未接 license（helper 权益 B 期既有项，不在本批）。
- **冷启动同口径仪器化**：`ZYDRIVE_COLD_START_PROBE=1` 开启，
  两壳同形日志行落同一 desktop.log：
  `[cold-start] shell=swift|mygo stage=process-start|window-created|core-ready|page-loaded|first-rpc elapsed_ms=N`。
  t0 为壳进程启动（Swift 壳经 env 传 core）；first-rpc 为前端
  探针（?coldstart=1）GetVersions 到达 Go 的时刻。本地冒烟：
  core-ready 约 0.1s（空配置、Linux，仅证链路通）。
- **写操作自动化**：127 写方法中 79 成功隔离真跑（本地盘/
  假凭证/mock）、46 仅错误形状、2 完全用户点验；48 个真实
  成功路径仍需点验，步骤在清单阶段 3 节。参数解码/个数错误
  改 HTTP 400（桥保留错误文案抛 CallError）。
- **安装/Gatekeeper**：`install-macos.sh` 加包结构校验（主程序/
  appex/fpdaemon 缺件停住、打印 app/appex 版本、认 Swift 壳包
  与旧包）；`docs/macos-install.md` 加新包结构说明，放行流程
  不变（整包一次放行，内部组件不逐个放行）。

待编译机/双机验证清单（阶段 3 验收，计划 §6）：
1. 编译机 `bash scripts/package-macos.sh --adhoc` 出 Swift 壳包，
   签名 verify、pluginkit 扩展注册、CloudStorage 三盘在。
2. 装 /Applications 冷启动：页面/托盘/菜单/关窗重开/退出确认
   GUI 点验；写操作按清单逐页点验。
3. 使用机（macOS 26）干净安装 + Gatekeeper 放行全流程。
4. 冷启动同口径对照：同机同配置分别以
   `ZYDRIVE_COLD_START_PROBE=1` 启动 Swift 壳包与 mygo 包，
   对 desktop.log 的 first-rpc elapsed_ms（各 3 次取中位）。
5. CI 手动触发 shell=swift 试打包 artifact 验证。
6. 过后：CI tag 默认改 swift、私有 pro workflow 换壳。

### 阶段 3 编译机验证结果（2026-12-23，macbook-pro-zkiss macOS 14.8.7）

- **打包**：`package-macos.sh --adhoc --skip-frontend` 出 Swift 壳包，
  main.swift/appex/小助手/桥 swiftc 直编过（本批新改 main.swift
  首次编译即过），分层签名 verify 过、appex entitlements 在，
  版本同包校验 app/appex/core/fpdaemon 全等。编译机无 Go/mygo/
  Node：core/fpdaemon 为 VM 交叉编译经 s22871 中转分片同步
  （哈希核对），脚本 go 步骤以预编译二进制垫片满足；CI 为真
  go build。途中修两处脚本 bug：build.sh 相对输出路径、
  package-macos.sh swiftc 未带 clt-fix `-resource-dir`。
- **安装/扩展**：装 /Applications（旧 0.73.6 已备份可回滚），
  pluginkit 扩展 0.73.0→0.73.7，CloudStorage 三盘
  （hub@inc.mba、sp@sdyun、zk-dropbox）都在，fpdaemon 单实例
  自动升版重启。页面 page-loaded + first-rpc 证渲染链路；
  无辅助权限，托盘/菜单/关窗重开 GUI 点击留用户点验
  （代码路径已核：windowShouldClose 隐藏、reopen 显示、
  applicationShouldTerminate 走退出确认）。退出（AppleScript
  quit 触发确认流）壳+core 干净退出、fpdaemon 常驻；
  核心 kill -9 后自动拉起；重复 open 不双跑。
- **阻断项发现并已修**：core 是 Helpers/ 子进程，
  NSFileProviderManager domain 注册/列举/注销在 core 里报
  「找不到有效文件提供者 (null)」（存量 domain 不受影响，
  但新开启挂载必失败）。修复：domain 操作经 shell broker
  （shell:fp-domain）交壳主进程执行，core 启动 re-register
  改异步等页面 SSE 连接。修后重打包重装：re-register 无
  报错、三盘在。
- **冷启动同口径**（同机同配置，t0=壳进程启动，first-rpc
  中位，各 3 次）：Swift 壳修复前 1028ms（FP init 阻塞
  core-ready），修复后 **347ms**；mygo 包 **332ms**。基本持平。
- **发版**：升 0.73.8，CI tag 默认改 swift（手动可选 mygo
  回滚），Release 说明标注 Swift 壳首发 + 回滚方式。
  使用机 macOS 26 干净安装/Gatekeeper、GUI 点验、写操作
  48 个真实成功路径仍待用户验证；私有 pro workflow 换壳
  不在本批。
