// SPDX-License-Identifier: MIT
// App — desktop shell frontend, rebuilt from the
// user-confirmed UI Demo (v8, 2026-11-24). Layout:
//   top: ZyDrive + search (Ctrl+K) — sync creation lives on the
//         Sync Tasks page (v0.13.0: the header 新建同步 button was
//         removed; it duplicated the page's own 创建同步任务 button)
//   left: navigation + mounts grouped + Agent summary card (kept on
//         every page, including the sync dual-pane)
//   middle: file browsing (Inspector on demand) / sync jobs (scheme A
//           dual-pane) / settings (Agent list)
//   bottom-right: transfer capsule (no permanent bottom bar)
//
// All data comes from the backend through api/client (DesktopService RPC).
// There is no demo data anywhere: no mounts means an empty state
// with an add-drive guide, never invented drives or files.
//
// Motion (ai-design-skills, B7): page switches fade + rise 500ms
// (base curve) via .page-enter, keyed by page; loading states are
// skeleton blocks shaped like the real content, never "加载中…" text.
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import type { Agent, AgentStatus, ExitSummary, Mount, MountQuota, MountSummary, PlayerState, Settings, Transfer } from './rpc'
import { events } from './rpc'
import { event as shellEvent } from './rpc'
import { api, friendlyError, isPlayerCrashExit } from './api/client'
import { t, type Lang } from './lib/i18n'
import { createLatestFetcher } from './lib/latestFetch'
import {
  pollDesktopUpdateResult,
  shouldShowUpdateSuccess,
  updateResultKey,
  updateResultText,
  updateSuccessAckKey,
  type DesktopUpdateResultLike,
} from './lib/desktopUpdate'
import {
  isQuotaAuthExpiredError,
  loadFirstScreenCache,
  mergeMounts,
  mergeQuotas,
  pruneCacheMounts,
  sanitizeMount,
  sanitizeQuotas,
  saveFirstScreenCache,
  staleLabel,
  type FirstScreenCache,
} from './lib/firstScreenCache'
import { decideMountSelection } from './lib/mountRestore'
import { QUOTA_RETRY_DELAY_MS, shouldRetryQuotas } from './lib/quotaRetry'
import { parseMenuAction } from './lib/menuAction'
import {
  successHoldMs,
  transferFeedbackIdle,
  transferFeedbackReduce,
  type TransferFeedback,
  type TransferFeedbackEvent,
} from './lib/transferFeedback'
import { Skeleton } from './components/motion'
import Sidebar, { type Page } from './components/Sidebar'
import FileBrowser, { type SearchTarget } from './components/FileBrowser'
import NowPlayingBar from './components/NowPlayingBar'
import MusicBar, { type PlayerPageTab } from './components/MusicBar'
import NowPlayingPage from './components/NowPlayingPage'
import TransferDock from './components/TransferDock'
import ToastHost, { type ToastAction, type ToastItem, type ToastTone } from './components/Toasts'
import CommandPalette, { type PaletteResult } from './components/CommandPalette'
import AddMountDialog from './components/AddMountDialog'
import ExitDialog from './components/ExitDialog'
import UpdateSuccessDialog from './components/UpdateSuccessDialog'
import SyncJobsPage from './pages/SyncJobs'
import AgentDashboardPage from './pages/AgentDashboard'
import SharesPage from './pages/Shares'
import TrashPage from './pages/Trash'
import ImageHostPage from './pages/ImageHost'
import FavoritesPage from './pages/Favorites'
import GalleryPage from './pages/Gallery'
import RecentsPage from './pages/Recents'
import SettingsPage, { type SettingsSection } from './pages/Settings'
import type { LocateTarget } from './lib/locate'
import { vaultMount, type VaultInfo } from './lib/vault'

function applyTheme(theme: string) {
  document.documentElement.dataset.theme = theme === 'dark' ? 'dark' : 'light'
}

// 首屏缓存（lib/firstScreenCache.ts）：模块加载时同步读一次，
// 第一帧就用上次确认过的网盘/配额/上次打开的盘渲染，后台刷
// 新原地纠正。没有缓存（首次启动/版本失效）就是 null，走原
// 来的骨架路径。主题也在这里先应用，避免深色用户先闪白。
const firstScreenCache: FirstScreenCache | null = loadFirstScreenCache()
if (firstScreenCache) applyTheme(firstScreenCache.theme)

// parentDirOf returns the parent directory of a display path:
// "/照片/2026/报告.pdf" -> "/照片/2026", "/报告.pdf" -> "/".
// Display paths always start with "/" (domain.Node.Path).
function parentDirOf(p: string): string {
  const trimmed = p.replace(/\/+$/, '')
  const i = trimmed.lastIndexOf('/')
  return i <= 0 ? '/' : trimmed.slice(0, i)
}

// 退出事件 payload（Swift 壳协议）：对话框开着时重复
// Cmd+Q，壳重发 zydrive:exit-request 并带 shellInFlight——
// 壳侧在途工作（菜单栏图床上传、文件上传批次），后端计数
// 可能还是 0（间隙期）。形状不对一律当没带，不编数。
interface ShellInFlight {
  imageHostUpload: boolean
  fileUploadBatches: number
}

function parseShellInFlight(payload: unknown): ShellInFlight | null {
  if (typeof payload !== 'object' || payload === null) return null
  const shell = (payload as { shellInFlight?: unknown }).shellInFlight
  if (typeof shell !== 'object' || shell === null) return null
  const { imageHostUpload, fileUploadBatches } = shell as {
    imageHostUpload?: unknown
    fileUploadBatches?: unknown
  }
  return {
    imageHostUpload: imageHostUpload === true,
    fileUploadBatches:
      typeof fileUploadBatches === 'number' && Number.isFinite(fileUploadBatches) && fileUploadBatches > 0
        ? Math.floor(fileUploadBatches)
        : 0,
  }
}

// 合并退出汇总呈现：后端计数为准；shellInFlight 只在后端
// 对应计数为 0 时补（避免与后端已计的同一批重复）。本地
// 图床 in-flight（含编码间隙）与后端取 max——本地计数包
// 含已进后端阶段的那批，相加会重复。ExitSummary 没有
// fileUploadBatches 字段，批次并入 activeTransfers 行呈现。
function mergeExitSummary(
  st: ExitSummary,
  shell: ShellInFlight | null,
  localImageHostUploads: number,
): ExitSummary {
  const backendImageHost = st.imageHostUploads ?? 0
  const backendTransfers = st.activeTransfers ?? 0
  return {
    ...st,
    imageHostUploads: Math.max(
      backendImageHost,
      localImageHostUploads,
      backendImageHost === 0 && shell?.imageHostUpload ? 1 : 0,
    ),
    activeTransfers:
      backendTransfers === 0 && shell && shell.fileUploadBatches > 0
        ? shell.fileUploadBatches
        : backendTransfers,
  }
}

// 非文件页顶栏标题（批3）：与侧栏导航同名，内容区不再重复 h1。
const PAGE_TITLES: Record<string, string> = {
  sync: '同步任务',
  agents: 'Agent 管理',
  shares: '分享',
  favorites: '收藏',
  recents: '最近文件',
  trash: '回收站',
  imagehost: '图床',
  gallery: '画廊',
  settings: '设置',
}

export default function App() {
  const [page, setPage] = useState<Page>('browse')
  // 首屏缓存先行：有缓存时 mounts/quotas/上次盘直接以缓存为
  // 初值渲染全部卡片，pendingMountIds 标记还没被本次刷新确
  // 认的盘（卡片上轻量「更新中」，不是骨架）；刷新逐个纠正，
  // 全部确认后 pending 清空。cacheSavedAt 是缓存的确认时
  // 间，刷新失败时侧栏标注「上次更新 HH:MM」。
  const [mounts, setMounts] = useState<Mount[]>(() => firstScreenCache?.mounts ?? [])
  const [pendingMountIds, setPendingMountIds] = useState<string[]>(() =>
    (firstScreenCache?.mounts ?? []).map((m) => m.id),
  )
  const [cacheSavedAt, setCacheSavedAt] = useState<number>(() => firstScreenCache?.savedAt ?? 0)
  const cacheSavedAtRef = useRef(firstScreenCache?.savedAt ?? 0)
  const [refreshFailed, setRefreshFailed] = useState(false)
  // Quotas: one batch call for all mounts, on open + every 5 min
  // (+ manual refresh from the browse header). Never per listing:
  // Drime must not be polled per List. A failed mount stays in the
  // map with quota.error set — the sidebar shows "容量暂不可用"
  // for that mount only, the rest still render.
  const [quotas, setQuotas] = useState<Record<string, MountQuota>>(() => firstScreenCache?.quotas ?? {})
  const [agents, setAgents] = useState<Agent[]>([])
  const [agentStatus, setAgentStatus] = useState<AgentStatus | null>(() => firstScreenCache?.agentStatus ?? null)
  const [transfers, setTransfers] = useState<Transfer[]>([])
  // 上传乐观反馈（lib/transferFeedback）：确认瞬间胶囊先动，
  // 不等 5 秒轮询；完成成功态停留 successHoldMs 再收起。
  const [transferFeedback, setTransferFeedback] = useState<TransferFeedback>(transferFeedbackIdle)
  const feedbackTimer = useRef<ReturnType<typeof setTimeout> | null>(null)
  // 已保存同步任务数（v0.15.0）：导航“同步任务”旁的角标
  // （Demo v8 .cnt）。只在 browse 页加载 + 回到 browse 页时
  // 重数——任务在同步页里增删，App 靠页面切换感知变化。
  const [syncJobCount, setSyncJobCount] = useState(() => firstScreenCache?.syncJobCount ?? 0)
  // 上次打开的盘先从缓存选上，文件列表立刻有落点；核心的
  // getLastActiveMount 返回后若不一致，trySelectMount 纠正
  // （缓存的 active 只在它还在缓存列表里时才用）。
  const [activeMountId, setActiveMountId] = useState<string | null>(() => {
    const c = firstScreenCache
    return c?.activeMountId && c.mounts.some((m) => m.id === c.activeMountId) ? c.activeMountId : null
  })
  // v0.70.0：端到端加密保险库。vaults 是后端登记列表（侧栏
  // 分组用）；activeVaultId 是当前浏览的保险库，与普通挂载
  // 浏览互斥——它非空且已解锁时主区浏览保险库，activeMountId
  // 只作锁定 / 移除后退回的落点，不同时高亮。
  const [vaults, setVaults] = useState<VaultInfo[]>([])
  const [activeVaultId, setActiveVaultId] = useState<string | null>(null)
  // #4: a search result the palette just picked — the directory to
  // open plus the node to select once it loads. FileBrowser
  // consumes it (and reports back) once; sidebar navigation clears
  // it. Null the rest of the time.
  const [searchTarget, setSearchTarget] = useState<SearchTarget | null>(null)
  // 有首屏缓存就没有骨架：loading 只在真没缓存的首次启动为
  // 真，且只等网盘列表/摘要先到者，不再等配额/Agent/设置。
  const [loading, setLoading] = useState(() => !firstScreenCache || firstScreenCache.mounts.length === 0)
  // v0.18.0: async startup mount load — true while the backend
  // is still building mounts (the window is already open).
  const [mountsLoading, setMountsLoading] = useState(true) // 启动即加载中，轮询确认建完才熄；初始 false 会让分享/图床等先闪假空态
  // v0.40.0: saved-mount summaries for the sidebar loading
  // skeletons — one cheap SQLite read at startup. Null until the
  // fetch resolves (or fails: then no skeletons, today's
  // behaviour). Never re-fetched: skeletons only render while
  // mountsLoading is true, i.e. during the startup load.
  const [mountSummaries, setMountSummaries] = useState<MountSummary[] | null>(null)
  const mountSummariesRef = useRef<MountSummary[] | null>(null)
  useEffect(() => {
    mountSummariesRef.current = mountSummaries
  }, [mountSummaries])
  const [loadError, setLoadError] = useState<string | null>(null)
  const [showPalette, setShowPalette] = useState(false)
  const [showAddMount, setShowAddMount] = useState(false)
  const [reauthMount, setReauthMount] = useState<Mount | null>(null)
  // 重授权成功信号：同 id/rootRef 时 FileBrowser 不会因 props
  // 变化重拉，靠这个 nonce 强制它清旧列表重拉当前目录（换
  // 账号后旧列表不能继续操作）。
  const [reauthRefresh, setReauthRefresh] = useState<{ mountId: string; nonce: number } | null>(null)
  // Toasts (v0.13.0, top-right): transient confirmations such as
  // "已在文件管理器中打开 … 所在位置。" — at most three at once;
  // only ok toasts are dropped to make room, never errors.
  const [toasts, setToasts] = useState<ToastItem[]>([])
  const toastId = useRef(0)
  // 更新成功首开模态弹窗（2026-12-30 用户反馈小字太小）：
  // 非空即显示，关闭时按版本号记已读，同一版本不再弹。
  const [updateSuccess, setUpdateSuccess] = useState<DesktopUpdateResultLike | null>(null)
  // 全屏状态（v0.73.67）：全屏无红绿灯，品牌行 84px 预留要
  // 收掉，顶栏高度不变。初值来自壳 bridge（__zyShell），
  // 进出全屏壳发 zydrive:fullscreen 事件。
  const [isFullscreen, setIsFullscreen] = useState<boolean>(
    () => (globalThis as { __zyShell?: { fullscreen?: boolean } }).__zyShell?.fullscreen === true,
  )
  // 批3 右缘四条线对齐：量一次经典滚动条宽写进
  // --scrollbar-w，顶栏/状态栏右缘按「10px 内边距 + 滚动
  // 条宽」收，线尾与滚动区内容右缘（表格线/卡片边）同一
  // x；overlay 滚动条量出 0，不收。滚动区本身
  // scrollbar-gutter: stable（.main-scroll），有无滚动条
  // 内容宽不变。
  useEffect(() => {
    const probe = document.createElement('div')
    probe.style.cssText = 'position:absolute;top:-9999px;width:100px;height:100px;overflow-y:auto;scrollbar-gutter:stable;visibility:hidden'
    document.body.appendChild(probe)
    const w = probe.offsetWidth - probe.clientWidth
    probe.remove()
    document.documentElement.style.setProperty('--scrollbar-w', `${Math.max(0, w)}px`)
  }, [])
  useEffect(() => {
    let off: (() => void) | undefined
    try {
      off = shellEvent<unknown>('zydrive:fullscreen').on((payload) => {
        const fs = (payload as { fullscreen?: unknown } | null)?.fullscreen
        if (typeof fs === 'boolean') setIsFullscreen(fs)
      })
    } catch {
      // 不在桌面窗口里（开发壳 / 纯浏览器）：没有这个事件源。
    }
    return () => off?.()
  }, [])
  // v0.54.0: second arg picks the tone — ok (default, 5s) or error
  // (red left edge + icon, 8s auto-dismiss since 批4). Every onToast
  // prop in the tree takes the same (message, tone?) signature, so
  // failure call sites pass 'error' and success sites stay as-is.
  // v0.61.0: optional third arg is one action button on the toast
  // ("查看安装指引" jumps to the Settings player section); call
  // sites that don't need it pass nothing, as before.
  const pushToast = useCallback((message: string, tone?: ToastTone, action?: ToastAction, key?: string) => {
    setToasts((prev) => {
      // Keyed toast (loading -> progress -> done/failed): update
      // in place, same slot, so a long download is one toast
      // that changes its words, not a stack of lines.
      if (key) {
        const i = prev.findIndex((t) => t.key === key)
        if (i >= 0) {
          const next = [...prev]
          next[i] = { ...next[i], message, tone: tone ?? 'ok', action }
          return next
        }
      }
      // 批4 同错去重：同文案+同 tone 已在屏上就不叠新条，
      // 原条计数 ×N 并重启消失倒计时（轮询类同错刷屏的根治）。
      // keyed/loading 不走这里（上面已按 key 更新）。
      if (!key && tone !== 'loading') {
        const i = prev.findIndex((t) => !t.key && t.message === message && (t.tone ?? 'ok') === (tone ?? 'ok'))
        if (i >= 0) {
          const next = [...prev]
          next[i] = { ...next[i], count: (next[i].count ?? 1) + 1, updatedAt: Date.now(), action: action ?? next[i].action }
          return next
        }
      }
      const id = ++toastId.current
      const item: ToastItem = { id, message, tone: tone ?? 'ok', action, key }
      // At most three at once. ok toasts make room first, then
      // the oldest error (批4 起 error 8 秒自动消失，不再需要
      // 无限堆叠保命；失败原因在传输队列/任务日志里可查).
      // Loading toasts stay (their done/failed update needs
      // the slot).
      let next = [...prev, item]
      while (next.length > 3) {
        let drop = next.findIndex((t) => t.tone === 'ok' && t.id !== id)
        if (drop < 0) drop = next.findIndex((t) => t.tone === 'error' && t.id !== id)
        if (drop < 0) break
        next = next.filter((_, j) => j !== drop)
      }
      return next
    })
  }, [])
  // Async open-with events (用其他应用打开 / 在 Finder 中显示):
  // the click put up a loading toast keyed sysopen:<jobId>;
  // progress/done/failed update that same toast. Subscribed at
  // App level so the result lands even if the user navigated
  // away from the folder mid-download.
  useEffect(() => {
    let off: (() => void) | undefined
    try {
      off = events.zydriveAppEvent.on((ev) => {
        if (!ev.message) return
        // Gallery source scans report the same way: one keyed
        // loading Toast per source that becomes the result,
        // visible even after navigating away from the page.
        if (ev.type.startsWith('gallery.scan')) {
          const tone: ToastTone =
            ev.type === 'gallery.scan-failed' ? 'error' : ev.type === 'gallery.scan-done' ? 'ok' : 'loading'
          pushToast(ev.message, tone, undefined, ev.jobId ? `gallery:${ev.jobId}` : undefined)
          return
        }
        if (!ev.type.startsWith('system-open.')) return
        const tone: ToastTone =
          ev.type === 'system-open.failed' ? 'error' : ev.type === 'system-open.done' ? 'ok' : 'loading'
        pushToast(ev.message, tone, undefined, ev.jobId ? `sysopen:${ev.jobId}` : undefined)
      })
    } catch {
      // No event source outside the desktop window.
    }
    return () => off?.()
  }, [pushToast])
  // 更新后首开：成功弹模态弹窗明说「已更新到 vX」
  // （2026-12-30 用户反馈关于页小字太小；关闭按版本号记
  // 已读、同一版本只弹一次，新版本再弹）；失败保持原样，
  // 右上角 Toast 报原因+出路、关于页横幅仍可关闭。
  // 后端读结果文件即删、结论缓存整个会话，页面重载会再
  // 挂载到这里——失败用 sessionStorage 记已报身份防重报；
  // 成功弹窗未关就重载会再弹（还没确认过，理应再弹），
  // 关掉后已读键挡住重载与后续启动。
  useEffect(() => {
    let alive = true
    void (async () => {
      try {
        // 安装脚本先拉起新版、确认存活几秒后才写结果文件，
        // 页面挂载时查一次查不到就永不弹（2026-12-30 审计）。
        // 有限轮询等结论出现（30 次 × 1 秒，查满即停）；
        // 普通启动无结论，轮询静默结束。只弹一次语义不变：
        // 成功靠已读键、失败靠 sessionStorage 身份键。
        const r = await pollDesktopUpdateResult(
          async () =>
            (await api.desktopUpdateStatus()) as {
              lastResult?: DesktopUpdateResultLike | null
            },
          { shouldContinue: () => alive },
        )
        if (!alive || !r) return
        if (r.ok) {
          let acked: string | null = null
          try {
            acked = window.localStorage.getItem('zy-update-success-acked')
          } catch { /* localStorage 不可用就照常弹，不吞结论 */ }
          if (shouldShowUpdateSuccess(r, acked)) setUpdateSuccess(r)
          return
        }
        const key = updateResultKey(r)
        try {
          if (window.sessionStorage.getItem('zy-update-result-toast') === key) return
          window.sessionStorage.setItem('zy-update-result-toast', key)
        } catch { /* sessionStorage 不可用就照常报，不吞结论 */ }
        pushToast(updateResultText(r), 'error')
      } catch { /* 旧后端无此接口就不打扰 */ }
    })()
    return () => { alive = false }
  }, [pushToast])
  const closeUpdateSuccess = useCallback(() => {
    setUpdateSuccess((r) => {
      if (r) {
        try {
          window.localStorage.setItem('zy-update-success-acked', updateSuccessAckKey(r))
        } catch { /* 存不下就下次再弹，不假装已读 */ }
      }
      return null
    })
  }, [])
  const dismissToast = useCallback((id: number) => {
    setToasts((prev) => prev.filter((t) => t.id !== id))
  }, [])
  // v0.60.0: builtin player state (mpv-player-design §10).
  // Active: poll every 1s (position/duration for the Now Playing
  // strip). Inactive: poll every 5s, so a mpv window closed from
  // the outside is noticed and the strip disappears. A failed
  // poll is silent (no
  // backend in the dev shell must never toast). When active flips
  // true → false and the user did NOT press Stop, the player
  // exited on its own (window closed / mpv quit) — one plain
  // Toast, never a red error. playerStopNonce ticks on every
  // such stop so FileBrowser refreshes Continue Watching.
  const [playerState, setPlayerState] = useState<PlayerState | null>(null)
  const [playerStopNonce, setPlayerStopNonce] = useState(0)
  const playerActiveRef = useRef(false)
  const playerStopExpectedRef = useRef(false)
  const pollPlayerState = useCallback(async () => {
    try {
      const st = await api.playerState()
      const wasActive = playerActiveRef.current
      playerActiveRef.current = st.active
      if (wasActive && !st.active) {
        setPlayerStopNonce((n) => n + 1)
        if (!playerStopExpectedRef.current) {
          // The player exited on its own: say why, not just
          // "exited". A crash (backend words it "mpv 意外退出…")
          // is an error Toast that stays; a window the user
          // closed is the plain line it always was.
          const reason = st.exitReason ?? ''
          if (reason && isPlayerCrashExit(reason)) {
            pushToast(reason, 'error')
          } else if (reason) {
            pushToast(reason)
          } else {
            pushToast('播放器已退出')
          }
        }
        playerStopExpectedRef.current = false
      }
      setPlayerState(st)
    } catch {
      // 没接上后端时不报错、不清旧状态。
    }
  }, [pushToast])
  const playerActive = playerState?.active ?? false
  // v0.62.0 (M1 music player): the audio session is "audio"
  // kind; a backend that predates M1 sends no kind, and that
  // reads as video (the only mode that existed) — MusicBar and
  // the Now Playing page only render on an explicit "audio".
  const isAudioSession = playerActive && playerState?.kind === 'audio'
  // The expanded Now Playing page (two-page spread): open from
  // the mini bar, 收起 returns to the file list. It closes
  // itself when the audio session ends or flips to video, and
  // navigating away closes it too (it is a browse-page view).
  const [playerPageOpen, setPlayerPageOpen] = useState(false)
  const [playerPageTab, setPlayerPageTab] = useState<PlayerPageTab>('lyrics')
  useEffect(() => {
    if (!isAudioSession) setPlayerPageOpen(false)
  }, [isAudioSession])
  const openPlayerPage = useCallback((tab: PlayerPageTab) => {
    setPlayerPageTab(tab)
    setPlayerPageOpen(true)
  }, [])
  useEffect(() => {
    void pollPlayerState()
    const t = setInterval(() => void pollPlayerState(), playerActive ? 1000 : 5000)
    return () => clearInterval(t)
  }, [playerActive, pollPlayerState])
  // A successful playerPlay / playerPlayAt pulls state at once
  // (the strip should appear immediately, not at the next tick).
  const handlePlayerStarted = useCallback(() => {
    void pollPlayerState()
  }, [pollPlayerState])
  const handleBringToFront = useCallback(async () => {
    try {
      await api.playerBringToFront()
    } catch {
      pushToast('没能把视频窗口带到前面，请在 Dock 里点一下 mpv 窗口。', 'error')
    }
  }, [pushToast])
  const handlePlayerStop = useCallback(async () => {
    playerStopExpectedRef.current = true
    try {
      await api.playerStop()
    } catch (e) {
      playerStopExpectedRef.current = false
      pushToast(`停止播放${playerState?.name ? `「${playerState.name}」` : ''}失败：${friendlyError(e)}`, 'error')
      return
    }
    void pollPlayerState()
  }, [pushToast, pollPlayerState, playerState])

  // 退出确认：有同步任务/传输在跑时先问一句。触发源是壳的
  // 退出拦截（壳事件 "zydrive:exit-request"，见
  // ExitDialog.tsx 头注；另有同名 DOM 事件与
  // window.__zydriveRequestExit 备用入口）。前端只负责问
  // 用户；“退出”本身由后端执行：决定经
  // __zydriveExitDecision(quit) 回调或 "zydrive:exit-decision"
  // DOM 事件回传，落点是 api.confirmExit（ConfirmExit Bind）。
  const [exitDialog, setExitDialog] = useState<ExitSummary | null>(null)
  const exitDialogOpenRef = useRef(false)
  // 图床页本地 in-flight 上传数（含编码间隙，后端还不知道
  // 的那段）：ImageHostPage 增减上报，退出汇总合并呈现。
  const imageHostLocalUploadsRef = useRef(0)
  const handleImageHostInFlight = useCallback((delta: number) => {
    imageHostLocalUploadsRef.current = Math.max(0, imageHostLocalUploadsRef.current + delta)
  }, [])
  // Tell the Swift shell the page is alive and handling the
  // quit / menu route: without this the shell's 5s native
  // fallback fires while this dialog is still open (user
  // thinking >5s) and stacks a second native confirm on
  // top, and menu routes clicked during a reload have no
  // "page ready" signal to queue against. No-op outside
  // the shell (a plain browser has no message handler).
  const postShellMessage = useCallback((action: string) => {
    try {
      const w = window as unknown as {
        webkit?: { messageHandlers?: { shell?: { postMessage: (m: unknown) => void } } }
      }
      w.webkit?.messageHandlers?.shell?.postMessage({ action })
    } catch {
      // 不在 Swift 壳里：没有这个通道。
    }
  }, [])
  const notifyExitDecision = useCallback((quit: boolean) => {
    try {
      const w = window as unknown as { __zydriveExitDecision?: (quit: boolean) => void }
      w.__zydriveExitDecision?.(quit)
    } catch {
      // 回调未安装（不在桌面窗口里）：决定发不出去。
    }
    window.dispatchEvent(new CustomEvent('zydrive:exit-decision', { detail: { quit } }))
  }, [])
  const closeExitDialog = useCallback(
    (quit: boolean) => {
      exitDialogOpenRef.current = false
      setExitDialog(null)
      notifyExitDecision(quit)
    },
    [notifyExitDecision],
  )
  const requestExit = useCallback(
    async (payload?: unknown) => {
      // Ack first, even if the dialog is already open: the
      // shell cancels its native fallback on this, so a slow
      // summary read or a long think never stacks two
      // confirm dialogs.
      postShellMessage('exit-request-ack')
      const shell = parseShellInFlight(payload)
      const alreadyOpen = exitDialogOpenRef.current
      let raw: ExitSummary
      try {
        raw = await api.getExitSummary()
      } catch {
        if (alreadyOpen) {
          // 对话框开着时重读失败：保留现有对话框，不擅自退出。
          postShellMessage('exit-dialog-open')
          return
        }
        // 读不到退出状态（没接后端）：不拦退出，决定权交回后端。
        closeExitDialog(true)
        return
      }
      // 首次打开与对话框已开（重复 Cmd+Q）都合并
      // shellInFlight + 本地图床 in-flight；已开时原地更新
      // 对话框内容，不叠第二个。
      const st = mergeExitSummary(raw, shell, imageHostLocalUploadsRef.current)
      if (
        st.runningSyncJobs === 0 &&
        st.activeTransfers === 0 &&
        (st.externalPlaybacks ?? 0) === 0 &&
        (st.systemOpenDownloads ?? 0) === 0 &&
        (st.imageHostUploads ?? 0) === 0
      ) {
        // 没有在途工作了（含对话框开着期间跑完又按 Cmd+Q）：
        // 直接退出，不留一个没有内容的确认框。
        closeExitDialog(true)
        return
      }
      exitDialogOpenRef.current = true
      setExitDialog(st)
      postShellMessage('exit-dialog-open')
    },
    [closeExitDialog, postShellMessage],
  )
  useEffect(() => {
    let off: (() => void) | undefined
    try {
      off = shellEvent<unknown>('zydrive:exit-request').on((payload) => void requestExit(payload))
    } catch {
      // 不在桌面窗口里（开发壳 / 纯浏览器）：没有这个事件源。
    }
    const onDom = (e: Event) => void requestExit((e as CustomEvent).detail)
    window.addEventListener('zydrive:exit-request', onDom)
    const w = window as unknown as {
      __zydriveRequestExit?: (payload?: unknown) => void
      __zydriveExitDecision?: (quit: boolean) => void
    }
    w.__zydriveRequestExit = (payload?: unknown) => void requestExit(payload)
    w.__zydriveExitDecision = (quit: boolean) => {
      void api.confirmExit(quit).catch(() => {
        // 不在桌面窗口里（开发壳 / 纯浏览器）：没有后端可回传，忽略。
      })
    }
    return () => {
      off?.()
      window.removeEventListener('zydrive:exit-request', onDom)
      if (w.__zydriveRequestExit) delete w.__zydriveRequestExit
      if (w.__zydriveExitDecision) delete w.__zydriveExitDecision
    }
  }, [requestExit])
  // Settings live here because theme/language apply app-wide the
  // moment they change (Settings page edits them through these
  // handlers, which save + apply immediately).
  const [settings, setSettings] = useState<Settings | null>(null)
  const [theme, setTheme] = useState(() => firstScreenCache?.theme ?? 'light')
  const [lang, setLang] = useState<Lang>(() => (firstScreenCache?.lang === 'en' ? 'en' : 'zh'))

  const activeMountIdRef = useRef<string | null>(activeMountId)
  // v0.72.0: last browsed regular mount, restored at startup so
  // reopening lands on the mount (and, via browse_state, folder)
  // the user left — not always the first mount in the list.
  const restoredMountIdRef = useRef<string | null>(null)
  // v0.72.7: startup selection gate. The mounts poll can land a
  // partial list before getLastActiveMount returns; selecting
  // the first loaded mount then froze the restore (the restored
  // mount arriving later never replaced it). Selection now waits
  // until the restore query is known and either the restored
  // mount has loaded or the whole list finished loading.
  const restoreKnownRef = useRef(false)
  const mountsLoadCompleteRef = useRef(false)
  // mountsFinalRef：轮询确认后端建完、做最终刷新时置位——这
  // 一次的列表是完整集，mergeMounts 整体替换（删盘/改名在
  // 这一步纠正）；此前的部分列表只原地纠正已到的盘。
  const mountsFinalRef = useRef(false)
  const mountsRef = useRef<Mount[]>(mounts)
  const quotasRef = useRef<Record<string, MountQuota>>(quotas)
  const restoreWaitedRef = useRef(false)
  const setActiveMount = (id: string | null, record = true) => {
    activeMountIdRef.current = id
    setActiveMountId(id)
    saveFirstScreenCache({ activeMountId: id })
    if (record && id) void api.setLastActiveMount(id).catch(() => {})
  }

  // v0.72.7: the one place startup/fallback selection happens,
  // re-evaluated whenever the mount list, the restore answer, or
  // the load-complete flag changes (see lib/mountRestore.ts).
  // 用户本次会话手动选过盘后，缓存/恢复的自动纠正不再抢选。
  const userSelectedMountRef = useRef(false)
  const trySelectMount = () => {
    // 首屏缓存先选了上次的盘；核心的恢复记录若与缓存不一致
    // （如另一台设备改过），以核心为准纠正一次——但绝不抢
    // 用户本次手动选的盘。
    if (
      restoreKnownRef.current &&
      restoredMountIdRef.current &&
      restoredMountIdRef.current !== activeMountIdRef.current &&
      !userSelectedMountRef.current &&
      mountsRef.current.some((m) => m.id === restoredMountIdRef.current)
    ) {
      setActiveMount(restoredMountIdRef.current, false)
      return
    }
    // 有缓存列表、核心确认没有恢复记录时，直接选缓存的第一个
    // 盘打开文件列表，不等全部网盘建完（被删了会在完整刷新
    // 时回退）。
    if (
      firstScreenCache &&
      restoreKnownRef.current &&
      !restoredMountIdRef.current &&
      !activeMountIdRef.current &&
      !userSelectedMountRef.current &&
      mountsRef.current.length > 0
    ) {
      setActiveMount(mountsRef.current[0].id, false)
      return
    }
    const decision = decideMountSelection({
      restoreKnown: restoreKnownRef.current,
      restoredId: restoredMountIdRef.current,
      mountIds: mountsRef.current.map((m) => m.id),
      mountsLoadComplete: mountsLoadCompleteRef.current,
      activeId: activeMountIdRef.current,
    })
    if (decision.action === 'wait') {
      restoreWaitedRef.current = true
      console.log(
        `[browse-restore] waiting (${decision.reason}), last mount=${restoredMountIdRef.current ?? '<unknown>'} loaded=${mountsRef.current.length}`,
      )
      return
    }
    if (decision.action === 'select') {
      console.log(
        `[browse-restore] final selection mount=${decision.id} reason=${decision.reason}${restoreWaitedRef.current ? ' (waited)' : ''}`,
      )
      setActiveMount(decision.id, false)
    }
  }

  // 删盘清理：已删盘的配额（内存+缓存）、缓存文件夹列表、
  // active 指向一并清掉，别让首屏缓存留着已删盘的残留。
  // 返回要并进 saveFirstScreenCache 的 patch。
  const pruneMountCache = (keepIds: string[]) => {
    const keep = new Set(keepIds)
    const nextQuotas = Object.fromEntries(
      Object.entries(quotasRef.current).filter(([id]) => keep.has(id)),
    )
    if (Object.keys(nextQuotas).length !== Object.keys(quotasRef.current).length) {
      quotasRef.current = nextQuotas
      setQuotas(nextQuotas)
    }
    const cached = loadFirstScreenCache()
    const pruned = cached ? pruneCacheMounts(cached, keepIds) : null
    return {
      quotas: sanitizeQuotas(nextQuotas),
      listing: pruned ? pruned.listing : undefined,
      activeMountId:
        activeMountIdRef.current && keep.has(activeMountIdRef.current)
          ? activeMountIdRef.current
          : null,
    }
  }

  // v0.30.0: loadMounts goes through the generation guard
  // (lib/latestFetch.ts) — it is called from the startup effect,
  // the 2s mountsLoading poll, and every manual refresh, so two
  // calls in flight can resolve out of order; without the guard a
  // stale (smaller) snapshot overwrites the fresh list and the
  // sidebar shows fewer mounts than the backend has. The fetcher
  // is built once (lazy ref init): its closures only touch stable
  // setters and activeMountIdRef, so the first render's copy stays
  // correct. Returns true when this call's list was applied.
  const loadMountsFetcherRef = useRef<ReturnType<typeof createLatestFetcher<Mount[]>> | null>(null)
  if (loadMountsFetcherRef.current === null) {
    loadMountsFetcherRef.current = createLatestFetcher<Mount[]>(
      () => api.listMounts(),
      (ms) => {
        // 首屏缓存 SWR：启动中途的部分列表只原地纠正已到的
        // 盘、没到的缓存卡保留（pending 标记）；最终刷新/
        // 运行期刷新是完整集，整体替换——删盘、改名、授权
        // 过期都在这一步落定。确认过的数据落回缓存供下次
        // 启动，savedAt 只在确认时推进。
        const complete = mountsFinalRef.current || mountsLoadCompleteRef.current
        const merged = mergeMounts(mountsRef.current, ms, complete)
        mountsRef.current = merged.mounts
        setMounts(merged.mounts)
        setPendingMountIds(merged.pendingIds)
        setLoadError(null)
        setRefreshFailed(false)
        setLoading(false)
        // savedAt 只在全部确认（无 pending）时推进：部分确认
        // 时没到的盘仍是旧数据，标注不能假装刚更新过。
        if (merged.pendingIds.length === 0) {
          cacheSavedAtRef.current = Date.now()
          setCacheSavedAt(cacheSavedAtRef.current)
        }
        if (complete) {
          // 完整列表确认后清已删盘残留（配额/缓存列表/active），
          // 设置页删盘也走这条（onMountsChanged 重拉）。
          const patch = pruneMountCache(merged.mounts.map((m) => m.id))
          if (activeMountIdRef.current && !merged.mounts.some((m) => m.id === activeMountIdRef.current)) {
            activeMountIdRef.current = null
            setActiveMountId(null)
          }
          saveFirstScreenCache({
            savedAt: cacheSavedAtRef.current || Date.now(),
            mounts: merged.mounts.map(sanitizeMount),
            ...patch,
          })
        } else {
          saveFirstScreenCache({
            savedAt: cacheSavedAtRef.current || Date.now(),
            mounts: merged.mounts.map(sanitizeMount),
            activeMountId: activeMountIdRef.current,
          })
        }
        trySelectMount()
      },
      (e) => {
        // 刷新失败保留缓存渲染，只标注过期；没缓存可显时才
        // 是原来的错误框。
        setLoading(false)
        if (mountsRef.current.length > 0) {
          setRefreshFailed(true)
        } else {
          setLoadError(friendlyError(e))
        }
      },
    )
  }
  const loadMounts = useCallback(() => loadMountsFetcherRef.current!(), [])

  const loadAgents = useCallback(async () => {
    try {
      // 列表与状态并行拉（原来串行 await，首屏白等一轮）。
      const [list, status] = await Promise.all([api.listAgents(), api.agentStatus()])
      setAgents(list)
      setAgentStatus(status)
      saveFirstScreenCache({ agentStatus: status })
    } catch {
      // Agent list is non-fatal for browsing; the Settings page
      // reports its own load error. Cached status stays on screen.
    }
  }, [])

  // Mirror for the menu-action handler (transfers action reads
  // the queue without re-subscribing the listener per poll).
  const transfersRef = useRef<Transfer[]>([])
  const loadTransfers = useCallback(async () => {
    try {
      const list = await api.transfers()
      transfersRef.current = list
      setTransfers(list)
    } catch {
      // Dock polling is best-effort; a failed poll keeps old data.
    }
  }, [])

  const onUploadFeedback = useCallback((ev: TransferFeedbackEvent) => {
    setTransferFeedback((s) => transferFeedbackReduce(s, ev))
    if (ev.type === 'settled' && ev.ok > 0) {
      if (feedbackTimer.current) clearTimeout(feedbackTimer.current)
      feedbackTimer.current = setTimeout(
        () => setTransferFeedback((s) => transferFeedbackReduce(s, { type: 'tick', now: Date.now() })),
        successHoldMs + 50,
      )
    }
    // 入队/完成都立刻拉一次真实队列，胶囊尽快切到真实进度。
    void loadTransfers()
  }, [])

  const loadSyncJobCount = useCallback(async () => {
    try {
      const n = (await api.listSyncJobs()).length
      setSyncJobCount(n)
      saveFirstScreenCache({ syncJobCount: n })
    } catch {
      // 角标是非致命信息：失败就留着旧数，不挡浏览。
    }
  }, [])

  // 容量短重试（v0.73.67）：启动时探活撞上账号锁忙/代理未
  // 就绪会整批失败（要走网络的盘全显暂不可用），暂时性失败
  // 30 秒后自动再探，最多两次；授权/权限/不明原因不重试
  // （判定见 lib/quotaRetry），5 分钟定时刷新照常。
  const quotaRetryAttemptsRef = useRef(0)
  const quotaRetryTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null)
  const loadQuotas = useCallback(async () => {
    try {
      const qs = await api.mountQuotas()
      if (shouldRetryQuotas(qs, quotaRetryAttemptsRef.current)) {
        quotaRetryAttemptsRef.current += 1
        if (quotaRetryTimerRef.current) clearTimeout(quotaRetryTimerRef.current)
        quotaRetryTimerRef.current = setTimeout(() => void loadQuotasRef.current(), QUOTA_RETRY_DELAY_MS)
      } else if (!qs.some((q) => q.error)) {
        quotaRetryAttemptsRef.current = 0
      }
      // Merge, never replace: one fetch only covers the mounts
      // loaded so far. A mount whose probe failed this round
      // keeps its cached numbers instead of flashing to
      // 「容量暂不可用」 (mergeQuotas); fresh numbers land in
      // the first-screen cache for the next start.
      const next = mergeQuotas(quotasRef.current, qs)
      quotasRef.current = next
      setQuotas(next)
      saveFirstScreenCache({ quotas: sanitizeQuotas(next) })
      // 配额探活发现授权过期时后端已把盘标 auth_expired，但
      // 侧栏状态来自网盘列表——不重拉就一直显示正常。只在
      // 本地状态还没跟上时重拉一次，避免每轮探活都刷列表。
      const authGone = qs.some(
        (q) =>
          isQuotaAuthExpiredError(q.error) &&
          mountsRef.current.some((m) => m.id === q.mountId && m.status !== 'auth_expired'),
      )
      if (authGone) void loadMounts()
    } catch {
      // Quota failure never breaks the app: cached numbers stay
      // on the cards until the next refresh.
    }
  }, [loadMounts])
  const loadQuotasRef = useRef(loadQuotas)
  loadQuotasRef.current = loadQuotas

  // v0.40.0: saved-mount summaries for the sidebar loading
  // skeletons (see the state above). One SQLite read, no
  // providers, no network — a failure just means no skeletons.
  const loadMountSummaries = useCallback(async () => {
    try {
      setMountSummaries(await api.mountSummaries())
      // 摘要一到侧栏就能渲染真实卡片（名称/图标/分组），首
      // 屏骨架到此为止，不等全部网盘建完。
      setLoading(false)
    } catch {
      // Summaries are display-only: without them the sidebar
      // behaves exactly as before (no skeletons).
    }
  }, [])

  // v0.70.0：保险库登记列表。失败不挡浏览（侧栏分组先空
  // 着），但要出声——静默空列表会让用户以为保险库没了。
  // 正在浏览的保险库若不在新列表里（被移除登记）或已锁定，
  // 退回普通挂载浏览。
  const loadVaults = useCallback(async () => {
    try {
      const vs = await api.listVaults()
      setVaults(vs)
      setActiveVaultId((cur) => {
        if (!cur) return cur
        const v = vs.find((x) => x.id === cur)
        return v && v.unlocked ? cur : null
      })
    } catch (e) {
      console.error('[vaults] list failed', e)
      pushToast(`保险库列表没加载出来：${friendlyError(e)}`, 'error')
    }
  }, [pushToast])

  const loadSettings = useCallback(async () => {
    try {
      const s = await api.getSettings()
      setSettings(s)
      setTheme(s.theme)
      setLang(s.language === 'en' ? 'en' : 'zh')
      applyTheme(s.theme)
      saveFirstScreenCache({ theme: s.theme, lang: s.language === 'en' ? 'en' : 'zh' })
    } catch {
      // Dev shell / no backend yet: keep cached theme/language.
    }
  }, [])

  useEffect(() => {
    // 首屏请求全并行、互不等待：原来 getLastActiveMount 串行
    // 挡在所有请求前面，且 loading 要等 Promise.all 里最慢的
    // 一个（配额逐盘探时能拖几十秒）才熄，侧栏与主区一起骨
    // 架。现在缓存先渲染，各项刷新各自原地纠正；loading 只
    // 由网盘列表/摘要先到者熄灭（见各自的 setLoading(false)）。
    void (async () => {
      try {
        const last = await api.getLastActiveMount()
        console.log(`[browse-restore] last mount from backend=${last || '<none>'}`)
        if (last) restoredMountIdRef.current = last
      } catch {
        // No recorded mount: first-mount fallback as before.
      }
      restoreKnownRef.current = true
      trySelectMount()
    })()
    void loadMounts()
    void loadMountSummaries()
    void loadQuotas()
    void loadAgents()
    void loadTransfers()
    void loadSettings()
    void loadSyncJobCount()
    void loadVaults()
  }, [loadMounts, loadAgents, loadTransfers, loadSettings, loadQuotas, loadMountSummaries, loadSyncJobCount, loadVaults])

  // v0.18.0: the backend loads mounts asynchronously after the
  // window opens, so poll mountsLoading() every 2s and refresh
  // the list while it is true — mounts fill in as they arrive.
  // v0.30.0: the tick that sees loading finished must do one
  // FINAL loadMounts() before stopping — mounts that finished
  // loading after the previous tick's fetch would otherwise never
  // reach the sidebar (that was the "sidebar shows fewer mounts
  // until a manual refresh" bug). Timeout chain (not a resident
  // interval): stops when loading ends, after 120s, or on
  // unmount. v0.33.0: a single failed tick must NOT kill the
  // chain — the old catch returned without scheduling the next
  // tick, so one mountsLoading() error left the sidebar
  // permanently short until a manual refresh; a failed tick now
  // only logs and retries. The 120s branch also does one FINAL
  // loadMounts() before stopping, like the "no longer loading"
  // branch, and the chain logs when it gives up so the next
  // diagnosis has something to look at.
  // v0.40.0: two more holes closed. (1) The final refresh is
  // now loadMounts() + loadQuotas(): quotas were fetched once at
  // startup while mounts were still loading, so slow mounts had
  // no capacity line until the 5-minute timer or a manual
  // refresh. (2) The chain must not die on a failed final
  // refresh: the 120s catch branch used to await loadMounts()
  // unguarded, so one error escaped tick() (called as
  // void tick()) and killed the poll; the final refresh now
  // retries (bounded) instead of stopping. The startup race is
  // fixed on the backend: MountsLoading() is true until the
  // first load completes, so the first tick can never mistake
  // "not started yet" for "finished".
  const mountsPollTimer = useRef<ReturnType<typeof setTimeout> | null>(null)
  useEffect(() => {
    let cancelled = false
    let elapsed = 0
    let finalRetries = 0
    const scheduleNext = () => {
      // 800ms：缓存卡片的「更新中」标记靠这一轮轮纠正，2s 一
      // 轮会让已建好的盘还挂着旧状态多等一会儿。ListMounts
      // 是内存读，轮询只在启动加载期跑。
      if (!cancelled) mountsPollTimer.current = setTimeout(() => void tick(), 800)
    }
    // v0.40.0: the refresh that runs when the chain ends —
    // mounts first, then quotas for the mounts that just
    // arrived. Returns false instead of throwing: a failure is
    // a retryable outcome, never an escaped exception that kills
    // the chain. (loadMounts() reports false when its fetch
    // errored or was superseded by a newer call, so a false
    // counts as failed too.)
    const finalRefresh = async (): Promise<boolean> => {
      try {
        if (!(await loadMounts())) return false
        await loadQuotas()
        return true
      } catch (e) {
        console.error('[mounts] final refresh failed, will retry', e)
        return false
      }
    }
    // v0.40.0: end the chain, but only after a successful final
    // refresh — a failed one is retried (bounded), then the chain
    // logs and gives up instead of dying silently.
    const finishPoll = async (reason: string): Promise<void> => {
      // 这一次刷新拿到的是完整集：mergeMounts 整体替换，缓
      // 存里已被删/改名的盘在这一步纠正，不留假卡片。
      mountsFinalRef.current = true
      // mountsLoading 必须等最终刷新成功后才熄：提前熄灭会
      // 让消费方误判「已完整」——设置页挂载节按部分集剔行
      // （挂载行消失）、图床把部分集里的盘钉成默认目标、设
      // 置页 seedComplete 提前为真。刷新失败重试期间保持
      // 加载中，放弃时才熄。
      if (await finalRefresh()) {
        setMountsLoading(false)
        // v0.72.7: list is complete — a restored mount still
        // missing now truly does not exist, fall back to first.
        mountsLoadCompleteRef.current = true
        trySelectMount()
        console.log(`[mounts] poll stopped (${reason}, final refresh done)`)
        return
      }
      finalRetries += 1
      if (finalRetries >= 5) {
        // Giving up: unblock startup selection with the list we
        // have instead of leaving the browse page loading forever.
        setMountsLoading(false)
        mountsLoadCompleteRef.current = true
        trySelectMount()
        console.log(`[mounts] poll stopped (${reason}): final refresh failed 5 times`)
        return
      }
      scheduleNext()
    }
    const tick = async () => {
      if (cancelled) return
      try {
        const stillLoading = await api.mountsLoading()
        if (cancelled) return
        if (!stillLoading) {
          await finishPoll('loading finished')
          return
        }
        setMountsLoading(true)
        await loadMounts()
        if (cancelled) return
        elapsed += 800
        if (elapsed >= 120000) {
          await finishPoll('after 120s')
          return
        }
      } catch (e) {
        // v0.33.0: one failed tick only logs and retries — never
        // return without scheduling the next tick.
        console.error('[mounts] poll tick failed, will retry', e)
        if (cancelled) return
        elapsed += 800
        if (elapsed >= 120000) {
          await finishPoll('after 120s')
          return
        }
      }
      scheduleNext()
    }
    void tick()
    return () => {
      cancelled = true
      if (mountsPollTimer.current) clearTimeout(mountsPollTimer.current)
    }
  }, [loadMounts, loadQuotas])

  // 同步徽标（已保存任务总数）：切页重数 + 20 秒轮询——任务在
  // 同步页里增删时侧栏徽标就在眼前，只靠回浏览页刷新会一直
  // 显示旧数。listSyncJobs 是本地读，轮询成本可忽略。
  useEffect(() => {
    void loadSyncJobCount()
    const t = setInterval(() => void loadSyncJobCount(), 20000)
    return () => clearInterval(t)
  }, [page, loadSyncJobCount])

  // Poll the transfer queue while the app is open. 有传输在跑
  // 或乐观反馈未落定时 1 秒一拉（小文件别等 5 秒才在胶囊
  // 上出现/完成），空闲 5 秒。
  const transfersActive =
    transferFeedback.pending > 0 ||
    transfers.some((t) => t.status === 'running' || t.status === 'queued')
  useEffect(() => {
    const t = setInterval(() => void loadTransfers(), transfersActive ? 1000 : 5000)
    return () => clearInterval(t)
  }, [loadTransfers, transfersActive])

  // Refresh quotas every 5 minutes (and on manual refresh from the
  // browse header, plus once when the mounts poll finishes loading
  // — v0.40.0); never per file listing.
  useEffect(() => {
    const t = setInterval(() => void loadQuotas(), 5 * 60 * 1000)
    return () => clearInterval(t)
  }, [loadQuotas])

  // Ctrl+K opens the command palette (shortcuts live below,
  // next to navigate, so they can call it — see below).

  const activeMount = mounts.find((m) => m.id === activeMountId) ?? null
  // v0.70.0：当前浏览的保险库（已解锁才算浏览态；锁定后
  // activeVaultId 已被清掉，这里再兜一层）。合成 Mount 用
  // useMemo 稳住身份，FileBrowser 不因每次渲染的新对象重拉。
  const activeVault = vaults.find((v) => v.id === activeVaultId && v.unlocked) ?? null
  const activeVaultMount = useMemo(() => (activeVault ? vaultMount(activeVault) : null), [activeVault])
  const browseMount = activeVaultMount ?? activeMount

  // v0.26.0：分享页的页内选中盘。Sidebar 在 App 外面，所以这
  // 个状态只能放在 App 层——但它与浏览的 activeMountId 完全
  // 隔离：它只决定分享页列哪张盘，绝不改文件浏览的盘。
  const [sharesMountId, setSharesMountId] = useState<string | null>(null)

  // v0.32.0：回收站页的页内选中盘，与 sharesMountId 同款——
  // Sidebar 在 App 外面，所以状态放 App 层；它只决定回收站
  // 页列哪张盘，绝不改文件浏览的盘。
  const [trashMountId, setTrashMountId] = useState<string | null>(null)

  // 进分享页时页内选中默认 = 当前全局 activeMount（离开再回
  // 来重新取一次）；其他页照常。
  const navigate = useCallback((p: Page) => {
    if (p === 'shares') setSharesMountId(activeMountIdRef.current)
    if (p === 'trash') setTrashMountId(activeMountIdRef.current)
    // Leaving browse closes the expanded player page (it is a
    // browse-page view, not a global overlay).
    setPlayerPageOpen(false)
    setPage(p)
  }, [])

  // v0.54.0: 侧栏 Agent 卡片“管理 Agent”按钮带的 Tab 请求——
  // SettingsPage 消费后清掉（onInitialTabConsumed），这样在设置
  // 页里切走后、再点按钮还能重新切过去。
  const [settingsTab, setSettingsTab] = useState<SettingsSection | null>(null)
  const openSettingsTab = useCallback((tab: SettingsSection) => {
    setSettingsTab(tab)
    // Same as navigate(): the expanded player page is a
    // browse-page view — without this, opening Settings from
    // the menu bar while it is up would change the page under
    // it and show nothing.
    setPlayerPageOpen(false)
    setPage('settings')
  }, [])

  // Menu-bar requests that land inside a page (menu-bar full
  // batch): a sync job to select on the sync page, the transfer
  // dock to expand, the 图床 history to scroll to. Nonces, not
  // booleans, so asking twice in a row re-fires; the sync focus
  // is consumed (cleared) by the page once resolved.
  const [syncFocusJob, setSyncFocusJob] = useState<{ jobId: string; nonce: number } | null>(null)
  const consumeSyncFocusJob = useCallback(() => setSyncFocusJob(null), [])
  const [transferOpenNonce, setTransferOpenNonce] = useState(0)
  const [imageHostRecordsNonce, setImageHostRecordsNonce] = useState(0)
  const consumeImageHostRecords = useCallback(() => setImageHostRecordsNonce(0), [])

  // v0.53.0：导航快捷键——⌘/Ctrl+K 开命令面板，⌘/Ctrl+1/2/3
  // 切文件浏览 / 同步任务 / 分享（Sidebar 导航的 title 里
  // 写了提示）。在输入框里也生效：切页比先点出输入框再点
  // 导航更快；⌘K 在输入框里开面板同理。
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
        e.preventDefault()
        setShowPalette((v) => !v)
        return
      }
      if (e.metaKey || e.ctrlKey) {
        if (e.key === '1') {
          e.preventDefault()
          navigate('browse')
        } else if (e.key === '2') {
          e.preventDefault()
          navigate('sync')
        } else if (e.key === '3') {
          e.preventDefault()
          navigate('shares')
        }
      }
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [navigate])

  const selectMount = (m: Mount) => {
    userSelectedMountRef.current = true
    setSearchTarget(null)
    // v0.70.0：选普通挂载即离开保险库浏览（互斥）。
    setActiveVaultId(null)
    setActiveMount(m.id)
    setPage('browse')
  }

  // v0.70.0：进入保险库浏览（侧栏点已解锁条目 / 解锁成功 /
  // 创建完成）。先把这条登记并进本地列表再切浏览态——创建
  // 与解锁刚完成时 loadVaults 还没回来，activeVault 不能等
  // 它；随后 onVaultsChanged 的重拉会与后端对齐。
  const openVault = (vault: VaultInfo) => {
    setVaults((prev) => {
      const i = prev.findIndex((v) => v.id === vault.id)
      if (i < 0) return [...prev, vault]
      const next = [...prev]
      next[i] = { ...next[i], ...vault }
      return next
    })
    setSearchTarget(null)
    setActiveVaultId(vault.id)
    setPage('browse')
  }

  // v0.70.0：保险库被锁定 / 移除登记时，若正在浏览它就退回
  // 普通挂载（activeMountId 一直留着作落点；没有挂载时主区
  // 是“还没有网盘”空态）。
  const handleVaultGone = (vaultId: string) => {
    setActiveVaultId((cur) => (cur === vaultId ? null : cur))
  }

  // v0.26.0：侧栏点盘的路由。分享页里只切页内选中，不跳页、
  // 不动浏览的盘（绝不复用上面的 selectMount）；回收站页同款
  // （只切 trashMountId）；其他页照常。
  const handleSelectMount = (m: Mount) => {
    if (page === 'shares') {
      setSharesMountId(m.id)
      return
    }
    if (page === 'trash') {
      setTrashMountId(m.id)
      return
    }
    selectMount(m)
  }

  // #4: open a search result instead of just switching to its
  // mount. Refs mean different things per provider, so the target
  // directory is derived from the result's own shape:
  // - a folder hit is entered directly (its ref IS the directory
  //   to list — an ID for Drive, a path for everyone else);
  // - a file hit opens its parent directory (from the display
  //   path) and selects the file by ref once the listing loads;
  // - Drive files are the exception: Drive refs are stable IDs
  //   and its search results carry no parent path (Path is just
  //   "/"+name), so the parent cannot be derived — fall back to
  //   the mount root and select by ref, which only matches a
  //   root-level file. Full Drive parent resolution needs the
  //   Drive driver to return parent paths (follow-up, needs a
  //   real-account check).
  const pickSearchResult = (m: Mount, r: PaletteResult) => {
    setActiveVaultId(null)
    setActiveMount(m.id)
    setPage('browse')
    const nonce = Date.now()
    if (r.isDir) {
      setSearchTarget({ mountId: m.id, dirRef: r.ref || r.path, dirPath: r.path, dirName: r.name, selectRef: null, nonce })
      return
    }
    if (m.provider === 'drive') {
      setSearchTarget({ mountId: m.id, dirRef: m.rootRef, dirPath: '/', selectRef: r.ref || null, nonce })
      return
    }
    const parent = parentDirOf(r.path)
    setSearchTarget({
      mountId: m.id,
      dirRef: parent === '/' ? m.rootRef : parent,
      dirPath: parent,
      selectRef: r.ref || null,
      nonce,
    })
  }

  // v0.32.0: 收藏 / 最近页跳回文件浏览并定位一个文件。
  // dirRef 的算法与 pickSearchResult 同源：文件夹本身就是
  // 目录；ID 型盘（Drive/OneDrive）没有父路径可推，只能回
  // 根目录再按 ref 选中；路径型盘按显示路径取父目录。
  // openFile 时选中后直接打开（FileBrowser 的 pendingSelect
  // 认领：开全屏预览，视频走外部播放器）。
  const locateFile = useCallback(
    (item: LocateTarget, openFile: boolean) => {
      const m = mounts.find((x) => x.id === item.mountId)
      if (!m) return
      setActiveVaultId(null)
      setActiveMount(m.id)
      setPage('browse')
      const nonce = Date.now()
      if (item.isDir) {
        setSearchTarget({ mountId: m.id, dirRef: item.ref, dirPath: item.path, selectRef: null, nonce })
        return
      }
      if (m.caps.idBased) {
        setSearchTarget({ mountId: m.id, dirRef: m.rootRef, dirPath: '/', selectRef: item.ref, nonce, openFile })
        return
      }
      const parent = parentDirOf(item.path)
      setSearchTarget({
        mountId: m.id,
        dirRef: parent === '/' ? m.rootRef : parent,
        dirPath: parent,
        selectRef: item.ref,
        nonce,
        openFile,
      })
    },
    [mounts],
  )

  // Theme/language change from the Settings page: apply immediately
  // (whole app follows, no restart). The Settings page owns saving:
  // it persists the draft after calling these, so there is exactly
  // one save path and an unsaved draft can't be clobbered here.
  const changeTheme = (next: string) => {
    setTheme(next)
    applyTheme(next)
    saveFirstScreenCache({ theme: next })
    setSettings((prev) => (prev ? { ...prev, theme: next } : prev))
  }

  const changeLanguage = (next: Lang) => {
    setLang(next)
    saveFirstScreenCache({ lang: next })
    setSettings((prev) => (prev ? { ...prev, language: next } : prev))
  }

  const openReauth = useCallback((m: Mount) => {
    setReauthMount(m)
    setShowAddMount(true)
  }, [])

  // Menu-bar actions (menu-bar full batch): the shell routes
  // menu clicks through the core, which broadcasts
  // "zydrive:menu-action" with { action, mountId?, jobId? }
  // (lib/menuAction.ts is the contract). Same dual channel as
  // exit-request above: the shell event, plus a same-named DOM
  // event as fallback. If both channels deliver one click, the
  // second copy inside 500ms is dropped — navigation is
  // idempotent anyway, but the Toasts (empty queue, unknown
  // mount) must not double. Unknown actions are ignored so a
  // newer shell menu never breaks an older frontend.
  const lastMenuActionRef = useRef<{ key: string; at: number }>({ key: '', at: 0 })
  const pendingMenuReauthRef = useRef<Set<string>>(new Set())
  useEffect(() => {
    const handle = (raw: unknown) => {
      const payload = parseMenuAction(raw)
      if (!payload) return
      const key = `${payload.action}|${payload.mountId ?? ''}|${payload.jobId ?? ''}`
      const now = Date.now()
      if (lastMenuActionRef.current.key === key && now - lastMenuActionRef.current.at < 500) return
      lastMenuActionRef.current = { key, at: now }
      switch (payload.action) {
        case 'search':
          setShowPalette(true)
          break
        case 'gallery':
          navigate('gallery')
          break
        case 'recents':
          navigate('recents')
          break
        case 'shares':
          navigate('shares')
          break
        case 'settings':
          navigate('settings')
          break
        case 'settings-mount':
          openSettingsTab('mount')
          break
        case 'settings-about':
          // 检查更新 lives in the about section.
          openSettingsTab('about')
          break
        case 'sync':
          navigate('sync')
          break
        case 'sync-job':
          if (payload.jobId) setSyncFocusJob({ jobId: payload.jobId, nonce: now })
          navigate('sync')
          break
        case 'imagehost':
          navigate('imagehost')
          break
        case 'imagehost-records':
          setImageHostRecordsNonce((n) => n + 1)
          navigate('imagehost')
          break
        case 'transfers':
          setTransferOpenNonce((n) => n + 1)
          if (transfersRef.current.length === 0) {
            pushToast('现在还没有传输记录，上传、下载或同步开始后会出现在这里。')
          }
          break
        case 'reauth': {
          const id = payload.mountId
          const m = id ? mountsRef.current.find((x) => x.id === id) : undefined
          if (m) {
            openReauth(m)
            break
          }
          if (!id) {
            pushToast('没找到要重新授权的网盘，可能已经被移除了。', 'error')
            break
          }
          // 网盘还没加载完时 mounts 里没有它不等于被移除：
          // 等完整列表（或摘要证明它不存在）再下结论，别误报。
          if (pendingMenuReauthRef.current.has(id)) break
          pendingMenuReauthRef.current.add(id)
          void (async () => {
            try {
              // 与启动轮询的 120s 上限对齐。
              for (let i = 0; i < 400; i++) {
                const found = mountsRef.current.find((x) => x.id === id)
                if (found) {
                  openReauth(found)
                  return
                }
                const summaries = mountSummariesRef.current
                if (
                  mountsLoadCompleteRef.current ||
                  (summaries !== null && !summaries.some((s) => s.id === id))
                ) {
                  pushToast('没找到要重新授权的网盘，可能已经被移除了。', 'error')
                  return
                }
                await new Promise((r) => setTimeout(r, 300))
              }
              pushToast('网盘还在加载，稍等一下再点重新授权。', 'error')
            } finally {
              pendingMenuReauthRef.current.delete(id)
            }
          })()
          break
        }
        default:
          console.warn('[menu-action] unknown action ignored:', payload.action)
      }
    }
    let off: (() => void) | undefined
    try {
      off = shellEvent<unknown>('zydrive:menu-action').on(handle)
    } catch {
      // 不在桌面窗口里（开发壳 / 纯浏览器）：没有这个事件源。
    }
    const onDom = (e: Event) => handle((e as CustomEvent).detail)
    window.addEventListener('zydrive:menu-action', onDom)
    // Listener is live: menu routes the shell queued while
    // the page was loading/reloading can be delivered now
    // instead of on a guessed delay after didFinish.
    postShellMessage('page-ready')
    return () => {
      off?.()
      window.removeEventListener('zydrive:menu-action', onDom)
    }
  }, [navigate, openSettingsTab, openReauth, pushToast, postShellMessage])

  // 分享/回收站页的实际选中盘（批1）：页内选中不支持该页时
  // 页面回退到第一个支持的盘，侧栏高亮必须跟页面实际选中的
  // 盘走，不能高亮浏览盘——清空/撤销前认错盘是安全问题。
  const effectiveSharesMountId =
    mounts.find((m) => m.id === sharesMountId && m.caps.supportsShareList)?.id ??
    mounts.find((m) => m.caps.supportsShareList)?.id ??
    null
  const effectiveTrashMountId =
    mounts.find((m) => m.id === trashMountId && m.caps.supportsTrashList)?.id ??
    mounts.find((m) => m.caps.supportsTrashList)?.id ??
    null
  const sidebarActiveMountId =
    page === 'shares'
      ? effectiveSharesMountId
      : page === 'trash'
        ? effectiveTrashMountId
        : activeVault
          ? null
          : activeMountId

  return (
    <div className={`app-shell${isFullscreen ? ' is-fullscreen' : ''}`}>
      <div className="app-body">
        <Sidebar
          page={page}
          lang={lang}
          loading={loading}
          mountsLoading={mountsLoading}
          mountSummaries={mountSummaries}
          pendingMountIds={pendingMountIds}
          onNavigate={navigate}
          mounts={mounts}
          quotas={quotas}
          // v0.70.0：浏览保险库时普通挂载不高亮（互斥）。
          // 分享/回收站页高亮页面实际选中盘（批1），不是浏览盘。
          activeMountId={sidebarActiveMountId}
          onSelectMount={handleSelectMount}
          vaults={vaults}
          activeVaultId={activeVault?.id ?? null}
          onOpenVault={openVault}
          onVaultsChanged={() => void loadVaults()}
          onVaultGone={handleVaultGone}
          // v0.26.0：分享页的侧栏只列支持列分享的盘
          // （caps.supportsShareList：Dropbox、pCloud）。
          // v0.32.0：回收站页同款，只列支持列回收站的盘
          // （caps.supportsTrashList：Google Drive、OneDrive）。
          mountFilter={
            page === 'shares'
              ? (m: Mount) => m.caps.supportsShareList
              : page === 'trash'
                ? (m: Mount) => m.caps.supportsTrashList
                : undefined
          }
          mountFilterEmptyNote={page === 'trash' ? '没有支持回收站的网盘。' : undefined}
          onGroupsChanged={() => void loadMounts()}
          onAddMount={() => setShowAddMount(true)}
          onRemoveMount={(id) => {
            // 先清缓存残留再重拉：重拉失败也不能让已删盘的
            // 列表/配额/active 留在首屏缓存里。
            const patch = pruneMountCache(mountsRef.current.filter((m) => m.id !== id).map((m) => m.id))
            saveFirstScreenCache({
              mounts: mountsRef.current.filter((m) => m.id !== id).map(sanitizeMount),
              ...patch,
            })
            void loadMounts()
          }}
          onRefreshQuota={() => void loadQuotas()}
          onToast={pushToast}
          // v0.11.0：拖拽排序松手时先乐观更新本地顺序（Sidebar
          // 内部算好新数组直接 setMounts），再调后端确认。
          onMountsReordered={(next) => {
            mountsRef.current = next
            setMounts(next)
            saveFirstScreenCache({ mounts: next.map(sanitizeMount) })
          }}
        />

        <main style={{ flex: 1, minWidth: 0, minHeight: 0, display: 'flex', flexDirection: 'column' }}>
          {playerPageOpen && isAudioSession && playerState ? (
            <NowPlayingPage state={playerState} initialTab={playerPageTab} onClose={() => setPlayerPageOpen(false)} onToast={pushToast} />
          ) : (
          <>
          {page !== 'browse' && (
            <div className="main-toolbar">
              {/* 批3：非文件页顶栏左放页面标题（旧左 80% 空条、
                  标题在内容区重复）；内容区 h1 已去掉，计数/
                  动作仍在内容区首行。 */}
              <h1 className="main-toolbar-title">
                {page === 'settings' ? t(lang, 'settings') : PAGE_TITLES[page]}
              </h1>
              <span style={{ flex: 1 }} />
              <button type="button" className="search-capsule" onClick={() => setShowPalette(true)} aria-label="搜索全部网盘">
                <svg aria-hidden width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round"><circle cx="11" cy="11" r="7" /><line x1="21" y1="21" x2="16.5" y2="16.5" /></svg>
                <span>搜索全部网盘</span><kbd>⌘K</kbd>
              </button>
            </div>
          )}
          <div key={page} className="page-enter" style={{ flex: 1, minHeight: 0, display: 'flex', flexDirection: 'column' }}>
            {page === 'browse' && (
              <>
                {(loading && mounts.length === 0) || (!browseMount && (mountsLoading || mounts.length > 0)) ? (
                  <div style={{ padding: 10 }}>
                    <Skeleton height={20} width={240} />
                    <div style={{ marginTop: 16, display: 'grid', gap: 8 }}>
                      {[0, 1, 2, 3, 4].map((i) => (
                        <Skeleton key={i} height={36} />
                      ))}
                    </div>
                  </div>
                ) : loadError && mounts.length === 0 ? (
                  <div style={{ padding: 10 }}>
                    <div className="error-box">{loadError}</div>
                    <button className="btn" onClick={() => void loadMounts()}>
                      {t(lang, 'retry')}
                    </button>
                  </div>
                ) : mounts.length === 0 && !activeVaultMount ? (
                  <div style={{ padding: 10 }}>
                    <div className="empty">
                      <h2>还没有添加网盘</h2>
                      <p>添加一个网盘后，就能在这里浏览、上传、下载，在同步任务里跨网盘复制。</p>
                      <button className="btn-primary" onClick={() => setShowAddMount(true)}>
                        添加网盘
                      </button>
                    </div>
                  </div>
                ) : browseMount ? (
                  <FileBrowser
                    onOpenSearch={() => setShowPalette(true)}
                    key={browseMount.id}
                    mount={browseMount}
                    mountPending={pendingMountIds.includes(browseMount.id)}
                    mounts={mounts}
                    onToast={pushToast}
                    onOpenMpvGuide={() => openSettingsTab('player')}
                    navigateTarget={searchTarget}
                    onNavigateTargetConsumed={() => setSearchTarget(null)}
                    onPlayerStarted={handlePlayerStarted}
                    watchRefreshNonce={playerStopNonce}
                    // v0.62.0 (M1): the file list marks the
                    // playing audio row ("正在播放" + EQ bars)
                    // and routes audio rows to the music session.
                    playerState={playerState}
                    onSwitchMount={selectMount}
                    onMountsChanged={() => void loadMounts()}
                    onReauth={openReauth}
                    onUploadFeedback={onUploadFeedback}
                    reauthNonce={reauthRefresh?.mountId === browseMount.id ? reauthRefresh.nonce : 0}
                  />
                ) : null}
              </>
            )}
            {page === 'sync' && (
              <div className="main-scroll">
                <SyncJobsPage
                  mounts={mounts}
                  agents={agents}
                  onRan={() => void loadTransfers()}
                  onToast={pushToast}
                  focusJob={syncFocusJob}
                  onFocusJobConsumed={consumeSyncFocusJob}
                />
              </div>
            )}
            {page === 'agents' && (
              <div className="main-scroll">
                <AgentDashboardPage onToast={pushToast} onManageAgents={() => openSettingsTab('agent')} />
              </div>
            )}
            {page === 'shares' && (
              <div className="main-scroll">
                <SharesPage
                  mounts={mounts}
                  mountsLoading={mountsLoading}
                  pendingMountIds={pendingMountIds}
                  selectedMountId={effectiveSharesMountId}
                  onToast={pushToast}
                  onAddMount={() => setShowAddMount(true)}
                  onGoBrowse={(mountId) => {
                    const m = mounts.find((x) => x.id === mountId)
                    if (m) selectMount(m)
                  }}
                />
              </div>
            )}
            {page === 'favorites' && (
              <div className="main-scroll">
                <FavoritesPage mounts={mounts} onToast={pushToast} onLocate={locateFile} />
              </div>
            )}
            {page === 'recents' && (
              <div className="main-scroll">
                <RecentsPage mounts={mounts} onToast={pushToast} onLocate={locateFile} />
              </div>
            )}
            {page === 'trash' && (
              <div className="main-scroll">
                <TrashPage
                  mounts={mounts}
                  mountsLoading={mountsLoading}
                  pendingMountIds={pendingMountIds}
                  selectedMountId={effectiveTrashMountId}
                  onToast={pushToast}
                  onAddMount={() => setShowAddMount(true)}
                />
              </div>
            )}
            {page === 'gallery' && (
              <div className="main-scroll">
                <GalleryPage mounts={mounts} mountsLoading={mountsLoading} pendingMountIds={pendingMountIds} onToast={pushToast} onLocate={locateFile} />
              </div>
            )}
            {page === 'imagehost' && (
              <div className="main-scroll">
                <ImageHostPage mounts={mounts} mountsLoading={mountsLoading} pendingMountIds={pendingMountIds} onToast={pushToast} onReauth={openReauth} onUploadInFlightChange={handleImageHostInFlight} focusRecordsNonce={imageHostRecordsNonce} onFocusRecordsConsumed={consumeImageHostRecords} />
              </div>
            )}
            {page === 'settings' && (
              <div className="main-scroll">
                <SettingsPage
                  lang={lang}
                  theme={theme}
                  quotas={quotas}
                  seedMounts={mounts}
                  seedComplete={!mountsLoading}
                  seedPendingIds={pendingMountIds}
                  onThemeChange={changeTheme}
                  onLanguageChange={changeLanguage}
                  onReauth={openReauth}
                  reauthActiveMountId={showAddMount ? (reauthMount?.id ?? null) : null}
                  onAddMount={() => setShowAddMount(true)}
                  onMountsChanged={() => void loadMounts()}
                  onAgentsChanged={() => void loadAgents()}
                  onToast={pushToast}
                  initialTab={settingsTab}
                  onInitialTabConsumed={() => setSettingsTab(null)}
                />
              </div>
            )}
          </div>
          </>
          )}
          {/* v0.60.0: Now Playing strip — bottom of the browse
              page only, only while something is playing. It sits
              under the page content (outside FileBrowser, so the
              ResumePrompt inside the file list stays above it).
              v0.62.0 (M1): exactly one strip renders — MusicBar
              for an audio session, NowPlayingBar for video — and
              neither shows while the expanded player page is
              open (the page has its own controls). */}
          {page === 'browse' && !playerPageOpen && playerState?.active &&
            (isAudioSession ? (
              <MusicBar state={playerState} onExpand={openPlayerPage} onToast={pushToast} />
            ) : (
              <NowPlayingBar state={playerState} onBringToFront={() => void handleBringToFront()} onStop={() => void handlePlayerStop()} />
            ))}
        </main>
      </div>

      {/* v0.73.62 底部状态栏（Sonar 式）：只显示 App 真实状态——
          网盘数、进行中传输、同步任务数、Agent 在线（取不到不
          显示，绝不编数字、不假装正常）。
          v0.73.67「正在更新」去重：顶栏小字、侧栏一行、状态栏
          三处只留状态栏这一处（带上次更新时间）；顶栏只留项数
          统计，侧栏那行去掉不占高。刷新失败是警告语义，不随
          去重丢掉：状态栏整句可见 + title 全文。 */}
      <footer className="status-bar" aria-label="状态栏">
        {refreshFailed ? (
          <span
            className="sb-item sb-warn"
            role="status"
            title={`网盘列表刷新失败，先显示${staleLabel(cacheSavedAt) || '上次的网盘列表'}，网络恢复后会自动刷新`}
          >
            <span className="sb-dot sb-dot-warn" aria-hidden />
            <span className="sb-warn-text">
              刷新失败，先显示{staleLabel(cacheSavedAt) || '上次的网盘列表'} · {mounts.length} 个网盘
            </span>
          </span>
        ) : mountsLoading || pendingMountIds.length > 0 ? (
          <span
            className="sb-item"
            role="status"
            title={cacheSavedAt > 0 ? `网盘更新中… ${staleLabel(cacheSavedAt)}` : '网盘更新中…'}
          >
            <span className="sb-dot sb-dot-warn" aria-hidden />
            网盘更新中…{cacheSavedAt > 0 ? ` ${staleLabel(cacheSavedAt)}` : ''} · {mounts.length} 个网盘
          </span>
        ) : (
          <span className="sb-item">
            <span className={`sb-dot ${mounts.length > 0 ? 'sb-dot-on' : 'sb-dot-off'}`} aria-hidden />
            {mounts.length} 个网盘
          </span>
        )}
        {/* 传输计数只在右下角胶囊报一处（批1 去双报），状态栏不再重复。 */}
        {syncJobCount > 0 && <span className="sb-item sb-pill meta-pill-blue">{syncJobCount} 个同步任务</span>}
        <span className="sb-spacer" />
        {agentStatus && agentStatus.total > 0 && (
          <span className="sb-item">
            <span className={`sb-dot ${agentStatus.online > 0 ? 'sb-dot-on' : 'sb-dot-off'}`} aria-hidden />
            Agent {agentStatus.online}/{agentStatus.total} 在线
          </span>
        )}
      </footer>

      <TransferDock transfers={transfers} feedback={transferFeedback} mounts={mounts} onRetry={() => void loadTransfers()} onToast={pushToast} onGoToSyncJobs={() => navigate('sync')} openNonce={transferOpenNonce} />

      <ToastHost toasts={toasts} onDismiss={dismissToast} />

      {showPalette && (
        <CommandPalette
          mounts={mounts}
          // v0.70.0：浏览保险库时“当前网盘”不指向退回落点的
          // 普通挂载（那会搜错盘）；保险库内搜索走文件列表。
          activeMount={activeVault ? null : activeMount}
          onClose={() => setShowPalette(false)}
          onPick={pickSearchResult}
        />
      )}
      {showAddMount && (
        <AddMountDialog
          initialProvider={reauthMount?.provider}
          initialStep={reauthMount ? 2 : 1}
          initialName={reauthMount?.displayName}
          initialGroup={reauthMount?.group ?? ''}
          reauthMount={reauthMount ?? undefined}
          seedMounts={mounts}
          seedComplete={!mountsLoading}
          seedPendingIds={pendingMountIds}
          onClose={() => {
            setShowAddMount(false)
            setReauthMount(null)
          }}
          onToast={pushToast}
          onAdded={(m) => {
            const wasReauth = reauthMount?.id === m.id
            setShowAddMount(false)
            setReauthMount(null)
            if (wasReauth) {
              // 换账号/换凭证后旧列表作废：失效该盘缓存列表，
              // 并通知 FileBrowser 清 error、清旧列表强制重拉
              // 当前目录（同 id/rootRef 也不能跳过）。
              if (loadFirstScreenCache()?.listing?.mountId === m.id) {
                saveFirstScreenCache({ listing: null })
              }
              setReauthRefresh({ mountId: m.id, nonce: Date.now() })
            }
            void loadMounts().then(() => setActiveMount(m.id))
          }}
        />
      )}
      {exitDialog && (
        <ExitDialog
          state={exitDialog}
          onQuitNow={() => closeExitDialog(true)}
          onStay={() => closeExitDialog(false)}
        />
      )}
      {updateSuccess && !exitDialog && (
        <UpdateSuccessDialog result={updateSuccess} onClose={closeUpdateSuccess} />
      )}
    </div>
  )
}
