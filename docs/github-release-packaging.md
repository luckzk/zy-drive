# GitHub Actions 打包与 Release 中转（macOS）

维护者文档。用户侧安装引导见 `macos-install.md`，签名口径依据
`file-provider-architecture.md` §8。

## 为什么走 GitHub 打包

本地 VM 到打包机 Mac 的传输极慢（单流约 14KB/s），桌面 +
fpdaemon 70 多 MB 每次都要经服务器中转分片传。改在 GitHub 的
macOS runner（`macos-14`，arm64）上构建组装，产物直接发
GitHub Release，用户从 Release 页下载，绕开慢速传输。仓库是
公开的，Release 包同样公开——本来就是分发包，无妨。

流水线文件：`.github/workflows/release-macos.yml`。

## 怎么触发

| 方式 | 产物落点 |
|---|---|
| push tag `v*`（如 `v0.73.2`） | 打包 + 发布 GitHub Release（zip + `.sha256` + `install-macos.sh`） |
| Actions 页手动 `workflow_dispatch`（版本号可填可不填） | 只打包，产物传 workflow artifact，**不发 Release** |

手动触发是试打包/验证流水线用的稳妥路径，不污染 Release
列表。正式发版走 tag。

版本校验：触发版本（tag 去 `v` 前缀，或手动输入）必须与仓库
`VERSION` 文件一致，否则流水线直接停住。二进制内版本号编译
自 `internal/version`，zip 名与它不一致就是货不对板。发版前
先按版本号纪律升齐各出处（`VERSION`、`mygo.json`、
`frontend/package.json` 等）再打 tag。

## 流水线做了什么

1. checkout，解析并校验版本（见上）。
2. setup-go（版本读 `go.mod`）、setup-node 22。
3. 前端 `npm ci && npm run build`。
4. 生成图标：`resources/icon.png` / `tray-icon.png` 被
   `.gitignore` 排除、不在仓库里，现场用 ImageMagick +
   librsvg 从 `frontend/public/logo.svg` 生成（icon
   1024×1024 方形、云朵 820×579 居中；tray 64×64、云朵
   60×42，口径同 `scripts/visual-check/export-logo-png.mjs`），
   并校验正方形（非正方形会被 mygo 拉进方形 .icns 槽位压扁）。
5. `go install github.com/egoist/mygo/cmd/mygo@v0.10.0`
   （与 `go.mod` 的 mygo 版本、Makefile `app` 目标提示一致），
   `mygo build -platform darwin/arm64 -skip-dmg` 出桌面本体
   `build/darwin-arm64/ZyDrive.app`。
6. swiftc 直编 File Provider 组件并组装进 .app：
   - 扩展：`ZyDriveFileProvider/Shared/` + `Extension/` 全部
     Swift 源文件单模块编译（`-parse-as-library`、模块名
     `ZyDriveFileProvider`、入口 `_NSExtensionMain`、目标
     `arm64-apple-macos14.0`），组装
     `Contents/PlugIns/ZyDriveFileProvider.appex`，Info.plist
     由仓库 Xcode 变量版逐项替换实值（含必需的
     `NSExtensionFileProviderSupportsEnumeration`，缺了 domain
     注册后 user-disabled、边栏无条目）。
   - 诊断小助手 → `Contents/Helpers/zydrive-fphelper`
     （Go 侧按此名找）。
   - 桥 dylib → `Contents/Frameworks/libzydrivefp.dylib`
     （domain 管理必须宿主主进程调用，桌面 dlopen 进程内调）。
   - 常驻 daemon：`go build ./cmd/fphelper` →
     `Contents/Helpers/zydrive-fpdaemon`。
   - 前端 dist → `Contents/Resources/frontend/dist`，
     tray 图标 → `Contents/Resources/tray-icon.png`。
7. 分层 ad-hoc 签名（内层先签：appex 带
   `Extension.entitlements`、小助手带 `Helper.entitlements`、
   fpdaemon、桥 dylib，最后整个 .app 带 `App.entitlements`），
   `codesign --verify --deep --strict` 自检。**不要**
   `codesign --deep` 一把梭重签——会剥掉 appex 的
   entitlements 并丢扩展注册（2026-12-18 打包机实测）。
8. `ditto -c -k --keepParent` 打
   `ZyDrive-<版本>-macos-arm64.zip` + `.sha256`。
9. tag 触发：`gh release create/upload` 发 Release
   （已存在则 `--clobber` 覆盖资产）；手动触发：上传
   artifact。权限 `permissions: contents: write`，同 ref
   并发自动取消旧跑。

为什么不用 `scripts/package-macos.sh`：它走 xcodebuild
scheme，但仓库没有 shared scheme，且它默认的
`HELPER_SCHEME=zydrive-fphelper`/产物名与 Xcode 工程实际
target（`ZyDriveFPHelper`）对不上，CI 上跑不通。本流水线走
打包机实测过的 swiftc 直编 + 手工组装路线，组装内容与该
脚本第 3~6 步一致。本地自签正式包仍走该脚本（需自签证书）。

## 签名口径与 Gatekeeper（ad-hoc，如实说）

- 不开 Apple Developer Program、无 Developer ID、无公证。
  本流水线产物是 **ad-hoc 签名**，不是自签证书包。
- 用户首次打开大概率被 Gatekeeper 拦（「无法验证开发者」
  等），按 `macos-install.md` 放行一次：系统设置「仍要
  打开」、右键打开（旧系统）、或安装脚本只对 ZyDrive.app
  去隔离标记。不关 Gatekeeper、不改系统安全设置。
- ad-hoc 无稳定签名身份，每版 code hash 都变：更新覆盖后
  TCC 权限、File Provider 开关/domain 关联可能要重走一遍。
  这是已知取舍，Release 说明里已写明，不要把 ad-hoc 包
  说成自签正式包（`package-macos.sh` 对此有同样警告）。

## 待验证点（首次跑流水线时逐项确认）

本地无法真跑 macOS 步骤，以下均未在 runner 上验证：

- `go.mod` 的 Go 版本在 setup-go 能否取到（版本较新时
  runner 预装/下载通道是否就绪）。
- `go install mygo@v0.10.0` 与 `mygo build` 在 runner 上
  的完整行为（本地打包机走的是交叉编译+替换二进制，
  mygo 在 Mac 上整包构建未实测）。
- ImageMagick/librsvg 渲染 logo.svg 的图标观感（渐变、
  clipPath、透明底）与本地 Chromium 导出是否一致。
- swiftc 直编 appex（`_NSExtensionMain` 入口、模块名、
  Info.plist 替换）在干净 Mac 上能否被 pluginkit 发现、
  启用，domain 注册与 Finder 枚举是否正常——打包机上同
  路线组装的包已验，runner 产物仍须下载到真机走一遍
  `file-provider-m0-checklist.md` 相关项。
- Release 资产与安装脚本下载地址的衔接
  （`macos-install.md` 的链接占位符、`install-macos.sh`
  的 `DEFAULT_DOWNLOAD_URL` 正式发布时同步）。
