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

## 桌面检查更新（官网）

- 桌面查 `https://zydrive.tool.mba/version.json`，格式：

  ```json
  {
    "version": "0.74.0",
    "url": "https://zydrive.tool.mba/download/ZyDrive-0.74.0-macos-arm64.zip",
    "notes": "本次更新说明（可选）"
  }
  ```

- `version` 不带 `v` 前缀（带了桌面也会剥）。`url` 是
  官方包下载地址（Pro 包走官网分发，不发公开 Release）。
- 有新版：设置 → 关于提示 + 「下载」按钮开浏览器。
  不做静默自替换（ad-hoc 签名覆盖安装要用户手动放行）。
- 接口不存在 / 连不上 / 格式不对：报「暂无更新信息」，
  不假装已是最新。

## 发版时官网侧要做的

1. 官方包（私有仓库 CI 打，见 zy-drive-pro 的
   `.github/workflows/release-pro.yml` 草案）传到官网
   下载目录。
2. 更新 `version.json` 的 version/url/notes。
3. 公开版打 tag `v<version>`，Actions 自动打包桌面 zip +
   Agent 双架构 + checksums.txt 发 Release。
