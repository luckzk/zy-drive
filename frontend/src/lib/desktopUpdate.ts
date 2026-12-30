// SPDX-License-Identifier: MIT
// 桌面版「从 GitHub 更新」的纯逻辑：状态文案、进度/发布时间/
// 更新说明格式化、退出前在途工作判断。抽出来是为了能单测
// （tests/desktopUpdate.test.mjs），about 页只管状态与轮询。
import { formatSize, formatTime } from './format.ts'

export type DesktopUpdatePhase = 'idle' | 'downloading' | 'verifying' | 'staged' | 'error'

export interface DesktopUpdateResultLike {
  ok: boolean
  version?: string
  message?: string
  time?: string
}

export interface DesktopUpdateStatusLike {
  phase: DesktopUpdatePhase
  version?: string
  downloadedBytes: number
  totalBytes: number
  percent: number
  // 后端实时估算；0/缺失 = 还估不出来，不显示，不编数。
  speedBytesPerSec?: number
  etaSeconds?: number
  message?: string
  error?: string
  // 上次安装脚本的结论（成功「已更新到 X」/失败原因），
  // 后端读到结果文件后带在状态里，看过可关闭。
  lastResult?: DesktopUpdateResultLike | null
}

// 下载/校验中才需要轮询；staged/error/idle 是终态（error 可重试）。
// phase 收 string：生成绑定里它是 string，未知值按非活跃处理。
export function isUpdateActive(phase: string): boolean {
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

// 剩余时间人话：「还剩约 30 秒 / 3 分钟 / 1.5 小时」。
// 非正数/非有限数给空串（估不出来就不显示）。
export function formatEta(seconds?: number | null): string {
  if (!seconds || !Number.isFinite(seconds) || seconds <= 0) return ''
  if (seconds < 60) return `还剩约 ${Math.ceil(seconds)} 秒`
  if (seconds < 3600) return `还剩约 ${Math.ceil(seconds / 60)} 分钟`
  return `还剩约 ${(seconds / 3600).toFixed(1)} 小时`
}

// 「45% · 12.3 MB / 27.0 MB · 1.2 MB/s · 还剩约 12 秒」；
// 总大小未知时只报已下多少，不编总数；速度/剩余估不出来
// 就不显示那一段。校验阶段字节已下完，只报百分比没意义，
// 给空串让调用方只显示阶段文案。
export function updateProgressText(status: DesktopUpdateStatusLike): string {
  if (status.phase === 'verifying' || status.phase === 'staged') return ''
  const pct = `${clampPercent(status)}%`
  let text: string
  if (status.totalBytes > 0) {
    text = `${pct} · ${formatSize(Math.max(0, status.downloadedBytes))} / ${formatSize(status.totalBytes)}`
  } else if (status.downloadedBytes > 0) {
    text = `${pct} · 已下载 ${formatSize(status.downloadedBytes)}`
  } else {
    text = pct
  }
  if (status.phase === 'downloading' && status.speedBytesPerSec && status.speedBytesPerSec > 0) {
    text += ` · ${formatSize(status.speedBytesPerSec)}/s`
    const eta = formatEta(status.etaSeconds)
    if (eta) text += ` · ${eta}`
  }
  return text
}

// 上次安装结论的人话：优先后端脚本写好的 message；缺失时
// 按 ok/version 兜底，绝不显示空白或内部字段。无结果给空串。
export function updateResultText(
  result?: DesktopUpdateResultLike | null,
): string {
  if (!result) return ''
  const msg = (result.message ?? '').trim()
  if (msg) return msg
  if (result.ok) return result.version ? `已更新到 ${result.version}。` : '已更新到最新版。'
  return '上次更新没装上，已恢复旧版，可以稍后重新下载更新。'
}

// 安装结论的身份键：同一次结论在状态轮询/页面重载里反复
// 出现时靠它认出「已经报过这条」，新结论（哪怕同版本、
// 同文案）时间不同就是另一条。无结果给空串。
export function updateResultKey(
  result?: DesktopUpdateResultLike | null,
): string {
  if (!result) return ''
  return `${result.time ?? ''}|${result.version ?? ''}|${result.ok ? 'ok' : 'fail'}|${result.message ?? ''}`
}

// 更新成功弹窗的已读键：按版本号记（localStorage 持久化，
// App 侧存取）。版本缺失时退回结论身份键，免得无版本结论
// 每次首开都弹。失败/无结果给空串（失败走横幅/Toast，不弹窗）。
export function updateSuccessAckKey(
  result?: DesktopUpdateResultLike | null,
): string {
  if (!result || !result.ok) return ''
  const v = (result.version ?? '').trim().replace(/^v/, '')
  return v ? `v${v}` : updateResultKey(result)
}

// 成功结论要不要弹模态弹窗：已读键与已持久化的相同就不弹
// （同一版本只弹一次），新版本（键不同）再弹。
export function shouldShowUpdateSuccess(
  result: DesktopUpdateResultLike | null | undefined,
  ackedKey: string | null | undefined,
): boolean {
  const key = updateSuccessAckKey(result)
  return key !== '' && key !== (ackedKey ?? '')
}

// 首开等安装结论的有限轮询。安装脚本先拉起新版、确认进程
// 存活几秒后才写结果文件（写早了新版崩掉回滚时结论就假
// 了），新版页面挂载时查一次多半还查不到——只查一次的话
// 成功弹窗正常路径永远不弹（2026-12-30 审计）。所以挂载
// 后每秒查一次、最多查满 attempts 次：结论延迟几秒出现也
// 能弹；普通启动没有结论，查满就停，不常驻轮询。fetch 抛
// 错（旧后端无此接口）同样查满为止，不打扰。sleep 可注入
// 便于单测；shouldContinue 为假（组件已卸载）立刻停。
export const UPDATE_RESULT_POLL_ATTEMPTS = 30
export const UPDATE_RESULT_POLL_INTERVAL_MS = 1000

export async function pollDesktopUpdateResult(
  fetchStatus: () => Promise<{ lastResult?: DesktopUpdateResultLike | null } | null | undefined>,
  opts: {
    attempts?: number
    intervalMs?: number
    sleep?: (ms: number) => Promise<void>
    shouldContinue?: () => boolean
  } = {},
): Promise<DesktopUpdateResultLike | null> {
  const attempts = Math.max(1, opts.attempts ?? UPDATE_RESULT_POLL_ATTEMPTS)
  const intervalMs = opts.intervalMs ?? UPDATE_RESULT_POLL_INTERVAL_MS
  const sleep = opts.sleep ?? ((ms: number) => new Promise<void>((r) => setTimeout(r, ms)))
  for (let i = 0; i < attempts; i++) {
    if (opts.shouldContinue && !opts.shouldContinue()) return null
    try {
      const st = await fetchStatus()
      const r = st?.lastResult
      if (r) return r
    } catch { /* 旧后端无此接口/后端未就绪：继续等，查满为止 */ }
    if (i + 1 < attempts) await sleep(intervalMs)
  }
  return null
}

export function updateSuccessTitle(
  result?: DesktopUpdateResultLike | null,
): string {
  const v = (result?.version ?? '').trim().replace(/^v/, '')
  return v ? `已更新到 v${v}` : '已更新到最新版'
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

// 点「重启并更新」确认后的全屏状态文案：明确说清自动退出、
// 换包、自动重新打开，不许只像刷新页面。版本缺失不编。
export function installOverlayText(version?: string | null): { title: string; detail: string } {
  const v = (version ?? '').trim()
  return {
    title: v ? `正在退出并更新到 ${v}` : '正在退出并更新',
    detail: 'ZyDrive 会自动退出、替换为新版，然后自动重新打开。',
  }
}

// 安装状态机：idle -> checking（读退出汇总/警告弹窗）->
// exiting（全屏状态，防连点）-> idle（仅失败回退；成功时
// 进程退出，不回 idle）。checking 取消回 idle。
export type InstallStage = 'idle' | 'checking' | 'exiting'
export function nextInstallStage(stage: InstallStage, ev: 'click' | 'confirm' | 'cancel' | 'fail'): InstallStage {
  if (ev === 'click') return stage === 'idle' ? 'checking' : stage
  if (ev === 'confirm') return stage === 'checking' || stage === 'idle' ? 'exiting' : stage
  if (ev === 'cancel') return stage === 'checking' ? 'idle' : stage
  return stage === 'exiting' || stage === 'checking' ? 'idle' : stage
}
