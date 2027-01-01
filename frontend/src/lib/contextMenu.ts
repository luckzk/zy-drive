// SPDX-License-Identifier: MIT
// contextMenu — the pure builder for the file-list right-click
// menu (v0.32.0). Extracted from FileBrowser.menuItems so the
// menu's labels and order are unit-testable without rendering
// React: the demo-phase probe never managed to click the
// "收藏/取消收藏" item, so this builder is covered by
// frontend/tests/contextMenu.test.mjs (Node 24 node:test), which
// asserts the favorite item exists and sits between "重命名" and
// "删除". FileBrowser delegates to this function — the menu has
// exactly one construction site, never two that can drift apart.
//
// The builder only decides labels, order and separators from its
// inputs; every action stays a caller-supplied callback, so the
// function is pure for test purposes (same inputs → same labels).
import type { ContextMenuEntry } from '../components/ContextMenu'

// GPG 加密文件后缀（与 lib/gpg.ts 的 isGPGFileName 同一口径；
// 这里内联一份是因为本文件要能被 Node 测试直接加载，
// 无扩展名的相对导入在 Node ESM 下解析不了）。
function isGPGFileName(name: string): boolean {
  const lower = name.toLowerCase()
  return ['.gpg', '.pgp', '.asc'].some((ext) => lower.endsWith(ext) && lower.length > ext.length)
}

/** The per-row facts the menu needs: identity + kind only. */
export interface FileMenuTarget {
  ref: string
  name: string
  isDir: boolean
  /** v0.72.10: Dropbox is_downloadable=false。 */
  notDownloadable?: boolean
}

/** One app in the 用其他应用打开 submenu (mirrors the backend
 * OpenWithApp; declared here so this builder stays loadable by
 * the Node tests without the generated bindings). */
export interface OpenWithMenuApp {
  name: string
  path: string
  isDefault: boolean
}

/** One callback per menu action; the caller wires them to its own handlers. */
export interface FileMenuActions {
  open: () => void
  preview: () => void
  /** v0.60.0: play one video file in the builtin (mpv) player. */
  playInPlayer: () => void
  /** v0.62.0 (M1): play one audio file in the music session. Optional: callers without an audio path pass nothing and the item never appears. */
  playAudio?: () => void
  /** External-player streaming open by player ID. Optional:
      callers without detected players pass nothing. */
  openExternal?: (playerID: string) => void
  download: () => void
  /** v0.72.10: 在网盘网页中打开（Google Drive / OneDrive webUrl）。
      Optional: 无 webUrl 时不传，菜单项不出现。 */
  webOpen?: () => void
  /** v0.69.0: GPG 解密下载。Optional: callers without it pass nothing and the item never appears. */
  decryptDownload?: () => void
  /** v0.72.19: 图床直链（OneDrive 试点）。Optional: 非图片/不支持的盘不传，菜单项不出现。 */
  imageHost?: () => void
  copyTo: () => void
  moveTo: () => void
  /** v0.67.0 (Phase 7): family→personal server-side transfer.
      Optional: callers without a sibling personal mount pass
      nothing and the item never appears. */
  transferToPersonal?: () => void
  rename: () => void
  toggleFavorite: () => void
  remove: () => void
  reveal: () => void
  /** 用其他应用打开: open in the picked app (non-video files;
      video uses openExternal's streaming submenu instead). */
  openWithApp?: (app: OpenWithMenuApp) => void
  details: () => void
  versions: () => void
}

export function buildFileContextMenuItems(opts: {
  targets: FileMenuTarget[]
  /** current favorite state of the single target (ignored for multi-select) */
  favorite: boolean
  canRename: boolean
  canDelete: boolean
  supportsVersions: boolean
  /** v0.60.0: the single target is a video file (VIDEO_EXT or VIDEO_UNPLAYABLE_EXT) — the builtin player entry shows. */
  canPlayInPlayer: boolean
  /** v0.73.24: normal-drive video — external submenu shows
      even though the builtin entry is hidden. */
  canPlayExternal?: boolean
  /** v0.62.0 (M1): the single target is an audio file — the plain "播放" entry shows. Optional, defaults to false. */
  canPlayAudio?: boolean
  /** v0.67.0 (Phase 7): the current mount is a 189 family mount
      with a sibling personal mount — "转存到个人云…" shows.
      Optional, defaults to false. */
  canTransferToPersonal?: boolean
  /** v0.71.0: vault files cannot open in another app (that
      would land plaintext on disk) — items show disabled. */
  canOpenWithApp?: boolean
  /** 打开 and 预览 are the same entry here (gallery: image
      open IS the big view; video open goes to the external
      player, same as the big view's play) — show only 打开,
      never two items that do one thing. */
  openCoversPreview?: boolean
  /** Single target is a video file: it already has the
      streaming 用其他播放器打开 submenu, so 用其他应用打开
      never appears for it. */
  isVideo?: boolean
  /** Apps that can open the single target's type, default
      first. null/undefined = still looking them up (the entry
      shows disabled with a 正在查找 hint); [] = the OS knows
      no app (disabled explanation, never a vanished entry). */
  openWithApps?: OpenWithMenuApp[] | null
  /** v0.72.19: 单选图片且挂载支持图床直链（caps.supportsImageHost）。Optional, defaults to false. */
  canImageHost?: boolean
  /** v0.72.10: 「在 Google Drive 中打开」文案（调用方按厂商拼，
      说 Google Drive 不说 Drive）；空 = 不显示这一项。 */
  webOpenLabel?: string
  /** OS-appropriate "show in file manager" wording (PreviewPane.revealLabel()); passed in so the builder stays pure. */
  revealLabel: string
  /** Detected external players (menu order). QuickTime is
      filtered out here for formats it cannot open; an empty
      list (or a vault file) hides the submenu entirely. */
  externalPlayers?: { id: string; name: string }[]
  /** False while installed-player detection is still in
      flight: the entry shows disabled with a 检测中 hint
      instead of silently missing (v0.73.23). Defaults true. */
  externalPlayersReady?: boolean
  actions: FileMenuActions
}): ContextMenuEntry[] {
  const { targets, favorite, canRename, canDelete, supportsVersions, canPlayInPlayer, canPlayExternal, canPlayAudio, canTransferToPersonal, canOpenWithApp, isVideo, openWithApps, canImageHost, webOpenLabel, revealLabel, externalPlayers, externalPlayersReady, openCoversPreview, actions: a } = opts
  const single = targets.length === 1 ? targets[0] : null
  const items: ContextMenuEntry[] = []
  if (single) {
    items.push({ label: '打开', onClick: a.open })
    if (!single.isDir && !openCoversPreview) items.push({ label: '预览', onClick: a.preview })
    // v0.60.0: builtin player — single video file only, directly
    // after "预览" (the file's own playback entry, before the
    // transfer actions).
    if (!single.isDir && (canPlayInPlayer || canPlayExternal)) {
      if (canPlayInPlayer) items.push({ label: '用内置播放器播放', onClick: a.playInPlayer })
      // External players stream the file over a loopback Range
      // link (no whole-file download). Only installed players
      // are listed; QuickTime only appears for mp4/mov/m4v (the
      // formats it can open); vault files never get the entry
      // (canOpenWithApp === false), same as open-with-app.
      const players = (externalPlayers ?? []).filter(
        (pl) => pl.id !== 'quicktime' || /\.(mp4|mov|m4v)$/i.test(single.name),
      )
      if (canOpenWithApp !== false && a.openExternal) {
        if (externalPlayersReady === false) {
          items.push({ label: '用其他播放器打开', disabled: true, hint: '正在检测播放器…', onClick: () => {} })
        } else if (players.length > 0) {
          items.push({
            label: '用其他播放器打开',
            onClick: () => {},
            children: players.map((pl) => ({
              label: pl.name,
              onClick: () => a.openExternal?.(pl.id),
            })),
          })
        }
      }
    }
    // v0.62.0 (M1): music session — single audio file only,
    // same slot as the video entry (a file is exactly one
    // tier, so the two never appear together).
    if (!single.isDir && canPlayAudio && a.playAudio) {
      items.push({ label: '播放', onClick: a.playAudio })
    }
  }
  // 批4 菜单分组：打开/播放 | 下载/网页/解密/图床 | 复制/
  // 移动/转存 | 重命名/收藏/删除 | 显示/其他应用 | 详情/版本。
  // 只加分隔线，项序不变（收藏仍在重命名与删除之间）。
  if (items.length > 0) items.push('sep')
  // v0.72.10: 不可下载文件（Dropbox 只读共享）下载项灰掉并
  // 写清原因，不等点了才失败；多选时照常可用，批量下载会
  // 跳过不可下载的并说明。
  if (single && single.notDownloadable) {
    items.push({ label: '下载', disabled: true, hint: '这个文件被设为不可下载', onClick: a.download })
  } else {
    items.push({ label: '下载', onClick: a.download })
  }
  if (single && webOpenLabel && a.webOpen) {
    items.push({ label: webOpenLabel, onClick: a.webOpen })
  }
  // v0.69.0: GPG 解密下载——选中的全是 .gpg/.pgp/.asc 文件时
  // 可用（单选多选都行）；混选了别的文件/文件夹时灰掉并写清
  // 原因，而不是悄悄消失让用户以为功能没了；一个加密文件都
  // 没有时不出现。
  if (a.decryptDownload && targets.some((t) => !t.isDir && isGPGFileName(t.name))) {
    const allGPG = targets.every((t) => !t.isDir && isGPGFileName(t.name))
    items.push(
      allGPG
        ? { label: '解密下载', onClick: a.decryptDownload }
        : { label: '解密下载', disabled: true, hint: '只选 .gpg 文件时可用', onClick: a.decryptDownload },
    )
  }
  // v0.72.19: 图床直链——单选图片 + 支持的盘（OneDrive 试点）。
  if (single && !single.isDir && canImageHost && a.imageHost) {
    items.push({ label: '图床直链', onClick: a.imageHost })
  }
  items.push('sep')
  items.push({ label: '复制到…', onClick: a.copyTo })
  items.push({ label: '移动到…', onClick: a.moveTo })
  // v0.67.0 (Phase 7): family→personal server-side transfer —
  // single file/folder only, directly after "移动到…" (the
  // transfer group). Only when the caller found a sibling
  // personal mount; otherwise the item never appears.
  if (single && canTransferToPersonal && a.transferToPersonal) {
    items.push({ label: '转存到个人云…', onClick: a.transferToPersonal })
  }
  if (single) items.push('sep')
  if (single && canRename) {
    items.push({ label: '重命名', onClick: a.rename })
  }
  // v0.32.0: favorite toggle — single-file only, same group as
  // rename, directly after it and before delete.
  if (single) {
    items.push({ label: favorite ? '取消收藏' : '收藏', onClick: a.toggleFavorite })
  }
  if (canDelete) {
    items.push({ label: '删除', danger: true, onClick: a.remove })
  }
  if (single && !single.isDir) {
    items.push('sep')
    if (canOpenWithApp === false) {
      items.push({ label: revealLabel, disabled: true, hint: '保险库文件不能用其他应用打开', onClick: a.reveal })
      items.push({ label: '用其他应用打开', disabled: true, hint: '保险库文件不能用其他应用打开', onClick: () => {} })
    } else {
      items.push({ label: revealLabel, onClick: a.reveal })
      // Video already has the streaming player submenu above;
      // everything else picks from the apps the OS lists for
      // its type (default first, marked 默认).
      if (!isVideo && a.openWithApp) {
        if (openWithApps == null) {
          items.push({ label: '用其他应用打开', disabled: true, hint: '正在查找应用…', onClick: () => {} })
        } else if (openWithApps.length === 0) {
          items.push({ label: '用其他应用打开', disabled: true, hint: '没有找到能打开它的应用', onClick: () => {} })
        } else {
          items.push({
            label: '用其他应用打开',
            onClick: () => {},
            children: openWithApps.map((app) => ({
              label: app.isDefault ? `${app.name}（默认）` : app.name,
              onClick: () => a.openWithApp?.(app),
            })),
          })
        }
      }
    }
  }
  if (single) {
    items.push('sep')
    items.push({ label: '详情', onClick: a.details })
    if (!single.isDir && supportsVersions) {
      items.push({ label: '历史版本…', onClick: a.versions })
    }
  }
  return items
}
