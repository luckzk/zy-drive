// SPDX-License-Identifier: MIT
// icons — the single place for every UI icon in the app.
//
// Two families, kept strictly apart (2026-11-25 decision):
//  - Brand logos: the vendors' own marks, full colour, from
//    Simple Icons (CC0 1.0, simple-icons v12 paths, bundled locally —
//    never fetched from a CDN). Drime has no Simple Icons entry, so
//    its symbol is a vector trace of the official logo file from
//    drime.cloud (the combined logo webp, symbol half only), filled
//    with Drime brand green #56E16C. A local folder is not a brand:
//    it gets the flat-color-icons folder, like any other folder.
//  - Everything else: Iconify flat-color-icons (MIT, Icons8 set,
//    48×48 colourful glyphs). Imported per icon as data objects
//    from @iconify-icons/flat-color-icons and rendered with
//    @iconify/react's <Icon icon={data}> — fully offline, no CDN,
//    no API provider call; only the imported icons are bundled.
//    A few glyphs have no good match in the set and are drawn here:
//    pencil (rename) and chevron (advanced toggle) as neutral
//    lines — never emoji, never another icon library. 2026-11-30,
//    user decision: the browse header and the batch bar are ALL
//    colourful. The set has no copy glyph and no folder+action
//    glyph, so those two are built here in the set's flat palette:
//    a hand-drawn coloured copy (two pages) and folder+action
//    badges composed from two set glyphs (folder + plus / up /
//    right on a white disc). Colourful icons carry their own
//    fills, so they do not follow currentColor and do not change
//    colour on hover; hover feedback is the background only.
//    The fullscreen preview overlay keeps neutral line chrome
//    (white on a dark bar) — its download/copy are
//    IconDownloadLine / IconCopyLine, not the coloured ones.
//
// File-type icons are picked by extension, not by MIME: the table
// only ever sees a name. flat-color-icons has no PDF-specific glyph,
// so PDF shares `document` with the other text documents (closest
// match, not invented); slides use `video-projector` (a projector,
// the closest the set has to a presentation).
import { Icon } from '@iconify/react'
import folderIcon from '@iconify-icons/flat-color-icons/folder'
import openedFolderIcon from '@iconify-icons/flat-color-icons/opened-folder'
import fileIcon from '@iconify-icons/flat-color-icons/file'
import documentIcon from '@iconify-icons/flat-color-icons/document'
import dataSheetIcon from '@iconify-icons/flat-color-icons/data-sheet'
import videoProjectorIcon from '@iconify-icons/flat-color-icons/video-projector'
import imageFileIcon from '@iconify-icons/flat-color-icons/image-file'
import videoFileIcon from '@iconify-icons/flat-color-icons/video-file'
import audioFileIcon from '@iconify-icons/flat-color-icons/audio-file'
import packageIcon from '@iconify-icons/flat-color-icons/package'
import commandLineIcon from '@iconify-icons/flat-color-icons/command-line'
import synchronizeIcon from '@iconify-icons/flat-color-icons/synchronize'
import highPriorityIcon from '@iconify-icons/flat-color-icons/high-priority'
import settingsIcon from '@iconify-icons/flat-color-icons/settings'
import cancelIcon from '@iconify-icons/flat-color-icons/cancel'
import fullTrashIcon from '@iconify-icons/flat-color-icons/full-trash'
import checkmarkIcon from '@iconify-icons/flat-color-icons/checkmark'
import refreshIcon from '@iconify-icons/flat-color-icons/refresh'
import searchIcon from '@iconify-icons/flat-color-icons/search'
import infoIcon from '@iconify-icons/flat-color-icons/info'
import uploadIcon from '@iconify-icons/flat-color-icons/upload'
import downloadIcon from '@iconify-icons/flat-color-icons/download'
import exportIcon from '@iconify-icons/flat-color-icons/export'
import listIcon from '@iconify-icons/flat-color-icons/list'
import gridIcon from '@iconify-icons/flat-color-icons/grid'
import plusIcon from '@iconify-icons/flat-color-icons/plus'
import upIcon from '@iconify-icons/flat-color-icons/up'
import rightIcon from '@iconify-icons/flat-color-icons/right'
import type { ProviderKind } from '../rpc'

// ---------------------------------------------------------------- UI icons
// flat-color-icons, 48×48 colourful glyphs, sized by the caller.

export function IconClose({ size = 16 }: { size?: number }) {
  return <Icon icon={cancelIcon} width={size} height={size} aria-hidden="true" />
}

export function IconTrash({ size = 16 }: { size?: number }) {
  return <Icon icon={fullTrashIcon} width={size} height={size} aria-hidden="true" />
}

export function IconRefresh({ size = 16 }: { size?: number }) {
  return <Icon icon={refreshIcon} width={size} height={size} aria-hidden="true" />
}

export function IconCheck({ size = 16 }: { size?: number }) {
  return <Icon icon={checkmarkIcon} width={size} height={size} aria-hidden="true" />
}

// v0.60.0: builtin player — the play triangle for the
// PreviewOverlay top bar (neutral line chrome, same family as
// IconDownloadLine: white on the dark bar, currentColor) and
// the player Settings section glyph. The flat-color-icons set
// has no play glyph, so it is drawn here.
export function IconPlay({ size = 16 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 24 24" fill="currentColor" aria-hidden="true">
      <path d="M7 4.5v15l13-7.5z" />
    </svg>
  )
}

// v0.54.0: error Toast 的红色感叹号（线条图标，与 IconDatabase
// 等同款 stroke 画法；flat-color-icons 里没有合适的错误图标）。
export function IconAlert({ size = 16 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" aria-hidden="true">
      <circle cx="12" cy="12" r="9" />
      <line x1="12" y1="7.5" x2="12" y2="13.5" />
      <circle cx="12" cy="17" r="0.5" fill="currentColor" />
    </svg>
  )
}

// v0.72.72: 同步任务编辑器网盘说明的问号入口（线条图标，
// 与 IconAlert 同款 stroke 画法；悬停展示 providerNotes）。
export function IconHelp({ size = 16 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round" aria-hidden="true">
      <circle cx="12" cy="12" r="9" />
      <path d="M9.5 9.2a2.6 2.6 0 1 1 3.9 2.3c-.9.4-1.4 1-1.4 2" />
      <circle cx="12" cy="17" r="0.5" fill="currentColor" />
    </svg>
  )
}

// IconAgentServer — the Agent server-rack glyph, copied verbatim
// (geometry and colours) from the official site homepage
// (zydrive-site/index.html, the Agent drive-grid tile) so the
// desktop and the site show the same Agent icon (v0.72.71).
// Do not redraw: update both places together.
export function IconAgentServer({ size = 18 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 32 32" aria-hidden="true" style={{ flexShrink: 0 }}>
      <rect x="5" y="5" width="22" height="9" rx="2.5" fill="#1f2937" />
      <rect x="5" y="18" width="22" height="9" rx="2.5" fill="#374151" />
      <circle cx="10" cy="9.5" r="1.8" fill="#22c55e" />
      <circle cx="10" cy="22.5" r="1.8" fill="#22c55e" />
      <rect x="15" y="8.3" width="8" height="2.4" rx="1.2" fill="#9ca3af" />
      <rect x="15" y="21.3" width="8" height="2.4" rx="1.2" fill="#9ca3af" />
    </svg>
  )
}

// SectionIcon — one flat-color-icons glyph per Settings section
// (same icon family as the file manager, kept consistent):
// general → settings, drives → folder, sync defaults →
// synchronize, search → search, Agent → IconAgentServer (the
// official-site rack glyph), about → info.
// Network has no globe/wifi in the installed flat-color-icons set,
// so it uses the neutral line globe (IconGlobe) below; cache
// likewise uses a neutral line database cylinder (IconDatabase),
// mount a neutral line hard drive (IconHardDrive), proxy a
// neutral line pass-through glyph (IconProxy, v0.29.0).
export function SectionIcon({ section, size = 20 }: { section: 'general' | 'drives' | 'sync' | 'agent' | 'about' | 'network' | 'cache' | 'mount' | 'search' | 'proxy' | 'player' | 'gpg' | 'pro'; size?: number }) {
  if (section === 'network') return <IconGlobe size={size} />
  if (section === 'cache') return <IconDatabase size={size} />
  if (section === 'mount') return <IconHardDrive size={size} />
  if (section === 'proxy') return <IconProxy size={size} />
  if (section === 'player') return <IconPlay size={size} />
  if (section === 'gpg') return <IconKey size={size} />
  if (section === 'pro') return <IconCrown size={size} />
  if (section === 'agent') return <IconAgentServer size={size} />
  const data =
    section === 'general'
      ? settingsIcon
      : section === 'drives'
        ? folderIcon
        : section === 'sync'
          ? synchronizeIcon
          : section === 'search'
            ? searchIcon
            : infoIcon
  return <Icon icon={data} width={size} height={size} aria-hidden="true" style={{ flexShrink: 0 }} />
}

// Pro（v0.73.5）：皇冠，沿用 LineSvg 中性线条画法。
export function IconCrown({ size = 20 }: { size?: number }) {
  return (
    <LineSvg size={size}>
      <path d="M3 8l4.5 4L12 5l4.5 7L21 8l-1.6 10H4.6L3 8z" />
      <path d="M5 21h14" />
    </LineSvg>
  )
}

// GPG 私钥（v0.69.0）：钥匙 / 锁 / 开锁，flat-color-icons 里
// 没有钥匙，沿用 LineSvg 的中性线条画法（同 IconGlobe 一家）。
export function IconKey({ size = 18 }: { size?: number }) {
  return (
    <LineSvg size={size}>
      <circle cx="8" cy="15" r="4.5" />
      <path d="M11.2 11.8L20 3" />
      <path d="M16 7l3 3" />
      <path d="M13.5 9.5l2 2" />
    </LineSvg>
  )
}

export function IconLock({ size = 18 }: { size?: number }) {
  return (
    <LineSvg size={size}>
      <rect x="5" y="11" width="14" height="9" rx="2" />
      <path d="M8 11V8a4 4 0 0 1 8 0v3" />
      <circle cx="12" cy="15.5" r="1" fill="currentColor" stroke="none" />
    </LineSvg>
  )
}

export function IconUnlock({ size = 18 }: { size?: number }) {
  return (
    <LineSvg size={size}>
      <rect x="5" y="11" width="14" height="9" rx="2" />
      <path d="M8 11V8a4 4 0 0 1 7.8-1.3" />
      <circle cx="12" cy="15.5" r="1" fill="currentColor" stroke="none" />
    </LineSvg>
  )
}

export function IconDatabase({ size = 20 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
      <ellipse cx="12" cy="5" rx="8" ry="3" />
      <path d="M4 5v14c0 1.66 3.58 3 8 3s8-1.34 8-3V5" />
      <path d="M4 12c0 1.66 3.58 3 8 3s8-1.34 8-3" />
    </svg>
  )
}

// Neutral line hard-drive glyph for the Mount settings section
// (same 1.8px stroke, currentColor, 24×24 grid as IconGlobe /
// IconDatabase above).
export function IconHardDrive({ size = 20 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
      <rect x="3" y="7" width="18" height="10" rx="2" />
      <circle cx="7.5" cy="12" r="1" fill="currentColor" stroke="none" />
      <path d="M12 12h6" />
    </svg>
  )
}

// Neutral line pass-through glyph for the Proxy settings
// section (v0.29.0): traffic in, traffic out through one node —
// same 1.8px stroke, currentColor, 24×24 grid as IconGlobe /
// IconDatabase / IconHardDrive above.
export function IconProxy({ size = 20 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
      <circle cx="12" cy="12" r="9" />
      <path d="M7 12h10" />
      <path d="M10 9l-3 3 3 3" />
      <path d="M14 9l3 3-3 3" />
    </svg>
  )
}

// Neutral line SVGs (no match in flat-color-icons): a pencil for
// rename, a chevron for the advanced toggle, a globe for the
// Network settings section, a database cylinder for the Cache
// section. 1.8px stroke, currentColor, same 24×24 grid habit as
// the rest of the UI.
export function IconGlobe({ size = 20 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
      <circle cx="12" cy="12" r="9" />
      <path d="M3 12h18" />
      <path d="M12 3a13.5 13.5 0 0 1 3.5 9 13.5 13.5 0 0 1-3.5 9 13.5 13.5 0 0 1-3.5-9 13.5 13.5 0 0 1 3.5-9z" />
    </svg>
  )
}

// Overlay chrome icons (v0.14.0, fullscreen preview): the same
// neutral line style, but drawn for a dark top/bottom bar —
// currentColor so they read white on the dark mask. Chevron
// left/right are the prev/next file arrows; download / info /
// zoom / rotate / expand / copy / open-external are the top-bar
// and adaptive toolbar buttons.
function LineSvg({ size = 18, children }: { size?: number; children: React.ReactNode }) {
  return (
    <svg width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.7" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
      {children}
    </svg>
  )
}

export function IconXLine({ size = 18 }: { size?: number }) {
  return (
    <LineSvg size={size}>
      <path d="M6 6l12 12M18 6L6 18" />
    </LineSvg>
  )
}

export function IconChevronLeft({ size = 20 }: { size?: number }) {
  return (
    <LineSvg size={size}>
      <path d="M15 5l-7 7 7 7" />
    </LineSvg>
  )
}

export function IconChevronRight({ size = 20 }: { size?: number }) {
  return (
    <LineSvg size={size}>
      <path d="M9 5l7 7-7 7" />
    </LineSvg>
  )
}

// Download icon for the batch bar (v0.33.0, coloured):
// flat-color-icons `download` (blue arrow + tray). The fullscreen
// preview overlay uses IconDownloadLine below — a coloured glyph
// does not read white on a dark bar.
export function IconDownload({ size = 18 }: { size?: number }) {
  return <Icon icon={downloadIcon} width={size} height={size} aria-hidden="true" />
}

// Line download for the dark preview overlay (v0.14.0 chrome):
// the paths IconDownload used to carry.
export function IconDownloadLine({ size = 18 }: { size?: number }) {
  return (
    <LineSvg size={size}>
      <path d="M12 3v11" />
      <path d="M7 10l5 5 5-5" />
      <path d="M4 20h16" />
    </LineSvg>
  )
}

// Upload icon for the browse header (v0.31.0, coloured since
// v0.33.0): flat-color-icons `upload` (teal arrow + tray).
export function IconUpload({ size = 18 }: { size?: number }) {
  return <Icon icon={uploadIcon} width={size} height={size} aria-hidden="true" />
}

// Sync icon for the diff-preview grid (v0.35.0, coloured):
// flat-color-icons `synchronize` (orange circular arrows) — the
// "更新 → 目标" action.
export function IconSync({ size = 18 }: { size?: number }) {
  return <Icon icon={synchronizeIcon} width={size} height={size} aria-hidden="true" />
}

// Conflict icon for the diff-preview grid (v0.35.0, coloured):
// flat-color-icons `high-priority` (red diamond with a white "!") —
// the "冲突" action. The amber badge text carries the amber; the
// glyph itself is the set's own red.
export function IconConflict({ size = 18 }: { size?: number }) {
  return <Icon icon={highPriorityIcon} width={size} height={size} aria-hidden="true" />
}

// Push-to-Agent icon for the sync-job card (v0.34.0, coloured):
// flat-color-icons `export` (orange arrow leaving a box —
// "send out"). Distinct from IconUpload above: upload is a file
// going up into a tray, export is a package going out — the
// one-click push sends the task bundle out to the Agent.
export function IconPushToAgent({ size = 18 }: { size?: number }) {
  return <Icon icon={exportIcon} width={size} height={size} aria-hidden="true" />
}

// FolderBadge — a yellow folder with a small action badge at the
// bottom-right corner (2026-11-30): new folder = green plus,
// upload folder = indigo up arrow, move = indigo right arrow.
// flat-color-icons has no folder+action glyph, so the badge is
// composed from two set glyphs on a white disc — same palette,
// no hand drawing, reads at 18px.
function FolderBadge({ badge, size = 18 }: { badge: typeof folderIcon; size?: number }) {
  const b = Math.max(10, Math.round(size * 0.55))
  return (
    <span style={{ position: 'relative', display: 'inline-flex', width: size, height: size, flexShrink: 0 }} aria-hidden="true">
      <Icon icon={folderIcon} width={size} height={size} />
      <span
        style={{
          position: 'absolute',
          right: -1,
          bottom: -1,
          width: b,
          height: b,
          borderRadius: '50%',
          background: '#fff',
          display: 'inline-flex',
          alignItems: 'center',
          justifyContent: 'center',
        }}
      >
        <Icon icon={badge} width={b - 2} height={b - 2} />
      </span>
    </span>
  )
}

// New-folder icon for the browse header: folder + green plus
// badge (v0.33.0, coloured).
export function IconNewFolder({ size = 18 }: { size?: number }) {
  return <FolderBadge badge={plusIcon} size={size} />
}

// Upload-folder icon for the browse header (v0.32.0, coloured
// since v0.33.0): folder + up-arrow badge — folder + plus is new
// folder, bare up arrow is upload file.
export function IconUploadFolder({ size = 18 }: { size?: number }) {
  return <FolderBadge badge={upIcon} size={size} />
}

// Move icon for the batch bar "移动到…" (v0.33.0, coloured):
// folder + right-arrow badge — the set has no move glyph, so it
// is the same FolderBadge composition as new/upload folder.
export function IconMove({ size = 18 }: { size?: number }) {
  return <FolderBadge badge={rightIcon} size={size} />
}

// Bare folder for "所在位置" (v0.52.0): the same flat-color-icons
// yellow folder the FolderBadge compositions start from, without
// an action badge — it means "the containing folder", not an action.
export function IconFolder({ size = 18 }: { size?: number }) {
  return <Icon icon={folderIcon} width={size} height={size} aria-hidden="true" />
}

// List / grid icons for the ViewToggle (v0.33.0, coloured):
// flat-color-icons `list` (blue) and `grid` (light blue).
export function IconList({ size = 16 }: { size?: number }) {
  return <Icon icon={listIcon} width={size} height={size} aria-hidden="true" />
}

export function IconGrid({ size = 16 }: { size?: number }) {
  return <Icon icon={gridIcon} width={size} height={size} aria-hidden="true" />
}

// ---- v0.73.65 顶部工具栏单色线性图标 ----
// 用户真机截图：顶栏黄色文件夹/绿色上传/蓝色视图分段太花。
// 顶栏统一 currentColor 线性图标（同 LineSvg 1.8px 笔画）；
// 彩色只留分类 pill 与网盘官方图标。旧彩色 IconNewFolder /
// IconUpload / IconList / IconGrid 仍供其他面使用，不删。
export function IconPlusLine({ size = 16 }: { size?: number }) {
  return (
    <LineSvg size={size}>
      <path d="M12 5v14M5 12h14" />
    </LineSvg>
  )
}

export function IconFolderPlusLine({ size = 16 }: { size?: number }) {
  return (
    <LineSvg size={size}>
      <path d="M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z" />
      <path d="M12 11v6M9 14h6" />
    </LineSvg>
  )
}

export function IconUploadLine({ size = 16 }: { size?: number }) {
  return (
    <LineSvg size={size}>
      <path d="M12 16V4" />
      <path d="M7 9l5-5 5 5" />
      <path d="M4 20h16" />
    </LineSvg>
  )
}

export function IconUploadFolderLine({ size = 16 }: { size?: number }) {
  return (
    <LineSvg size={size}>
      <path d="M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z" />
      <path d="M12 17v-6" />
      <path d="M9.5 13.5L12 11l2.5 2.5" />
    </LineSvg>
  )
}

export function IconFilterLine({ size = 16 }: { size?: number }) {
  return (
    <LineSvg size={size}>
      <path d="M4 5h16l-6.2 7.2V19l-3.6-2v-4.8z" />
    </LineSvg>
  )
}

export function IconListLine({ size = 16 }: { size?: number }) {
  return (
    <LineSvg size={size}>
      <path d="M9 6h11M9 12h11M9 18h11" />
      <circle cx="4.5" cy="6" r="1" fill="currentColor" stroke="none" />
      <circle cx="4.5" cy="12" r="1" fill="currentColor" stroke="none" />
      <circle cx="4.5" cy="18" r="1" fill="currentColor" stroke="none" />
    </LineSvg>
  )
}

export function IconGridLine({ size = 16 }: { size?: number }) {
  return (
    <LineSvg size={size}>
      <rect x="4" y="4" width="7" height="7" rx="1.5" />
      <rect x="13" y="4" width="7" height="7" rx="1.5" />
      <rect x="4" y="13" width="7" height="7" rx="1.5" />
      <rect x="13" y="13" width="7" height="7" rx="1.5" />
    </LineSvg>
  )
}

export function IconRefreshLine({ size = 16 }: { size?: number }) {
  return (
    <LineSvg size={size}>
      <path d="M20 12a8 8 0 1 1-2.34-5.66" />
      <path d="M20 3v4h-4" />
    </LineSvg>
  )
}

// Star icons for favorites (v0.32.0): the hollow line star is
// drawn in currentColor (secondary text); the filled star is
// #111111 — never brand green, whose contrast on white is under
// 3:1 (the icon minimum). Same 24×24 star path in both, taken
// from the v0.32.0 demo page.
const STAR_PATH = 'M12 4.5l2.2 4.6 5 .6-3.7 3.4 1 4.9L12 15.6l-4.5 2.4 1-4.9L4.8 9.7l5-.6z'

export function IconStarLine({ size = 18 }: { size?: number }) {
  return (
    <svg
      className="star-line"
      width={size}
      height={size}
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.7"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
    >
      <path d={STAR_PATH} />
    </svg>
  )
}

export function IconStarFill({ size = 18 }: { size?: number }) {
  return (
    <svg
      className="star-fill"
      width={size}
      height={size}
      viewBox="0 0 24 24"
      fill="currentColor"
      stroke="currentColor"
      strokeWidth="1.2"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
    >
      <path d={STAR_PATH} />
    </svg>
  )
}

// Clock line icon for the Recents nav entry (v0.32.0): same
// LineSvg habit as IconShare.
export function IconClock({ size = 18 }: { size?: number }) {
  return (
    <LineSvg size={size}>
      <circle cx="12" cy="12" r="8.5" />
      <path d="M12 7.5V12l3 2" />
    </LineSvg>
  )
}

// Image line icon for the 图床 nav entry (v0.72.20).
export function IconImageLine({ size = 18 }: { size?: number }) {
  return (
    <LineSvg size={size}>
      <rect x="3.5" y="5" width="17" height="14" rx="2" />
      <circle cx="9" cy="10" r="1.6" />
      <path d="m5 17 4.5-4.5 3 3L16 12l3 3" />
    </LineSvg>
  )
}

// Gallery nav icon: a 2x2 photo grid (distinct from the image
// host's single framed picture).
export function IconGallery({ size = 18 }: { size?: number }) {
  return (
    <LineSvg size={size}>
      <rect x="3.5" y="3.5" width="7.5" height="7.5" rx="1.5" />
      <rect x="13" y="3.5" width="7.5" height="7.5" rx="1.5" />
      <rect x="3.5" y="13" width="7.5" height="7.5" rx="1.5" />
      <rect x="13" y="13" width="7.5" height="7.5" rx="1.5" />
    </LineSvg>
  )
}

export function IconInfoLine({ size = 18 }: { size?: number }) {
  return (
    <LineSvg size={size}>
      <circle cx="12" cy="12" r="9" />
      <path d="M12 11v5" />
      <path d="M12 7.5h.01" />
    </LineSvg>
  )
}

export function IconZoomIn({ size = 18 }: { size?: number }) {
  return (
    <LineSvg size={size}>
      <circle cx="11" cy="11" r="7" />
      <path d="M21 21l-4.5-4.5" />
      <path d="M11 8v6M8 11h6" />
    </LineSvg>
  )
}

export function IconZoomOut({ size = 18 }: { size?: number }) {
  return (
    <LineSvg size={size}>
      <circle cx="11" cy="11" r="7" />
      <path d="M21 21l-4.5-4.5" />
      <path d="M8 11h6" />
    </LineSvg>
  )
}

export function IconRotate({ size = 18 }: { size?: number }) {
  return (
    <LineSvg size={size}>
      <path d="M21 12a9 9 0 1 1-2.64-6.36" />
      <path d="M21 3v6h-6" />
    </LineSvg>
  )
}

export function IconExpand({ size = 18 }: { size?: number }) {
  return (
    <LineSvg size={size}>
      <path d="M8 3H5a2 2 0 0 0-2 2v3" />
      <path d="M16 3h3a2 2 0 0 1 2 2v3" />
      <path d="M8 21H5a2 2 0 0 1-2-2v-3" />
      <path d="M16 21h3a2 2 0 0 0 2-2v-3" />
    </LineSvg>
  )
}

// Copy icon for the batch bar "复制到…" (v0.33.0, coloured):
// flat-color-icons has NO copy glyph (only copyleft/copyright),
// so this is hand-drawn in the set's flat palette — a solid blue
// front page with white text lines over a light-blue back page,
// 48×48 like the set's glyphs. The preview overlay uses
// IconCopyLine below.
export function IconCopy({ size = 18 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 48 48" aria-hidden="true">
      <rect x="16" y="6" width="26" height="32" rx="2" fill="#90CAF9" />
      <rect x="6" y="12" width="26" height="32" rx="2" fill="#2196F3" />
      <rect x="11" y="19" width="16" height="3" rx="1.5" fill="#fff" />
      <rect x="11" y="25" width="16" height="3" rx="1.5" fill="#fff" />
      <rect x="11" y="31" width="11" height="3" rx="1.5" fill="#fff" />
    </svg>
  )
}

// Line copy for the dark preview overlay (v0.14.0 chrome): the
// paths IconCopy used to carry.
export function IconCopyLine({ size = 18 }: { size?: number }) {
  return (
    <LineSvg size={size}>
      <rect x="9" y="9" width="12" height="12" rx="2" />
      <path d="M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1" />
    </LineSvg>
  )
}

export function IconOpenExternal({ size = 18 }: { size?: number }) {
  return (
    <LineSvg size={size}>
      <path d="M14 4h6v6" />
      <path d="M20 4L10 14" />
      <path d="M18 13v6a1 1 0 0 1-1 1H5a1 1 0 0 1-1-1V7a1 1 0 0 1 1-1h6" />
    </LineSvg>
  )
}

// Share-nodes icon for the Shares nav entry (no match in
// flat-color-icons, same LineSvg habit as IconCopy above).
export function IconShare({ size = 18 }: { size?: number }) {
  return (
    <LineSvg size={size}>
      <circle cx="18" cy="5" r="3" />
      <circle cx="6" cy="12" r="3" />
      <circle cx="18" cy="19" r="3" />
      <line x1="8.6" y1="13.5" x2="15.4" y2="17.5" />
      <line x1="15.4" y1="6.5" x2="8.6" y2="10.5" />
    </LineSvg>
  )
}

// Neutral line SVGs (no match in flat-color-icons): a pencil for
// rename and a chevron for the advanced toggle. 1.8px stroke,
// currentColor, same 24×24 grid habit as the rest of the UI.
export function IconPencil({ size = 15 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
      <path d="M4 20l1-4L16.5 4.5a2.12 2.12 0 0 1 3 3L8 19l-4 1z" />
      <path d="M14.5 6.5l3 3" />
    </svg>
  )
}

export function IconChevronDown({ size = 14, open = false }: { size?: number; open?: boolean }) {
  return (
    <svg
      width={size}
      height={size}
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth="2"
      strokeLinecap="round"
      strokeLinejoin="round"
      aria-hidden="true"
      style={{ transform: open ? 'rotate(180deg)' : undefined, transition: 'transform 200ms cubic-bezier(0.22,1,0.36,1)' }}
    >
      <path d="M6 9l6 6 6-6" />
    </svg>
  )
}

// NavIcon — 侧栏导航全套同一线框家族（v0.73.68 语言定版）：
// 24 网格、1.7px stroke、currentColor，16px 显示。以前文件
// 浏览/同步/回收站/设置是 flat-color 彩色实心图再靠 grayscale
// 滤镜压灰、Agent 是官网机架实心图、其余是线框——只统一了
// 颜色没统一形态。官网机架图（IconAgentServer）仍在设置页
// 分类图标用，侧栏不用。
export function NavIcon({ page, size = 16 }: { page: 'browse' | 'sync' | 'agents' | 'shares' | 'settings' | 'favorites' | 'recents' | 'trash' | 'imagehost' | 'gallery'; size?: number }) {
  switch (page) {
    case 'browse':
      return (
        <LineSvg size={size}>
          <path d="M3 7.5A1.5 1.5 0 0 1 4.5 6h4l2 2.5h9A1.5 1.5 0 0 1 21 10v7.5a1.5 1.5 0 0 1-1.5 1.5h-15A1.5 1.5 0 0 1 3 17.5z" />
        </LineSvg>
      )
    case 'sync':
      return (
        <LineSvg size={size}>
          <path d="M20 12a8 8 0 0 1-13.7 5.7L4 15.5" />
          <path d="M4 20v-4.5h4.5" />
          <path d="M4 12a8 8 0 0 1 13.7-5.7L20 8.5" />
          <path d="M20 4v4.5h-4.5" />
        </LineSvg>
      )
    case 'agents':
      return (
        <LineSvg size={size}>
          <rect x="3.5" y="4" width="17" height="7" rx="2" />
          <rect x="3.5" y="13" width="17" height="7" rx="2" />
          <circle cx="7.5" cy="7.5" r="1" fill="currentColor" stroke="none" />
          <circle cx="7.5" cy="16.5" r="1" fill="currentColor" stroke="none" />
          <path d="M12 7.5h5M12 16.5h5" />
        </LineSvg>
      )
    case 'shares':
      return <IconShare size={size} />
    case 'favorites':
      return <IconStarLine size={size} />
    case 'recents':
      return <IconClock size={size} />
    case 'trash':
      return (
        <LineSvg size={size}>
          <path d="M4 6.5h16" />
          <path d="M9.5 6V4.5A.5.5 0 0 1 10 4h4a.5.5 0 0 1 .5.5V6" />
          <path d="M6 6.5l.8 12A2 2 0 0 0 8.8 20.5h6.4a2 2 0 0 0 2-2l.8-12" />
          <path d="M10 10.5v6M14 10.5v6" />
        </LineSvg>
      )
    case 'imagehost':
      return <IconImageLine size={size} />
    case 'gallery':
      return <IconGallery size={size} />
    case 'settings':
      return (
        <LineSvg size={size}>
          <circle cx="12" cy="12" r="3.2" />
          <path d="M12 2.8v2.6M12 18.6v2.6M2.8 12h2.6M18.6 12h2.6M5.5 5.5l1.8 1.8M16.7 16.7l1.8 1.8M18.5 5.5l-1.8 1.8M7.3 16.7l-1.8 1.8" />
        </LineSvg>
      )
  }
}

// ---------------------------------------------------------------- file types
const DOC_EXTS = new Set(['doc', 'docx', 'txt', 'md', 'markdown', 'rtf', 'odt', 'pdf'])
const SHEET_EXTS = new Set(['xls', 'xlsx', 'csv', 'tsv', 'numbers', 'ods'])
const SLIDE_EXTS = new Set(['ppt', 'pptx', 'key', 'odp'])
const IMAGE_EXTS = new Set(['png', 'jpg', 'jpeg', 'gif', 'webp', 'svg', 'bmp', 'heic', 'heif', 'avif', 'ico', 'tif', 'tiff', 'raw'])
const VIDEO_EXTS = new Set(['mp4', 'mkv', 'mov', 'avi', 'webm', 'm4v', 'wmv', 'flv', 'mpg', 'mpeg', 'm2ts', '3gp', 'vob', 'rmvb', 'rm'])
const AUDIO_EXTS = new Set(['mp3', 'wav', 'flac', 'aac', 'ogg', 'm4a', 'opus', 'wma'])
const ARCHIVE_EXTS = new Set(['zip', 'rar', '7z', 'tar', 'gz', 'bz2', 'xz', 'iso', 'dmg', 'pkg'])
const CODE_EXTS = new Set([
  'js', 'jsx', 'ts', 'tsx', 'py', 'go', 'rs', 'java', 'c', 'h', 'cpp', 'cc', 'cs',
  'css', 'scss', 'html', 'htm', 'json', 'yaml', 'yml', 'toml', 'xml', 'sh', 'bash', 'sql', 'php', 'rb', 'swift', 'kt',
])

function extOf(name: string): string {
  const i = name.lastIndexOf('.')
  if (i <= 0 || i === name.length - 1) return ''
  return name.slice(i + 1).toLowerCase()
}

/** FileTypeIcon — one flat-color-icons glyph per file kind, by
 *  extension. Folders get the yellow folder; unknown types get the
 *  generic `file`, never a blank. */
export function FileTypeIcon({ name, isDir, size = 18 }: { name: string; isDir: boolean; size?: number }) {
  if (isDir) {
    // v0.73.64 文件夹单色线性（Sonar 口径），不再米黄 flat-color。
    return (
      <svg width={size} height={size} viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.7" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true" style={{ flexShrink: 0 }} className="folder-line-icon">
        <path d="M3 7.5A1.5 1.5 0 0 1 4.5 6h4l2 2.5h9A1.5 1.5 0 0 1 21 10v7.5a1.5 1.5 0 0 1-1.5 1.5h-15A1.5 1.5 0 0 1 3 17.5z" />
      </svg>
    )
  }
  let data = fileIcon
  {
    const ext = extOf(name)
    if (DOC_EXTS.has(ext)) data = documentIcon
    else if (SHEET_EXTS.has(ext)) data = dataSheetIcon
    else if (SLIDE_EXTS.has(ext)) data = videoProjectorIcon
    else if (IMAGE_EXTS.has(ext)) data = imageFileIcon
    else if (VIDEO_EXTS.has(ext)) data = videoFileIcon
    else if (AUDIO_EXTS.has(ext)) data = audioFileIcon
    else if (ARCHIVE_EXTS.has(ext)) data = packageIcon
    else if (CODE_EXTS.has(ext)) data = commandLineIcon
  }
  return <Icon icon={data} width={size} height={size} aria-hidden="true" style={{ flexShrink: 0 }} />
}

/** OpenedFolderIcon — the ".." parent row in the dual-pane picker. */
export function OpenedFolderIcon({ size = 18 }: { size?: number }) {
  return <Icon icon={openedFolderIcon} width={size} height={size} aria-hidden="true" style={{ flexShrink: 0 }} />
}

// ---------------------------------------------------------------- brand logos
// Official COLOUR marks: exact Simple Icons brand shapes with inline
// SVG (no external assets): Google Drive three-colour ribbon,
// OneDrive two-tone cloud, Dropbox blue box, MEGA red disc, Box blue
// tile, S3 orange bucket / Cloudflare orange cloud for R2, pCloud
// cyan cloud, Drime green pinwheel, 天翼 blue cloud. Clear at both
// sidebar (20px) and add-drive card (32px) sizes.
const CLOUDFLARE_PATH = 'M16.5088 16.8447c.1475-.5068.0908-.9707-.1553-1.3154-.2246-.3164-.6045-.499-1.0615-.5205l-8.6592-.1123a.1559.1559 0 0 1-.1333-.0713c-.0283-.042-.0351-.0986-.021-.1553.0278-.084.1123-.1484.2036-.1562l8.7359-.1123c1.0351-.0489 2.1601-.8868 2.5537-1.9136l.499-1.3013c.0215-.0561.0293-.1128.0147-.168-.5625-2.5463-2.835-4.4453-5.5499-4.4453-2.5039 0-4.6284 1.6177-5.3876 3.8614-.4927-.3658-1.1187-.5625-1.794-.499-1.2026.119-2.1665 1.083-2.2861 2.2856-.0283.31-.0069.6128.0635.894C1.5683 13.171 0 14.7754 0 16.752c0 .1748.0142.3515.0352.5273.0141.083.0844.1475.1689.1475h15.9814c.0909 0 .1758-.0645.2032-.1553l.12-.4268zm2.7568-5.5634c-.0771 0-.1611 0-.2383.0112-.0566 0-.1054.0415-.127.0976l-.3378 1.1744c-.1475.5068-.0918.9707.1543 1.3164.2256.3164.6055.498 1.0625.5195l1.8437.1133c.0557 0 .1055.0263.1329.0703.0283.043.0351.1074.0214.1562-.0283.084-.1132.1485-.204.1553l-1.921.1123c-1.041.0488-2.1582.8867-2.5527 1.914l-.1406.3585c-.0283.0713.0215.1416.0986.1416h6.5977c.0771 0 .1474-.0489.169-.126.1122-.4082.1757-.837.1757-1.2803 0-2.6025-2.125-4.727-4.7344-4.727'

// Official logo files embedded verbatim (Wikimedia Commons / vendor sites).
const LOGO_DRIVE = 'data:image/svg+xml;base64,PHN2ZyB3aWR0aD0iODAwIiBoZWlnaHQ9Ijc0MS4zNjk2IiBmaWxsPSJub25lIiB4bWxucz0iaHR0cDovL3d3dy53My5vcmcvMjAwMC9zdmciIHhtbG5zOnN2Zz0iaHR0cDovL3d3dy53My5vcmcvMjAwMC9zdmciPgogIDxtYXNrIGlkPSJhIiB3aWR0aD0iMTY4IiBoZWlnaHQ9IjE1NCIgeD0iMTIiIHk9IjE4IiBtYXNrVW5pdHM9InVzZXJTcGFjZU9uVXNlIj4KICAgIDxwYXRoIGZpbGw9IiNmZmYiIGQ9Ik02My4wOSAzN2MxNC42MjYtMjUuMzMzIDUxLjE5My0yNS4zMzQgNjUuODE5IDBsNDUuMDMzIDc4YzE0LjYyNiAyNS4zMzQtMy42NTcgNTcuMDAxLTMyLjkxIDU3LjAwMUg1MC45NjdjLTI5LjI1MyAwLTQ3LjUzNi0zMS42NjctMzIuOTEtNTcuMDAxWiIvPgogIDwvbWFzaz4KICA8ZyBtYXNrPSJ1cmwoI2EpIiB0cmFuc2Zvcm09Im1hdHJpeCg0LjgxNDA1MzIsMCwwLDQuODE0MDUzMiwtNjIuMTQ2NzAxLC04Ni42NTIzNTYpIj4KICAgIDxwYXRoIGZpbGw9InVybCgjYikiIGQ9Ik0yMDYuOTA1IDE3Mi4wMmgtOTEuODg4bC0xOS4wMTUtMzIuOTM0IDQ1Ljk0NC03OS41NzhaIi8+CiAgICA8cGF0aCBmaWxsPSJ1cmwoI2MpIiBkPSJNLTE0LjkxOSAxNzIuMDA2IDUwLjA0IDU5LjQ5NHYuMDAyTDMxLjAzMiA5Mi40MjJoMzguMDJMMTE1IDE3Mi4wMDRsLTEyOS45MTguMDAxWiIvPgogICAgPHBhdGggZmlsbD0idXJsKCNkKSIgZD0iTTk2LjAwNy0yMC4wODUgMTQxLjk1NCA1OS41bC0xOS4wMTEgMzIuOTI4SDMxLjA0OFoiLz4KICA8L2c+CiAgPGRlZnM+CiAgICA8bGluZWFyR3JhZGllbnQgaWQ9ImIiIHgxPSIxOTMuNiIgeDI9IjEwMy4wOSIgeTE9IjE2NS42IiB5Mj0iMTExLjIxIiBncmFkaWVudFVuaXRzPSJ1c2VyU3BhY2VPblVzZSI+CiAgICAgIDxzdG9wIG9mZnNldD0iLjA5IiBzdG9wLWNvbG9yPSIjZmZlOTIxIi8+CiAgICAgIDxzdG9wIG9mZnNldD0iMSIgc3RvcC1jb2xvcj0iI2ZlYzcwMCIvPgogICAgPC9saW5lYXJHcmFkaWVudD4KICAgIDxsaW5lYXJHcmFkaWVudCBpZD0iYyIgeDE9IjExNC40IiB4Mj0iMTUuNTMiIHkxPSIxODEuNjEiIHkyPSIxMjEuOCIgZ3JhZGllbnRVbml0cz0idXNlclNwYWNlT25Vc2UiPgogICAgICA8c3RvcCBvZmZzZXQ9Ii4xNSIgc3RvcC1jb2xvcj0iI2E5YThmZiIvPgogICAgICA8c3RvcCBvZmZzZXQ9Ii4zMyIgc3RvcC1jb2xvcj0iIzZkOTdmZiIvPgogICAgICA8c3RvcCBvZmZzZXQ9Ii40OCIgc3RvcC1jb2xvcj0iIzMxODZmZiIvPgogICAgPC9saW5lYXJHcmFkaWVudD4KICAgIDxsaW5lYXJHcmFkaWVudCBpZD0iZCIgeDE9IjEyOC44OCIgeDI9IjI4LjciIHkxPSIzNy44OCIgeTI9Ijg0LjY0IiBncmFkaWVudFVuaXRzPSJ1c2VyU3BhY2VPblVzZSI+CiAgICAgIDxzdG9wIG9mZnNldD0iLjU1IiBzdG9wLWNvbG9yPSIjMGViYzVmIi8+CiAgICAgIDxzdG9wIG9mZnNldD0iLjg1IiBzdG9wLWNvbG9yPSIjNzhjOWZmIi8+CiAgICA8L2xpbmVhckdyYWRpZW50PgogIDwvZGVmcz4KPC9zdmc+Cg=='
const LOGO_ONEDRIVE = 'data:image/svg+xml;base64,PHN2ZyB4bWxucz0iaHR0cDovL3d3dy53My5vcmcvMjAwMC9zdmciIHhtbG5zOnhsaW5rPSJodHRwOi8vd3d3LnczLm9yZy8xOTk5L3hsaW5rIiB2ZXJzaW9uPSIxLjEiIHZpZXdCb3g9IjM1Ljk4IDEzOS4yIDY0OC4wMyA0MzAuODUiPgo8ZGVmcz4KPHJhZGlhbEdyYWRpZW50IGlkPSJyYWRpYWwwIiBncmFkaWVudFVuaXRzPSJ1c2VyU3BhY2VPblVzZSIgY3g9IjAiIGN5PSIwIiBmeD0iMCIgZnk9IjAiIHI9IjEiIGdyYWRpZW50VHJhbnNmb3JtPSJtYXRyaXgoMTMwLjg2NDgxNCwxNTYuODA0ODY0LC0yNjAuMDg5OTk0LDIxNy4wNjM2MDMsNDguNjY5NjAyLDIyOC43NjY0OTQpIj4KPHN0b3Agb2Zmc2V0PSIwIiBzdHlsZT0ic3RvcC1jb2xvcjpyZ2IoMjguMjM1Mjk0JSw1OC4wMzkyMTYlLDk5LjYwNzg0MyUpO3N0b3Atb3BhY2l0eToxOyIvPgo8c3RvcCBvZmZzZXQ9IjAuNjk1MDcyIiBzdHlsZT0ic3RvcC1jb2xvcjpyZ2IoMy41Mjk0MTIlLDIwLjM5MjE1NyUsNzAuMTk2MDc4JSk7c3RvcC1vcGFjaXR5OjE7Ii8+CjwvcmFkaWFsR3JhZGllbnQ+CjxyYWRpYWxHcmFkaWVudCBpZD0icmFkaWFsMSIgZ3JhZGllbnRVbml0cz0idXNlclNwYWNlT25Vc2UiIGN4PSIwIiBjeT0iMCIgZng9IjAiIGZ5PSIwIiByPSIxIiBncmFkaWVudFRyYW5zZm9ybT0ibWF0cml4KC01NzUuMjg5NjY4LDY2My41OTQwMDMsLTQ5MS43Mjg0ODgsLTQyNi4yOTQyNjcsNTk2Ljk1NjUwMSwtNi4zODAyMzUpIj4KPHN0b3Agb2Zmc2V0PSIwLjE2NTMyNyIgc3R5bGU9InN0b3AtY29sb3I6cmdiKDEzLjcyNTQ5JSw3NS4yOTQxMTglLDk5LjYwNzg0MyUpO3N0b3Atb3BhY2l0eToxOyIvPgo8c3RvcCBvZmZzZXQ9IjAuNTM0IiBzdHlsZT0ic3RvcC1jb2xvcjpyZ2IoMTAuOTgwMzkyJSw1Ni44NjI3NDUlLDEwMCUpO3N0b3Atb3BhY2l0eToxOyIvPgo8L3JhZGlhbEdyYWRpZW50Pgo8cmFkaWFsR3JhZGllbnQgaWQ9InJhZGlhbDIiIGdyYWRpZW50VW5pdHM9InVzZXJTcGFjZU9uVXNlIiBjeD0iMCIgY3k9IjAiIGZ4PSIwIiBmeT0iMCIgcj0iMSIgZ3JhZGllbnRUcmFuc2Zvcm09Im1hdHJpeCgtMTM2Ljc1MzM4MywtMTE0LjgwNjY5OCwyNjIuODE2OTM1LC0zMTMuMDU3NTYyLDE4MS4xOTY5OTUsMjQwLjM5NTk5NCkiPgo8c3RvcCBvZmZzZXQ9IjAiIHN0eWxlPSJzdG9wLWNvbG9yOnJnYigxMDAlLDEwMCUsMTAwJSk7c3RvcC1vcGFjaXR5OjAuNDsiLz4KPHN0b3Agb2Zmc2V0PSIwLjY2MDUyOCIgc3R5bGU9InN0b3AtY29sb3I6cmdiKDY3Ljg0MzEzNyUsNzUuMjk0MTE4JSwxMDAlKTtzdG9wLW9wYWNpdHk6MDsiLz4KPC9yYWRpYWxHcmFkaWVudD4KPHJhZGlhbEdyYWRpZW50IGlkPSJyYWRpYWwzIiBncmFkaWVudFVuaXRzPSJ1c2VyU3BhY2VPblVzZSIgY3g9IjAiIGN5PSIwIiBmeD0iMCIgZnk9IjAiIHI9IjEiIGdyYWRpZW50VHJhbnNmb3JtPSJtYXRyaXgoLTE1My42Mzg0MjgsLTEzMC4wMDAwNjMsMTk3LjQzMzAxNCwtMjMzLjMzMjk0OCwzNzUuMzUzOTk0LDQ1MS40MzU0OSkiPgo8c3RvcCBvZmZzZXQ9IjAiIHN0eWxlPSJzdG9wLWNvbG9yOnJnYigxLjE3NjQ3MSUsMjIuNzQ1MDk4JSw4MCUpO3N0b3Atb3BhY2l0eToxOyIvPgo8c3RvcCBvZmZzZXQ9IjEiIHN0eWxlPSJzdG9wLWNvbG9yOnJnYigyMS4xNzY0NzElLDU1LjY4NjI3NSUsMTAwJSk7c3RvcC1vcGFjaXR5OjA7Ii8+CjwvcmFkaWFsR3JhZGllbnQ+CjxyYWRpYWxHcmFkaWVudCBpZD0icmFkaWFsNCIgZ3JhZGllbnRVbml0cz0idXNlclNwYWNlT25Vc2UiIGN4PSIwIiBjeT0iMCIgZng9IjAiIGZ5PSIwIiByPSIxIiBncmFkaWVudFRyYW5zZm9ybT0ibWF0cml4KDE3NS41ODU4OTksNDA1LjE5ODAyNiwtNDM3LjQzNDUyMiwxODkuNTU1MDU1LDE2OS4zNzg0OTUsMTI1LjU4OTI5NCkiPgo8c3RvcCBvZmZzZXQ9IjAuNTkyNjE4IiBzdHlsZT0ic3RvcC1jb2xvcjpyZ2IoMjAuMzkyMTU3JSwzOS4yMTU2ODYlLDg5LjAxOTYwOCUpO3N0b3Atb3BhY2l0eTowOyIvPgo8c3RvcCBvZmZzZXQ9IjEiIHN0eWxlPSJzdG9wLWNvbG9yOnJnYigxLjE3NjQ3MSUsMjIuNzQ1MDk4JSw4MCUpO3N0b3Atb3BhY2l0eTowLjY7Ii8+CjwvcmFkaWFsR3JhZGllbnQ+CjxyYWRpYWxHcmFkaWVudCBpZD0icmFkaWFsNSIgZ3JhZGllbnRVbml0cz0idXNlclNwYWNlT25Vc2UiIGN4PSIwIiBjeT0iMCIgZng9IjAiIGZ5PSIwIiByPSIxIiBncmFkaWVudFRyYW5zZm9ybT0ibWF0cml4KC00NTkuMzI5NDkxLDQ1OS4zMjk0OTEsLTcxOS42MTQ0NTUsLTcxOS42MTQ0NTUsNTg5Ljg3NjQ5OSwzOS40ODQ2NDkpIj4KPHN0b3Agb2Zmc2V0PSIwIiBzdHlsZT0ic3RvcC1jb2xvcjpyZ2IoMjkuNDExNzY1JSw5OS4yMTU2ODYlLDkwLjk4MDM5MiUpO3N0b3Atb3BhY2l0eTowLjg5ODAzOTsiLz4KPHN0b3Agb2Zmc2V0PSIwLjU0MzkzNyIgc3R5bGU9InN0b3AtY29sb3I6cmdiKDI5LjQxMTc2NSUsOTkuMjE1Njg2JSw5MC45ODAzOTIlKTtzdG9wLW9wYWNpdHk6MDsiLz4KPC9yYWRpYWxHcmFkaWVudD4KPGxpbmVhckdyYWRpZW50IGlkPSJsaW5lYXIwIiBncmFkaWVudFVuaXRzPSJ1c2VyU3BhY2VPblVzZSIgeDE9IjI5Ljk5OTcwMSIgeTE9IjM3Ljk4MjMiIHgyPSIyOS45OTk3MDEiIHkyPSIxOC4zOTgxOTkiIGdyYWRpZW50VHJhbnNmb3JtPSJtYXRyaXgoMTUsMCwwLDE1LDAsMCkiPgo8c3RvcCBvZmZzZXQ9IjAiIHN0eWxlPSJzdG9wLWNvbG9yOnJnYigwJSw1Mi41NDkwMiUsMTAwJSk7c3RvcC1vcGFjaXR5OjE7Ii8+CjxzdG9wIG9mZnNldD0iMC40OSIgc3R5bGU9InN0b3AtY29sb3I6cmdiKDAlLDczLjMzMzMzMyUsMTAwJSk7c3RvcC1vcGFjaXR5OjE7Ii8+CjwvbGluZWFyR3JhZGllbnQ+CjxyYWRpYWxHcmFkaWVudCBpZD0icmFkaWFsNiIgZ3JhZGllbnRVbml0cz0idXNlclNwYWNlT25Vc2UiIGN4PSIwIiBjeT0iMCIgZng9IjAiIGZ5PSIwIiByPSIxIiBncmFkaWVudFRyYW5zZm9ybT0ibWF0cml4KDI3My42MjIxMDgsMTA4LjUxMzY4NCwtMjA1LjQ4ODQyOCw1MTguMTQ4MjYxLDI5Ni40ODg0OTUsMzA3LjQ0MTQ5MikiPgo8c3RvcCBvZmZzZXQ9IjAiIHN0eWxlPSJzdG9wLWNvbG9yOnJnYigxMDAlLDEwMCUsMTAwJSk7c3RvcC1vcGFjaXR5OjAuNDsiLz4KPHN0b3Agb2Zmc2V0PSIwLjc4NTI2MiIgc3R5bGU9InN0b3AtY29sb3I6cmdiKDEwMCUsMTAwJSwxMDAlKTtzdG9wLW9wYWNpdHk6MDsiLz4KPC9yYWRpYWxHcmFkaWVudD4KPHJhZGlhbEdyYWRpZW50IGlkPSJyYWRpYWw3IiBncmFkaWVudFVuaXRzPSJ1c2VyU3BhY2VPblVzZSIgY3g9IjAiIGN5PSIwIiBmeD0iMCIgZnk9IjAiIHI9IjEiIGdyYWRpZW50VHJhbnNmb3JtPSJtYXRyaXgoLTMwNS42ODM5MDksMjYzLjQ1OTIyMywtMjY0LjM1MjMyNCwtMzA2LjcyMDE0Nyw2NzQuODQ1NTA1LDI0OS4zNzgwMDQpIj4KPHN0b3Agb2Zmc2V0PSIwIiBzdHlsZT0ic3RvcC1jb2xvcjpyZ2IoMjkuNDExNzY1JSw5OS4yMTU2ODYlLDkwLjk4MDM5MiUpO3N0b3Atb3BhY2l0eTowLjg5ODAzOTsiLz4KPHN0b3Agb2Zmc2V0PSIwLjU4NDcyNCIgc3R5bGU9InN0b3AtY29sb3I6cmdiKDI5LjQxMTc2NSUsOTkuMjE1Njg2JSw5MC45ODAzOTIlKTtzdG9wLW9wYWNpdHk6MDsiLz4KPC9yYWRpYWxHcmFkaWVudD4KPC9kZWZzPgo8ZyBpZD0ic3VyZmFjZTEiPgo8cGF0aCBzdHlsZT0iIHN0cm9rZTpub25lO2ZpbGwtcnVsZTpub256ZXJvO2ZpbGw6dXJsKCNyYWRpYWwwKTsiIGQ9Ik0gMjE1LjA3ODEyNSAyMDUuMDg5ODQ0IEMgMTE2LjAxMTcxOSAyMDUuMDkzNzUgNDEuOTU3MDMxIDI4Ni4xODc1IDM2LjM4MjgxMiAzNzYuNTI3MzQ0IEMgMzkuODM1OTM4IDM5NS45OTIxODggNTEuMTc1NzgxIDQzNC40Mjk2ODggNjguOTQxNDA2IDQzMi40NTcwMzEgQyA5MS4xNDQ1MzEgNDI5Ljk4ODI4MSAxNDcuMDY2NDA2IDQzMi40NTcwMzEgMTk0Ljc2NTYyNSAzNDYuMTA1NDY5IEMgMjI5LjYwOTM3NSAyODMuMDI3MzQ0IDMwMS4yODUxNTYgMjA1LjA4NTkzOCAyMTUuMDc4MTI1IDIwNS4wODk4NDQgWiBNIDIxNS4wNzgxMjUgMjA1LjA4OTg0NCAiLz4KPHBhdGggc3R5bGU9IiBzdHJva2U6bm9uZTtmaWxsLXJ1bGU6bm9uemVybztmaWxsOnVybCgjcmFkaWFsMSk7IiBkPSJNIDE5Mi4xNzE4NzUgMjM4LjgxMjUgQyAxNTguODcxMDk0IDI5MS41MzUxNTYgMTE0LjA0Mjk2OSAzNjcuMDg1OTM4IDk4LjkxNDA2MiAzOTAuODU5Mzc1IEMgODAuOTI5Njg4IDQxOS4xMjEwOTQgMzMuMzA0Njg4IDQwNy4xMTMyODEgMzcuMjUgMzY2LjYwOTM3NSBDIDM2Ljg2MzI4MSAzNjkuODk0NTMxIDM2LjU2MjUgMzczLjIxMDkzOCAzNi4zNTU0NjkgMzc2LjU0Njg3NSBDIDI5Ljg0Mzc1IDQ4MS45MzM1OTQgMTEzLjM5ODQzOCA1NjkuNDUzMTI1IDIxNy4zNzUgNTY5LjQ1MzEyNSBDIDMzMS45Njg3NSA1NjkuNDUzMTI1IDYwNS4yNjk1MzEgNDI2LjY3MTg3NSA1NzcuNjA5Mzc1IDI4My42MDkzNzUgQyA1NDguNDU3MDMxIDE5OS41MTk1MzEgNDY2LjUyMzQzOCAxMzkuMjAzMTI1IDM3My42NjQwNjIgMTM5LjIwMzEyNSBDIDI4MC44MDg1OTQgMTM5LjIwMzEyNSAyMjEuMjk2ODc1IDE5Mi42OTkyMTkgMTkyLjE3MTg3NSAyMzguODEyNSBaIE0gMTkyLjE3MTg3NSAyMzguODEyNSAiLz4KPHBhdGggc3R5bGU9IiBzdHJva2U6bm9uZTtmaWxsLXJ1bGU6bm9uemVybztmaWxsOnVybCgjcmFkaWFsMik7IiBkPSJNIDE5Mi4xNzE4NzUgMjM4LjgxMjUgQyAxNTguODcxMDk0IDI5MS41MzUxNTYgMTE0LjA0Mjk2OSAzNjcuMDg1OTM4IDk4LjkxNDA2MiAzOTAuODU5Mzc1IEMgODAuOTI5Njg4IDQxOS4xMjEwOTQgMzMuMzA0Njg4IDQwNy4xMTMyODEgMzcuMjUgMzY2LjYwOTM3NSBDIDM2Ljg2MzI4MSAzNjkuODk0NTMxIDM2LjU2MjUgMzczLjIxMDkzOCAzNi4zNTU0NjkgMzc2LjU0Njg3NSBDIDI5Ljg0Mzc1IDQ4MS45MzM1OTQgMTEzLjM5ODQzOCA1NjkuNDUzMTI1IDIxNy4zNzUgNTY5LjQ1MzEyNSBDIDMzMS45Njg3NSA1NjkuNDUzMTI1IDYwNS4yNjk1MzEgNDI2LjY3MTg3NSA1NzcuNjA5Mzc1IDI4My42MDkzNzUgQyA1NDguNDU3MDMxIDE5OS41MTk1MzEgNDY2LjUyMzQzOCAxMzkuMjAzMTI1IDM3My42NjQwNjIgMTM5LjIwMzEyNSBDIDI4MC44MDg1OTQgMTM5LjIwMzEyNSAyMjEuMjk2ODc1IDE5Mi42OTkyMTkgMTkyLjE3MTg3NSAyMzguODEyNSBaIE0gMTkyLjE3MTg3NSAyMzguODEyNSAiLz4KPHBhdGggc3R5bGU9IiBzdHJva2U6bm9uZTtmaWxsLXJ1bGU6bm9uemVybztmaWxsOnVybCgjcmFkaWFsMyk7IiBkPSJNIDE5Mi4xNzE4NzUgMjM4LjgxMjUgQyAxNTguODcxMDk0IDI5MS41MzUxNTYgMTE0LjA0Mjk2OSAzNjcuMDg1OTM4IDk4LjkxNDA2MiAzOTAuODU5Mzc1IEMgODAuOTI5Njg4IDQxOS4xMjEwOTQgMzMuMzA0Njg4IDQwNy4xMTMyODEgMzcuMjUgMzY2LjYwOTM3NSBDIDM2Ljg2MzI4MSAzNjkuODk0NTMxIDM2LjU2MjUgMzczLjIxMDkzOCAzNi4zNTU0NjkgMzc2LjU0Njg3NSBDIDI5Ljg0Mzc1IDQ4MS45MzM1OTQgMTEzLjM5ODQzOCA1NjkuNDUzMTI1IDIxNy4zNzUgNTY5LjQ1MzEyNSBDIDMzMS45Njg3NSA1NjkuNDUzMTI1IDYwNS4yNjk1MzEgNDI2LjY3MTg3NSA1NzcuNjA5Mzc1IDI4My42MDkzNzUgQyA1NDguNDU3MDMxIDE5OS41MTk1MzEgNDY2LjUyMzQzOCAxMzkuMjAzMTI1IDM3My42NjQwNjIgMTM5LjIwMzEyNSBDIDI4MC44MDg1OTQgMTM5LjIwMzEyNSAyMjEuMjk2ODc1IDE5Mi42OTkyMTkgMTkyLjE3MTg3NSAyMzguODEyNSBaIE0gMTkyLjE3MTg3NSAyMzguODEyNSAiLz4KPHBhdGggc3R5bGU9IiBzdHJva2U6bm9uZTtmaWxsLXJ1bGU6bm9uemVybztmaWxsOnVybCgjcmFkaWFsNCk7IiBkPSJNIDE5Mi4xNzE4NzUgMjM4LjgxMjUgQyAxNTguODcxMDk0IDI5MS41MzUxNTYgMTE0LjA0Mjk2OSAzNjcuMDg1OTM4IDk4LjkxNDA2MiAzOTAuODU5Mzc1IEMgODAuOTI5Njg4IDQxOS4xMjEwOTQgMzMuMzA0Njg4IDQwNy4xMTMyODEgMzcuMjUgMzY2LjYwOTM3NSBDIDM2Ljg2MzI4MSAzNjkuODk0NTMxIDM2LjU2MjUgMzczLjIxMDkzOCAzNi4zNTU0NjkgMzc2LjU0Njg3NSBDIDI5Ljg0Mzc1IDQ4MS45MzM1OTQgMTEzLjM5ODQzOCA1NjkuNDUzMTI1IDIxNy4zNzUgNTY5LjQ1MzEyNSBDIDMzMS45Njg3NSA1NjkuNDUzMTI1IDYwNS4yNjk1MzEgNDI2LjY3MTg3NSA1NzcuNjA5Mzc1IDI4My42MDkzNzUgQyA1NDguNDU3MDMxIDE5OS41MTk1MzEgNDY2LjUyMzQzOCAxMzkuMjAzMTI1IDM3My42NjQwNjIgMTM5LjIwMzEyNSBDIDI4MC44MDg1OTQgMTM5LjIwMzEyNSAyMjEuMjk2ODc1IDE5Mi42OTkyMTkgMTkyLjE3MTg3NSAyMzguODEyNSBaIE0gMTkyLjE3MTg3NSAyMzguODEyNSAiLz4KPHBhdGggc3R5bGU9IiBzdHJva2U6bm9uZTtmaWxsLXJ1bGU6bm9uemVybztmaWxsOnVybCgjcmFkaWFsNSk7IiBkPSJNIDE5Mi4xNzE4NzUgMjM4LjgxMjUgQyAxNTguODcxMDk0IDI5MS41MzUxNTYgMTE0LjA0Mjk2OSAzNjcuMDg1OTM4IDk4LjkxNDA2MiAzOTAuODU5Mzc1IEMgODAuOTI5Njg4IDQxOS4xMjEwOTQgMzMuMzA0Njg4IDQwNy4xMTMyODEgMzcuMjUgMzY2LjYwOTM3NSBDIDM2Ljg2MzI4MSAzNjkuODk0NTMxIDM2LjU2MjUgMzczLjIxMDkzOCAzNi4zNTU0NjkgMzc2LjU0Njg3NSBDIDI5Ljg0Mzc1IDQ4MS45MzM1OTQgMTEzLjM5ODQzOCA1NjkuNDUzMTI1IDIxNy4zNzUgNTY5LjQ1MzEyNSBDIDMzMS45Njg3NSA1NjkuNDUzMTI1IDYwNS4yNjk1MzEgNDI2LjY3MTg3NSA1NzcuNjA5Mzc1IDI4My42MDkzNzUgQyA1NDguNDU3MDMxIDE5OS41MTk1MzEgNDY2LjUyMzQzOCAxMzkuMjAzMTI1IDM3My42NjQwNjIgMTM5LjIwMzEyNSBDIDI4MC44MDg1OTQgMTM5LjIwMzEyNSAyMjEuMjk2ODc1IDE5Mi42OTkyMTkgMTkyLjE3MTg3NSAyMzguODEyNSBaIE0gMTkyLjE3MTg3NSAyMzguODEyNSAiLz4KPHBhdGggc3R5bGU9IiBzdHJva2U6bm9uZTtmaWxsLXJ1bGU6bm9uemVybztmaWxsOnVybCgjbGluZWFyMCk7IiBkPSJNIDIxNS42OTkyMTkgNTY5LjQ5NjA5NCBDIDIxNS42OTkyMTkgNTY5LjQ5NjA5NCA0ODkuMzIwMzEyIDU3MC4wMzUxNTYgNTM1LjczNDM3NSA1NzAuMDM1MTU2IEMgNjE5Ljk2MDkzOCA1NzAuMDM1MTU2IDY4NCA1MDEuMjczNDM4IDY4NCA0MjEuMDMxMjUgQyA2ODQgMzQwLjc4OTA2MiA2MTguNjcxODc1IDI3Mi40NDUzMTIgNTM1LjczNDM3NSAyNzIuNDQ1MzEyIEMgNDUyLjc5Mjk2OSAyNzIuNDQ1MzEyIDQwNS4wMjczNDQgMzM0LjQ5MjE4OCAzNjkuMTUyMzQ0IDQwMi4yMjY1NjIgQyAzMjcuMTE3MTg4IDQ4MS41OTM3NSAyNzMuNDg4MjgxIDU2OC41NDY4NzUgMjE1LjY5OTIxOSA1NjkuNDk2MDk0IFogTSAyMTUuNjk5MjE5IDU2OS40OTYwOTQgIi8+CjxwYXRoIHN0eWxlPSIgc3Ryb2tlOm5vbmU7ZmlsbC1ydWxlOm5vbnplcm87ZmlsbDp1cmwoI3JhZGlhbDYpOyIgZD0iTSAyMTUuNjk5MjE5IDU2OS40OTYwOTQgQyAyMTUuNjk5MjE5IDU2OS40OTYwOTQgNDg5LjMyMDMxMiA1NzAuMDM1MTU2IDUzNS43MzQzNzUgNTcwLjAzNTE1NiBDIDYxOS45NjA5MzggNTcwLjAzNTE1NiA2ODQgNTAxLjI3MzQzOCA2ODQgNDIxLjAzMTI1IEMgNjg0IDM0MC43ODkwNjIgNjE4LjY3MTg3NSAyNzIuNDQ1MzEyIDUzNS43MzQzNzUgMjcyLjQ0NTMxMiBDIDQ1Mi43OTI5NjkgMjcyLjQ0NTMxMiA0MDUuMDI3MzQ0IDMzNC40OTIxODggMzY5LjE1MjM0NCA0MDIuMjI2NTYyIEMgMzI3LjExNzE4OCA0ODEuNTkzNzUgMjczLjQ4ODI4MSA1NjguNTQ2ODc1IDIxNS42OTkyMTkgNTY5LjQ5NjA5NCBaIE0gMjE1LjY5OTIxOSA1NjkuNDk2MDk0ICIvPgo8cGF0aCBzdHlsZT0iIHN0cm9rZTpub25lO2ZpbGwtcnVsZTpub256ZXJvO2ZpbGw6dXJsKCNyYWRpYWw3KTsiIGQ9Ik0gMjE1LjY5OTIxOSA1NjkuNDk2MDk0IEMgMjE1LjY5OTIxOSA1NjkuNDk2MDk0IDQ4OS4zMjAzMTIgNTcwLjAzNTE1NiA1MzUuNzM0Mzc1IDU3MC4wMzUxNTYgQyA2MTkuOTYwOTM4IDU3MC4wMzUxNTYgNjg0IDUwMS4yNzM0MzggNjg0IDQyMS4wMzEyNSBDIDY4NCAzNDAuNzg5MDYyIDYxOC42NzE4NzUgMjcyLjQ0NTMxMiA1MzUuNzM0Mzc1IDI3Mi40NDUzMTIgQyA0NTIuNzkyOTY5IDI3Mi40NDUzMTIgNDA1LjAyNzM0NCAzMzQuNDkyMTg4IDM2OS4xNTIzNDQgNDAyLjIyNjU2MiBDIDMyNy4xMTcxODggNDgxLjU5Mzc1IDI3My40ODgyODEgNTY4LjU0Njg3NSAyMTUuNjk5MjE5IDU2OS40OTYwOTQgWiBNIDIxNS42OTkyMTkgNTY5LjQ5NjA5NCAiLz4KPC9nPgo8L3N2Zz4='
// Microsoft SharePoint 官方图标（Wikimedia Commons
// Microsoft Office SharePoint (2025–present).svg，原图内嵌，
// 与上面几家同源同法，不重画）。
const LOGO_SHAREPOINT = 'data:image/svg+xml;base64,PD94bWwgdmVyc2lvbj0iMS4wIiBlbmNvZGluZz0iVVRGLTgiPz4KPHN2ZyB4bWxucz0iaHR0cDovL3d3dy53My5vcmcvMjAwMC9zdmciIHhtbG5zOnhsaW5rPSJodHRwOi8vd3d3LnczLm9yZy8xOTk5L3hsaW5rIiB3aWR0aD0iNDUwcHgiIGhlaWdodD0iNTAwcHgiIHZpZXdCb3g9IjAgMCA0NTAgNTAwIiB2ZXJzaW9uPSIxLjEiPgo8ZGVmcz4KPGxpbmVhckdyYWRpZW50IGlkPSJsaW5lYXIwIiBncmFkaWVudFVuaXRzPSJ1c2VyU3BhY2VPblVzZSIgeDE9IjkyLjE4IiB5MT0iNDc3LjQ4MDAxMSIgeDI9IjI5Mi4yOTAwMDkiIHkyPSIyMTQuODM5OTk2IiBncmFkaWVudFRyYW5zZm9ybT0ibWF0cml4KDEsMCwwLC0xLDAsNTAyKSI+CjxzdG9wIG9mZnNldD0iMCIgc3R5bGU9InN0b3AtY29sb3I6cmdiKDAlLDg5LjAxOTYwOCUsODcuNDUwOTglKTtzdG9wLW9wYWNpdHk6MTsiLz4KPHN0b3Agb2Zmc2V0PSIwLjQxIiBzdHlsZT0ic3RvcC1jb2xvcjpyZ2IoMCUsNTkuMjE1Njg2JSw2NS44ODIzNTMlKTtzdG9wLW9wYWNpdHk6MTsiLz4KPHN0b3Agb2Zmc2V0PSIxIiBzdHlsZT0ic3RvcC1jb2xvcjpyZ2IoMCUsNDYuNjY2NjY3JSw1Ni44NjI3NDUlKTtzdG9wLW9wYWNpdHk6MTsiLz4KPC9saW5lYXJHcmFkaWVudD4KPHJhZGlhbEdyYWRpZW50IGlkPSJyYWRpYWwwIiBncmFkaWVudFVuaXRzPSJ1c2VyU3BhY2VPblVzZSIgY3g9Ii03NzcuMTQwMDE1IiBjeT0iNzcwLjg0MDAyNyIgZng9Ii03NzcuMTQwMDE1IiBmeT0iNzcwLjg0MDAyNyIgcj0iMC45IiBncmFkaWVudFRyYW5zZm9ybT0ibWF0cml4KC05OC4wMjIwNTIsLTIzNi44Nzk5NjgsLTQyNi41NTU1MTcsMTc1Ljk3ODA0MSwyNTI4NjguMTI1LC0zMTkzOTMuNzE4NzUpIj4KPHN0b3Agb2Zmc2V0PSIwLjI5IiBzdHlsZT0ic3RvcC1jb2xvcjpyZ2IoMCUsMjMuMTM3MjU1JSwzNi40NzA1ODglKTtzdG9wLW9wYWNpdHk6MC4yOyIvPgo8c3RvcCBvZmZzZXQ9IjAuNjEiIHN0eWxlPSJzdG9wLWNvbG9yOnJnYigwJSwyOS4wMTk2MDglLDQyLjM1Mjk0MSUpO3N0b3Atb3BhY2l0eTowLjEzODAzOTsiLz4KPHN0b3Agb2Zmc2V0PSIwLjk3IiBzdHlsZT0ic3RvcC1jb2xvcjpyZ2IoMCUsNDMuNTI5NDEyJSw1OC4wMzkyMTYlKTtzdG9wLW9wYWNpdHk6MDsiLz4KPC9yYWRpYWxHcmFkaWVudD4KPHJhZGlhbEdyYWRpZW50IGlkPSJyYWRpYWwxIiBncmFkaWVudFVuaXRzPSJ1c2VyU3BhY2VPblVzZSIgY3g9Ii03ODUuMjI5OTgiIGN5PSI3NjYuOTAwMDI0IiBmeD0iLTc4NS4yMjk5OCIgZnk9Ijc2Ni45MDAwMjQiIHI9IjAuOSIgZ3JhZGllbnRUcmFuc2Zvcm09Im1hdHJpeCgtODEuMzY4NjM5LC0yMDAuNDg3MjA1LC0zNjAuNTgyODc5LDE0NS44OTU4ODMsMjEyODU1LjczNDM3NSwtMjY5MDU3LjM3NSkiPgo8c3RvcCBvZmZzZXQ9IjAuMjYiIHN0eWxlPSJzdG9wLWNvbG9yOnJnYigwJSwxNi40NzA1ODglLDI1Ljg4MjM1MyUpO3N0b3Atb3BhY2l0eTowLjMwOTgwNDsiLz4KPHN0b3Agb2Zmc2V0PSIwLjYxIiBzdHlsZT0ic3RvcC1jb2xvcjpyZ2IoMCUsMjUuODgyMzUzJSwzOC4wMzkyMTYlKTtzdG9wLW9wYWNpdHk6MC4yMTM4MjU7Ii8+CjxzdG9wIG9mZnNldD0iMC45NyIgc3R5bGU9InN0b3AtY29sb3I6cmdiKDAlLDQzLjUyOTQxMiUsNTguMDM5MjE2JSk7c3RvcC1vcGFjaXR5OjA7Ii8+CjwvcmFkaWFsR3JhZGllbnQ+CjxyYWRpYWxHcmFkaWVudCBpZD0icmFkaWFsMiIgZ3JhZGllbnRVbml0cz0idXNlclNwYWNlT25Vc2UiIGN4PSItNzM5Ljg0MDAyNyIgY3k9Ijg3Mi43MTAwMjIiIGZ4PSItNzM5Ljg0MDAyNyIgZnk9Ijg3Mi43MTAwMjIiIHI9IjAuOSIgZ3JhZGllbnRUcmFuc2Zvcm09Im1hdHJpeCgtMTAyLjUzMzEzLDE0OS4yNDI0MzcsMTQ5LjQ2ODAxNSwxMDIuMzgxMzY5LC0yMDYwMjQuNSwyMTA5NC4yMjA3MDMpIj4KPHN0b3Agb2Zmc2V0PSIwIiBzdHlsZT0ic3RvcC1jb2xvcjpyZ2IoNDcuMDU4ODI0JSw5Mi45NDExNzYlLDEwMCUpO3N0b3Atb3BhY2l0eTowLjY5ODAzOTsiLz4KPHN0b3Agb2Zmc2V0PSIxIiBzdHlsZT0ic3RvcC1jb2xvcjpyZ2IoMTcuMjU0OTAyJSw4MS4xNzY0NzElLDc5LjIxNTY4NiUpO3N0b3Atb3BhY2l0eTowOyIvPgo8L3JhZGlhbEdyYWRpZW50Pgo8bGluZWFyR3JhZGllbnQgaWQ9ImxpbmVhcjEiIGdyYWRpZW50VW5pdHM9InVzZXJTcGFjZU9uVXNlIiB4MT0iMjQ1LjEzOTk5OSIgeTE9IjMzMS41NzAwMDciIHgyPSI0MTEuODk5OTk0IiB5Mj0iMTEyLjY5OTk5NyIgZ3JhZGllbnRUcmFuc2Zvcm09Im1hdHJpeCgxLDAsMCwtMSwwLDUwMikiPgo8c3RvcCBvZmZzZXQ9IjAiIHN0eWxlPSJzdG9wLWNvbG9yOnJnYigwJSw4OS4wMTk2MDglLDg3LjQ1MDk4JSk7c3RvcC1vcGFjaXR5OjE7Ii8+CjxzdG9wIG9mZnNldD0iMC40OCIgc3R5bGU9InN0b3AtY29sb3I6cmdiKDAlLDYzLjUyOTQxMiUsNzIuMTU2ODYzJSk7c3RvcC1vcGFjaXR5OjE7Ii8+CjxzdG9wIG9mZnNldD0iMC45NSIgc3R5bGU9InN0b3AtY29sb3I6cmdiKDAlLDM4LjgyMzUyOSUsNDguNjI3NDUxJSk7c3RvcC1vcGFjaXR5OjE7Ii8+CjwvbGluZWFyR3JhZGllbnQ+CjxyYWRpYWxHcmFkaWVudCBpZD0icmFkaWFsMyIgZ3JhZGllbnRVbml0cz0idXNlclNwYWNlT25Vc2UiIGN4PSItNzQ2LjM4MDAwNSIgY3k9Ijc0My43NSIgZng9Ii03NDYuMzgwMDA1IiBmeT0iNzQzLjc1IiByPSIwLjkiIGdyYWRpZW50VHJhbnNmb3JtPSJtYXRyaXgoNTYuNjA3Mjk2LC0xNjIuMjgwMzQyLC0yOTIuODM5ODIzLC0xMDEuODMxODk1LDI2MDI5Ni4yNjU2MjUsLTQ1MDE5LjI1KSI+CjxzdG9wIG9mZnNldD0iMCIgc3R5bGU9InN0b3AtY29sb3I6cmdiKDAlLDIzLjEzNzI1NSUsMzYuNDcwNTg4JSk7c3RvcC1vcGFjaXR5OjAuNTAxOTYxOyIvPgo8c3RvcCBvZmZzZXQ9IjAuNDkiIHN0eWxlPSJzdG9wLWNvbG9yOnJnYigwJSwyOS44MDM5MjIlLDQyLjM1Mjk0MSUpO3N0b3Atb3BhY2l0eTowLjM2MjE5OTsiLz4KPHN0b3Agb2Zmc2V0PSIwLjk3IiBzdHlsZT0ic3RvcC1jb2xvcjpyZ2IoMCUsNDcuODQzMTM3JSw1Mi41NDkwMiUpO3N0b3Atb3BhY2l0eTowOyIvPgo8L3JhZGlhbEdyYWRpZW50Pgo8cmFkaWFsR3JhZGllbnQgaWQ9InJhZGlhbDQiIGdyYWRpZW50VW5pdHM9InVzZXJTcGFjZU9uVXNlIiBjeD0iLTc0MS40NjAwMjIiIGN5PSI4ODguOTA5OTczIiBmeD0iLTc0MS40NjAwMjIiIGZ5PSI4ODguOTA5OTczIiByPSIwLjkiIGdyYWRpZW50VHJhbnNmb3JtPSJtYXRyaXgoLTg1LjQ0MzMyNywxMjQuMzY3MzE4LDEyNC41NTI1NTksODUuMzE0OTgsLTE3MzY3NS42ODc1LDE2NTQ2LjkwMDM5MSkiPgo8c3RvcCBvZmZzZXQ9IjAiIHN0eWxlPSJzdG9wLWNvbG9yOnJnYig0Ny4wNTg4MjQlLDkyLjk0MTE3NiUsMTAwJSk7c3RvcC1vcGFjaXR5OjAuNjk4MDM5OyIvPgo8c3RvcCBvZmZzZXQ9IjEiIHN0eWxlPSJzdG9wLWNvbG9yOnJnYigxNy4yNTQ5MDIlLDgxLjE3NjQ3MSUsNzkuMjE1Njg2JSk7c3RvcC1vcGFjaXR5OjA7Ii8+CjwvcmFkaWFsR3JhZGllbnQ+CjxsaW5lYXJHcmFkaWVudCBpZD0ibGluZWFyMiIgZ3JhZGllbnRVbml0cz0idXNlclNwYWNlT25Vc2UiIHgxPSIxNTMuNDE5OTk4IiB5MT0iMjE0LjUyOTk5OSIgeDI9IjI1OS43MDk5OTEiIHkyPSIxLjk3IiBncmFkaWVudFRyYW5zZm9ybT0ibWF0cml4KDEsMCwwLC0xLDAsNTAyKSI+CjxzdG9wIG9mZnNldD0iMC4wNSIgc3R5bGU9InN0b3AtY29sb3I6cmdiKDQ1Ljg4MjM1MyUsMTAwJSw5Ni40NzA1ODglKTtzdG9wLW9wYWNpdHk6MTsiLz4KPHN0b3Agb2Zmc2V0PSIwLjUxIiBzdHlsZT0ic3RvcC1jb2xvcjpyZ2IoMCUsNzguMDM5MjE2JSw4MS45NjA3ODQlKTtzdG9wLW9wYWNpdHk6MTsiLz4KPHN0b3Agb2Zmc2V0PSIwLjk2IiBzdHlsZT0ic3RvcC1jb2xvcjpyZ2IoMCUsNTguODIzNTI5JSw2Ny44NDMxMzclKTtzdG9wLW9wYWNpdHk6MTsiLz4KPC9saW5lYXJHcmFkaWVudD4KPGxpbmVhckdyYWRpZW50IGlkPSJsaW5lYXIzIiBncmFkaWVudFVuaXRzPSJ1c2VyU3BhY2VPblVzZSIgeDE9IjI5Mi40NDAwMDIiIHkxPSItMTIuMjciIHgyPSIyMzUuNjMwMDA1IiB5Mj0iNjcuNDQ5OTk3IiBncmFkaWVudFRyYW5zZm9ybT0ibWF0cml4KDEsMCwwLC0xLDAsNTAyKSI+CjxzdG9wIG9mZnNldD0iMC4yNiIgc3R5bGU9InN0b3AtY29sb3I6cmdiKDUuNDkwMTk2JSwzNS4yOTQxMTglLDM2LjQ3MDU4OCUpO3N0b3Atb3BhY2l0eTowLjMyMTU2OTsiLz4KPHN0b3Agb2Zmc2V0PSIwLjU0IiBzdHlsZT0ic3RvcC1jb2xvcjpyZ2IoNy4wNTg4MjQlLDQyLjM1Mjk0MSUsNDEuOTYwNzg0JSk7c3RvcC1vcGFjaXR5OjAuMjIxOTQ1OyIvPgo8c3RvcCBvZmZzZXQ9IjAuOTciIHN0eWxlPSJzdG9wLWNvbG9yOnJnYigxMC45ODAzOTIlLDU4LjAzOTIxNiUsNTQuMTE3NjQ3JSk7c3RvcC1vcGFjaXR5OjA7Ii8+CjwvbGluZWFyR3JhZGllbnQ+CjxyYWRpYWxHcmFkaWVudCBpZD0icmFkaWFsNSIgZ3JhZGllbnRVbml0cz0idXNlclNwYWNlT25Vc2UiIGN4PSItNjg2LjU5OTk3NiIgY3k9IjgwNC4xNzk5OTMiIGZ4PSItNjg2LjU5OTk3NiIgZnk9IjgwNC4xNzk5OTMiIHI9IjAuOSIgZ3JhZGllbnRUcmFuc2Zvcm09Im1hdHJpeCgyMjIuODg3MDAzLDIyMi41NzYwMDQsMjIyLjkyNjExNSwtMjIyLjUzNzM4MSwtMjYyMDguMTY5OTIyLDMzMjAyNS41MzEyNSkiPgo8c3RvcCBvZmZzZXQ9IjAuMDYiIHN0eWxlPSJzdG9wLWNvbG9yOnJnYigwJSw3MS4zNzI1NDklLDc0LjExNzY0NyUpO3N0b3Atb3BhY2l0eToxOyIvPgo8c3RvcCBvZmZzZXQ9IjAuODkiIHN0eWxlPSJzdG9wLWNvbG9yOnJnYigwJSwyOC42Mjc0NTElLDM2LjA3ODQzMSUpO3N0b3Atb3BhY2l0eToxOyIvPgo8L3JhZGlhbEdyYWRpZW50Pgo8cmFkaWFsR3JhZGllbnQgaWQ9InJhZGlhbDYiIGdyYWRpZW50VW5pdHM9InVzZXJTcGFjZU9uVXNlIiBjeD0iLTY4Ni4wNzAwMDciIGN5PSI4NjQuNDA5OTczIiBmeD0iLTY4Ni4wNzAwMDciIGZ5PSI4NjQuNDA5OTczIiByPSIwLjkiIGdyYWRpZW50VHJhbnNmb3JtPSJtYXRyaXgoMC4wMDAwMDAwMDAwMDAwMDk1MzksMTU1Ljc4OTk5MywxNzcuNjE5OTk1LC0wLjAwMDAwMDAwMDAwMDAxMDg3NiwtMTUzNDM5LjE0MDYyNSwxMDcyNDEuNjQwNjI1KSI+CjxzdG9wIG9mZnNldD0iMC41NyIgc3R5bGU9InN0b3AtY29sb3I6cmdiKDExLjc2NDcwNiUsNTIuMTU2ODYzJSw1MC41ODgyMzUlKTtzdG9wLW9wYWNpdHk6MDsiLz4KPHN0b3Agb2Zmc2V0PSIwLjk3IiBzdHlsZT0ic3RvcC1jb2xvcjpyZ2IoMTEuNzY0NzA2JSw3OS42MDc4NDMlLDkwLjE5NjA3OCUpO3N0b3Atb3BhY2l0eTowLjY7Ii8+CjwvcmFkaWFsR3JhZGllbnQ+CjwvZGVmcz4KPGcgaWQ9InN1cmZhY2UxIj4KPHBhdGggc3R5bGU9IiBzdHJva2U6bm9uZTtmaWxsLXJ1bGU6bm9uemVybztmaWxsOnVybCgjbGluZWFyMCk7IiBkPSJNIDE4Ny43ODkwNjIgMzAwIEMgMjcwLjc2MTcxOSAzMDAgMzM4LjAxOTUzMSAyMzIuODM5ODQ0IDMzOC4wMTk1MzEgMTUwIEMgMzM4LjAxOTUzMSA2Ny4xNjAxNTYgMjcwLjc1IDAgMTg3Ljc4OTA2MiAwIEMgMTA0LjgyODEyNSAwIDM3LjU1ODU5NCA2Ny4xNjAxNTYgMzcuNTU4NTk0IDE1MCBDIDM3LjU1ODU5NCAyMzIuODM5ODQ0IDEwNC44MjAzMTIgMzAwIDE4Ny43ODkwNjIgMzAwIFogTSAxODcuNzg5MDYyIDMwMCAiLz4KPHBhdGggc3R5bGU9IiBzdHJva2U6bm9uZTtmaWxsLXJ1bGU6bm9uemVybztmaWxsOnVybCgjcmFkaWFsMCk7IiBkPSJNIDE4Ny43ODkwNjIgMzAwIEMgMjcwLjc2MTcxOSAzMDAgMzM4LjAxOTUzMSAyMzIuODM5ODQ0IDMzOC4wMTk1MzEgMTUwIEMgMzM4LjAxOTUzMSA2Ny4xNjAxNTYgMjcwLjc1IDAgMTg3Ljc4OTA2MiAwIEMgMTA0LjgyODEyNSAwIDM3LjU1ODU5NCA2Ny4xNjAxNTYgMzcuNTU4NTk0IDE1MCBDIDM3LjU1ODU5NCAyMzIuODM5ODQ0IDEwNC44MjAzMTIgMzAwIDE4Ny43ODkwNjIgMzAwIFogTSAxODcuNzg5MDYyIDMwMCAiLz4KPHBhdGggc3R5bGU9IiBzdHJva2U6bm9uZTtmaWxsLXJ1bGU6bm9uemVybztmaWxsOnVybCgjcmFkaWFsMSk7IiBkPSJNIDE4Ny43ODkwNjIgMzAwIEMgMjcwLjc2MTcxOSAzMDAgMzM4LjAxOTUzMSAyMzIuODM5ODQ0IDMzOC4wMTk1MzEgMTUwIEMgMzM4LjAxOTUzMSA2Ny4xNjAxNTYgMjcwLjc1IDAgMTg3Ljc4OTA2MiAwIEMgMTA0LjgyODEyNSAwIDM3LjU1ODU5NCA2Ny4xNjAxNTYgMzcuNTU4NTk0IDE1MCBDIDM3LjU1ODU5NCAyMzIuODM5ODQ0IDEwNC44MjAzMTIgMzAwIDE4Ny43ODkwNjIgMzAwIFogTSAxODcuNzg5MDYyIDMwMCAiLz4KPHBhdGggc3R5bGU9IiBzdHJva2U6bm9uZTtmaWxsLXJ1bGU6bm9uemVybztmaWxsOnVybCgjcmFkaWFsMik7IiBkPSJNIDE4Ny43ODkwNjIgMzAwIEMgMjcwLjc2MTcxOSAzMDAgMzM4LjAxOTUzMSAyMzIuODM5ODQ0IDMzOC4wMTk1MzEgMTUwIEMgMzM4LjAxOTUzMSA2Ny4xNjAxNTYgMjcwLjc1IDAgMTg3Ljc4OTA2MiAwIEMgMTA0LjgyODEyNSAwIDM3LjU1ODU5NCA2Ny4xNjAxNTYgMzcuNTU4NTk0IDE1MCBDIDM3LjU1ODU5NCAyMzIuODM5ODQ0IDEwNC44MjAzMTIgMzAwIDE4Ny43ODkwNjIgMzAwIFogTSAxODcuNzg5MDYyIDMwMCAiLz4KPHBhdGggc3R5bGU9IiBzdHJva2U6bm9uZTtmaWxsLXJ1bGU6bm9uemVybztmaWxsOnVybCgjbGluZWFyMSk7IiBkPSJNIDMyNC44MDg1OTQgNDAwIEMgMzkzLjk0OTIxOSA0MDAgNDUwIDM0NC4wMzkwNjIgNDUwIDI3NSBDIDQ1MCAyMDUuOTYwOTM4IDM5My45NDkyMTkgMTUwIDMyNC44MDg1OTQgMTUwIEMgMjU1LjY3MTg3NSAxNTAgMTk5LjYyMTA5NCAyMDUuOTYwOTM4IDE5OS42MjEwOTQgMjc1IEMgMTk5LjYyMTA5NCAzNDQuMDM5MDYyIDI1NS42NzE4NzUgNDAwIDMyNC44MDg1OTQgNDAwIFogTSAzMjQuODA4NTk0IDQwMCAiLz4KPHBhdGggc3R5bGU9IiBzdHJva2U6bm9uZTtmaWxsLXJ1bGU6bm9uemVybztmaWxsOnVybCgjcmFkaWFsMyk7IiBkPSJNIDMyNC44MDg1OTQgNDAwIEMgMzkzLjk0OTIxOSA0MDAgNDUwIDM0NC4wMzkwNjIgNDUwIDI3NSBDIDQ1MCAyMDUuOTYwOTM4IDM5My45NDkyMTkgMTUwIDMyNC44MDg1OTQgMTUwIEMgMjU1LjY3MTg3NSAxNTAgMTk5LjYyMTA5NCAyMDUuOTYwOTM4IDE5OS42MjEwOTQgMjc1IEMgMTk5LjYyMTA5NCAzNDQuMDM5MDYyIDI1NS42NzE4NzUgNDAwIDMyNC44MDg1OTQgNDAwIFogTSAzMjQuODA4NTk0IDQwMCAiLz4KPHBhdGggc3R5bGU9IiBzdHJva2U6bm9uZTtmaWxsLXJ1bGU6bm9uemVybztmaWxsOnVybCgjcmFkaWFsNCk7IiBkPSJNIDMyNC44MDg1OTQgNDAwIEMgMzkzLjk0OTIxOSA0MDAgNDUwIDM0NC4wMzkwNjIgNDUwIDI3NSBDIDQ1MCAyMDUuOTYwOTM4IDM5My45NDkyMTkgMTUwIDMyNC44MDg1OTQgMTUwIEMgMjU1LjY3MTg3NSAxNTAgMTk5LjYyMTA5NCAyMDUuOTYwOTM4IDE5OS42MjEwOTQgMjc1IEMgMTk5LjYyMTA5NCAzNDQuMDM5MDYyIDI1NS42NzE4NzUgNDAwIDMyNC44MDg1OTQgNDAwIFogTSAzMjQuODA4NTk0IDQwMCAiLz4KPHBhdGggc3R5bGU9IiBzdHJva2U6bm9uZTtmaWxsLXJ1bGU6bm9uemVybztmaWxsOnVybCgjbGluZWFyMik7IiBkPSJNIDIwNi41NTg1OTQgNTAwIEMgMjY1LjMyODEyNSA1MDAgMzEyLjk2ODc1IDQ1Mi40Mjk2ODggMzEyLjk2ODc1IDM5My43NSBDIDMxMi45Njg3NSAzMzUuMDcwMzEyIDI2NS4zMjgxMjUgMjg3LjUgMjA2LjU1ODU5NCAyODcuNSBDIDE0Ny43ODkwNjIgMjg3LjUgMTAwLjE0ODQzOCAzMzUuMDcwMzEyIDEwMC4xNDg0MzggMzkzLjc1IEMgMTAwLjE0ODQzOCA0NTIuNDI5Njg4IDE0Ny43ODkwNjIgNTAwIDIwNi41NTg1OTQgNTAwIFogTSAyMDYuNTU4NTk0IDUwMCAiLz4KPHBhdGggc3R5bGU9IiBzdHJva2U6bm9uZTtmaWxsLXJ1bGU6bm9uemVybztmaWxsOnVybCgjbGluZWFyMyk7IiBkPSJNIDIwNi41NTg1OTQgNTAwIEMgMjY1LjMyODEyNSA1MDAgMzEyLjk2ODc1IDQ1Mi40Mjk2ODggMzEyLjk2ODc1IDM5My43NSBDIDMxMi45Njg3NSAzMzUuMDcwMzEyIDI2NS4zMjgxMjUgMjg3LjUgMjA2LjU1ODU5NCAyODcuNSBDIDE0Ny43ODkwNjIgMjg3LjUgMTAwLjE0ODQzOCAzMzUuMDcwMzEyIDEwMC4xNDg0MzggMzkzLjc1IEMgMTAwLjE0ODQzOCA0NTIuNDI5Njg4IDE0Ny43ODkwNjIgNTAwIDIwNi41NTg1OTQgNTAwIFogTSAyMDYuNTU4NTk0IDUwMCAiLz4KPHBhdGggc3R5bGU9IiBzdHJva2U6bm9uZTtmaWxsLXJ1bGU6bm9uemVybztmaWxsOnVybCgjcmFkaWFsNSk7IiBkPSJNIDQwLjY2MDE1NiAyMzcuNSBMIDE1OS42NDA2MjUgMjM3LjUgQyAxODIuMDk3NjU2IDIzNy41IDIwMC4zMDA3ODEgMjU1LjcwMzEyNSAyMDAuMzAwNzgxIDI3OC4xNjAxNTYgTCAyMDAuMzAwNzgxIDM5Ni44Mzk4NDQgQyAyMDAuMzAwNzgxIDQxOS4yOTY4NzUgMTgyLjA5NzY1NiA0MzcuNSAxNTkuNjQwNjI1IDQzNy41IEwgNDAuNjYwMTU2IDQzNy41IEMgMTguMjAzMTI1IDQzNy41IDAgNDE5LjI5Njg3NSAwIDM5Ni44Mzk4NDQgTCAwIDI3OC4xNjAxNTYgQyAwIDI1NS43MDMxMjUgMTguMjAzMTI1IDIzNy41IDQwLjY2MDE1NiAyMzcuNSBaIE0gNDAuNjYwMTU2IDIzNy41ICIvPgo8cGF0aCBzdHlsZT0iIHN0cm9rZTpub25lO2ZpbGwtcnVsZTpub256ZXJvO2ZpbGw6dXJsKCNyYWRpYWw2KTsiIGQ9Ik0gNDAuNjYwMTU2IDIzNy41IEwgMTU5LjY0MDYyNSAyMzcuNSBDIDE4Mi4wOTc2NTYgMjM3LjUgMjAwLjMwMDc4MSAyNTUuNzAzMTI1IDIwMC4zMDA3ODEgMjc4LjE2MDE1NiBMIDIwMC4zMDA3ODEgMzk2LjgzOTg0NCBDIDIwMC4zMDA3ODEgNDE5LjI5Njg3NSAxODIuMDk3NjU2IDQzNy41IDE1OS42NDA2MjUgNDM3LjUgTCA0MC42NjAxNTYgNDM3LjUgQyAxOC4yMDMxMjUgNDM3LjUgMCA0MTkuMjk2ODc1IDAgMzk2LjgzOTg0NCBMIDAgMjc4LjE2MDE1NiBDIDAgMjU1LjcwMzEyNSAxOC4yMDMxMjUgMjM3LjUgNDAuNjYwMTU2IDIzNy41IFogTSA0MC42NjAxNTYgMjM3LjUgIi8+CjxwYXRoIHN0eWxlPSIgc3Ryb2tlOm5vbmU7ZmlsbC1ydWxlOm5vbnplcm87ZmlsbDpyZ2IoMTAwJSwxMDAlLDEwMCUpO2ZpbGwtb3BhY2l0eToxOyIgZD0iTSA1NyAzNzIuMTQ4NDM4IEwgNzguNzE4NzUgMzYwLjgyODEyNSBDIDgxLjE3MTg3NSAzNjUuNzY5NTMxIDg0LjM1OTM3NSAzNjkuNDEwMTU2IDg4LjMwMDc4MSAzNzEuNzUgQyA5Mi4yODkwNjIgMzc0LjA4OTg0NCA5Ni42NjAxNTYgMzc1LjI2MTcxOSAxMDEuMzkwNjI1IDM3NS4yNjE3MTkgQyAxMDYuNjYwMTU2IDM3NS4yNjE3MTkgMTEwLjY3OTY4OCAzNzQuMTk5MjE5IDExMy40NDE0MDYgMzcyLjA3MDMxMiBDIDExNi4yMTA5MzggMzY5Ljg5MDYyNSAxMTcuNTg5ODQ0IDM2Ni42MjEwOTQgMTE3LjU4OTg0NCAzNjIuMjY5NTMxIEMgMTE3LjU4OTg0NCAzNTguODcxMDk0IDExNi4yNjE3MTkgMzU2IDExMy42MDE1NjIgMzUzLjY2MDE1NiBDIDExMC45NDE0MDYgMzUxLjI2OTUzMSAxMDYuMjMwNDY5IDM0OS40NjA5MzggOTkuNDY4NzUgMzQ4LjIzODI4MSBDIDg2LjU4OTg0NCAzNDUuODk4NDM4IDc3LjIxODc1IDM0MS44MDg1OTQgNzEuMzcxMDk0IDMzNS45NjA5MzggQyA2NS41NzAzMTIgMzMwLjEwOTM3NSA2Mi42NzE4NzUgMzIyLjgyODEyNSA2Mi42NzE4NzUgMzE0LjEyMTA5NCBDIDYyLjY3MTg3NSAzMDMuMjgxMjUgNjYuNSAyOTQuNjIxMDk0IDc0LjE3MTg3NSAyODguMTI4OTA2IEMgODEuODI4MTI1IDI4MS42NDg0MzggOTEuOTQ5MjE5IDI3OC40MTAxNTYgMTA0LjUxMTcxOSAyNzguNDEwMTU2IEMgMTEyLjk2ODc1IDI3OC40MTAxNTYgMTIwLjQyMTg3NSAyODAuMTQwNjI1IDEyNi44NTkzNzUgMjgzLjU4OTg0NCBDIDEzMy4zMDA3ODEgMjg3LjAzOTA2MiAxMzguNDEwMTU2IDI5MS45ODgyODEgMTQyLjE5MTQwNiAyOTguNDIxODc1IEwgMTIwLjk2MDkzOCAzMDkuMzM5ODQ0IEMgMTE4LjYyMTA5NCAzMDUuNzMwNDY5IDExNi4wODk4NDQgMzAzLjEyMTA5NCAxMTMuMzc4OTA2IDMwMS41MzEyNSBDIDExMC42NjAxNTYgMjk5Ljg3ODkwNiAxMDcuMjYxNzE5IDI5OS4wNTg1OTQgMTAzLjE2MDE1NiAyOTkuMDU4NTk0IEMgOTguMjYxNzE5IDI5OS4wNTg1OTQgOTQuNTM5MDYyIDMwMC4xMjEwOTQgOTEuOTgwNDY5IDMwMi4yNSBDIDg5LjQ4MDQ2OSAzMDQuMzc4OTA2IDg4LjIzMDQ2OSAzMDcuMTQwNjI1IDg4LjIzMDQ2OSAzMTAuNTM5MDYyIEMgODguMjMwNDY5IDMxMy40NjA5MzggODkuNDI5Njg4IDMxNi4wMzkwNjIgOTEuODIwMzEyIDMxOC4yNjk1MzEgQyA5NC4yNjk1MzEgMzIwLjQ0OTIxOSA5OS4xNjAxNTYgMzIyLjIzMDQ2OSAxMDYuNTExNzE5IDMyMy42MDkzNzUgQyAxMTguODU5Mzc1IDMyNS45NDkyMTkgMTI4LjA3MDMxMiAzMzAuMTk5MjE5IDEzNC4xMjg5MDYgMzM2LjM3MTA5NCBDIDE0MC4yNSAzNDIuNDgwNDY5IDE0My4zMDg1OTQgMzUwLjIxMDkzOCAxNDMuMzA4NTk0IDM1OS41NzAzMTIgQyAxNDMuMzA4NTk0IDM3MC45NDE0MDYgMTM5LjY2MDE1NiAzNzkuOTQ5MjE5IDEzMi4zNzEwOTQgMzg2LjU4OTg0NCBDIDEyNS4wNzgxMjUgMzkzLjIzMDQ2OSAxMTQuNjcxODc1IDM5Ni41NTA3ODEgMTAxLjE2MDE1NiAzOTYuNTUwNzgxIEMgOTEuMzcxMDk0IDM5Ni41NTA3ODEgODIuNTMxMjUgMzk0LjQyMTg3NSA3NC42NjAxNTYgMzkwLjE3MTg3NSBDIDY2LjgzOTg0NCAzODUuODcxMDk0IDYwLjk2MDkzOCAzNzkuODU5Mzc1IDU3LjAxOTUzMSAzNzIuMTQ4NDM4IFogTSA1NyAzNzIuMTQ4NDM4ICIvPgo8L2c+Cjwvc3ZnPgo='
const LOGO_DROPBOX = 'data:image/svg+xml;base64,PD94bWwgdmVyc2lvbj0iMS4wIiBlbmNvZGluZz0iVVRGLTgiIHN0YW5kYWxvbmU9Im5vIj8+Cjxzdmcgd2lkdGg9IjQzcHgiIHhtbG5zPSJodHRwOi8vd3d3LnczLm9yZy8yMDAwL3N2ZyIgdmlld0JveD0iMCAwIDQzIDQwIiB2ZXJzaW9uPSIxLjEiIGhlaWdodD0iNDBweCI+CiA8cGF0aCBkPSJtMTIuNSAwbC0xMi41IDguMSA4LjcgNyAxMi41LTcuOC04LjctNy4zem0tMTIuNSAyMS45bDEyLjUgOC4yIDguNy03LjMtMTIuNS03LjctOC43IDYuOHptMjEuMiAwLjlsOC44IDcuMyAxMi40LTguMS04LjYtNi45LTEyLjYgNy43em0yMS4yLTE0LjdsLTEyLjQtOC4xLTguOCA3LjMgMTIuNiA3LjggOC42LTd6bS0yMS4xIDE2LjNsLTguOCA3LjMtMy43LTIuNXYyLjhsMTIuNSA3LjUgMTIuNS03LjV2LTIuOGwtMy44IDIuNS04LjctNy4zeiIgZmlsbD0iIzAwN0VFNSIvPgo8L3N2Zz4K'
const LOGO_BOX = 'data:image/svg+xml;base64,PHN2ZyB3aWR0aD0iNDEiIGhlaWdodD0iMjIiIHhtbG5zPSJodHRwOi8vd3d3LnczLm9yZy8yMDAwL3N2ZyI+PHBhdGggZD0iTTM5LjcgMTkuMmMuNS43LjQgMS42LS4yIDIuMS0uNy41LTEuNy40LTIuMi0uMmwtMy41LTQuNS0zLjQgNC40Yy0uNS43LTEuNS43LTIuMi4yLS43LS41LS44LTEuNC0uMy0yLjFsNC01LjItNC01LjJjLS41LS43LS4zLTEuNy4zLTIuMi43LS41IDEuNy0uMyAyLjIuM2wzLjQgNC41TDM3LjMgN2MuNS0uNyAxLjQtLjggMi4yLS4zLjcuNS43IDEuNS4yIDIuMkwzNS44IDE0bDMuOSA1LjJ6bS0xOC4yLS42Yy0yLjYgMC00LjctMi00LjctNC42IDAtMi41IDIuMS00LjYgNC43LTQuNnM0LjcgMi4xIDQuNyA0LjZjLS4xIDIuNi0yLjIgNC42LTQuNyA0LjZ6bS0xMy44IDBjLTIuNiAwLTQuNy0yLTQuNy00LjYgMC0yLjUgMi4xLTQuNiA0LjctNC42czQuNyAyLjEgNC43IDQuNmMwIDIuNi0yLjEgNC42LTQuNyA0LjZ6TTIxLjUgNi40Yy0yLjkgMC01LjUgMS42LTYuOCA0LTEuMy0yLjQtMy45LTQtNi45LTQtMS44IDAtMy40LjYtNC43IDEuNVYxLjVDMy4xLjcgMi40IDAgMS42IDAgLjcgMCAwIC43IDAgMS41djEyLjZjLjEgNC4yIDMuNSA3LjUgNy43IDcuNSAzIDAgNS42LTEuNyA2LjktNC4xIDEuMyAyLjQgMy45IDQuMSA2LjggNC4xIDQuMyAwIDcuOC0zLjQgNy44LTcuNy4xLTQuMS0zLjQtNy41LTcuNy03LjV6IiBmaWxsPSIjMDA3MUY3Ii8+PC9zdmc+'
const LOGO_S3 = 'data:image/svg+xml;base64,PD94bWwgdmVyc2lvbj0iMS4wIiBlbmNvZGluZz0iVVRGLTgiPz4KPHN2ZyB2aWV3Qm94PSIwIDAgNzAgNzAiIHhtbDpzcGFjZT0icHJlc2VydmUiIHhtbG5zPSJodHRwOi8vd3d3LnczLm9yZy8yMDAwL3N2ZyI+CiAgICA8cGF0aCBkPSJtNjMuOTUgMTUuNzg2YzAgNC4wMDYtMTIuOTYzIDcuMjM4LTI4Ljk0OSA3LjIzOC0xNS45ODggMC0yOC45NTEtMy4yMzItMjguOTUxLTcuMjM4bDkuNjUgNDMuODM5YzAgMi42NzIgOC42MzcgNC44MjYgMTkuMzAxIDQuODI2IDEwLjY2MiAwIDE5LjI5OS0yLjE1NCAxOS4yOTktNC44MjZsOS42NS00My44Mzl6IiBjbGlwLXJ1bGU9ImV2ZW5vZGQiIGZpbGw9IiMxNDZFQjQiIGZpbGwtcnVsZT0iZXZlbm9kZCIvPgogICAgPHBhdGggZD0ibTYzLjk1IDEyLjc4NmMwLTQuMDA0LTEyLjk2My03LjIzNy0yOC45NDktNy4yMzctMTUuOTg4IDAtMjguOTUxIDMuMjMzLTI4Ljk1MSA3LjIzNyAwIDQuMDA2IDEyLjk2MyA3LjIzOCAyOC45NTEgNy4yMzggMTUuOTg2IDAgMjguOTQ5LTMuMjMyIDI4Ljk0OS03LjIzOHoiIGNsaXAtcnVsZT0iZXZlbm9kZCIgZmlsbD0iIzE0NkVCNCIgZmlsbC1ydWxlPSJldmVub2RkIi8+Cjwvc3ZnPgo='
const LOGO_PCLOUD = 'data:image/svg+xml;base64,PD94bWwgdmVyc2lvbj0iMS4wIiBlbmNvZGluZz0idXRmLTgiPz4NCjwhLS0gR2VuZXJhdG9yOiBBZG9iZSBJbGx1c3RyYXRvciAxNS4xLjAsIFNWRyBFeHBvcnQgUGx1Zy1JbiAuIFNWRyBWZXJzaW9uOiA2LjAwIEJ1aWxkIDApICAtLT4NCjwhRE9DVFlQRSBzdmcgUFVCTElDICItLy9XM0MvL0RURCBTVkcgMS4xLy9FTiIgImh0dHA6Ly93d3cudzMub3JnL0dyYXBoaWNzL1NWRy8xLjEvRFREL3N2ZzExLmR0ZCI+DQo8c3ZnIHZlcnNpb249IjEuMSIgaWQ9IkxheWVyXzEiIHhtbG5zPSJodHRwOi8vd3d3LnczLm9yZy8yMDAwL3N2ZyIgeG1sbnM6eGxpbms9Imh0dHA6Ly93d3cudzMub3JnLzE5OTkveGxpbmsiIHg9IjBweCIgeT0iMHB4Ig0KCSB3aWR0aD0iNjRweCIgaGVpZ2h0PSI2NHB4IiB2aWV3Qm94PSIwIDAgNjQgNjQiIGVuYWJsZS1iYWNrZ3JvdW5kPSJuZXcgMCAwIDY0IDY0IiB4bWw6c3BhY2U9InByZXNlcnZlIj4NCjxnPg0KCTxwYXRoIGZpbGw9IiMxRUJDQzUiIGQ9Ik02My40NTcsMzIuNjI5YzAtMy4xODMtMS40NzYtNi4wMTgtMy43NzQtNy44NjljLTAuOTEsMS44MzgtMi40NzQsMy4yODYtNC4zODIsNC4wNzINCgkJYzIuNzIzLTEuNDA4LDQuNTg4LTQuMjQzLDQuNTg4LTcuNTE4YzAtNC42NzUtMy43ODQtOC40MTUtOC40NTktOC40MTVjLTAuMzU1LDAtMC42ODksMC4wMjYtMS4wMzQsMC4wNjgNCgkJYzEuMTcsMi41NTksMS44MTgsNS4zNDksMS44MTgsOC4zNDdjMCwwLjE5My0wLjAxLDAuMzg0LTAuMDE3LDAuNTc2QzUxLjg2MSwxMS4wMjUsNDIuOTU0LDIuMzE5LDMyLjAwNSwyLjMxOQ0KCQljLTEwLjkxNiwwLTE5LjgwNiw4LjY1Ny0yMC4xOSwxOS40ODFjLTAuMDA0LTAuMTYzLTAuMDE5LTAuMzIzLTAuMDE5LTAuNDg2YzAtMi45OTIsMC42NjctNS44MjIsMS44MzMtOC4zNzYNCgkJQzYuMjUzLDEzLjg2MywwLjU0MywyMC4xNDUsMC41NDMsMjcuNzcyYzAsOC4yNjUsNi43LDE0Ljk2NSwxNC45NjUsMTQuOTY1aDM4LjA1NHYtMC4wMTcNCgkJQzU5LjA0NCw0Mi42MDksNjMuNDU3LDM4LjEzOCw2My40NTcsMzIuNjI5Ii8+DQoJPHBhdGggZmlsbD0iI0ZGRkZGRiIgZD0iTTMxLjgzOSwzNi42MzRjLTcuODI0LDAtMTQuMTY3LTYuMzQzLTE0LjE2Ny0xNC4xNjdjMC03LjgyMyw2LjM0My0xNC4xNjcsMTQuMTY3LTE0LjE2Nw0KCQljNy44MjUsMCwxNC4xNjcsNi4zNDMsMTQuMTY3LDE0LjE2N0M0Ni4wMDYsMzAuMjkxLDM5LjY2NCwzNi42MzQsMzEuODM5LDM2LjYzNCBNMzEuODQ2LDYuMjI2DQoJCWMtOC45ODQsMC0xNi4yNjYsNy4yODItMTYuMjY2LDE2LjI2NXM3LjI4MiwxNi4yNjYsMTYuMjY2LDE2LjI2NnMxNi4yNjUtNy4yODMsMTYuMjY1LTE2LjI2NlM0MC44Myw2LjIyNiwzMS44NDYsNi4yMjYiLz4NCgk8cGF0aCBmaWxsPSIjRkZGRkZGIiBkPSJNMzQuMzM4LDIyLjM0OUgzNC4zMmgtNC40MjVoLTAuMDE4di0zLjU1NmgwLjAxOGg0LjQyNWgwLjAxOGMwLjk4MiwwLDEuNzc4LDAuNzk2LDEuNzc4LDEuNzc3DQoJCUMzNi4xMTYsMjEuNTUyLDM1LjMyLDIyLjM0OSwzNC4zMzgsMjIuMzQ5IE0yNy42MTEsMTQuNTUyYy0xLjI2MSwwLTIuMjg0LDEuMDIyLTIuMjg0LDIuMjg0djEyLjM5Mg0KCQljMCwxLjI2MSwxLjAyMywyLjI4NSwyLjI4NCwyLjI4NWMxLjI2MywwLDIuMjg0LTEuMDI0LDIuMjg0LTIuMjg1di0yLjYzNmg0LjQyNXYtMC4wMDljMy4zMjIsMCw2LjAxNy0yLjY5Myw2LjAxNy02LjAxNQ0KCQljMC0zLjMyMy0yLjY5NC02LjAxNi02LjAxNy02LjAxNiIvPg0KCTxwYXRoIGZpbGw9IiMyMzFGMjAiIGQ9Ik0yOC44MDUsNDguODAxaC0wLjAzOWMtMC41MzIsMC0wLjk2NywwLjQ0Ny0wLjk2NywwLjk5NXY4LjE3NmMwLDAuNTUsMC40MzUsMC45OTYsMC45NjcsMC45OTZoMC4wMzkNCgkJYzAuNTMxLDAsMC45NjUtMC40NDYsMC45NjUtMC45OTZ2LTguMTc2QzI5Ljc3LDQ5LjI0OCwyOS4zMzYsNDguODAxLDI4LjgwNSw0OC44MDEiLz4NCgk8cGF0aCBmaWxsPSIjMjMxRjIwIiBkPSJNMzQuMjg2LDU3LjYxM2MtMS4wNjMsMC0xLjkyMi0xLjA2NC0xLjkyMi0yLjM3NGMwLTEuMzA3LDAuODU5LTIuMzcyLDEuOTIyLTIuMzcyczEuOTIxLDEuMDY1LDEuOTIxLDIuMzcyDQoJCUMzNi4yMDcsNTYuNTQ5LDM1LjM1LDU3LjYxMywzNC4yODYsNTcuNjEzIE0zNC4yODYsNTEuNTEyYy0yLjEyMSwwLTMuODQzLDEuNjY4LTMuODQzLDMuNzI4YzAsMi4wNjMsMS43MjIsMy43MywzLjg0MywzLjczDQoJCWMyLjEyLDAsMy44NDQtMS42NjgsMy44NDQtMy43M0MzOC4xMyw1My4xOCwzNi40MDYsNTEuNTEyLDM0LjI4Niw1MS41MTIiLz4NCgk8cGF0aCBmaWxsPSIjMjMxRjIwIiBkPSJNMTMuNjU3LDU3LjYxM2MtMS4wODksMC0xLjk2OS0xLjA2NC0xLjk2OS0yLjM3NGMwLTEuMzA3LDAuODgtMi4zNzIsMS45NjktMi4zNzINCgkJYzEuMDksMCwxLjk3LDEuMDY1LDEuOTcsMi4zNzJDMTUuNjI3LDU2LjU0OSwxNC43NDgsNTcuNjEzLDEzLjY1Nyw1Ny42MTMgTTEzLjk4Niw1MS41MTJjLTAuODczLDAtMS42NzQsMC4zMTktMi4yOTgsMC44NTR2MC4xNjINCgkJYzAtMC41NjItMC40NC0xLjAxNy0wLjk4NS0xLjAxN2MtMC41NDQsMC0wLjk4NSwwLjQ1NS0wLjk4NSwxLjAxN3Y4LjEzNWMwLDAuNTYzLDAuNDQsMS4wMTgsMC45ODUsMS4wMTgNCgkJYzAuNTQ1LDAsMC45ODUtMC40NTUsMC45ODUtMS4wMTh2LTIuNTQ4YzAuNjI0LDAuNTM0LDEuNDI1LDAuODU0LDIuMjk4LDAuODU0YzEuOTk2LDAsMy42MTEtMS42NjgsMy42MTEtMy43Mw0KCQlDMTcuNTk3LDUzLjE4LDE1Ljk4Miw1MS41MTIsMTMuOTg2LDUxLjUxMiIvPg0KCTxwYXRoIGZpbGw9IiMyMzFGMjAiIGQ9Ik01MC4xMzksNTcuNjEzYy0xLjA5MSwwLTEuOTctMS4wNjQtMS45Ny0yLjM3NGMwLTEuMzA4LDAuODc5LTIuMzcxLDEuOTctMi4zNzFzMS45NzEsMS4wNjMsMS45NzEsMi4zNzENCgkJQzUyLjEwOSw1Ni41NDksNTEuMjI5LDU3LjYxMyw1MC4xMzksNTcuNjEzIE01My4xMTMsNDguODAyaC0wLjAzOWMtMC41MzIsMC0wLjk2NSwwLjQ0Ni0wLjk2NSwwLjk5NXYyLjU2OQ0KCQljLTAuNjI1LTAuNTM1LTEuNDI1LTAuODU0LTIuMjk4LTAuODU0Yy0xLjk5NiwwLTMuNjEsMS42NjgtMy42MSwzLjcyOGMwLDIuMDYzLDEuNjE0LDMuNzI5LDMuNjEsMy43MjkNCgkJYzAuODczLDAsMS42NzMtMC4zMTgsMi4yOTgtMC44NTR2LTAuMTQ0YzAsMC41NSwwLjQzMywwLjk5NywwLjk2NSwwLjk5N2gwLjAzOWMwLjUzMiwwLDAuOTY0LTAuNDQ3LDAuOTY0LTAuOTk3di04LjE3NQ0KCQlDNTQuMDc3LDQ5LjI0OCw1My42NDYsNDguODAyLDUzLjExMyw0OC44MDIiLz4NCgk8cGF0aCBmaWxsPSIjMjMxRjIwIiBkPSJNNDQuNTQzLDUxLjUwNUw0NC41NDMsNTEuNTA1Yy0wLjU0NSwwLTAuOTg0LDAuNDQxLTAuOTg0LDAuOTg0djMuNTMzYzAsMC44Ny0wLjU3NCwxLjU3NC0xLjM5OSwxLjU3NA0KCQljLTAuODI0LDAtMS4zODgtMC42OTMtMS4zODgtMS41NjR2LTAuMTI3di0wLjE4di0zLjIzNmMwLTAuNTQzLTAuNDQtMC45ODQtMC45ODUtMC45ODRjLTAuNTQzLDAtMC45ODQsMC40NDEtMC45ODQsMC45ODR2My4yODkNCgkJdjAuMTI3djAuMjAydjAuMTljMCwxLjY3MywwLjk3MywyLjY2NSwyLjYyNiwyLjY2NWMxLjExOCwwLDEuNjY0LTAuMjQsMi4xNTQtMC43NzZjMC4wOTYsMC40NDMsMC40ODgsMC43NzYsMC45NjEsMC43NzYNCgkJYzAuNTQ0LDAsMC45ODQtMC40NDEsMC45ODQtMC45ODV2LTUuNDg4QzQ1LjUyNyw1MS45NDYsNDUuMDg3LDUxLjUwNSw0NC41NDMsNTEuNTA1Ii8+DQoJPHBhdGggZmlsbD0iIzIzMUYyMCIgZD0iTTIzLjYxNyw1MC42MDhjMC43MzQsMCwxLjQxMiwwLjIyMSwxLjk2NywwLjU5N2wwLjAwMS0wLjAwMWMwLjIwMSwwLjEwMiwwLjMyNCwwLjE1NywwLjUxNSwwLjE1Nw0KCQljMC41MDksMCwwLjkyMi0wLjQxMywwLjkyMi0wLjkyM2MwLTAuMzk2LTAuMy0wLjY3NC0wLjYwNC0wLjg2MWMtMC44MjQtMC40ODYtMS43ODYtMC43ODEtMi44MzItMC43ODENCgkJYy0yLjk3NSwwLTUuMzg3LDIuMjYyLTUuNDA2LDUuMDU4YzAsMC4wMDktMC4wMDEsMC4wMTctMC4wMDEsMC4wMjd2MC4wMDJ2MC4wMDFjMCwwLjAxMSwwLjAwMSwwLjAyLDAuMDAxLDAuMDI5DQoJCWMwLjAxOSwyLjc5NSwyLjQzMSw1LjA1Nyw1LjQwNiw1LjA1N2MxLjA0NiwwLDIuMDA4LTAuMjk0LDIuODMyLTAuNzgxYzAuMzA0LTAuMTg4LDAuNjA0LTAuNDY1LDAuNjA0LTAuODYxDQoJCWMwLTAuNTExLTAuNDEzLTAuOTIzLTAuOTIyLTAuOTIzYy0wLjE5MSwwLTAuMzE0LDAuMDU3LTAuNTE1LDAuMTU3bC0wLjAwMS0wLjAwMWMtMC41NTUsMC4zNzUtMS4yMzIsMC41OTctMS45NjcsMC41OTcNCgkJYy0xLjg5LDAtMy40MjEtMS40NS0zLjQzNi0zLjI0NGgwLjAwMWMwLTAuMDExLTAuMDAyLTAuMDIxLTAuMDAzLTAuMDNjMC4wMDEtMC4wMTEsMC4wMDMtMC4wMiwwLjAwMy0wLjAyOWgtMC4wMDENCgkJQzIwLjE5Niw1Mi4wNTksMjEuNzI4LDUwLjYwOCwyMy42MTcsNTAuNjA4Ii8+DQo8L2c+DQo8L3N2Zz4NCg=='
const LOGO_MEGA = 'data:image/png;base64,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'
const LOGO_DRIME = 'data:image/png;base64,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'
const LOGO_CLOUD189 = 'data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAACAAAAAgCAYAAABzenr0AAAEzklEQVR42s2XW2xVRRSGvzV7d/e0lJ5KS8mhpaVcKqFAKBgIl6ig8RJDSLBJEzQ8gA9qjAmPJr7IC1FDgjG8mGiUJ1GMKIEIIaggQSFBBEovXA6F3qCl9LSHXs7ZM8uHcquFlEao/skkk70zs778e83stYR7pKr++caWdapUo8xHmKiqwr+QiChKO8JJEXbMKJ28XUTCO+9vT841tlY453ZmZQazJkRziEQCPGN4FLLO0d+fojORpG8gVWeMqZpZGqu5A3CusbUCa48U5Eejebk5PE51dSfpuJ5I4HnLZpbGaoyq+s65nWMRHCAvN4eC/GjUObdTVX05d6l5fWYQfD4lVsBY6kprBwOp1AajSvWEaA5jrQnRHFSpNijzI5FgzAEikQCU+QZh4qPK9tHIMwaEif5oz3lPGo5eg28blFxPWV0Gi2OGTH/0EKoqo1p2sM3x0RnhUrdAenDsPQ8VUcv7S4X5sdE7+dAAB68q754QrBO8MCSWAQ6lpQ9qb2Tw5u4Uz0zxwAlLSpRVFR6eeQQAbQNw+abywVlL2vjMzQh5fSoURUBVqE/Al2fTtCUD9lwACWFPDRy/aNm0amSIBwI09SlbLyu/tENXPxjnUywhG6dBaVTIzjIYYNpEpSBi2Xw0pDQHevuUujbhhzM+K5+0PDfLGz1AvE95o1ZpCg2qIM4iHizLhXkxj/HZ9+at8Gy2kB1YcjPAiPDpb8rvjfDxPrjS4ah6SsiJyMMBWIVNcccV9cgacKyOOubFoGPAMjsq/wg+qKxAWFjqEzqIeMrTMyx/NEFLt8eWA7D/VMjWtR6FeTIywOmbyuGkwVjl7ZiytsgjOxCsU6w+2Mpxx04g04qgaBLzig2vLXC0XbccqhNqWn027Qr5ZJ0/LCeGAfzcpUhgKE2lqS72GX/LOs978HWhl1qQz75Hy0uQ99YzZ7JHXsTi1FBRpGzbb/m1TqhpUuaVDN1nWI7u63SIg+IsQ17kIe6oVAq+2AXOIXWN6N7D+AamFniUFXisWWiYOylNtudx8LQdtnwYwNpCgxpoTkGoI8d3Px5C4lfBWXAW+e4g7nzTrWoI8scZZucNEA17OfJX38gAS6OGjAFLPDRsb3YjApgF5di3XkUzfBCwVS8gBdG7BqWVrqZu8rWPDSu8kZNwRhasKYBvuoQP40pdt2VRnuAr4AaHOAaPpwpZmSU8v6QEfj4GtY3YP+vpWVxJrkJfb8iBPS24tiSTgpssLJ8+vGasv9ik5WVFQx4mQthYbzmS9AaDpkDSQDh400kaNH13vmUlvNR7ATZvh9ByYdxkGkrn0NGjdPUYUiaTBS9OZsUrxUPiNMSb738RRX3YNsvj6zZld5tyLa1gFATEAN6gEwYhGhHKsgWmTMe9U435ajfTb7TwRH0/8aCQ60EW+SsrWPBy0f2r5vs5MPSXCUkLDElIRW4V1IGB4J5Pq903kVMN9P50nKCyHFk0G29K4X33bog344uI3lueD6/rYfwwnx58PCV3HCyvJHt55UP1DAal3TrHWMs6B0q7QTjZ358ac4D+/hQIJ40IOzoTyTEH6EwkEWEHqurXx5trbyR6dKx0I9Gj9fHmWlX1jYiExpiqjuuJRFf343fidmtmjKkSkfD/0Zz+l+35377clM71oBL6AAAAAElFTkSuQmCC'

/** BrandLogo — the vendor's own colour mark, display only. S3 mounts
 *  show Cloudflare when the endpoint is R2, otherwise the S3 bucket. */
export function BrandLogo({ provider, endpointHost, size = 20 }: { provider: ProviderKind | 'sharepoint'; endpointHost?: string; size?: number }) {
  const style = { flexShrink: 0 } as const
  const svg = (label: string, key: string, children: React.ReactNode) => (
    <svg width={size} height={size} viewBox="0 0 24 24" role="img" aria-label={label} data-brand={key} style={style}>
      {children}
    </svg>
  )
  switch (provider) {
    case 'local':
      return <Icon icon={folderIcon} width={size} height={size} aria-hidden="true" style={style} />
    case 'drive':
      return <img src={LOGO_DRIVE} width={size} height={size} alt="Google Drive" data-brand="drive" style={{ ...style, objectFit: 'contain' }} />
    case 'onedrive':
      return <img src={LOGO_ONEDRIVE} width={size} height={size} alt="Microsoft OneDrive" data-brand="onedrive" style={{ ...style, objectFit: 'contain' }} />
    case 'sharepoint':
      return <img src={LOGO_SHAREPOINT} width={size} height={size} alt="Microsoft SharePoint" data-brand="sharepoint" style={{ ...style, objectFit: 'contain' }} />
    case 'dropbox':
      return <img src={LOGO_DROPBOX} width={size} height={size} alt="Dropbox" data-brand="dropbox" style={{ ...style, objectFit: 'contain' }} />
    case 'mega':
      return <img src={LOGO_MEGA} width={size} height={size} alt="MEGA" data-brand="mega" style={{ ...style, objectFit: 'contain' }} />
    case 'box':
      return <img src={LOGO_BOX} width={size} height={size} alt="Box" data-brand="box" style={{ ...style, objectFit: 'contain' }} />
    case 's3':
      if ((endpointHost ?? '').includes('r2.cloudflarestorage.com'))
        return svg('Cloudflare R2', 'cloudflare', <path d={CLOUDFLARE_PATH} fill="#F38020" />)
      return <img src={LOGO_S3} width={size} height={size} alt="Amazon S3" data-brand="s3" style={{ ...style, objectFit: 'contain' }} />
    case 'pcloud':
      return <img src={LOGO_PCLOUD} width={size} height={size} alt="pCloud" data-brand="pcloud" style={{ ...style, objectFit: 'contain' }} />
    case 'drime':
      return <img src={LOGO_DRIME} width={size} height={size} alt="Drime" data-brand="drime" style={{ ...style, objectFit: 'contain' }} />
    case 'cloud189':
      return <img src={LOGO_CLOUD189} width={size} height={size} alt="天翼云盘" data-brand="cloud189" style={{ ...style, objectFit: 'contain' }} />
    case 'facebook':
      return svg('Facebook', 'facebook', <>
        <circle cx="12" cy="12" r="11" fill="#1877F2" />
        <text x="12" y="18" textAnchor="middle" fontSize="15" fontWeight="700" fill="#fff" fontFamily="sans-serif">f</text>
      </>)
    case 'instagram':
      return svg('Instagram', 'instagram', <>
        <rect x="2" y="2" width="20" height="20" rx="5.5" fill="#E1306C" />
        <circle cx="12" cy="12" r="4.2" fill="none" stroke="#fff" strokeWidth="2" />
        <circle cx="17.4" cy="6.6" r="1.4" fill="#fff" />
      </>)
    default:
      return <Icon icon={folderIcon} width={size} height={size} aria-hidden="true" style={style} />
  }
}
