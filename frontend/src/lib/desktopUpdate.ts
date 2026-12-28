// SPDX-License-Identifier: MIT
// 桌面版「从 GitHub 更新」的纯逻辑：状态文案、进度/发布时间/
// 更新说明格式化、退出前在途工作判断。抽出来是为了能单测
// （tests/desktopUpdate.test.mjs），about 页只管状态与轮询。
import { formatSize, formatTime } from './format.ts'

export type DesktopUpdatePhase = 'idle' | 'downloading' | 'verifying' | 'staged' | 'error'

export interface DesktopUpdateStatusLike {
  phase: DesktopUpdatePhase
  version?: string
  downloadedBytes: number
  totalBytes: number
  percent: number
  message?: string
  error?: string
}

// 下载/校验中才需要轮询；staged/error/idle 是终态（error 可重试）。
export function isUpdateActive(phase: DesktopUpdatePhase): boolean {
  return phase === 'downloading' || phase === 'verifying'
}

// percent 以后端为准，但防脏数据：非有限数/越界都夹回 0–100；
// 后端没给（0）而字节数齐全时按字节算，免得进度条一直 0%。
export function clampPercent(status: DesktopUpdateStatusLike): number {
  let p = status.percent
  if (!Number.isFinite(p) || (p <= 0 && status.totalBytes > 0 && status.downloadedBytes > 0)) {
    p = status.totalBytes > 0 ? (status.downloadedBytes / status.totalBytes) * 100 : 0
  }
  if (!Number.isFinite(p)) return 0
  return Math.min(100, Math.max(0, Math.round(p)))
}

export function updatePhaseLabel(status: DesktopUpdateStatusLike): string {
  const v = status.version ? ` ${status.version}` : ''
  switch (status.phase) {
    case 'downloading':
      return `正在下载新版${v}…`
    case 'verifying':
      return '正在校验下载包…'
    case 'staged':
      return `新版${v}已准备好，重启即可更新`
    case 'error':
      return '更新没成功'
    default:
      return ''
  }
}

// 「45% · 12.3 MB / 27.0 MB」；总大小未知时只报已下多少，
// 不编总数。校验阶段字节已下完，只报百分比没意义，给空串
// 让调用方只显示阶段文案。
export function updateProgressText(status: DesktopUpdateStatusLike): string {
  if (status.phase === 'verifying' || status.phase === 'staged') return ''
  const pct = `${clampPercent(status)}%`
  if (status.totalBytes > 0) {
    return `${pct} · ${formatSize(Math.max(0, status.downloadedBytes))} / ${formatSize(status.totalBytes)}`
  }
  if (status.downloadedBytes > 0) return `${pct} · 已下载 ${formatSize(status.downloadedBytes)}`
  return pct
}

// GitHub 发布时间（ISO）→ 本地时间文案；拿不到/解析不了给
// 空串，调用方就不显示这一段，不显示「—」占位。
export function formatPublishedAt(iso?: string | null): string {
  const s = formatTime(iso)
  return s === '—' ? '' : s
}

// 更新说明截断展示：超长先给前 max 字 + 省略号，展开/收起
// 由调用方切换。空白说明给空串。
export function truncateNotes(
  notes?: string | null,
  max = 280,
): { text: string; truncated: boolean } {
  const t = (notes ?? '').trim()
  if (t.length <= max) return { text: t, truncated: false }
  return { text: `${t.slice(0, max).trimEnd()}…`, truncated: true }
}

export interface ExitSummaryLike {
  runningSyncJobs: number
  activeTransfers: number
  externalPlaybacks?: number
  systemOpenDownloads?: number
  imageHostUploads?: number
}

// 重启更新前有没有会被打断的在途工作（与 App 退出判断同口径）。
export function hasRunningWork(s: ExitSummaryLike | null | undefined): boolean {
  if (!s) return false
  return (
    s.runningSyncJobs > 0 ||
    s.activeTransfers > 0 ||
    (s.externalPlaybacks ?? 0) > 0 ||
    (s.systemOpenDownloads ?? 0) > 0 ||
    (s.imageHostUploads ?? 0) > 0
  )
}
