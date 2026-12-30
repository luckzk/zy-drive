# ZyDriveFileProvider：Apple File Provider 扩展 + 小助手

ZyDrive 的 Finder 挂载组件（架构 `docs/file-provider-architecture.md`、
实施计划 `docs/file-provider-implementation-plan.md` WP-06/07/08）。
形态：薄 Swift `NSFileProviderReplicatedExtension`（`.appex`）+
命令行小助手，扩展只调 Go daemon 的回环 HTTP（控制面）与共享容器
暂存文件（数据面）；扩展内无云 API 地址、无 OAuth、无云 token。

> **状态：2026-12-17 已在用户 Mac（macOS 14.8.7、CLT Swift 6.0.3、
> SDK 15.2）用 swiftc 手工编译通过**（扩展+小助手均 arm64、
> macOS 14 目标；appex 组装 + ad-hoc 签名 + codesign --verify 过；
> 无宿主 app 时 pluginkit 未发现，预期内）。未真机运行验证，
> M0 干净机七项未做。编译期定的 API 结论已回填文末清单。
> 注：该 Mac 的 CLT 有残留旧 modulemap 致 swiftc 全挂，绕法是
> APFS 克隆一份工具链资源目录删残留文件后 -resource-dir 指过去，
> 未改系统文件；装 Xcode 16.2 后此绕法可弃。

## 目录

```
ZyDriveFileProvider/
├── Shared/                 扩展与小助手共用
│   ├── DTO.swift           fpapi DTO、错误信封、错误码、错误语义映射
│   ├── Descriptor.swift    描述符读取（App Group → 扩展容器回退阶梯）
│   └── DaemonClient.swift  回环 HTTP 客户端（鉴权/重试/错误翻译）
├── Extension/              .appex target（com.luckzk.zy-drive.fileprovider）
│   ├── Extension.swift     主类：系统回调转调 DaemonClient、错误映射
│   ├── Enumerator.swift    目录/working set/changes 枚举
│   ├── Item.swift          FPItem → NSFileProviderItem
│   ├── Staging.swift       上传硬链接/复制入暂存、下载路径校验
│   ├── Progress.swift      任务轮询 → NSProgress
│   ├── Info.plist          NSExtension（com.apple.fileprovider-nonui）
│   └── Extension.entitlements
├── Helper/                 小助手 target（com.luckzk.zy-drive.fphelper）
│   ├── main.swift          register/remove/rename/list，JSON 输出
│   ├── Info.plist          参考/备用（命令行工具默认不带，见文件头）
│   └── Helper.entitlements
├── App.entitlements        参考：宿主 ZyDrive.app 签名时用
├── Tests/                  纯逻辑单测源码（未接 target，见「单测」）
└── ZyDriveFileProvider.xcodeproj/   手写最小工程（两 target，macOS 14）
```

工程文件选**手写 `project.pbxproj`** 而非 XcodeGen `project.yml`：
免得在 Mac 上多装一个工具；代价是 pbxproj 未经 Xcode 验证，
首次打开可能要修正（Xcode 若提示升级工程格式，接受即可）。

## 协议速览（与 daemon 的契约）

- 描述符 JSON（daemon 写、扩展每次调用前重读）：
  落点顺序 ① App Group 容器 `group.com.luckzk.zy-drive` 下
  `descriptor.json`；② 扩展自身容器 `Documents/descriptor.json`。
  结构 `{"protocol":1,"port":<int>,"stagingDir":"<绝对路径>",
  "domains":[{"domainId","mountId","displayName","token"}]}`，
  token 在描述符内（回退阶梯①，文件 0600）。
- 接口：`GET /fp/v1/health|domains`、`GET /fp/v1/{domain}/root|children|item|changes|thumbnail`、
  `POST /fp/v1/{domain}/download|upload|mkdir|rename|delete|refresh`、
  `GET|POST /fp/v1/{domain}/tasks/{taskId}[/ack]`。
  鉴权 `Authorization: Bearer <token>`，每请求 `X-Request-Id`，
  POST 带 `Idempotency-Key`；元数据超时 35s；仅 retryable 错误
  按 1s/4s/15s 重试，`rate_limited` 按 `retryAfterSec`。
- 上传：扩展先把本地文件硬链接（失败复制）到
  `stagingDir/staging/<domainId>/<uuid>.part`，请求体传相对路径
  `stagingRelPath`；下载完成 daemon 回相对 `stagingPath`
  （`.done` 文件），扩展校验后交系统物化并 ack。

## Mac 上编译

前置：macOS 14+、Xcode 15+（Swift 5.9+ 工具链；工程语言版本设 5.0）。

```bash
cd ZyDriveFileProvider
# 两个 target 一起编（Release）
xcodebuild -project ZyDriveFileProvider.xcodeproj \
  -target ZyDriveFileProvider -configuration Release build
xcodebuild -project ZyDriveFileProvider.xcodeproj \
  -target ZyDriveFPHelper -configuration Release build
# 产物在 ~/Library/Developer/Xcode/DerivedData/.../Build/Products/Release/
# 用 -showBuildSettings | grep BUILT_PRODUCTS_DIR 查确切路径
```

或直接用 Xcode 打开 `.xcodeproj` 选 target 编译。签名设置工程里
是 Manual + 空 Team（见下节两种签名），首次编译若因签名报错，
先按「签名」选一种配好再编。

## 签名（两种）

背景：不开 Apple Developer Program（架构 §8.2，用户 2026-12-17 定），
无 Developer ID、无公证，自签分发 + 用户手动放行 Gatekeeper。

### 方式 A：自签证书（正式分发口径，架构 §8.4）

1. 钥匙串访问 → 证书助理 → 创建证书：名称如 `ZyDrive Self-Signed`，
   身份类型「自签名根证书」，证书类型「代码签名」，有效期设长（如 10 年）。
2. **私钥导出备份、离线保管**（与 master.key 同级）：私钥丢了等于
   换签名身份，用户侧权限/扩展注册要重走。
3. 签名时内层先签（见「注入 PlugIns」命令），身份用该证书名；
   entitlements 分别带 Extension/Helper/App 三份文件。
4. 工程里 `CODE_SIGN_STYLE=Manual`、`DEVELOPMENT_TEAM` 为空即为此
   方式准备；xcodebuild 阶段可先不签（`CODE_SIGNING_ALLOWED=NO`），
   注入后再统一 codesign。

### 方式 B：Personal Team（开发机调试）

1. Xcode → Settings → Accounts 登录 Apple ID，得到 Personal Team。
2. 两个 target 的 Signing & Capabilities 选该 Team，
   `CODE_SIGN_STYLE` 改 Automatic；App Group capability 在
   Personal Team 下能否添加/生效待核实（可能要改 bundle id 前缀）。
3. 注意：Personal Team 有 provisioning profile，**开发机跑通不算
   干净机验证通过**——它会掩盖无 profile 时受限 entitlement 的
   问题（架构 §8.3）。M0 结论必须以方式 A + 干净 Mac 为准。

## 注入 PlugIns 并签名（打包口径，架构 §8.7）

```bash
APP=build/darwin-arm64/ZyDrive.app          # package-macos.sh 产物
PRODUCTS=<DerivedData>/Build/Products/Release
IDENTITY="ZyDrive Self-Signed"              # 自签证书名

mkdir -p "$APP/Contents/PlugIns" "$APP/Contents/Helpers"
cp -R "$PRODUCTS/ZyDriveFileProvider.appex" "$APP/Contents/PlugIns/"
cp "$PRODUCTS/ZyDriveFPHelper" "$APP/Contents/Helpers/"

# 内层先签，再签整个 .app
codesign --force --sign "$IDENTITY" \
  --entitlements Extension/Extension.entitlements \
  "$APP/Contents/PlugIns/ZyDriveFileProvider.appex"
codesign --force --sign "$IDENTITY" \
  --entitlements Helper/Helper.entitlements \
  "$APP/Contents/Helpers/ZyDriveFPHelper"
codesign --force --sign "$IDENTITY" \
  --entitlements App.entitlements "$APP"
codesign --verify --deep --strict "$APP"
```

小助手放 `Contents/Helpers/` 是约定位置，Go 侧按此路径调用；
待 Mac 核实小助手在此位置能否调 `addDomain`（见待核实清单）。

## 干净机七项验证清单（架构 §8.3，M0 第一件事）

在**干净 Mac**（无 Xcode、无开发证书、模拟用户下载 zip → 解压 →
拖进 /Applications → 手动放行）上逐项记录结论，失败项进回退阶梯
（① token 进描述符——本代码已按此写；② 无 App Group 改扩展容器
——描述符读取已支持回退，暂存目录由描述符 stagingDir 决定；
③ XPC broker 中转；④ 阶梯全灭回头再议付费账号，决策门在 M0 结束）：

1. 自签 `.app`（含 `.appex`）下载解压后，Gatekeeper 放行三条路径
   （右键打开 / 系统设置「仍要打开」/ `xattr -dr com.apple.quarantine`）
   哪条通、提示原文是什么。
2. ZyDrive 是否出现在「系统设置 → 通用 → 登录项与扩展 →
   File Provider」开关列表，能否打开开关。
3. 小助手 `addDomain` 能否注册 domain，Finder 边栏是否出现条目。
4. 扩展进程能否启动并连上 daemon（health 日志为证），有没有被
   AMFI 杀（系统日志/崩溃报告为证）。
5. App Group 容器能否共享：daemon 写描述符、扩展读到端口；
   暂存文件 daemon 写、扩展读，硬链接是否可用。
6. 共享 Keychain 能否用：小助手写回环 token、扩展与 daemon 读。
   （本代码按阶梯① token 放描述符；此项验的是能否改回 Keychain。）
7. 更新一版（换包覆盖）后：开关状态、domain、TCC 权限是否保留，
   Gatekeeper 是否再次拦截。

另附发现条件三项（架构 §8.5）：应用是否必须在 /Applications、
磁盘是否必须 APFS、系统开关状态能否从应用侧检测
（候选：`NSFileProviderManager` 查询、`pluginkit -m -p com.apple.fileprovider`）。

## 单测

`Tests/` 是纯逻辑单测源码（DTO 解码、错误翻译、描述符解析、
Item 映射、暂存路径校验），VM 内无法运行，未接进工程 target
（工程保持两 target）。Mac 上接线二选一：

- 新建 Unit Test target，把 `Shared/*.swift`、`Extension/Item.swift`、
  `Extension/Staging.swift` 与 `Tests/*.swift` 加入其 membership，
  链接 FileProvider/UniformTypeIdentifiers framework，Cmd-U；
- 或让 test target `@testable import ZyDriveFileProvider`，
  在每个测试文件顶部加 import 行。

## 已知待核实 API 清单

以下均已在代码注释标「待 Mac 核实」，M0/M1 在 Mac 上逐项核对
SDK 头文件与真机行为后回填：

**扩展协议与回调**
1. `NSFileProviderReplicatedExtension` 各回调确切签名
   （enumerator/item/fetchContents/createItem/modifyItem/deleteItem
   的参数与 completionHandler 形状、options 类型）。
2. 可选方法是否存在及签名：`importDidFinish`、
   `materializedItemsDidChange`、`pendingItemsDidChange`、
   `fetchThumbnails`（及是否需 Info.plist 声明、尺寸参数）。
3. 复制型扩展是否确无 evict 回调（逐出全由系统做）。
4. 取消后是否仍须回调 completionHandler 一次带错误。
5. ✅ 编译定：Enumerator 签名无误；`initialPageSortedByName/Date`
   常量本身是 NSData（非 NSFileProviderPage），比较须转 Data。

**错误与条目**
6. ✅ 编译定：无 itemAlreadyExists，同名冲突码是 filenameCollision
   (-1001)；其余 noSuchItem/notAuthenticated/serverUnreachable/
   insufficientQuota/syncAnchorExpired/pageExpired/
   cannotSynchronize）与带 userInfo 的构造方式、
   `NSFileProviderErrorDomain` 常量名；Finder 是否展示
   NSLocalizedDescriptionKey 的人话文案。
7. `NSFileProviderItemCapabilities` 选项名全表；
   `allowsWriting` 对文件夹是否表示「可新建子项」。
8. `NSFileProviderItemFields` 选项名（.contents/.filename/
   .parentItemIdentifier）；不实现 isDownloaded 等可选属性时
   Finder 状态点是否正常。
9. `NSFileProviderItemVersion(contentVersion:metadataVersion:)`
   构造与 baseVersion 原样带回的保证。

**domain 管理（小助手）**
10. ✅ 编译定：Swift 名 add/remove（addDomain/removeDomain 已
    obsoleted）；getDomainsWithCompletionHandler 签名无误。
11. ✅ 编译机实测（2026-12-17）：调用方必须是含扩展的宿主
    App **主进程**。裸命令行小助手、Contents/Helpers 内独立
    .app（bundle id 与宿主相同也不行）均报「找不到有效文件
    提供者」；宿主主进程 list/register/remove 均 ok。已改
    `Helper/Bridge.swift` 桥 dylib 由桌面进程 dlopen 进程内
    调用，小助手只作诊断。
12. ✅ 编译定：remove 有 mode 版（removeAll/preserveDirtyUserData/
    preserveDownloadedUserData），小助手已改用
    preserveDownloadedUserData；空 displayName 能否匹配注销待真机。
13. ✅ 头文件定：无专用 rename API，同 identifier 重新 add
    官方注明更新 displayName；本地副本保留待真机。
14. 小助手是否须沙箱、须放 `.app/Contents/Helpers/` 内；
    命令行工具是否需要嵌 Info.plist 才有 bundle 身份。

**沙箱与 entitlement（M0 核心）**
15. 沙箱扩展连 127.0.0.1 回环 HTTP 是否被拦（被拦改 XPC broker，
    架构 §2.4）；`connectionProxyDictionary` 置空是否生效。
16. App Group 容器在自签无 profile 时 `containerURL` 是否非 nil、
    是否真共享；application-groups entitlement 是否被 AMFI 接受。
17. 是否另有 File Provider 专用 entitlement key
    （候选 testing-mode 不应进正式包，未包含）。
18. 宿主 App 是否必须沙箱化扩展才被发现（桌面现为非沙箱 Go 应用）。
19. `NSExtensionFileProviderDocumentGroup` 键复制型扩展是否需要。
20. 硬链接：沙箱扩展能否把 CloudStorage 内文件硬链接到
    App Group 容器（不能则恒复制，linkMode 字段统计）。
21. 系统物化 .done 文件是移动还是复制、ack 时机与 daemon
    延迟删除的配合（计划 §4.2）。
22. Progress 总量中途变更时 Finder 进度显示行为。

**协议对齐（与 daemon 侧定稿）**
23. upload 完成 TaskInfo 是否回带 `item`（不回带时扩展靠
    children 按名查找兜底）；domains 响应信封 vs 裸数组；
    FPItem 是否发 `createdAt`；linkMode 取值字符串；
    thumbnail 是否带尺寸参数；任务取消端点（当前无，
    取消后 daemon 任务靠跑完/清扫）。
24. working set 完整口径（已知范围）需 daemon 接口支持后
    替换 Enumerator 里的简化实现（当前 children parentId=""）。

**工程**
25. 手写 pbxproj 首次被 Xcode 打开是否无误、签名设置是否
    需要调整；`SWIFT_VERSION=5.0` 与工具链的配合。
