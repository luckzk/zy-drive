<div align="center">

# ZyDrive

**Every cloud drive, one window.**

Manage Google Drive, OneDrive, Dropbox, Amazon S3 / Cloudflare R2, Drime, Box,
pCloud, MEGA, China Telecom Cloud (天翼云盘) and local folders from a single
desktop app — browse, transfer, sync and play without juggling web pages and
separate clients.

[![Version](https://img.shields.io/badge/version-v0.72.57-brightgreen)](https://github.com/luckzk/zy-drive)
[![Go](https://img.shields.io/badge/Go-1.27-00ADD8?logo=go&logoColor=white)](https://go.dev)
[![License](https://img.shields.io/badge/license-MPL--2.0-blue)](LICENSE)
[![Website](https://img.shields.io/badge/website-zydrive.tool.mba-green)](https://zydrive.tool.mba)

[Website](https://zydrive.tool.mba) · [Features](https://zydrive.tool.mba/features.html) · [Agent](https://zydrive.tool.mba/agent.html) · [中文](#中文简介)

</div>

---

## Features

- **Multi-drive management** — every account is a mount in one sidebar; multiple
  accounts per provider stay isolated. Cross-drive copy, move and search happen
  in the same window, no local download round-trip.
- **Sync tasks** — one-way copy, mirror and two-way sync. Each run scans both
  sides, builds a plan (upload / update / delete / same) and transfers inside
  the task with live progress, logs and a persisted summary. The scan snapshot
  never expires mid-run, so an interrupted 24-hour transfer resumes from the
  same list instead of rescanning; after a run completes, incremental sync
  picks up only what changed since; with Google Drive / OneDrive /
  Dropbox as the source, continuous sync watches the change cursor
  and runs incremental rounds automatically. Deletion is off by default, and a safety
  gate stops the run when too many files would be deleted. Uploads preserve
  the source modification time where the provider supports it (OneDrive,
  Google Drive, Dropbox, Box, pCloud, Drime, local), so size+time compare
  works cross-drive; where it does not (S3/R2, MEGA, China Telecom Cloud),
  cross-drive copy compares by size automatically instead of re-uploading
  already-transferred files. See
  [docs/sync-modes.md](docs/sync-modes.md).
- **Server Agent** — deploy a headless agent on your own server; the desktop
  pairs with it over HTTPS and pushes per-task config bundles, so scheduled
  sync keeps running with the desktop closed.
- **End-to-end encrypted vault** — carve an encrypted folder out of any drive
  at any level. Content and filenames are encrypted before upload
  (AES-256-GCM + AES-SIV); unlock with a passphrase or recovery code.
  Decryption is always free.
- **Built-in player** — video and music stream straight from the drive with
  resume, subtitles, lyrics and album art; huge folders use a virtual queue so
  playback starts immediately.
- **Cross-drive search & preview** — one search across every mount, with
  in-app preview for images, video, PDF and text.
- **Transfer queue** — parallel uploads/downloads with resumable transfers,
  speed limits and per-day statistics.
- **GPG decryption** — import private keys and decrypt `.gpg` files in place,
  with automatic key selection.

No rclone: every provider is implemented natively against its official API
(China Telecom Cloud uses its PC-client protocol with QR login; no password is
stored).

## Supported drives

| Drive | Browse | Upload / Download | Sync | Share | Trash | Versions |
|---|---|---|---|---|---|---|
| Google Drive | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ |
| OneDrive | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ |
| Dropbox | ✓ | ✓ | ✓ | ✓ | — | ✓ |
| Amazon S3 / Cloudflare R2 | ✓ | ✓ | ✓ | ✓ | — | ✓ (S3) |
| Drime | ✓ | ✓ | ✓ | ✓ | — | — |
| Box | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ |
| pCloud | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ |
| MEGA | ✓ | ✓ | ✓ | ✓ | ✓ | ✓ |
| China Telecom Cloud （天翼云盘） | ✓ | ✓ | ✓ | — | — | — |
| Local folder | ✓ | ✓ | ✓ | — | — | — |

Full per-feature matrix: [docs/provider-capability-matrix.md](docs/provider-capability-matrix.md)
or the [website feature table](https://zydrive.tool.mba/features.html).

## Quick start

Requires Go 1.27+ and Node.js (for the frontend build).

```sh
make build        # frontend + agent + CLI + core
make run-core     # dev only: headless core serving the frontend
```

The macOS desktop app (Swift shell + Go core) is packaged on a
Mac with `scripts/package-macos.sh`; release builds come from
GitHub Releases. Other targets: `make test`, `make lint`,
`make fmt`, `make generate-rpc` (regenerate the frontend RPC
client after changing `internal/app` bind methods).

## Architecture

- **Go backend, pure Go (no cgo)** — provider drivers behind a common
  interface, a shared sync engine, and SQLite (pure-Go driver) for local state.
- **Desktop UI** — React + TypeScript in a Swift shell window,
  talking to the Go core over a loopback RPC bridge; the same
  backend powers the headless Agent.
- **Credentials** — OAuth tokens and secrets are stored encrypted on your
  device; there is no ZyDrive server collecting your files.

## Documentation

- [Architecture](docs/architecture.md)
- [Provider capability matrix](docs/provider-capability-matrix.md) · [Provider guide](docs/provider-guide.md)
- [Sync modes: copy / two-way / mirror](docs/sync-modes.md)
- [Agent deployment](docs/agent-deploy.md) · [Agent/desktop data split](docs/agent-desktop-data-split.md)
- [End-to-end vault design](docs/e2e-vault-design.md) · [GPG decryption design](docs/gpg-decrypt-design.md)
- [Google Drive own-app setup](docs/google-drive-own-app.md) · [OAuth apps](docs/oauth-apps/)
- [Roadmap](docs/roadmap-next.md)

## License

- Core: [MPL-2.0](LICENSE)
- Frontend (`frontend/`): MIT — see [frontend/LICENSE](frontend/LICENSE)
- Pro modules and the Agent server side are proprietary and live in a separate
  private repository; this repo contains the free feature set and the Pro
  entry points.

---

## 中文简介

**所有网盘，一处管理。**

ZyDrive 是桌面多网盘管家：Google Drive、OneDrive、Dropbox、Amazon S3 /
Cloudflare R2、Drime、Box、pCloud、MEGA、天翼云盘与本地文件夹放进同一个
窗口，浏览、传输、同步、播放不用再来回切换网页和客户端。全部走各家官方
API 原生实现，不用 rclone。

主要功能：多账号挂载与跨盘复制/搜索；单向复制、镜像、双向同步（扫描
快照定清单、中断续跑不重扫、跑完可增量同步，源端是 Google Drive/OneDrive/Dropbox 还可开持续同步自动增量，删除默认关、删太多有安全
闸，上传保留源修改时间（支持的盘跨盘可用大小+时间比对，不支持的自动按大小比对防重复传），逻辑见 docs/sync-modes.md）；服务器 Agent 定时
同步（桌面关机也能跑）；端到端加密保险库（内容与文件名上云前加密，口令 +
恢复码解锁，解密永远免费）；内置视频/音乐播放器；跨盘搜索与预览；断点
续传传输队列；GPG 文件解密。

官网：<https://zydrive.tool.mba>（默认英文，可切换中文）

构建：需要 Go 1.27+ 与 Node.js，`make build` 编前端、Agent、
CLI 与 Go 核心；macOS 桌面 App（Swift 壳 + Go 核心）在 Mac 上
用 `scripts/package-macos.sh` 打包，正式版从 GitHub Releases
下载。

许可证：核心 MPL-2.0，前端 MIT，Pro 模块与 Agent 服务端为专有部分（独立
私有仓库）。
