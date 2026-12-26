# ZyDriveShell（原型）

Swift 壳 + Go 核心去 mygo 原型，计划见 `docs/swift-shell-plan.md`。
独立构建目标，不进现有打包链，不影响 mygo 桌面生产路径。

## 构建与运行（编译机）

```bash
# Go 核心（VM 交叉编译或本机）
GOOS=darwin GOARCH=arm64 go build -o zydrive-core ./cmd/core
# Swift 壳
ZyDriveShell/build.sh ZyDriveShell/ZyDriveShell
# 运行：核心与前端 dist 路径经环境变量给壳
ZYDRIVE_CORE_BIN=$PWD/zydrive-core \
ZYDRIVE_FRONTEND_DIR=$PWD/frontend/dist \
ZYDRIVE_TRAY_ICON=$PWD/resources/tray-icon.png \
  ZyDriveShell/ZyDriveShell
```

壳生成随机 token 经 `ZYDRIVE_CORE_TOKEN` 传核心，读核心 stdout 的
`ZYCORE_READY` 行拿回环地址，注入 `globalThis.mygo` 桥加载前端。
关窗隐藏不退，托盘「显示主窗口」重开，「退出」停核心后退出。

## 菜单栏（完整版）

顶部云图标菜单每次打开现拉核心 `GET /api/menu-status` 重建：状态区
（授权过期优先且可点重新授权 / 同步中速度 / 空闲上次同步）、剪贴板
与选图上传图床（全局热键 ⌃⌥U，Carbon 注册，失败则菜单不显示快捷键）、
复制最近图链接、上传文件到网盘、Finder 打开挂载、同步任务进度/暂停/
立即运行、传输队列与快速打开（搜索/画廊/最近/分享/设置/检查更新）。
有网盘授权过期时云图标叠橙点（启动后 + 每 30 秒轮询状态只更新橙点）。
不开主窗口的动作结果走系统通知（首次使用请求授权，被拒则静默）。
页面跳转经 `POST /api/shell-event` 的 `zydrive:menu-action` 事件。
