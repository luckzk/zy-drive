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
