# File Provider M0 干净机验证清单（使用机）

> 2026-12-17。验证机：用户使用机 macOS 26 / M3 / 无 Xcode（干净机）。
> 编译机（macOS 14.8.7）冒烟不算 M0 结论，本清单在使用机上逐项做、
> 逐项回报。架构依据 `file-provider-architecture.md` §8.3 七项 +
> §8.5 发现条件。任一项失败不要自行修，记录原文回报，进回退阶梯。

## 准备

1. 拿到 `ZyDrive-0.73.0-macos-arm64.zip` 与 `.sha256`（编译机
   `~/zydrive-fp-build/release/`，VM `release/` 同步一份）。
2. 校验：终端 `shasum -a 256 ZyDrive-0.73.0-macos-arm64.zip`，
   与 .sha256 文件内容一致再继续。
3. 模拟用户路径：用浏览器或访达把 zip 放到「下载」文件夹，
   双击解压（不要用命令行解压、不要先清隔离属性）。

## 七项逐项验（记录每项：通/不通 + 提示原文/截图）

1. **Gatekeeper 放行**：把 ZyDrive.app 拖进「应用程序」，双击打开。
   记录拦截提示原文；依次试右键→打开、系统设置→隐私与安全性→
   「仍要打开」，哪条通。都失败才试终端
   `xattr -dr com.apple.quarantine /Applications/ZyDrive.app`。
2. **扩展开关出现**：系统设置→通用→登录项与扩展→
   File Provider（macOS 26 入口名以实际为准），看 ZyDrive
   是否在列表、开关能否打开。
3. **domain 注册**：打开 ZyDrive，设置→挂载→Finder 挂载（Pro），
   先设环境变量解锁测试 Pro（见下），打开一个 OneDrive 盘的
   开关；看状态词、Finder 边栏是否出现该盘条目。
   （无真账号时只验到注册与空枚举，登录账号由用户本人做。）
4. **扩展进程启动**：点开边栏条目，访达不报错/不无限转圈；
   终端 `pluginkit -m -p com.apple.fileprovider-nonui | grep -i zy`
   有输出；「控制台」里无 ZyDriveFileProvider 崩溃/AMFI 杀进程记录。
5. **共享容器/描述符**：边栏里能看到文件列表（或空文件夹不报错）
   即描述符与暂存至少一级落点通；若报「守护进程未运行」类错误，
   记录原文（说明两级落点都没读到）。
6. **共享 Keychain**：本版 token 在描述符文件，此项跳过实测，
   只记录第 5 项结论（决定将来是否改回 Keychain）。
7. **更新保留**：关掉 ZyDrive，用同一 zip 重新解压覆盖
   /Applications/ZyDrive.app，再打开：Gatekeeper 是否再拦、
   扩展开关与边栏条目是否保留、设置页状态词是否正常。

## 发现条件附带记录

- app 是否必须在 /Applications（从「下载」直接打开时开关是否出现）。
- 磁盘格式（APFS 与否，磁盘工具看）。
- 关开关后边栏条目是否消失、本地副本是否保留；
  重新打开开关是否恢复同一条目。

## 测试 Pro 解锁

终端启动（正式版走激活码，此为本机测试）：
`ZYDRIVE_PRO_DEV=1 /Applications/ZyDrive.app/Contents/MacOS/ZyDrive`

## 回报格式

每项一行：`项号 通/不通 提示原文或现象`；附系统设置开关页与
Finder 边栏截图。全通 → 进 M1 真账号测试；有不通 → 按架构 §8.3
回退阶梯处理，阶梯全灭在 M0 结束决策门再议付费开发者账号。
