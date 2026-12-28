# 更新渠道约定

两条渠道，同一套代码：公开免费版走 GitHub Release，官方
Pro 包走官网。桌面不做静默自替换。

## Agent 从 GitHub 更新（免费版）

- 桌面查 `GET https://api.github.com/repos/luckzk/zy-drive/releases/latest`
  （未认证，60 次/小时/IP，限流如实报错）。
- 按 Agent `/api/system` 的 os/arch 选资产，命名约定：
  `zy-drive-agent-<version>-linux-amd64` /
  `zy-drive-agent-<version>-linux-arm64`
  （`internal/app/releaseupdate.go` 的 `AgentAssetName`，
  与 `.github/workflows/release-macos.yml` 同步，改名两边一起改）。
- Release 必须附 `checksums.txt`（sha256sum 格式
  `<hex>  <name>`，含两个 Agent 资产与桌面 zip）。
  桌面下载后校验 SHA256，对不上中止，不喂 Agent。
- 校验过后喂现有 Agent `POST /api/update?version=<version>`
  （Agent 侧再校验 ELF 架构与自报版本、保留旧版可回滚、
  有任务运行时拒绝）。
- 无 Release / 无对应资产 / 无 checksums / 下载失败：
  如实报错走 Toast，手动上传保留作兜底。

## 桌面从 GitHub 更新（公开版）

- 设置 → 关于「检查更新」与菜单栏「检查更新…」查同一
  GitHub latest Release；有新版显示版本号/发布时间/说明，
  点「下载并更新」下载桌面 zip
  （`ZyDrive-<version>-macos-arm64.zip`），进度可取消。
- 下载后对 `checksums.txt`（缺失时退 `<zip>.sha256`）校验
  SHA256，对不上中止不解压；解压后校验包内版本与结构
  （主程序/core/fpdaemon/fphelper/扩展齐）才算准备好。
- 「重启并更新」：有同步/传输/外部播放等在跑先走退出
  汇总警告；退出后独立脚本备份旧 App、换新、只对新 App
  去 quarantine、拉起新版，失败回滚旧版并拉起。
- 只认 `github.com/luckzk/zy-drive/releases/download/<tag>/`
  资产 URL，重定向只放行 GitHub 资产域名。
- App 不在 `/Applications`（下载文件夹/App Translocation）
  时不硬装，提示先移到「应用程序」。
- 官方 Pro 包不走这条：GitHub zip 是公开版（不含 Pro
  激活），Pro 构建检测到后拒绝应用内更新，仍走官网/
  Portal。官网 `version.json` 旧路已删（从未部署）。
- 查不到（断网/限流）：人话报错，不假装已是最新。

## 发版时官网侧要做的

1. 官方包（私有仓库 CI 打，见 zy-drive-pro 的
   `.github/workflows/release-pro.yml` 草案）传到官网
   下载目录。
2. 官网下载页更新 Pro 包链接（桌面不再查 version.json）。
3. 公开版打 tag `v<version>`，Actions 自动打包桌面 zip +
   Agent 双架构 + checksums.txt 发 Release。
