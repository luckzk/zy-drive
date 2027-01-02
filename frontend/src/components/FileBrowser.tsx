// SPDX-License-Identifier: MIT
// FileBrowser — the browse page. Breadcrumbs + table, full width by
// default: the Inspector only mounts after the user clicks a file or
// folder, and hides on blank click / re-click / close. Double-click
// enters a folder without opening the Inspector.
//
// Drag-drop upload: the whole browse area is a drop zone. Real paths
// come from the shell bridge onFileDrop (DOM File objects carry no path);
// the DOM drop handler only prevents the browser from navigating to
// the file, and in a plain browser it says honestly that drag upload
// needs the ZyDrive desktop window. Highlight + text use only the
// Drime tokens in tokens.css (pale green #f0fdf4 = the .file-table
// selected-row background, var(--brand) dashed border); progress
// lives in the TransferDock capsule (brand-green bar), which polls
// transfers() every 5s.
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { isDesktopShell, onFileDrop } from '../rpc'
import type { Mount, Node, PlayerResumeInfo, PlayerState, PlayerWatchItem, Transfer } from '../rpc'
import { events } from '../rpc'
import { api, friendlyError, isMpvMissingError, type ExternalPlayer, type UploadSkipped } from '../api/client'
import { providerLabel } from '../lib/format'
import { Skeleton, useClosing } from './motion'
import ContextMenu, { type ContextMenuEntry } from './ContextMenu'
import FileTable, { type SortDir, type SortKey } from './FileTable'
import FileGrid from './FileGrid'
import Inspector from './Inspector'
import PreviewOverlay from './PreviewOverlay'
import ContinueWatching from './ContinueWatching'
import ResumePrompt from './ResumePrompt'
import type { ToastFn } from './Toasts'
import { openInExternalPlayer, startOpenWithApp, startReveal } from '../lib/openActions'
import { decideVideoOpen } from '../lib/playerDefaults'
import { revealLabel } from './PreviewPane'
import { isAudioFile, tierOf } from './previewShared'
import { buildFileContextMenuItems, type OpenWithMenuApp } from '../lib/contextMenu'
import { validateName } from '../lib/nameRules'
import { isTypingTarget, rangeIndices } from '../lib/keyboard'
import { isVaultMountId } from '../lib/vault'
import {
  dragOverlayIdle,
  dragOverlayReduce,
  type DragOverlayEvent,
  type DragOverlayState,
} from '../lib/dragOverlay'
import {
  loadFirstScreenCache,
  makeCachedListing,
  saveFirstScreenCache,
  staleLabel,
  type CachedListing,
} from '../lib/firstScreenCache'
import UploadTargetDialog from './UploadTargetDialog'
import {
  isTransferFailure,
  isTransferTerminal,
  type TransferFeedbackEvent,
} from '../lib/transferFeedback'
import GPGDecryptDialog from './GPGDecryptDialog'
import { PlayerStartingPill, usePlayerStarting } from './PlayerStarting'
import { IconUpload } from './icons'
import { buildCrumbs, readSortPref, sortNodes, ZY_DRAG_TYPE, type Crumb, type CrumbDnd, type FileDnd, type SearchTarget } from './file-browser/utils'
import { dragMoveRejectReason } from '../lib/flowBatch'
import Dialog from './Dialog'
import { BrowserToolbar, BulkBar, DropHighlight } from './file-browser/toolbar'
import { DeleteDialog, ImageHostDialog, NewFolderDialog, RenameDialog, TargetDialogs } from './file-browser/dialogs'

export type { SearchTarget } from './file-browser/utils'

export default function FileBrowser({
  mount,
  mountPending,
  mounts,
  onToast,
  onOpenMpvGuide,
  navigateTarget,
  onNavigateTargetConsumed,
  onPlayerStarted,
  watchRefreshNonce,
  playerState,
  onSwitchMount,
  onMountsChanged,
  onReauth,
  reauthNonce,
  onUploadFeedback,
  onOpenSearch,
}: {
  mount: Mount
  // 首屏缓存：这个盘还没被本次刷新确认（后台还在建）。确认
  // 的瞬间若缓存列表刷新失败过，自动重试一次。
  mountPending?: boolean
  mounts: Mount[]
  onToast?: ToastFn
  // v0.61.0 (Phase 3): mpv 未安装时，播放入口的 Toast 带“查看
  // 安装指引”——App 把它接到设置页播放器一节。
  onOpenMpvGuide?: () => void
  navigateTarget?: SearchTarget | null
  onNavigateTargetConsumed?: () => void
  // v0.60.0: builtin player — App pulls PlayerState at once
  // after a successful start (the Now Playing strip should
  // appear immediately, not at the next 1s tick); it ticks
  // watchRefreshNonce when playback stops so the Continue
  // Watching list refreshes.
  onPlayerStarted?: () => void
  watchRefreshNonce?: number
  // v0.62.0 (M1 music player): App's polled PlayerState. The
  // file list uses it for two things only — marking the playing
  // audio row ("正在播放" + EQ bars) and deciding the resume
  // threshold (audio 10s, video 30s, design §8). Null/absent
  // means nothing is playing.
  playerState?: PlayerState | null
  // v0.72.18: 189 空间切换（个人云/家庭云）切到对应挂载；
  // 首次切家庭自动建挂载后刷新挂载列表。
  onSwitchMount?: (m: Mount) => void
  onMountsChanged?: () => void
  // 授权过期就地重新授权：报错框里的按钮直达 App 的重授权
  // 弹窗，不用先去设置页找这个盘。
  onReauth?: (m: Mount) => void
  // 重授权成功信号（App）：变化时清 error 与旧列表、强制重
  // 拉当前目录——同 id/rootRef 时 load 的依赖不变，不靠它
  // 就不会刷新，换账号后旧列表还留在屏上可操作。
  reauthNonce?: number
  // 上传乐观反馈（App 胶囊）：确认瞬间 start、终态 settled，
  // 小文件不等轮询胶囊就有反应（lib/transferFeedback）。
  onUploadFeedback?: (ev: TransferFeedbackEvent) => void
  onOpenSearch?: () => void
}) {
  const nodeKey = (n: Node) => n.ref || n.path
  // stableKey — v0.25.0 #7: the re-anchor key for the Inspector /
  // overlay. nodeKey is path-based on 7 of 9 providers, so a
  // rename on another computer changes it; stableId is the
  // server item ID (Drive/Dropbox/OneDrive/Drime/Box/pCloud/
  // MEGA) and survives a rename. S3 and local have no item ID,
  // so they fall back to the path — and to the fingerprint
  // match in findSelected below. nodeKey is still the key for
  // selection / checked / batch ops: those address the node by
  // ref, which Ref semantics require.
  const stableKey = (n: Node) => n.stableId || nodeKey(n)
  // parentPath — the directory a node lives in, for the
  // fingerprint fallback: a rename keeps the parent.
  const parentPath = (p: string) => {
    const i = p.lastIndexOf('/')
    return i <= 0 ? '' : p.slice(0, i)
  }
  // findSelected — v0.25.0 #7/E10: locate the selected node in a
  // fresh listing. Order: (1) stable ID, (2) ref/path (the
  // unchanged-file case, and the only identity S3/local have),
  // (3) fingerprint — same folder, same kind, same size, same
  // modification instant, same hash when both sides have one —
  // accepted only when exactly one candidate matches, so two
  // identical files can never be confused. A rename is exactly
  // the case (3) exists for: the name/path changed but the file
  // is the same one.
  const findSelected = (fresh: Node[], sel: Node): Node | undefined => {
    if (sel.stableId) {
      const byId = fresh.find((n) => n.stableId === sel.stableId)
      if (byId) return byId
    }
    const byKey = fresh.find((n) => nodeKey(n) === nodeKey(sel))
    if (byKey) return byKey
    const selTime = new Date(sel.modTime ?? '').getTime()
    if (Number.isNaN(selTime)) return undefined
    const cands = fresh.filter(
      (n) =>
        n.isDir === sel.isDir &&
        n.size === sel.size &&
        new Date(n.modTime ?? '').getTime() === selTime &&
        parentPath(n.path) === parentPath(sel.path) &&
        (!sel.hash || !n.hash || n.hash === sel.hash),
    )
    return cands.length === 1 ? cands[0] : undefined
  }
  // 首屏缓存：上次打开的盘+文件夹列表先渲染（stale-while-
  // revalidate），后台 browse 原地纠正；失败保留缓存列表并
  // 标注，不清空、不闪骨架。保险库绝不进缓存（明文文件名
  // 不能落 localStorage），搜索定位进来时也不用缓存盖住目
  // 标目录。组件按 mount.id keyed，切盘即重挂、重新取种子。
  const seededListingRef = useRef<CachedListing | null | undefined>(undefined)
  if (seededListingRef.current === undefined) {
    const listing = isVaultMountId(mount.id) || navigateTarget?.mountId === mount.id
      ? null
      : (loadFirstScreenCache()?.listing ?? null)
    seededListingRef.current = listing && listing.mountId === mount.id ? listing : null
  }
  const seededListing = seededListingRef.current
  const [crumbs, setCrumbs] = useState<Crumb[]>(() => seededListing?.crumbs ?? [])
  const [nodes, setNodes] = useState<Node[]>(() => seededListing?.nodes ?? [])
  const [loading, setLoading] = useState(() => !seededListing)
  // 当前显示的列表是不是缓存的旧列表：savedAt 标注时间，
  // failed 表示这次刷新没成功（断网/盘还没建好）。
  const [listingStale, setListingStale] = useState<{
    savedAt: number
    failed: boolean
    // 种子列表被截断过：横幅明说只显示部分，别让用户以为
    // 文件丢了。reason 是刷新失败原因（人话），不丢。
    truncated?: boolean
    reason?: string
  } | null>(() =>
    seededListing ? { savedAt: seededListing.savedAt, failed: false, truncated: seededListing.truncated } : null,
  )
  // nodes 现在属于哪个目录（mount+ref）：load 失败时只有同
  // 目录的旧列表才保留，换目录失败仍是原来的错误框。
  const nodesKeyRef = useRef<string | null>(
    seededListing ? `${mount.id}\n${seededListing.ref}` : null,
  )
  const crumbsRef = useRef<Crumb[]>(crumbs)
  useEffect(() => {
    crumbsRef.current = crumbs
  }, [crumbs])
  // v0.54.0: 手动刷新是 quiet 的（不置 loading、不闪骨架），
  // 刷新按钮自己的转圈用这个状态，不再复用 loading。
  const [refreshing, setRefreshing] = useState(false)
  // Grid thumbnail retry epoch: bumped on every successful
  // re-list (load/loadQuiet). Failed covers retry on refresh;
  // unchanged loaded covers ignore it (gridThumbNeedsFetch),
  // so this never refetches the whole grid.
  const [thumbRefreshEpoch, setThumbRefreshEpoch] = useState(0)
  const [error, setError] = useState<string | null>(null)
  const [selected, setSelected] = useState<Node | null>(null)
  // #4: a node to select once its directory finishes loading
  // (a search pick). Cleared once the listing arrives — hit or
  // miss — so a stale pick never selects a same-ref node in a
  // later directory.
  const [pendingSelectRef, setPendingSelectRef] = useState<string | null>(null)
  // v0.32.0: 随 pendingSelectRef 一起来的“选中后打开”标记
  // （收藏/最近页的“打开”）：目录加载完、命中节点后才执行。
  const pendingSelectOpenRef = useRef(false)
  // #4: one-shot guard for navigateTarget (same nonce twice is
  // the same pick; App always sends a fresh nonce per pick).
  const consumedTargetNonce = useRef(0)
  // v0.43.0: per-mount remembered browse directory. restoreDone
  // gates the first load so the mount never flashes its root
  // listing before the remembered directory arrives;
  // restoredMount guards the restore effect against re-running
  // when a search pick lands (the pick, not the restore, owns
  // the crumbs then); restoreDoneRef is the same gate for the
  // background-refresh event handler, which must not subscribe
  // to restoreDone state itself.
  const [restoreDone, setRestoreDone] = useState(() => !!seededListing)
  const restoredMountRef = useRef<string | null>(null)
  const restoreDoneRef = useRef(false)
  // loadQuiet 读 selected 时用的镜像 ref：loadQuiet 是
  // useCallback（后台刷新事件订阅依赖它），直接读 state 会让
  // 它随每次选区变化重建、订阅反复重挂；ref 镜像保持它稳定。
  const selectedRef = useRef<Node | null>(null)
  // loadQuiet guards (v0.25.0 E6/E10):
  // - loadQuietEpoch: incremented at the start of every
  //   loadQuiet; a run whose epoch is stale when its fetch
  //   resolves does nothing — the newer run owns the decision,
  //   so two overlapping refreshes can never double-toast.
  // - suspected: a file missing from exactly one listing is
  //   only "suspected missing" (a List can genuinely miss a
  //   file once: eventual consistency, paging, a rename in
  //   flight). Selection stays until the NEXT refresh still
  //   misses it; if it comes back, the selection is restored
  //   by the normal found path, no toast ever fired.
  // - goneToastedKey: the anchor key the "file is gone" toast
  //   last fired for — one toast per disappearance.
  // - lastRefreshFailToast: the last "refresh failed" toast
  //   per directory, so a failing background refresh toasts at
  //   most once per 30s instead of once per event.
  const loadQuietEpochRef = useRef(0)
  const suspectedRef = useRef<{ key: string; node: Node } | null>(null)
  const suspectedOverlayRef = useRef<string | null>(null)
  const goneToastedKeyRef = useRef<string | null>(null)
  const lastRefreshFailToastRef = useRef<{ key: string; at: number } | null>(null)
  useEffect(() => {
    selectedRef.current = selected
    // A new selection (or an explicit deselect) ends any
    // "suspected missing" watch for the previous file: the
    // user has moved on, so a later refresh must not resurrect
    // the old toast/close decision.
    if (!selected || !suspectedRef.current || stableKey(selected) !== suspectedRef.current.key) {
      suspectedRef.current = null
    }
    if (!selected || !suspectedOverlayRef.current || stableKey(selected) !== suspectedOverlayRef.current) {
      suspectedOverlayRef.current = null
    }
    // A found file ends a previous "gone" episode: if it
    // disappears again later, the toast may fire again.
    if (selected) goneToastedKeyRef.current = null
  }, [selected])
  const [checked, setChecked] = useState<Set<string>>(new Set())
  // 批2 范围选择锚点：Shift 点选 / Shift+方向键从锚点扩到
  // 目标行。普通单击与方向键移动都更新锚点。
  const anchorKeyRef = useRef<string | null>(null)
  // 收藏（v0.32.0，本机）：当前盘已收藏的 ref 集合，一次
  // listFavorites 建好（绝不每行调 isFavorite）。切盘时重拉；
  // 切换只改本地集合 + 调 favorite/unfavorite，不重拉整表。
  const [favoriteRefs, setFavoriteRefs] = useState<Set<string>>(new Set())
  useEffect(() => {
    let cancelled = false
    api
      .listFavorites()
      .then((rows) => {
        if (cancelled) return
        setFavoriteRefs(new Set(rows.filter((r) => r.mountId === mount.id).map((r) => r.ref)))
      })
      .catch(() => {
        if (!cancelled) setFavoriteRefs(new Set())
      })
    return () => {
      cancelled = true
    }
  }, [mount.id])
  // v0.60.0: 继续观看 (builtin player) — files with saved
  // progress. Loaded once per mount, again when App reports a
  // playback stop (watchRefreshNonce), and again whenever the
  // user returns to the browse page (this component remounts
  // then, so the mount effect covers it). A failure is silent:
  // no list, no error box — the section simply does not render.
  const [watchItems, setWatchItems] = useState<PlayerWatchItem[]>([])
  const loadWatchList = useCallback(async () => {
    try {
      setWatchItems(await api.playerWatchList())
    } catch {
      // Silent: ContinueWatching hides on an empty list.
    }
  }, [])
  useEffect(() => {
    void loadWatchList()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [mount.id, watchRefreshNonce])

  // v0.60.0: 断点续播提示 — the file the prompt was opened
  // for (PlayerResumeInfo carries mount/ref/dirRef/position, so
  // the prompt's own actions need nothing else). Leaving the
  // directory dismisses it: the prompt belongs to a file in
  // this folder, not to the next one the user opens.
  const [resumePrompt, setResumePrompt] = useState<PlayerResumeInfo | null>(null)
  useEffect(() => {
    setResumePrompt(null)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [mount.id, crumbs.length])

  // External players + the default-player setting: detected
  // list feeds the right-click submenu; defaultPlayer ('' =
  // builtin mpv) decides where a video double-click / "打开"
  // goes. Reloaded per mount switch and on page entry (the
  // browse page remounts after Settings), so a just-changed
  // default or a just-installed player shows up.
  // null = not loaded yet. Open actions await playerReadyRef
  // instead of deciding on half-loaded state: deciding early
  // opened the preview / whole-file download the user opted
  // out of, or misreported the default as not detected when
  // the setting arrived before detection (v0.73.23 audit).
  const [externalPlayers, setExternalPlayers] = useState<ExternalPlayer[] | null>(null)
  const [defaultPlayer, setDefaultPlayer] = useState<string | null>(null)
  const playerReadyRef = useRef<Promise<{ players: ExternalPlayer[]; defaultPlayer: string }> | null>(null)
  const mountIdRef = useRef(mount.id)
  mountIdRef.current = mount.id
  useEffect(() => {
    let cancelled = false
    setExternalPlayers(null)
    setDefaultPlayer(null)
    const ready = Promise.all([
      api.listExternalPlayers().catch(() => [] as ExternalPlayer[]),
      api.getSettings().then((st) => st.defaultPlayer ?? '').catch(() => ''),
    ]).then(([players, def]) => {
      if (!cancelled) {
        setExternalPlayers(players)
        setDefaultPlayer(def)
      }
      return { players, defaultPlayer: def }
    })
    playerReadyRef.current = ready
    return () => { cancelled = true }
  }, [mount.id])
  /** Resolved setting + detection, waiting for both if needed. */
  const awaitPlayerReady = async () => {
    if (externalPlayers !== null && defaultPlayer !== null) {
      return { players: externalPlayers, defaultPlayer }
    }
    return playerReadyRef.current ?? { players: [] as ExternalPlayer[], defaultPlayer: '' }
  }
  const extInFlight = useRef<Set<string>>(new Set())
  const openExternal = async (n: Node, player: ExternalPlayer) => {
    const key = nodeKey(n)
    if (extInFlight.current.has(key)) return
    extInFlight.current.add(key)
    try {
      const ok = await openInExternalPlayer(onToast, mount.id, key, ref, n.name, player)
      if (ok) void api.recordRecent(mount.id, key, n.name, 'open', n.size, n.isDir).catch(() => {})
    } finally {
      extInFlight.current.delete(key)
    }
  }
  const isVideoNode = (n: Node) => tierOf(n) === 'video' || tierOf(n) === 'video-unplayable'
  // Double-click / "打开" on a video when an external default is
  // set. Unusable default (not detected, QuickTime + mkv, vault
  // file) falls back to the builtin player with a Toast saying
  // why — never a silent failure, never the preview overlay the
  // user opted out of by setting a default.
  const openVideoWithDefault = async (n: Node) => {
    const forMount = mount.id
    const { players, defaultPlayer: def } = await awaitPlayerReady()
    if (mountIdRef.current !== forMount) return
    const decision = decideVideoOpen({
      defaultPlayer: def, players, isVault: isVaultMountId(mount.id), fileName: n.name,
    })
    if (decision.kind === 'external') {
      if (decision.note) onToast?.(decision.note)
      const player = players.find((pl) => pl.id === decision.player.id)
      if (player) void openExternal(n, player)
    } else if (decision.reason === 'vault') {
      onToast?.('保险库文件不能用外部播放器打开，已用内置播放器播放。')
      void playInPlayer(n)
    } else if (decision.reason === 'no-external') {
      onToast?.('没有检测到外部播放器，已用内置播放器播放。装好 Movist Pro / Infuse / IINA / VLC 后会自动改用它。')
      void playInPlayer(n)
    } else {
      onToast?.('QuickTime Player 打不开这个格式，已用内置播放器播放。')
      void playInPlayer(n)
    }
  }
  const openFileDefault = (n: Node) => {
    // Video waits for setting + detection (fast local calls);
    // everything else opens at once as before.
    if (isVideoNode(n)) void openVideoWithDefault(n)
    else openOverlay(n)
  }

  // v0.60.0: builtin player entry points. mpv missing is the
  // one failure with its own wording (install guidance, not the
  // raw engine error); every other failure toasts the backend's
  // own human reason. A successful start tells App to poll
  // PlayerState at once so the Now Playing strip appears
  // immediately instead of at the next 1s tick.
  const handlePlayerError = (e: unknown) => {
    if (isMpvMissingError(e)) {
      // mpv missing: the Toast carries the fix, not just the
      // complaint — "查看安装指引" jumps to the Settings player
      // section (the guide card there has the install command).
      onToast?.('没有找到 mpv，请先安装：brew install mpv（mpv.io）', 'error', {
        label: '查看安装指引',
        onClick: () => onOpenMpvGuide?.(),
      })
    } else {
      onToast?.(`「${mount.displayName}」播放失败：${friendlyError(e)}`, 'error')
    }
  }
  // v0.72.2: 启动即时反馈——点击立刻出「正在启动播放器…」，
  // 防重复点，15 秒没起来报超时（mpv 冷启动慢时不再像没反应）。
  const { starting: playerStarting, run: runPlayerStart } = usePlayerStarting(() =>
    onToast?.('播放器启动超时，请再试一次；如果一直这样，检查 mpv 是否能正常打开。', 'error'),
  )
  const doStartPlayback = async (n: Node, resume: boolean) => {
    // v0.62.0 (M1): audio files start the music session
    // (PlayerPlayAudio), video the mpv window (PlayerPlay).
    if (tierOf(n) === 'audio') {
      await api.playerPlayAudio(mount.id, nodeKey(n), ref, resume)
    } else {
      await api.playerPlay(mount.id, nodeKey(n), ref, resume)
    }
    onPlayerStarted?.()
  }
  const startPlayback = async (n: Node, resume: boolean) => {
    await runPlayerStart(async () => {
      try {
        await doStartPlayback(n, resume)
      } catch (e) {
        handlePlayerError(e)
      }
    })
  }
  const playInPlayer = async (n: Node) => {
    // Ask the backend whether there is a resumable position
    // first: video shows the prompt past 30s and 30s from the
    // end; audio past 10s and 10s from the end (design §8 —
    // songs are short, a 30s bar would miss most of them).
    // Anything else (never played, finished, or the lookup
    // failed) plays from the start. Note the backend's
    // ResumeInfo applies the same threshold (progress.go
    // resumable()): until the backend M1 switches audio to 10s,
    // a 10–30s audio position still returns nil here and plays
    // from the start — the frontend check can only narrow, not
    // widen, the backend's answer.
    const audio = tierOf(n) === 'audio'
    const bar = audio ? 10 : 30
    await runPlayerStart(async () => {
      try {
        const info = await api.playerResumeInfo(mount.id, nodeKey(n))
        if (info && info.position > bar && info.duration > 0 && info.position < info.duration - bar) {
          setResumePrompt(info)
          return
        }
      } catch {
        // No resume info (lookup failed / backend predates the
        // player): play from the start, never block on it.
      }
      try {
        await doStartPlayback(n, false)
      } catch (e) {
        handlePlayerError(e)
      }
    })
  }
  const handleResumePlay = async () => {
    if (!resumePrompt) return
    const info = resumePrompt
    setResumePrompt(null)
    await runPlayerStart(async () => {
      try {
        await api.playerPlayAt(info.mountId, info.ref, info.dirRef, info.position)
        onPlayerStarted?.()
      } catch (e) {
        handlePlayerError(e)
      }
    })
  }
  const handleResumeRestart = async () => {
    if (!resumePrompt) return
    const info = resumePrompt
    setResumePrompt(null)
    await runPlayerStart(async () => {
      try {
        if (isAudioFile(info.name)) {
          await api.playerPlayAudio(info.mountId, info.ref, info.dirRef, false)
        } else {
          await api.playerPlay(info.mountId, info.ref, info.dirRef, false)
        }
        onPlayerStarted?.()
      } catch (e) {
        handlePlayerError(e)
      }
    })
  }
  // v0.62.0 (M1): the audio row currently playing in THIS
  // mount (mount check first: path-based refs can collide
  // across mounts). The table/grid mark it "正在播放" + EQ
  // bars; null means no audio session here.
  const playingAudioRef =
    playerState && playerState.active && playerState.kind === 'audio' && playerState.mountId === mount.id ? playerState.ref : null
  const playingAudio = playerState?.active === true && playerState.kind === 'audio' && playerState.playing === true
  const handleWatchPlay = async (item: PlayerWatchItem) => {
    await runPlayerStart(async () => {
      try {
        await api.playerPlayAt(item.mountId, item.ref, item.dirRef, item.position)
        onPlayerStarted?.()
      } catch (e) {
        handlePlayerError(e)
      }
    })
  }
  // v0.53.0：星星切换的 in-flight 锁（见 toggleFavorite）。
  const favoriteInFlight = useRef<Set<string>>(new Set())
  const toggleFavorite = async (n: Node) => {
    const key = nodeKey(n)
    // v0.53.0：乐观更新 + in-flight 锁。先变星，失败再回滚
    // 并 Toast；双击星星不再闪回（第二次点按在请求进行中
    // 直接忽略）。
    if (favoriteInFlight.current.has(key)) return
    const faved = favoriteRefs.has(key)
    favoriteInFlight.current.add(key)
    setFavoriteRefs((prev) => {
      const next = new Set(prev)
      if (faved) next.delete(key)
      else next.add(key)
      return next
    })
    try {
      if (faved) await api.unfavorite(mount.id, key)
      else await api.favorite(mount.id, key)
      onToast?.(faved ? '已取消收藏' : '已收藏')
    } catch (e) {
      // 失败回滚星星，原因走 Toast（通知类才走 Toast，
      // 但这里的失败是用户操作的结果，不是行内校验）。
      setFavoriteRefs((prev) => {
        const next = new Set(prev)
        if (faved) next.add(key)
        else next.delete(key)
        return next
      })
      onToast?.(`「${mount.displayName}」${faved ? '取消收藏' : '收藏'}失败：${friendlyError(e)}`, 'error')
    } finally {
      favoriteInFlight.current.delete(key)
    }
  }
  // List/grid view (v0.13.0): the choice persists in localStorage
  // (key zydrive.view), default list. Read lazily so a stored
  // choice survives reloads; a corrupt value falls back to list.
  const [view, setView] = useState<'list' | 'grid'>(() => {
    try {
      return window.localStorage.getItem('zydrive.view') === 'grid' ? 'grid' : 'list'
    } catch {
      return 'list'
    }
  })
  useEffect(() => {
    try {
      window.localStorage.setItem('zydrive.view', view)
    } catch {
      // Private mode / storage blocked: the toggle still works
      // for this session, it just doesn't persist.
    }
  }, [view])
  // Sorting (v0.15.0): per-mount preference, key zydrive.sort.<id>,
  // default name asc. Folders always stay on top (Finder habit);
  // each group (folders, files) is sorted by the key within itself.
  // The sorted order feeds both views and the overlay navigation,
  // so list, grid and preview never disagree about the order.
  const [sortKey, setSortKey] = useState<SortKey>(() => readSortPref(mount.id).key)
  const [sortDir, setSortDir] = useState<SortDir>(() => readSortPref(mount.id).dir)
  useEffect(() => {
    try {
      window.localStorage.setItem(`zydrive.sort.${mount.id}`, JSON.stringify({ key: sortKey, dir: sortDir }))
    } catch {
      // Storage blocked: sorting still works for this session.
    }
  }, [sortKey, sortDir, mount.id])
  const sortedNodes = useMemo(() => sortNodes(nodes, sortKey, sortDir), [nodes, sortKey, sortDir])
  // 当前文件夹内筛选（v0.53.0，Demo v8 #filterInput）：只对
  // 已加载的 nodes 按名字过滤，纯前端，不走后端搜索。筛选
  // 只影响展示的列表（全选、overlay 翻页都按筛选后的算），
  // crumbs 行的“共 N 项”仍是本文件夹的总数。
  const [filter, setFilter] = useState('')
  const visibleNodes = useMemo(() => {
    const q = filter.trim().toLowerCase()
    if (!q) return sortedNodes
    return sortedNodes.filter((n) => n.name.toLowerCase().includes(q))
  }, [sortedNodes, filter])
  const handleSort = (key: SortKey) => {
    if (key === sortKey) setSortDir(sortDir === 'asc' ? 'desc' : 'asc')
    else {
      setSortKey(key)
      setSortDir('asc')
    }
  }
  // Select-all (v0.15.0): the header checkbox toggles the visible
  // (sorted) rows only — it never reaches into other folders.
  const allChecked = visibleNodes.length > 0 && visibleNodes.every((n) => checked.has(nodeKey(n)))
  const someChecked = visibleNodes.some((n) => checked.has(nodeKey(n)))
  const toggleCheckAll = () => {
    setChecked((prev) => {
      const next = new Set(prev)
      if (allChecked) visibleNodes.forEach((n) => next.delete(nodeKey(n)))
      else visibleNodes.forEach((n) => next.add(nodeKey(n)))
      return next
    })
  }
  // Batch actions (V0.9.0): download / copy for the checked
  // selection. Upload of local files stays drag-drop (no system
  // file picker exists); the batch bar says so.
  const [batchBusy, setBatchBusy] = useState(false)
  const [copyMount, setCopyMount] = useState<Mount | null>(null)
  const [copyRefs, setCopyRefs] = useState<string[]>([])
  // v0.67.0 (Phase 7): 家庭云→个人云转存的目标框（UploadTargetDialog
  // 固定在对应的个人云挂载上，不能换盘）+ 正在转存的源。
  const [transferMount, setTransferMount] = useState<Mount | null>(null)
  const [transferRefs, setTransferRefs] = useState<string[]>([])
  // 右键菜单（v0.10.0）：菜单坐标 + 作用的目标（已选集合或单行）。
  const [ctxMenu, setCtxMenu] = useState<{ x: number; y: number; nodes: Node[] } | null>(null)
  // 用其他应用打开 submenu apps for the current right-click
  // target (null = still looking up). Cached per extension so
  // repeat right-clicks on the same type answer at once.
  const [openWithApps, setOpenWithApps] = useState<OpenWithMenuApp[] | null>(null)
  // 缓存带短 TTL：新装的应用过一会儿能出现，不必重启。
  const openWithCache = useRef<Map<string, { apps: OpenWithMenuApp[]; at: number }>>(new Map())
  // 代际校验：右键 A 的慢查询不能把应用列表串到后来右键的
  // B 菜单上；每次右键（任何目标）都推进代际。
  const openWithGenRef = useRef(0)
  // v0.69.0: GPG 解密下载对话框的目标文件（右键菜单打开）。
  const [decryptTargets, setDecryptTargets] = useState<Node[] | null>(null)
  // v0.72.19: 图床直链弹窗（OneDrive 试点）：目标图片 + 生成结果。
  const [imageHostTarget, setImageHostTarget] = useState<Node | null>(null)
  const [imageHostURL, setImageHostURL] = useState<string | null>(null)
  const [imageHostError, setImageHostError] = useState<string | null>(null)
  const [imageHostBusy, setImageHostBusy] = useState(false)
  const openImageHost = async (n: Node) => {
    setImageHostTarget(n)
    setImageHostURL(null)
    setImageHostError(null)
    setImageHostBusy(true)
    try {
      const r = await api.imageHostLink(mount.id, nodeKey(n))
      setImageHostURL(r.url)
    } catch (e) {
      setImageHostError(e instanceof Error ? e.message : String(e))
    } finally {
      setImageHostBusy(false)
    }
  }
  const [moveMount, setMoveMount] = useState<Mount | null>(null)
  const [moveRefs, setMoveRefs] = useState<string[]>([])
  // 批4 拖拽移动状态：拖起的节点（勾选集或单行）、当前悬停
  // 落点 key/是否可放、拖拽提示条、同名冲突待确认。
  const dragNodesRef = useRef<Node[]>([])
  const [dropKey, setDropKey] = useState<string | null>(null)
  const [dropValid, setDropValid] = useState(false)
  const [dropHint, setDropHint] = useState<{ text: string; valid: boolean } | null>(null)
  const [pendingDropMove, setPendingDropMove] = useState<{
    refs: string[]
    targetRef: string
    targetName: string
    collisions: string[]
  } | null>(null)
  const [renameTarget, setRenameTarget] = useState<Node | null>(null)
  const [renameValue, setRenameValue] = useState('')
  const [renameError, setRenameError] = useState<string | null>(null)
  const [deleteTargets, setDeleteTargets] = useState<Node[] | null>(null)
  // 新建文件夹（v0.15.0）：对话框与重命名对话框同一样式；
  // 名字校验与 UploadTargetDialog 的新建框一致（去首尾斜杠，
  // 为空或含 / 都不接受，后端同样会拒绝）。
  const [newFolderOpen, setNewFolderOpen] = useState(false)
  const [newFolderName, setNewFolderName] = useState('')
  const [newFolderError, setNewFolderError] = useState<string | null>(null)
  const [newFolderBusy, setNewFolderBusy] = useState(false)
  const [newFolderClosing, requestNewFolderClose, resetNewFolderClose] = useClosing(() => setNewFolderOpen(false))
  // “历史版本…”菜单项的一次性请求：Inspector 详情现在全部
  // 直接展示，点它就直接拉取版本列表，不用先展开哪一步。
  // 请求由 InspectorDetails 拉完后认领（onVersionsAutoLoaded），
  // 这里随即清掉。
  const [versionsAutoLoad, setVersionsAutoLoad] = useState(false)
  // 全屏预览 overlay（v0.14.0）：打开的文件在当前目录的文件
  // （不含文件夹）里的下标；切换文件时 Inspector 的选中也跟
  // 着走。overlayFiles 由 nodes 现算；目录刷新导致下标失效
  // 时 overlay 不渲染（渲染处守卫）。
  const [overlayIdx, setOverlayIdx] = useState<number | null>(null)
  const overlayFiles = visibleNodes.filter((n) => !n.isDir)
  // loadQuiet 的镜像 ref（见 selectedRef 的注释）：overlay 按
  // 下标渲染，刷新后排序变化/删文件会让下标错位，所以
  // loadQuiet 按 key 重新锚定下标；下标与 key 都要镜像。
  const overlayIdxRef = useRef<number | null>(null)
  const overlayKeyRef = useRef<string | null>(null)
  // The overlay node itself, mirrored for loadQuiet: the overlay
  // re-anchors by identity (stableId / fingerprint), not by
  // index, so a rename or a resort cannot misplace it.
  const overlayNodeRef = useRef<Node | null>(null)
  useEffect(() => {
    overlayIdxRef.current = overlayIdx
    const ovNode = overlayIdx !== null && overlayFiles[overlayIdx] ? overlayFiles[overlayIdx] : null
    overlayNodeRef.current = ovNode
    overlayKeyRef.current = ovNode ? stableKey(ovNode) : null
  }, [overlayIdx, overlayFiles])
  const openOverlay = (n: Node) => {
    const i = overlayFiles.findIndex((x) => nodeKey(x) === nodeKey(n))
    if (i >= 0) setOverlayIdx(i)
  }
  // 跨盘移动的收尾轮询（见 startMoveCleanupPoll）：与上传轮询
  // 各用一个计时器，卸载时都要清掉。
  const movePollTimer = useRef<ReturnType<typeof setTimeout> | null>(null)
  const [deleteClosing, requestDeleteClose, resetDeleteClose] = useClosing(() => setDeleteTargets(null))
  const [renameClosing, requestRenameClose, resetRenameClose] = useClosing(() => setRenameTarget(null))

  // 批量目标只认当前目录列表里真实存在的节点（v0.73.69
  // 批1 双保险）：勾选状态万一残留上一文件夹的 ref，也绝不
  // 把它发给下载/复制/移动/删除。
  const checkedRefs = () => [...checked].filter((r) => nodes.some((n) => nodeKey(n) === r))

  // refs 显式传入：右键菜单可能只作用于单行（不在已选集合
  // 里），只清掉实际操作过的那些，不动其余已选项。
  const handleBatchDownload = async (refsIn: string[]) => {
    if (refsIn.length === 0 || batchBusy) return
    // v0.72.10: 不可下载文件（Dropbox 只读共享）事前拦下并
    // 说明，其余照常下；全是不可下载时只提示不发请求。
    const blocked = refsIn.filter((r) => nodes.find((n) => nodeKey(n) === r)?.notDownloadable)
    const refs = refsIn.filter((r) => !blocked.includes(r))
    if (blocked.length > 0) {
      onToast?.(`「${mount.displayName}」有 ${blocked.length} 个文件被设为不可下载，已跳过。`)
      if (refs.length === 0) return
    }
    setBatchBusy(true)
    try {
      const settings = await api.getSettings()
      const dir = settings.downloadDir?.trim()
      if (!dir) {
        // v0.31.0：与 PreviewOverlay 同款——缺默认下载文件夹是
        // 提示，不是错误；走右上角 Toast，不进错误框。
        onToast?.('还没有设置默认下载文件夹：先去设置 → 通用里填一个，批量下载会下到那里。')
        return
      }
      const res = await api.batchDownload(mount.id, refs, dir)
      if (!res) throw new Error('批量下载没有返回结果。')
      const skipped = res.skipped?.length ? `；${res.skipped.length} 个没下：${res.skipped.map((s) => `${s.path}（${s.reason}）`).join('、')}` : ''
      onToast?.(`已把 ${res.transfers?.length ?? 0} 个文件加入下载队列，进度见右下角传输胶囊${skipped}。`)
      setChecked((prev) => {
        const next = new Set(prev)
        refs.forEach((r) => next.delete(r))
        return next
      })
      void load(true)
    } catch (e) {
      onToast?.(`「${mount.displayName}」批量下载失败：${friendlyError(e)}`, 'error')
    } finally {
      setBatchBusy(false)
    }
  }

  const handleBatchCopyConfirm = async (targetRef: string) => {
    if (!copyMount || copyRefs.length === 0 || batchBusy) return
    const dst = copyMount
    const refs = copyRefs
    setCopyMount(null)
    setCopyRefs([])
    setBatchBusy(true)
    try {
      const res = await api.batchCopy(mount.id, refs, dst.id, targetRef)
      if (!res) throw new Error('批量复制没有返回结果。')
      const skipped = res.skipped?.length ? `；${res.skipped.length} 个没复制：${res.skipped.map((s) => `${s.path}（${s.reason}）`).join('、')}` : ''
      onToast?.(`已把 ${res.transfers?.length ?? 0} 个文件加入复制队列（${mount.displayName} → ${dst.displayName}），进度见右下角传输胶囊${skipped}。`)
      setChecked((prev) => {
        const next = new Set(prev)
        refs.forEach((r) => next.delete(r))
        return next
      })
    } catch (e) {
      onToast?.(`批量复制失败（${mount.displayName} → ${dst.displayName}）：${friendlyError(e)}`, 'error')
    } finally {
      setBatchBusy(false)
    }
  }

  // v0.67.0 (Phase 7): 家庭云→个人云服务端转存——一次一个文件/
  // 文件夹，不走本地下载；同名文件保留双方、永不覆盖（后端
  // dealWay 2）。成功失败都走右上角 Toast（失败不再进列表
  // 底部红框，用户当下看不见）。目标文件夹在个人云里选。
  const handleTransferConfirm = async (targetRef: string) => {
    if (!transferMount || transferRefs.length === 0 || batchBusy) return
    const dst = transferMount
    const srcRef = transferRefs[0]
    const srcName = nodes.find((n) => nodeKey(n) === srcRef)?.name ?? srcRef
    setTransferMount(null)
    setTransferRefs([])
    setBatchBusy(true)
    try {
      await api.transferCloud189FamilyToPersonal(mount.id, srcRef, targetRef)
      onToast?.(`已把「${srcName}」转存到个人云「${dst.displayName}」。`)
    } catch (e) {
      onToast?.(`「${srcName}」转存到个人云「${dst.displayName}」失败：${friendlyError(e)}`, 'error')
    } finally {
      setBatchBusy(false)
    }
  }

  // ---- 右键菜单（v0.10.0） ----
  // 右键某行：已在已选集合里 → 菜单作用于整个集合；否则只
  // 作用于该行（并选中它，Inspector 同步显示）。
  const handleContextMenu = (n: Node, e: React.MouseEvent) => {
    const key = nodeKey(n)
    let targets: Node[]
    if (checked.has(key)) {
      targets = [...checked]
        .map((k) => nodes.find((x) => nodeKey(x) === k))
        .filter((x): x is Node => !!x)
    } else {
      targets = [n]
      setSelected(n)
    }
    setCtxMenu({ x: e.clientX, y: e.clientY, nodes: targets })
    const openWithGen = ++openWithGenRef.current
    // Non-video single file: look up the apps that can open
    // its type for the 用其他应用打开 submenu. The menu shows
    // a 正在查找 disabled entry until this lands, then
    // re-renders in place.
    const single = targets.length === 1 ? targets[0] : null
    if (single && !single.isDir && !isVideoNode(single) && !isVaultMountId(mount.id)) {
      const ext = single.name.split('.').pop()?.toLowerCase() ?? ''
      const cached = openWithCache.current.get(ext)
      if (cached && Date.now() - cached.at < 60_000) {
        setOpenWithApps(cached.apps)
      } else {
        setOpenWithApps(null)
        const forName = single.name
        void api
          .listOpenWithApps(forName)
          .then((apps) => {
            // 结果按扩展名缓存仍然有效；但只有当前这次右键
            // 还没被下一次取代时才上屏。
            openWithCache.current.set(ext, { apps, at: Date.now() })
            if (openWithGenRef.current === openWithGen) setOpenWithApps(apps)
          })
          .catch(() => {
            if (openWithGenRef.current === openWithGen) setOpenWithApps([])
          })
      }
    }
  }

  // 菜单项按 Caps 显隐（domain/caps.go 的规则：不支持的能力
  // 不出现，而不是灰掉点不动）。9 个驱动 CanRename/CanDelete
  // 都是 true；DeleteToTrash 只在本地文件夹与 S3/R2 上为 false。
  // v0.32.0: the construction itself lives in lib/contextMenu
  // (pure, node:test-covered) — this only wires the actions.
  // The favorite item reads favoriteRefs, so its label follows
  // the current state ("收藏" / "取消收藏").
  const menuItems = (targets: Node[]): ContextMenuEntry[] => {
    const refs = targets.map(nodeKey)
    const single = targets.length === 1 ? targets[0] : null
    // v0.60.0: builtin player — a video file is either tier
    // 'video' (browser-playable) or 'video-unplayable' (mkv et
    // al.): both play in mpv, which is the point of the player.
    const isVideoSingle = single ? tierOf(single) === 'video' || tierOf(single) === 'video-unplayable' : false
    // v0.73.24: builtin mpv entry hidden for normal drives;
    // vault video keeps it (external would leak plaintext).
    const canPlayInPlayer = isVideoSingle && isVaultMountId(mount.id)
    const canPlayExternal = isVideoSingle && !isVaultMountId(mount.id)
    // v0.62.0 (M1): audio files get the plain "播放" entry
    // (music session), video keeps "用内置播放器播放". A file
    // is exactly one tier, so the two never appear together.
    const canPlayAudio = single ? tierOf(single) === 'audio' : false
    // v0.67.0 (Phase 7): 家庭云→个人云转存——当前挂载是 189
    // 家庭云挂载，且能找到它对应的个人云挂载（familySourceMountId
    // 链）；找不到就不出现这一项（不支持的能力不出现）。
    const siblingPersonalMount =
      mount.provider === 'cloud189' && mount.familyCloud
        ? mounts.find((m) => m.id === mount.familySourceMountId)
        : undefined
    const canTransferToPersonal = !!siblingPersonalMount
    return buildFileContextMenuItems({
      targets: targets.map((n) => ({ ref: nodeKey(n), name: n.name, isDir: n.isDir, notDownloadable: n.notDownloadable })),
      webOpenLabel: single?.webUrl ? `在 ${providerLabel(mount.provider)} 中打开` : undefined,
      favorite: single ? favoriteRefs.has(nodeKey(single)) : false,
      canRename: mount.caps.canRename,
      canDelete: mount.caps.canDelete,
      supportsVersions: mount.caps.supportsVersions,
      canPlayInPlayer,
      canPlayExternal,
      canPlayAudio,
      canTransferToPersonal,
      canOpenWithApp: !isVaultMountId(mount.id),
      isVideo: isVideoSingle,
      openWithApps,
      canImageHost: !!mount.caps.supportsImageHost && !!single && !single.isDir && tierOf(single) === 'image',
      revealLabel: revealLabel(),
      externalPlayers: externalPlayers ?? [],
      externalPlayersReady: externalPlayers !== null,
      actions: {
        open: () => {
          if (!single) return
          // v0.53.0：右键“打开”对文件开全屏预览，与双击一致；
          // “详情”仍只选中（见下面的 details）。
          if (single.isDir) openDir(single)
          else openFileDefault(single)
        },
        preview: () => {
          if (single) openOverlay(single)
        },
        playInPlayer: () => {
          if (single) void playInPlayer(single)
        },
        playAudio: () => {
          if (single) void playInPlayer(single)
        },
        openExternal: (playerID: string) => {
          const player = (externalPlayers ?? []).find((pl) => pl.id === playerID)
          if (single && player) void openExternal(single, player)
        },
        download: () => void handleBatchDownload(refs),
        webOpen: () => {
          if (single?.webUrl) window.open(single.webUrl, '_blank', 'noopener')
        },
        decryptDownload: () => setDecryptTargets(targets),
        imageHost: () => {
          if (single) void openImageHost(single)
        },
        copyTo: () => {
          setCopyRefs(refs)
          const others = mounts.filter((m) => m.id !== mount.id)
          if (others.length > 0) setCopyMount(others[0])
        },
        moveTo: () => {
          setMoveRefs(refs)
          // 默认本盘内移动（目标框里仍可换到别的盘）。
          setMoveMount(mount)
        },
        // v0.67.0 (Phase 7): 转存只针对单选目标；目标框固定
        // 在对应的个人云挂载上（不能换盘），在个人云里选
        // 目标文件夹。
        transferToPersonal: () => {
          if (!single || !siblingPersonalMount) return
          setTransferRefs(refs)
          setTransferMount(siblingPersonalMount)
        },
        rename: () => {
          if (!single) return
          resetRenameClose()
          setRenameTarget(single)
          setRenameValue(single.name)
          setRenameError(null)
        },
        toggleFavorite: () => {
          if (single) void toggleFavorite(single)
        },
        remove: () => {
          if (targets.length === 0) return
          resetDeleteClose()
          setDeleteTargets(targets)
        },
        reveal: () => {
          if (single) void handleReveal(single)
        },
        openWithApp: (app) => {
          if (single) void handleOpenWithApp(single, app)
        },
        details: () => {
          if (single) setSelected(single)
        },
        versions: () => {
          if (!single) return
          setSelected(single)
          setVersionsAutoLoad(true)
        },
      },
    })
  }

  // Async open-with: a spinning loading Toast appears the
  // moment of the click, progress updates it, and the done /
  // failed event turns it into the result line (App listener).
  // No inline red box at the list bottom any more (2026-12-26
  // user report: click -> nothing -> red box a minute later).
  const handleReveal = async (n: Node) => {
    await startReveal(onToast, mount.id, nodeKey(n), n.name)
  }

  const handleOpenWithApp = async (n: Node, app: OpenWithMenuApp) => {
    const started = await startOpenWithApp(onToast, mount.id, nodeKey(n), n.name, app)
    if (started) {
      // v0.32.0 最近文件：亲手打开算一条（失败静默，不打扰）。
      void api.recordRecent(mount.id, nodeKey(n), n.name, 'open', n.size, n.isDir).catch(() => {})
    }
  }

  const handleRenameConfirm = async () => {
    if (!renameTarget || batchBusy) return
    const name = renameValue.trim()
    // v0.72.10: 事前校验 Caps 非法字符/保留名，不等服务端报错。
    const nameErr = validateName(name, mount.caps)
    if (nameErr) {
      setRenameError(nameErr)
      return
    }
    const target = renameTarget
    setBatchBusy(true)
    try {
      await api.renameNode(mount.id, nodeKey(target), name)
      onToast?.(`已重命名为 ${name}。`)
      requestRenameClose()
      setChecked((prev) => {
        const next = new Set(prev)
        next.delete(nodeKey(target))
        return next
      })
      if (selected && nodeKey(selected) === nodeKey(target)) setSelected(null)
      void load(true)
    } catch (e) {
      setRenameError(friendlyError(e))
    } finally {
      setBatchBusy(false)
    }
  }

  // 新建文件夹（v0.15.0）：名字拼到当前目录 ref 上再调
  // api.mkdir，与 UploadTargetDialog 的新建框是同一拼法
  // （ref 为空即根目录）。后端对已存在的文件夹返回成功
  // （幂等），所以这条消息只说“已新建”，不承诺之前不存在。
  const handleNewFolderConfirm = async () => {
    if (newFolderBusy) return
    const name = newFolderName.trim().replace(/^\/+|\/+$/g, '')
    const nameErr = validateName(name, mount.caps)
    if (nameErr) {
      setNewFolderError(nameErr)
      return
    }
    const target = ref ? `${ref}/${name}` : name
    setNewFolderBusy(true)
    setNewFolderError(null)
    try {
      await api.mkdir(mount.id, target)
      onToast?.(`已新建文件夹“${name}”。`)
      requestNewFolderClose()
      setNewFolderName('')
      void load(true)
    } catch (e) {
      setNewFolderError(friendlyError(e))
    } finally {
      setNewFolderBusy(false)
    }
  }

  const handleDeleteConfirm = async () => {
    if (!deleteTargets || deleteTargets.length === 0 || batchBusy) return
    const targets = deleteTargets
    const refs = targets.map(nodeKey)
    setBatchBusy(true)
    try {
      const res = await api.deleteNodes(mount.id, refs)
      if (!res) throw new Error('删除没有返回结果。')
      const failed = res.failed?.length ? `；${res.failed.length} 个没删掉：${res.failed.map((s) => `${s.path}（${s.reason}）`).join('、')}` : ''
      onToast?.(`已删除 ${res.done?.length ?? 0} 个${failed}。`, res.failed?.length ? 'error' : undefined)
      requestDeleteClose()
      setChecked((prev) => {
        const next = new Set(prev)
        refs.forEach((r) => next.delete(r))
        return next
      })
      if (selected && refs.includes(nodeKey(selected))) setSelected(null)
      void load(true)
    } catch (e) {
      onToast?.(`「${mount.displayName}」删除失败：${friendlyError(e)}`, 'error')
    } finally {
      setBatchBusy(false)
    }
  }

  const doMove = async (refs: string[], dst: Mount, targetRef: string, targetName?: string) => {
    if (refs.length === 0 || batchBusy) return
    setBatchBusy(true)
    try {
      const res = await api.moveNodes(mount.id, refs, dst.id, targetRef)
      if (!res) throw new Error('移动没有返回结果。')
      const failed = res.failed?.length ? `；${res.failed.length} 个没移动：${res.failed.map((x) => `${x.path}（${x.reason}）`).join('、')}` : ''
      setChecked((prev) => {
        const next = new Set(prev)
        refs.forEach((r) => next.delete(r))
        return next
      })
      if (dst.id === mount.id) {
        // 同盘：Rename 已同步完成，刷新即可。
        onToast?.(
          `已在「${dst.displayName}」移动 ${res.done?.length ?? 0} 个${targetName ? `到「${targetName}」` : ''}${failed}。`,
          res.failed?.length ? 'error' : undefined,
        )
        void load(true)
      } else {
        // 跨盘：文件在复制队列里跑，源文件由 worker 在各自复制
        // 成功后删除（复制失败的源文件绝不删）；现在不要 load()，
        // 列表里的源文件还真实存在，刷新后等收尾轮询处理。
        const queued = res.transfers?.length ?? 0
        onToast?.(
          `已把 ${queued} 个文件加入移动队列（${mount.displayName} → ${dst.displayName}），复制完成后自动删除源文件，进度见右下角传输胶囊${failed}。`,
          res.failed?.length ? 'error' : undefined,
        )
        startMoveCleanupPoll((res.transfers ?? []).filter((t): t is Transfer => !!t), refs)
      }
    } catch (e) {
      onToast?.(`「${mount.displayName}」移动失败：${friendlyError(e)}`, 'error')
    } finally {
      setBatchBusy(false)
    }
  }

  const handleMoveConfirm = async (targetRef: string) => {
    if (!moveMount || moveRefs.length === 0 || batchBusy) return
    const dst = moveMount
    const refs = moveRefs
    setMoveMount(null)
    setMoveRefs([])
    await doMove(refs, dst, targetRef)
  }

  // ---- 批4 拖拽移动（同盘）----
  // 行/卡片拖到文件夹行/卡片或面包屑段。不可放目标（保险库/
  // 只读/自己/子文件夹/当前文件夹）拖拽中明示原因、松手不
  // 静默；同名冲突先确认（不静默覆盖）；跨盘拖放不开放——
  // 拖到侧栏盘名会被明确拒绝（Sidebar），复制/移动跨盘走
  // 「复制到…/移动到…」对话框，语义在对话框里说清。
  const currentPath = crumbs.length === 0 ? '/' : `/${crumbs.map((c) => c.name).join('/')}`
  const clearDragState = () => {
    dragNodesRef.current = []
    setDropKey(null)
    setDropHint(null)
  }
  const dropReject = (targetName: string, targetPath: string) =>
    dragMoveRejectReason({
      dragged: dragNodesRef.current.map((n) => ({ name: n.name, path: n.path, isDir: n.isDir })),
      targetName,
      targetPath,
      currentPath,
      vault: isVaultMountId(mount.id),
      canMove: mount.caps.canRename,
      mountName: mount.displayName,
    })
  const dropMove = async (targetRef: string, targetName: string, targetPath: string) => {
    const dragged = dragNodesRef.current
    clearDragState()
    if (dragged.length === 0 || batchBusy) return
    const reason = dragMoveRejectReason({
      dragged: dragged.map((n) => ({ name: n.name, path: n.path, isDir: n.isDir })),
      targetName,
      targetPath,
      currentPath,
      vault: isVaultMountId(mount.id),
      canMove: mount.caps.canRename,
      mountName: mount.displayName,
    })
    if (reason) {
      onToast?.(reason, 'error')
      return
    }
    // 同名检查：先看目标文件夹里有没有同名，有就确认——各家
    // Rename 对同名的行为不一（覆盖/报错），绝不静默覆盖。
    // 查不到目标列表时宁可不移动，也不盲移。
    let existing: Node[]
    try {
      existing = await api.browse(mount.id, targetRef)
    } catch (e) {
      onToast?.(`「${mount.displayName}」没能确认「${targetName}」里有没有同名文件，为避免覆盖，这次没有移动：${friendlyError(e)}`, 'error')
      return
    }
    const existingNames = new Set(existing.map((n) => n.name))
    const collisions = dragged.filter((n) => existingNames.has(n.name)).map((n) => n.name)
    const refs = dragged.map(nodeKey)
    if (collisions.length > 0) {
      setPendingDropMove({ refs, targetRef, targetName, collisions })
      return
    }
    await doMove(refs, mount, targetRef, targetName)
  }
  const isInternalDrag = (e: React.DragEvent) => e.dataTransfer.types.includes(ZY_DRAG_TYPE)
  const isFileDrag = (e: React.DragEvent) => e.dataTransfer.types.includes('Files')
  const dnd: FileDnd = {
    dropKey,
    dropValid,
    onDragStart: (n, e) => {
      // 复选框/星标/播放等控件上起拖不算拖行。
      if ((e.target as HTMLElement).closest('input, button')) {
        e.preventDefault()
        return
      }
      const live = checked.has(nodeKey(n))
        ? nodes.filter((x) => checked.has(nodeKey(x)))
        : [n]
      dragNodesRef.current = live
      e.dataTransfer.setData(ZY_DRAG_TYPE, JSON.stringify(live.map(nodeKey)))
      e.dataTransfer.setData('text/plain', live.map((x) => x.name).join('\n'))
      e.dataTransfer.effectAllowed = 'move'
    },
    onDragEnd: clearDragState,
    onDragOverFolder: (n, e) => {
      if (isInternalDrag(e)) {
        e.preventDefault()
        e.stopPropagation()
        const reason = dropReject(n.name, n.path)
        setDropKey(nodeKey(n))
        setDropValid(!reason)
        setDropHint({ text: reason ?? `松开移动到「${n.name}」（${mount.displayName}）`, valid: !reason })
        e.dataTransfer.dropEffect = reason ? 'none' : 'move'
      } else if (isFileDrag(e)) {
        e.preventDefault()
        e.stopPropagation()
        setDropKey(nodeKey(n))
        setDropValid(true)
        setDropHint({ text: `松开上传到「${n.name}」（${mount.displayName}）`, valid: true })
        e.dataTransfer.dropEffect = isDesktopShell() ? 'copy' : 'none'
      }
    },
    onDragLeaveFolder: (n, e) => {
      if ((e.currentTarget as HTMLElement).contains(e.relatedTarget as HTMLElement | null)) return
      if (dropKey === nodeKey(n)) {
        setDropKey(null)
        setDropHint(null)
      }
    },
    onDropFolder: (n, e) => {
      if (isInternalDrag(e)) {
        e.preventDefault()
        e.stopPropagation()
        void dropMove(nodeKey(n), n.name, n.path)
      } else if (isFileDrag(e)) {
        // 外部文件：桌面窗口由原生 onFileDrop 按坐标定位到
        // 这个文件夹预选目标；浏览器里如实说用不了。
        e.preventDefault()
        e.stopPropagation()
        setDropKey(null)
        setDropHint(null)
        dragEvent('drop')
        if (!isDesktopShell()) {
          setUploadError('拖拽上传仅在 ZyDrive 桌面窗口中可用。在浏览器里打开时，请用桌面窗口拖拽上传。')
        }
      }
    },
  }
  const crumbDnd: CrumbDnd = {
    dropKey,
    dropValid,
    onDragOverCrumb: (ref, name, path, e) => {
      if (isInternalDrag(e)) {
        e.preventDefault()
        e.stopPropagation()
        const reason = dropReject(name, path)
        setDropKey(`crumb:${ref}`)
        setDropValid(!reason)
        setDropHint({ text: reason ?? `松开移动到「${name}」（${mount.displayName}）`, valid: !reason })
        e.dataTransfer.dropEffect = reason ? 'none' : 'move'
      } else if (isFileDrag(e)) {
        e.preventDefault()
        e.stopPropagation()
        setDropKey(`crumb:${ref}`)
        setDropValid(true)
        setDropHint({ text: `松开上传到「${name}」（${mount.displayName}）`, valid: true })
        e.dataTransfer.dropEffect = isDesktopShell() ? 'copy' : 'none'
      }
    },
    onDragLeaveCrumb: () => {
      setDropKey(null)
      setDropHint(null)
    },
    onDropCrumb: (ref, name, path, e) => {
      if (isInternalDrag(e)) {
        e.preventDefault()
        e.stopPropagation()
        void dropMove(ref, name, path)
      } else if (isFileDrag(e)) {
        e.preventDefault()
        e.stopPropagation()
        setDropKey(null)
        setDropHint(null)
        dragEvent('drop')
        if (!isDesktopShell()) {
          setUploadError('拖拽上传仅在 ZyDrive 桌面窗口中可用。在浏览器里打开时，请用桌面窗口拖拽上传。')
        }
      }
    },
  }

  // 跨盘移动的收尾（v0.10.0）：文件由 worker 在复制成功后逐
  // 个删源；选中的文件夹本身还留着（空文件夹）。等队列里的
  // 移动全部终态后，文件夹下所有文件都已复制成功、且没有失败
  // 的，才删文件夹——有任何失败文件留在里面时绝不删。复用
  // 上传轮询的 2s 间隔与 30 分钟上限；队列里找不到的传输
  // 视为已终态（不阻塞轮询），但它的文件夹不参与清理——
  // 不知道它成功还是失败。
  const startMoveCleanupPoll = (transfers: Transfer[], refs: string[]) => {
    const ids = new Set(transfers.map((t) => t.id))
    if (ids.size === 0) {
      void load(true)
      return
    }
    const folderRefs = refs.filter((r) => nodes.find((n) => nodeKey(n) === r)?.isDir)
    const started = Date.now()
    const tick = async () => {
      let all: Transfer[]
      try {
        all = await api.transfers()
      } catch {
        movePollTimer.current = setTimeout(() => void tick(), 2000)
        return
      }
      const mine = all.filter((t) => ids.has(t.id))
      // interrupted 也是终态：漏认会让移动收尾轮询卡满 30
      // 分钟，且中断的文件在 failedRefs 里（非 completed），
      // 它所在的文件夹不会被误删。
      const terminal = mine.filter((t) => isTransferTerminal(t.status))
      const missing = [...ids].filter((id) => !mine.some((t) => t.id === id))
      if (terminal.length + missing.length < ids.size) {
        if (Date.now() - started > 30 * 60 * 1000) {
          void load(true)
          return
        }
        movePollTimer.current = setTimeout(() => void tick(), 2000)
        return
      }
      const completedRefs = new Set(mine.filter((t) => t.status === 'completed').map((t) => t.srcRef))
      const failedRefs = new Set(mine.filter((t) => t.status !== 'completed').map((t) => t.srcRef))
      const deletable: string[] = []
      for (const f of folderRefs) {
        const under = [...completedRefs, ...failedRefs].filter((r) => r.startsWith(f + '/'))
        const hasFailed = [...failedRefs].some((r) => r.startsWith(f + '/'))
        if (under.length > 0 && !hasFailed) deletable.push(f)
      }
      if (deletable.length > 0) {
        try {
          await api.deleteNodes(mount.id, deletable)
        } catch {
          // 空文件夹删不掉不报错：它不占数据，用户可手动删。
        }
      }
      void load(true)
    }
    movePollTimer.current = setTimeout(() => void tick(), 2000)
  }
  // Inspector close animates out (300ms) before unmounting.
  const [inspectorClosing, setInspectorClosing] = useState(false)
  const inspectorTimer = useRef<ReturnType<typeof setTimeout> | null>(null)
  useEffect(
    () => () => {
      if (inspectorTimer.current) clearTimeout(inspectorTimer.current)
    },
    [],
  )
  const closeInspector = () => {
    if (inspectorClosing || !selected) return
    setInspectorClosing(true)
    inspectorTimer.current = setTimeout(() => {
      setSelected(null)
      setInspectorClosing(false)
    }, 300)
  }

  const ref = crumbs.length > 0 ? crumbs[crumbs.length - 1].ref : mount.rootRef

  // v0.54.0: load(quiet=true) 是刷新路径——重命名、删除、上传
  // 完成、手动刷新都不再经过 loading 骨架：列表不卸载，行 key
  // 不变，stagger 入场动画不重播（清单第 7 条，裁决“倾向仍在”）。
  // 只有换文件夹/换网盘（初次 load）才走骨架 + 入场动画。
  // quiet 与 loadQuiet 共用同一个 epoch：后发起的那次获胜，
  // 先发起的晚到结果直接丢弃，不会把旧目录的列表盖到新目录上。
  const load = useCallback(async (quiet = false) => {
    const epoch = ++loadQuietEpochRef.current
    const key = `${mount.id}\n${ref}`
    // 同目录已有列表在屏（首屏缓存种子或上次加载）：这次刷
    // 新一律 quiet——不闪骨架，失败保留旧列表只标注过期。
    const hasShownListing = nodesKeyRef.current === key
    const effectiveQuiet = quiet || hasShownListing
    if (!effectiveQuiet) {
      setLoading(true)
      setListingStale(null)
    }
    setError(null)
    try {
      const fresh = await api.browse(mount.id, ref)
      if (epoch !== loadQuietEpochRef.current) return
      nodesKeyRef.current = key
      setNodes(fresh)
      setThumbRefreshEpoch((n) => n + 1)
      setListingStale(null)
      if (!isVaultMountId(mount.id)) {
        saveFirstScreenCache({
          listing: makeCachedListing(mount.id, ref, crumbsRef.current, fresh, Date.now()),
        })
      }
    } catch (e) {
      if (epoch !== loadQuietEpochRef.current) return
      // v0.43.0: the remembered directory may have vanished
      // between restore and this load — re-validate; if the
      // backend now says the directory is gone, fall back to
      // the root instead of an error box for a folder that no
      // longer exists. Any other outcome keeps the error.
      if (ref !== mount.rootRef) {
        try {
          const st = await api.getBrowseState(mount.id)
          if (!st || !st.ref) {
            nodesKeyRef.current = null
            setCrumbs([])
            setError(null)
            setListingStale(null)
            return
          }
        } catch {
          // Re-validation itself failed: keep the error.
        }
      }
      if (hasShownListing) {
        // 刷新失败（断网、盘还没建好、授权过期）：旧列表留
        // 在屏上，标注上次更新时间；盘确认建好后
        // mountPending 变化会触发自动重试（见下方 effect）。
        setListingStale((prev) => ({
          savedAt: prev?.savedAt ?? Date.now(),
          failed: true,
          truncated: prev?.truncated ?? false,
          reason: friendlyError(e),
        }))
        setError(null)
        return
      }
      nodesKeyRef.current = null
      setNodes([])
      setError(friendlyError(e))
    } finally {
      if (!effectiveQuiet) setLoading(false)
    }
  }, [mount.id, mount.rootRef, ref])

  // 重授权成功：清 error 与旧账号列表（选中/勾选/预览一并
  // 清，旧列表不能再操作），强制重拉当前目录。只认 nonce
  // 变化——组件因切页重挂时带着旧 nonce 不重复触发（那时
  // 缓存种子已被 App 失效，正常加载即可）。
  const loadRef = useRef(load)
  loadRef.current = load
  const prevReauthNonceRef = useRef(reauthNonce ?? 0)
  useEffect(() => {
    if (!reauthNonce || reauthNonce === prevReauthNonceRef.current) return
    prevReauthNonceRef.current = reauthNonce
    setError(null)
    setListingStale(null)
    setNodes([])
    setChecked(new Set())
    setSelected(null)
    setOverlayIdx(null)
    nodesKeyRef.current = null
    void loadRef.current()
  }, [reauthNonce])

  // v0.43.0: remember the browse position on every navigation
  // (entering a directory, going up, crumbs, sidebar picks —
  // all of them flow through setCrumbs, so one effect covers
  // them). Fire-and-forget: a failed write must never disturb
  // browsing. Gated on restoreDone so the mount-switch reset
  // (crumbs []) cannot overwrite the stored directory before
  // the restore has read it.
  useEffect(() => {
    // restoredMountRef must match too: on a mount switch this
    // effect runs before the reset effect below re-arms the
    // gate, with restoreDone still true and crumbs still the
    // OLD mount's folder — writing that into the new mount's
    // browse_state would clobber its remembered folder.
    if (!restoreDone || restoredMountRef.current !== mount.id) return
    const path = crumbs.length === 0 ? '/' : `/${crumbs.map((c) => c.name).join('/')}`
    void api.setBrowseState(mount.id, ref, path).catch(() => {})
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [mount.id, ref, crumbs, restoreDone])

  // Quiet reload for browse.refreshed events (v0.22.0): the cache
  // is already fresh — the event fires only after the background
  // refresh wrote it — so read it without the loading skeleton
  // and without touching selection/checked state. A background
  // refresh must not flash the list away or disturb what the user
  // is doing. On success a stale load error clears too (the
  // refresh that just succeeded proves the folder reads again);
  // on failure the old listing stays and a toast says to refresh
  // manually.
  const loadQuiet = useCallback(async () => {
    // E6: epoch guard — only the newest overlapping loadQuiet
    // may mutate selection or toast. An older run whose fetch
    // resolves late returns silently; the newer run decides on
    // fresher data.
    const epoch = ++loadQuietEpochRef.current
    try {
      const fresh = await api.browseCached(mount.id, ref)
      if (epoch !== loadQuietEpochRef.current) return
      nodesKeyRef.current = `${mount.id}\n${ref}`
      setNodes(fresh)
      setThumbRefreshEpoch((n) => n + 1)
      setError(null)
      setListingStale(null)
      if (!isVaultMountId(mount.id)) {
        saveFirstScreenCache({
          listing: makeCachedListing(mount.id, ref, crumbsRef.current, fresh, Date.now()),
        })
      }
      // Inspector 跟随刷新（用户 2026-11-29 定：直接刷新，不暂
      // 缓）：选中文件还在新列表里 → 就地换成新 Node（名字、
      // 大小、修改时间、分享状态等以新数据为准）；不在了（删
      // 除/移走）→ 先记“疑似消失”，下一次刷新仍找不到才清
      // 空选中并给一句人话提示（E10：单次 List 漏文件不立刻
      // 清空；文件回来后选中自动恢复，因为这里仍按找到处理）。
      // 重锚定按 stableKey（#7：服务端 ID，改名后仍认得）；
      // 无 ID 的盘（S3/本地）用指纹兜底（见 findSelected）。
      // 只按身份匹配，绝不只比名字。内容没变时不换对象，免
      // 得 Inspector 白重渲染一次。（PreviewPane /
      // InspectorDetails 的 effect 都只依赖 node.ref，ref 不变
      // 时换对象不会重拉预览/版本；关闭动画进行中时换对象也
      // 不影响，定时器照常把面板关掉。）
      const sel = selectedRef.current
      let inspectorGone = false
      if (sel) {
        const freshSel = findSelected(fresh, sel)
        if (freshSel) {
          suspectedRef.current = null
          goneToastedKeyRef.current = null
          if (
            freshSel.name !== sel.name ||
            freshSel.size !== sel.size ||
            freshSel.modTime !== sel.modTime ||
            freshSel.path !== sel.path ||
            freshSel.mime !== sel.mime ||
            freshSel.hash !== sel.hash ||
            freshSel.hashKind !== sel.hashKind ||
            freshSel.storageClass !== sel.storageClass ||
            freshSel.createdAt !== sel.createdAt ||
            freshSel.shared !== sel.shared ||
            freshSel.sharedReadOnly !== sel.sharedReadOnly ||
            freshSel.notDownloadable !== sel.notDownloadable ||
            freshSel.webUrl !== sel.webUrl ||
            freshSel.thumbUrl !== sel.thumbUrl ||
            freshSel.stableId !== sel.stableId ||
            freshSel.isDir !== sel.isDir
          ) {
            setSelected(freshSel)
          }
        } else if (suspectedRef.current?.key === stableKey(sel)) {
          // 第二次连续刷新仍找不到：这次是真的没了。
          suspectedRef.current = null
          inspectorGone = true
          // 正在走关闭动画也一并取消：面板已经没了，别让定时
          // 器 300ms 后再碰一次状态。
          if (inspectorTimer.current) {
            clearTimeout(inspectorTimer.current)
            inspectorTimer.current = null
          }
          setInspectorClosing(false)
          setSelected(null)
          // E6: 同一次消失只弹一次 toast（并发 loadQuiet 已由
          // epoch 守卫串行化，这里再按 key 去重，双保险）。
          if (goneToastedKeyRef.current !== stableKey(sel)) {
            goneToastedKeyRef.current = stableKey(sel)
            onToast?.('该文件已被删除或移动，详情已关闭。')
          }
        } else {
          // 第一次找不到：只记下来，不清空、不提示——等下
          // 一次刷新再定。自己界面上重命名时 handleRename 已
          // 先 setSelected(null)，误 toast 只在 loadQuiet 抢跑
          // 时出现；疑似机制把它也吞掉了（选区已空，下次
          // loadQuiet 根本不会走到这里）。
          suspectedRef.current = { key: stableKey(sel), node: sel }
        }
      }
      // 全屏 overlay 同样跟随刷新：它的信息面板复用同一套
      // InspectorInfo，节点来自 files[index]，列表刷新后自动
      // 就是新数据；但下标会随排序变化/删文件错位，所以按
      // key 重新锚定下标。文件不在了就关掉 overlay（Inspector
      // 已为同一文件报过提示时不再重复报）；同样先疑似、再
      // 确认，免得一次漏列就闪关预览。
      const ovKey = overlayKeyRef.current
      const ovNode = overlayNodeRef.current
      if (ovKey !== null && ovNode) {
        const sortedFresh = sortNodes(fresh, sortKey, sortDir).filter((n) => !n.isDir)
        const newIdx = sortedFresh.findIndex((n) => findSelected([n], ovNode) !== undefined)
        if (newIdx >= 0) {
          suspectedOverlayRef.current = null
          if (newIdx !== overlayIdxRef.current) setOverlayIdx(newIdx)
        } else if (suspectedOverlayRef.current === ovKey) {
          suspectedOverlayRef.current = null
          setOverlayIdx(null)
          if (!inspectorGone) onToast?.('该文件已被删除或移动，预览已关闭。')
        } else {
          suspectedOverlayRef.current = ovKey
        }
      }
    } catch {
      if (epoch !== loadQuietEpochRef.current) return
      // E6: 刷新失败 toast 节流——同一目录 30 秒内只弹一次，
      // 免得每次后台刷新失败都刷一句。
      const failKey = `${mount.id}\n${ref}`
      const now = Date.now()
      const last = lastRefreshFailToastRef.current
      if (!last || last.key !== failKey || now - last.at >= 30_000) {
        lastRefreshFailToastRef.current = { key: failKey, at: now }
        onToast?.(`「${mount.displayName}」列表刷新失败，请手动刷新。`, 'error')
      }
    }
  }, [mount.id, ref, onToast, sortKey, sortDir])

  const [retrying, setRetrying] = useState(false)
  // 重试挂载本身（TestMount 按保存的凭证重建驱动，失败时
  // 返回真实原因），而不只是重新列目录：驱动是 nil 时重新
  // 列目录永远只会得到同一个错误。
  const retryMount = useCallback(async () => {
    setRetrying(true)
    try {
      await api.testMount(mount.id)
      await load()
    } catch (e) {
      setError(friendlyError(e))
    } finally {
      setRetrying(false)
    }
  }, [mount.id, load])

  // Reset navigation when switching mounts. 首屏缓存种子在
  // 第一次挂载时已经把 crumbs/nodes 放好，reset 不能把它们
  // 清掉（组件按 mount.id keyed，切盘是新挂载、种子重取，
  // 这里只跳过种子那一次）。
  const seededResetSkippedRef = useRef(false)
  useEffect(() => {
    if (seededListing && !seededResetSkippedRef.current) {
      seededResetSkippedRef.current = true
      return
    }
    nodesKeyRef.current = null
    setListingStale(null)
    setCrumbs([])
    setSelected(null)
    setPendingSelectRef(null)
    setChecked(new Set())
    setFilter('')
    setOverlayIdx(null)
    // v0.43.0: the new mount restores its own directory (below),
    // so the restore gate re-arms here.
    setRestoreDone(false)
    restoreDoneRef.current = false
    restoredMountRef.current = null
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [mount.id])

  // v0.43.0: restore the mount's remembered browse directory
  // (app.db, see internal/app/browse_state.go). A search target
  // for this mount skips the restore outright; a target arriving
  // while the fetch is in flight cancels it via the cleanup, so
  // the restore can never overwrite a pick's crumbs. A failed
  // read (no shell bridge) means root, never an
  // error box: browsing must not break over remembering.
  useEffect(() => {
    if (restoredMountRef.current === mount.id) return
    if (navigateTarget && navigateTarget.mountId === mount.id) {
      restoredMountRef.current = mount.id
      setRestoreDone(true)
      restoreDoneRef.current = true
      return
    }
    let cancelled = false
    void (async () => {
      try {
        const st = await api.getBrowseState(mount.id)
        if (cancelled) return
        if (st && st.ref) {
          // 与缓存种子目录一致就不动 crumbs（列表已在屏，
          // load 正在后台纠正）；不一致以核心记录为准。
          if (!seededListing || seededListing.ref !== st.ref) {
            setCrumbs(buildCrumbs(mount.provider, st.ref, st.path))
          }
        } else if (seededListing && seededListing.crumbs.length > 0) {
          // 核心说这个盘现在开根目录（记住的目录已没了）：
          // 缓存的子目录列表作废，回根目录重新加载。
          nodesKeyRef.current = null
          setListingStale(null)
          setCrumbs([])
        }
      } catch {
        // No stored state / no backend: keep the cached listing
        // if there is one, else open at the root.
      }
      if (cancelled) return
      restoredMountRef.current = mount.id
      setRestoreDone(true)
      restoreDoneRef.current = true
    })()
    return () => {
      cancelled = true
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [mount.id, navigateTarget])

  // #4: open a search pick. Crumbs are rebuilt from the target
  // directory: path-based mounts get one crumb per path segment
  // (so Back walks up the real hierarchy); Drive gets a single
  // ID-addressed crumb (its search results carry no parent path).
  // The target is consumed once — App clears it via the callback
  // — and the selection waits for the listing (pendingSelectRef
  // below). Declared after the mount-reset effect so a
  // mount-switch pick navigates after the reset, not before it.
  useEffect(() => {
    if (!navigateTarget || navigateTarget.mountId !== mount.id) return
    if (navigateTarget.nonce === consumedTargetNonce.current) return
    consumedTargetNonce.current = navigateTarget.nonce
    const { dirRef, dirPath, dirName, selectRef } = navigateTarget
    // 定位到别的目录同样是换文件夹：旧勾选/筛选不清会串到
    // 目标目录（选中由 pendingSelect 在列表到达后重新落）。
    setChecked(new Set())
    setSelected(null)
    setFilter('')
    setOverlayIdx(null)
    setCtxMenu(null)
    setCrumbs(buildCrumbs(mount.provider, dirRef, dirPath, dirName))
    setPendingSelectRef(selectRef ?? null)
    pendingSelectOpenRef.current = navigateTarget.openFile ?? false
    onNavigateTargetConsumed?.()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [navigateTarget, mount.id])

  // #4: select the picked node once its directory has loaded.
  // A miss (stale local result, or a Drive file that is not at
  // the root) gives up silently — the user is already looking at
  // the right mount, and a toast here would cry wolf.
  // v0.32.0: openFile 标记时选中后直接打开文件（开全屏
  // 预览，视频走外部播放器；文件夹则进入目录）。
  useEffect(() => {
    if (!pendingSelectRef || loading) return
    const hit = nodes.find((n) => nodeKey(n) === pendingSelectRef)
    const open = pendingSelectOpenRef.current
    pendingSelectOpenRef.current = false
    if (hit) {
      setSelected(hit)
      if (open) {
        if (hit.isDir) openDir(hit)
        else if (isVideoNode(hit)) {
          // Same readiness wait as double-click: deciding on
          // half-loaded state sent mkv to whole-file download.
          // No external default set -> preview overlay, except
          // browser-unplayable formats keep the open-with
          // route they had before external players existed.
          void openVideoWithDefault(hit)
        }
        // System tier opens the overlay too: its 用其他应用
        // 打开 button lets the user pick the app instead of
        // silently downloading to the old default-app open.
        else openOverlay(hit)
      }
    }
    setPendingSelectRef(null)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [nodes, loading, pendingSelectRef])

  // A directory change ends any "suspected missing" watch: the
  // watch belongs to the previous directory's listing.
  useEffect(() => {
    suspectedRef.current = null
    suspectedOverlayRef.current = null
    goneToastedKeyRef.current = null
  }, [mount.id, ref])

  useEffect(() => {
    // v0.43.0: the first load waits for the restore — without
    // this the mount would flash its root listing before the
    // remembered directory arrives.
    if (!restoreDone) return
    void load()
  }, [load, restoreDone])

  // 首屏缓存列表刷新失败时（盘还没建好 browse 就报错），等
  // 这个盘被刷新确认（mountPending 变 false）后自动重试一
  // 次，不用用户手动刷新。状态没变不重试，避免失败循环。
  const prevMountPendingRef = useRef(mountPending ?? false)
  useEffect(() => {
    const wasPending = prevMountPendingRef.current
    prevMountPendingRef.current = mountPending ?? false
    if (wasPending && !mountPending && listingStale?.failed) {
      void load(true)
    }
  }, [mountPending, listingStale, load])

  // Background-refresh events (v0.22.0): Go forwards the EventBus
  // over the single "zydrive:app-event" shell event.
  // Only the directory on screen reloads
  // (mount + ref must both match — ev.ref is absent when the ref
  // is the "" root, hence ?? ''); a refresh for another folder
  // never disturbs this view. browse.error toasts — it must not
  // setError, which would replace the still-usable cached listing
  // with the error box. Outside the desktop window (plain
  // browser) there is no event source and subscribing throws;
  // manual refresh keeps working there.
  useEffect(() => {
    let off: (() => void) | undefined
    try {
      off = events.zydriveAppEvent.on((ev) => {
        if (ev.mountId !== mount.id || (ev.ref ?? '') !== ref) return
        if (ev.type === 'browse.refreshed') {
          // v0.43.0: a refresh for the pre-restore root must not
          // overwrite the remembered directory's listing.
          if (restoreDoneRef.current) void loadQuiet()
        } else if (ev.type === 'browse.error' && ev.message) onToast?.(ev.message, 'error')
      })
    } catch {
      // No shell event source here; manual refresh stays.
    }
    return () => {
      off?.()
    }
  }, [mount.id, ref, loadQuiet, onToast])

  // 换文件夹统一走 navigate（v0.73.69 批1）：勾选/选中/筛选
  // 都是当前文件夹的状态，带到下一个文件夹会让批量栏报
  // 「已选 N 个」却一个可见勾选都没有，删除弹「删除 0 个」，
  // 下载/复制/移动把上一文件夹的文件发出去。导航即清：
  // 勾选、选中（含 Inspector）、筛选、预览下标、右键菜单。
  const navigate = (next: Crumb[]) => {
    setChecked(new Set())
    setSelected(null)
    setFilter('')
    setOverlayIdx(null)
    setCtxMenu(null)
    setCrumbs(next)
  }

  const openDir = (n: Node) => {
    navigate([...crumbs, { name: n.name, ref: n.ref || n.path }])
  }

  // ---- Drag-drop upload ----
  const zoneRef = useRef<HTMLDivElement>(null)
  const pollTimer = useRef<ReturnType<typeof setTimeout> | null>(null)
  // 拖拽遮罩状态机（lib/dragOverlay）：桌面窗口里 drop 被原生
  // 层消费、DOM drop/dragleave 可能不触发，只靠计数清遮罩会
  // 卡死盖住列表（2026-12-29 真机）。原生 drop、选择器完成、
  // 失焦、切盘切页都走 reset 事件无条件清。
  const [dragState, setDragState] = useState<DragOverlayState>(dragOverlayIdle)
  const dragOver = dragState.over
  const dragEvent = useCallback((ev: DragOverlayEvent) => {
    setDragState((s) => dragOverlayReduce(s, ev))
  }, [])
  useEffect(() => {
    const onBlur = () => dragEvent('blur')
    const onVis = () => {
      if (document.hidden) dragEvent('hidden')
    }
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') dragEvent('escape')
    }
    window.addEventListener('blur', onBlur)
    document.addEventListener('visibilitychange', onVis)
    window.addEventListener('keydown', onKey)
    return () => {
      window.removeEventListener('blur', onBlur)
      document.removeEventListener('visibilitychange', onVis)
      window.removeEventListener('keydown', onKey)
    }
  }, [dragEvent])
  const [uploadError, setUploadError] = useState<string | null>(null)
  const [skipped, setSkipped] = useState<UploadSkipped[]>([])
  const [failedPaths, setFailedPaths] = useState<string[]>([])
  // 拖拽进来后先不传：等用户在目标选择框里确认文件夹。lastTarget
  // 记着上次传到的文件夹，重试失败文件时还传到那里。
  const [pendingPaths, setPendingPaths] = useState<string[] | null>(null)
  // v0.32.0: pendingPaths 是文件还是文件夹（决定目标选择框
  // 的文案与入队成功的 Toast）；拖拽进来的一律按文件算。
  const [pendingPathsKind, setPendingPathsKind] = useState<'files' | 'folders'>('files')
  const [lastTargetRef, setLastTargetRef] = useState<string | null>(null)
  // 批4：外部文件拖到文件夹行/面包屑段上时，目标选择框预选
  // 那个文件夹（仍要用户确认才上传，不直接传）。
  const [pendingUploadTarget, setPendingUploadTarget] = useState<{ ref: string; crumbs: Crumb[] } | null>(null)
  // 原生 drop 回调是长驻闭包，读 ref 里的最新待确认批次与
  // Toast（74：目标框开着时二次拖入要拒绝，不能静默替换
  // 第一批——文件数变新、目标停旧，确认就传错文件夹）。
  const pendingPathsRef = useRef<string[] | null>(null)
  pendingPathsRef.current = pendingPaths
  const onToastRef = useRef(onToast)
  onToastRef.current = onToast

  // 切盘/切文件夹时遮罩无条件清：拖拽中途导航后计数无从平衡。
  useEffect(() => {
    dragEvent('navigate')
  }, [mount.id, ref, dragEvent])

  // 在途上传的乐观反馈对账函数：切盘卸载/新一批顶掉旧
  // 轮询时先对账清计数，胶囊不能永远停在「正在上传」。
  const uploadSettleRef = useRef<(() => void) | null>(null)
  // Unmount 时清掉两个轮询计时器（上传、跨盘移动收尾）。
  useEffect(
    () => () => {
      if (pollTimer.current) clearTimeout(pollTimer.current)
      if (movePollTimer.current) clearTimeout(movePollTimer.current)
      uploadSettleRef.current?.()
    },
    [],
  )

  // Esc 关闭重命名/删除/新建文件夹对话框（useClosing 的退出
  // 动画走完才真正关；与 UploadTargetDialog 各自的 Esc 监听一致）。
  useEffect(() => {
    if (!deleteTargets && !renameTarget && !newFolderOpen) return
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== 'Escape') return
      if (deleteTargets) requestDeleteClose()
      else if (renameTarget) requestRenameClose()
      else requestNewFolderClose()
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [deleteTargets, renameTarget, newFolderOpen, requestDeleteClose, requestRenameClose, requestNewFolderClose])

  // Uploads one batch of local paths into the given directory ref
  // and polls transfers() until the batch is terminal, then refreshes
  // the listing. Skipped paths (too big, unreadable) are shown
  // inline; failed ones can be retried on their own.
  const handleUpload = useCallback(
    async (paths: string[], targetRef?: string, opts?: { folders?: boolean }) => {
      if (paths.length === 0) return
      // 乐观反馈：确认瞬间胶囊先显示「正在上传 N 个文件」，
      // 不等入队返回/轮询；每条出口都 settled 对账。
      // 上一批还在看时新一批进来：旧轮询会被下面清掉，
      // 先把旧批对账（真实进度仍在胶囊/队列里），防计数卡死。
      uploadSettleRef.current?.()
      onUploadFeedback?.({ type: 'start', count: paths.length })
      let settleDone = false
      // 乐观计数先按拖入项数，入队返回后 adjust 到展开的
      // 文件数（文件夹一个变多个、跳过变少）；settled 用
      // 对账后的数清 pending，成功/秒传/失败按文件数报。
      let pendingCount = paths.length
      const settled = (ok: number, instant = 0, failed = 0) => {
        if (settleDone) return
        settleDone = true
        uploadSettleRef.current = null
        onUploadFeedback?.({
          type: 'settled',
          count: pendingCount,
          ok,
          instant,
          failed,
          now: Date.now(),
        })
      }
      uploadSettleRef.current = () => settled(0)
      const dest = targetRef ?? ref
      setLastTargetRef(dest)
      if (pollTimer.current) clearTimeout(pollTimer.current)
      setUploadError(null)
      setFailedPaths([])
      setSkipped([])
      let res
      try {
        res = await api.uploadFiles(mount.id, dest, paths)
      } catch (e) {
        settled(0)
        setUploadError(friendlyError(e))
        onToast?.(`「${mount.displayName}」上传失败：${friendlyError(e)}`, 'error')
        return
      }
      if (res.skipped.length > 0) setSkipped(res.skipped)
      if (res.transfers.length !== pendingCount) {
        onUploadFeedback?.({ type: 'adjust', from: pendingCount, to: res.transfers.length })
        pendingCount = res.transfers.length
      }
      const ids = new Set(res.transfers.map((t) => t.id))
      if (ids.size === 0) {
        settled(0)
        return
      }
      // v0.52.0: 上传开始走右上角 Toast（通知类消息一律 Toast），
      // 不再用行内 notice-box 把列表往下顶；文件与文件夹两路文
      // 案统一，被默认排除规则跳过的只报数量，不逐条列出。
      // 入队成功不再 Toast：胶囊已乐观显示进行中、完成转
      // 成功态，两处一起吵反而跟不上手；只有被排除规则跳
      // 过的要单独说清（胶囊计数对不上时用户知道为什么）。
      if (res.excluded > 0) {
        onToast?.(`跳过了 ${res.excluded} 个${opts?.folders ? '文件夹' : '文件'}（默认排除规则），其余正在上传。`)
      }
      const started = Date.now()
      const tick = async () => {
        let all: Transfer[]
        try {
          all = await api.transfers()
        } catch {
          // Best-effort poll: the App-level 5s poll still updates
          // the dock; retry this check shortly.
          pollTimer.current = setTimeout(() => void tick(), 2000)
          return
        }
        const mine = all.filter((t) => ids.has(t.id))
        // interrupted 认终态并计失败：漏认时已中断的文件被
        // 当还在传，胶囊假报「正在上传」直到 30 分钟超时。
        const terminal = mine.filter((t) => isTransferTerminal(t.status))
        const failed = mine.filter((t) => isTransferFailure(t.status))
        if (mine.length > 0 && terminal.length >= mine.length) {
          const completed = mine.filter((t) => t.status === 'completed')
          // 秒传（目标已有相同文件）与真上传分开计数，
          // 失败（含中断）也进完成汇总，胶囊三者分开报。
          const instant = completed.filter((t) => t.instant).length
          settled(completed.length, instant, failed.length)
          if (failed.length > 0) {
            const interrupted = failed.filter((t) => t.status === 'interrupted').length
            const msg =
              interrupted === failed.length
                ? `${interrupted} 个文件上传被中断（还没传完），可以只重试这些文件。`
                : interrupted > 0
                  ? `${failed.length} 个文件上传失败（其中 ${interrupted} 个被中断、还没传完），可以只重试失败的文件。`
                  : `${failed.length} 个文件上传失败，可以只重试失败的文件。`
            setFailedPaths(failed.map((t) => t.srcRef))
            setUploadError(msg)
            onToast?.(`「${mount.displayName}」${msg}`, 'error')
          }
          void load(true)
          return
        }
        if (Date.now() - started > 30 * 60 * 1000) {
          // Give up watching (very large batch); the dock still
          // shows the transfers, and the user can refresh manually.
          settled(0)
          void load(true)
          return
        }
        pollTimer.current = setTimeout(() => void tick(), 500)
      }
      // 立刻查一次：小文件可能入队返回时已经传完，别先睡
      // 2 秒才发现（列表刷新与胶囊成功态都等它）。
      void tick()
    },
    [mount.id, ref, load, onToast, onUploadFeedback],
  )

  // 上传文件（v0.15.0）：原生文件选择器（壳 NSOpenPanel，
  // 经 DesktopService.PickFiles）。选中的路径走与拖拽完全相同
  // 的流程：先弹 UploadTargetDialog 选目标文件夹，再上传。
  // 取消选择返回空数组，什么都不发生；桌面窗口之外（浏览器、
  // dev shell）如实报错，绝不放一个点了没反应的假按钮。
  const handlePickFiles = async () => {
    if (!isDesktopShell()) {
      setUploadError('上传文件仅在 ZyDrive 桌面窗口中可用。在浏览器里打开时，请用桌面窗口拖拽上传。')
      return
    }
    try {
      const paths = await api.pickFiles()
      if (paths.length > 0) {
        setPendingUploadTarget(null)
        setPendingPathsKind('files')
        setPendingPaths(paths)
      }
    } catch (e) {
      setUploadError(friendlyError(e))
    }
  }

  // 上传文件夹（v0.32.0）：原生文件夹选择器（可多选，经
  // DesktopService.PickFolders）。选完走同一个
  // UploadTargetDialog + handleUpload 流程（folders=true：入队
  // 成功报“已把 N 个文件夹加入上传队列”Toast）；空文件夹由
  // 后端在目标端补建，排除规则由后端接同步默认规则。
  const handlePickFolders = async () => {
    if (!isDesktopShell()) {
      setUploadError('上传文件夹仅在 ZyDrive 桌面窗口中可用。在浏览器里打开时，请用桌面窗口拖拽上传。')
      return
    }
    try {
      const paths = await api.pickFolders()
      if (paths.length > 0) {
        setPendingUploadTarget(null)
        setPendingPathsKind('folders')
        setPendingPaths(paths)
      }
    } catch (e) {
      setUploadError(friendlyError(e))
    }
  }

  // The shell gives real local paths via onFileDrop; register only
  // inside the desktop window (guarded by isDesktopShell, failure
  // never breaks the page). The drop is accepted only when it lands
  // inside this browser area. A drop only opens the target picker —
  // nothing uploads until the user confirms a folder there.
  useEffect(() => {
    if (!isDesktopShell()) return
    let unsubscribe: (() => void) | undefined
    try {
      unsubscribe = onFileDrop(({ paths, x, y }) => {
        // 原生 drop 即清遮罩：DOM drop 在桌面窗口可能不触发，
        // 不清计数遮罩会一直盖住列表（2026-12-29 真机）。
        dragEvent('nativeDrop')
        if (paths.length === 0) return
        // 弹窗守卫（74 审计）：上传目标框开着时二次拖入拒绝
        // 并明说，绝不静默替换第一批（文件数与目标必须同批
        // 一致）；删除确认/预览等其他弹窗开着时也不叠上传框。
        if (pendingPathsRef.current) {
          onToastRef.current?.(
            `已有一批 ${pendingPathsRef.current.length} 个文件等着选上传目标，先确认或取消那一批，再拖新的进来。刚拖的 ${paths.length} 个没有加入。`,
            'error',
          )
          return
        }
        if (document.querySelector('.dialog-backdrop, .preview-overlay')) {
          onToastRef.current?.('有弹窗/预览开着，先关掉它再拖文件上传。刚拖的这一批没有加入。', 'error')
          return
        }
        const zone = zoneRef.current
        const el = document.elementFromPoint(x, y)
        // 面包屑「…」菜单 portal 到 body、不在 zone 内，但菜
        // 单项是真落点（提示「松开上传到 X」必须兑现，74
        // 审计假落点）：落在菜单项上同样接受并预选该层。
        const inCrumbMenu = !!el?.closest('.crumb-menu')
        if (!zone || !el || (!zone.contains(el) && !inCrumbMenu)) return
        if (inCrumbMenu) window.dispatchEvent(new CustomEvent('zy-crumb-menu-close'))
        // 批4：落点在文件夹行/卡片或面包屑段上 → 预选该文件夹
        // 为上传目标（选择框里仍可改、确认后才传）。
        const dropEl = el.closest<HTMLElement>('[data-drop-ref]')
        if (dropEl) {
          const dropRef = dropEl.getAttribute('data-drop-ref') ?? ''
          const dropName = dropEl.getAttribute('data-drop-name') ?? ''
          const cur = crumbsRef.current
          const crumbIdx = cur.findIndex((c) => c.ref === dropRef)
          const targetCrumbs =
            dropRef === mount.rootRef && dropName === '根目录'
              ? []
              : crumbIdx >= 0
                ? cur.slice(0, crumbIdx + 1)
                : [...cur, { name: dropName, ref: dropRef }]
          setPendingUploadTarget({ ref: dropRef, crumbs: targetCrumbs })
        } else {
          setPendingUploadTarget(null)
        }
        // 预选目标只在这里定：落点在文件夹上保留预选、落点
        // 不在则清掉回当前文件夹。别再无条件清一次——72 曾
        // 在这行把刚设的预选抹掉，目标框打开在当前文件夹、
        // 与拖放提示不一致，有传错文件夹的风险。
        setPendingPathsKind('files')
        setPendingPaths(paths)
      })
    } catch {
      unsubscribe = undefined
    }
    return () => {
      unsubscribe?.()
    }
  }, [dragEvent, mount.rootRef])

  // 批2 修饰点选：Shift 点选锚点到目标的范围（勾选集合 =
  // 范围），⌘/Ctrl 点选逐个增减勾选，普通单击照旧选中/
  // 取消并更新锚点。
  const handleRowClick = (n: Node, e: React.MouseEvent, isSelected: boolean) => {
    const key = nodeKey(n)
    if (e.shiftKey && anchorKeyRef.current) {
      const anchorIdx = visibleNodes.findIndex((x) => nodeKey(x) === anchorKeyRef.current)
      const targetIdx = visibleNodes.findIndex((x) => nodeKey(x) === key)
      if (anchorIdx >= 0 && targetIdx >= 0) {
        setChecked(new Set(rangeIndices(anchorIdx, targetIdx).map((i) => nodeKey(visibleNodes[i]))))
        setSelected(n)
        return
      }
    }
    if (e.metaKey || e.ctrlKey) {
      setChecked((prev) => {
        const next = new Set(prev)
        if (next.has(key)) next.delete(key)
        else next.add(key)
        return next
      })
      setSelected(n)
      anchorKeyRef.current = key
      return
    }
    anchorKeyRef.current = key
    setSelected(isSelected ? null : n)
  }
  const handleExtendSelect = (targetIdx: number) => {
    const anchorIdx = anchorKeyRef.current
      ? visibleNodes.findIndex((x) => nodeKey(x) === anchorKeyRef.current)
      : selected
        ? visibleNodes.findIndex((x) => nodeKey(x) === nodeKey(selected))
        : targetIdx
    if (anchorIdx < 0) return
    setChecked(new Set(rangeIndices(anchorIdx, targetIdx).map((i) => nodeKey(visibleNodes[i]))))
    setSelected(visibleNodes[targetIdx])
  }

  // 批2 Finder 键盘集（文件区内）：⌘A 全选当前列表（不选
  // 整页文字）、Delete/Backspace 删除走确认、Esc 清选中/
  // 勾选。输入框聚焦不劫持；弹窗/菜单/预览开着时按键归
  // 它们（Dialog 壳捕获阶段已先处理 Esc，这里再查一遍
  // 防 Delete 漏进弹窗后面的列表）。
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (isTypingTarget(e.target)) return
      const zone = zoneRef.current
      if (!zone || !zone.contains(e.target as Element)) return
      if (document.querySelector('.dialog-backdrop, [role="menu"], .preview-overlay')) return
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'a') {
        e.preventDefault()
        setChecked(new Set(visibleNodes.map((n) => nodeKey(n))))
      } else if (e.key === 'Delete' || e.key === 'Backspace') {
        const targets = checked.size > 0
          ? visibleNodes.filter((n) => checked.has(nodeKey(n)))
          : selected
            ? [selected]
            : []
        if (targets.length === 0) return
        e.preventDefault()
        resetDeleteClose()
        setDeleteTargets(targets)
      } else if (e.key === 'Escape') {
        if (checked.size === 0 && !selected) return
        e.preventDefault()
        setChecked(new Set())
        setSelected(null)
        anchorKeyRef.current = null
      }
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [visibleNodes, checked, selected, resetDeleteClose])

  // List and grid views share exactly the same props (same data,
  // same selection, same context menu, same open behaviour) — one
  // object so the two can't drift apart.
  const listProps = {
    nodes: visibleNodes,
    selectedId: selected ? nodeKey(selected) : null,
    checked,
    onSelect: (n: Node | null) => {
      setSelected(n)
      if (n) anchorKeyRef.current = nodeKey(n)
    },
    onRowClick: handleRowClick,
    onExtendSelect: handleExtendSelect,
    onToggleCheck: (n: Node) => {
      setChecked((prev) => {
        const next = new Set(prev)
        const k = nodeKey(n)
        if (next.has(k)) next.delete(k)
        else next.add(k)
        return next
      })
    },
    onOpen: openDir,
    onContextMenu: handleContextMenu,
    // v0.62.0 (M1): double-click / Enter / Space on a file —
    // audio plays in the music session (resume prompt when
    // applicable), everything else opens the fullscreen preview
    // as before. The explicit "预览" menu item and the
    // Inspector still call openOverlay directly.
    onPreview: (n: Node) => {
      if (tierOf(n) === 'audio') void playInPlayer(n)
      else openFileDefault(n)
    },
    // v0.62.0 (M1): the playing audio row + its ▶ button.
    dnd,
    playingRef: playingAudioRef,
    playing: playingAudio,
    onPlayAudio: (n: Node) => void playInPlayer(n),
  }

  // 本文件夹文件总大小（文件夹不计）：crumbs 行“共 X”用。
  const totalFileBytes = nodes.reduce((s, n) => (n.isDir ? s : s + Math.max(0, n.size)), 0)

  return (
    <div
      ref={zoneRef}
      className={`browser-layout${selected ? ' has-inspector' : ''}`}
      style={{ flex: 1, minHeight: 0, position: 'relative' }}
      onDragEnter={(e) => {
        // 内部拖拽移动不触发上传遮罩（批4）。
        if (e.dataTransfer.types.includes(ZY_DRAG_TYPE)) return
        e.preventDefault()
        // 弹窗/预览开着时不显上传遮罩（74：落下会被拒绝，
        // 不能先给「松开上传」的假提示）。
        if (document.querySelector('.dialog-backdrop, .preview-overlay')) return
        dragEvent('enter')
      }}
      onDragOver={(e) => {
        if (e.dataTransfer.types.includes(ZY_DRAG_TYPE)) return
        e.preventDefault()
        const modalOpen = !!document.querySelector('.dialog-backdrop, .preview-overlay')
        e.dataTransfer.dropEffect = !modalOpen && isDesktopShell() ? 'copy' : 'none'
      }}
      onDragLeave={(e) => {
        if (e.dataTransfer.types.includes(ZY_DRAG_TYPE)) return
        dragEvent('leave')
      }}
      onDrop={(e) => {
        e.preventDefault()
        if (e.dataTransfer.types.includes(ZY_DRAG_TYPE)) {
          clearDragState()
          return
        }
        dragEvent('drop')
        if (!isDesktopShell()) {
          // Plain browser: DOM File objects carry no local path, so
          // say so instead of pretending the drop worked.
          setUploadError('拖拽上传仅在 ZyDrive 桌面窗口中可用。在浏览器里打开时，请用桌面窗口拖拽上传。')
          return
        }
        // In the desktop window the real paths arrive via onFileDrop;
        // nothing to do here besides stopping the navigation.
      }}
    >
      <DropHighlight dragOver={dragOver} />
      <div
        className={`main-scroll main-scroll-file${checked.size > 0 ? ' has-bulkbar' : ''}`}
        style={{ flex: 1, minWidth: 0 }}
        onClick={(e) => {
          // Blank click hides the Inspector.
          if (e.target === e.currentTarget) closeInspector()
        }}
      >
        <div className="browser-sticky">
        <BrowserToolbar
          mount={mount}
          mounts={mounts}
          crumbs={crumbs}
          setCrumbs={navigate}
          filter={filter}
          setFilter={setFilter}
          nodes={nodes}
          visibleCount={visibleNodes.length}
          totalFileBytes={totalFileBytes}
          resetNewFolderClose={resetNewFolderClose}
          setNewFolderName={setNewFolderName}
          setNewFolderError={setNewFolderError}
          setNewFolderOpen={setNewFolderOpen}
          handlePickFiles={handlePickFiles}
          handlePickFolders={handlePickFolders}
          view={view}
          setView={setView}
          loading={loading}
          refreshing={refreshing}
          setRefreshing={setRefreshing}
          load={load}
          onSwitchMount={onSwitchMount}
          onMountsChanged={onMountsChanged}
          onToast={onToast}
          onOpenSearch={onOpenSearch}
          staleNote={
            // v0.73.67「正在更新」去重：顶栏只留项数统计，
            // 更新状态只在底部状态栏一处。唯一例外是警告语
            // 义——列表被截断只显示部分文件时顶栏仍整句可
            // 见（pill 不截断，title 带上次更新时间全文）；
            // 刷新失败仍是列表上方整行带重试。
            listingStale && !listingStale.failed && !error && listingStale.truncated
              ? '只显示了部分文件'
              : null
          }
          crumbDnd={crumbDnd}
          staleTitle={
            listingStale && !listingStale.failed && listingStale.truncated
              ? `正在更新… ${staleLabel(listingStale.savedAt)}，只显示了部分文件，刷新完成后显示全部`
              : null
          }
        />

        </div>

        {skipped.length > 0 && (
          <div className="error-box">
            以下文件没有上传：
            {skipped.map((s) => (
              <div key={s.path} style={{ wordBreak: 'break-all', marginTop: 4 }}>
                {s.path}：{s.reason}
              </div>
            ))}
          </div>
        )}
        {uploadError && (
          <div className="error-box">
            {uploadError}
            {failedPaths.length > 0 && (
              <div style={{ marginTop: 8 }}>
                <button className="btn btn-sm" onClick={() => void handleUpload(failedPaths, lastTargetRef ?? ref)}>
                  重试失败的 {failedPaths.length} 个文件
                </button>
              </div>
            )}
          </div>
        )}

        {/* v0.60.0: 继续观看 — above the file list, hidden
            entirely when there is nothing in progress. */}
        <ContinueWatching items={watchItems} onPlay={(item) => void handleWatchPlay(item)} />
        {playerStarting && <PlayerStartingPill />}

        {/* v0.73.65：更新中（未失败）已并入顶栏面包屑小字，
            这里只剩刷新失败整行——它带重试/重新授权动作，
            必须整行可见。 */}
        {listingStale?.failed && !error && (
          <div
            className="muted"
            role="status"
            style={{ display: 'flex', alignItems: 'center', gap: 8, flexWrap: 'wrap', fontSize: 12.5, margin: '4px 0 8px' }}
          >
            <span>
              {`刷新失败，先显示上次的列表（${staleLabel(listingStale.savedAt) || '时间未知'}）`}
              {listingStale.truncated && '，只显示了部分文件，刷新成功后显示全部'}
              {listingStale.reason && `。${listingStale.reason}`}
            </span>
            {onReauth &&
              (mount.status === 'auth_expired' || listingStale.reason?.includes('授权')) && (
                <button
                  className="btn-primary btn-sm"
                  style={{ width: 'fit-content' }}
                  onClick={() => onReauth(mount)}
                >
                  重新授权「{mount.displayName}」
                </button>
              )}
            <button className="btn btn-sm" style={{ width: 'fit-content' }} onClick={() => void load(true)}>
              重试
            </button>
          </div>
        )}
        {error ? (
          <div className="error-box">
            {error}
            {(mount.status === 'auth_expired' || error.includes('授权')) && (
              <div style={{ marginTop: 8 }}>「{mount.displayName}」的授权过期了，重新授权后就能继续浏览。</div>
            )}
            <div style={{ marginTop: 8, display: 'flex', gap: 8, flexWrap: 'wrap' }}>
              {(mount.status === 'auth_expired' || error.includes('授权')) && onReauth && (
                <button className="btn-primary btn-sm" style={{ width: 'fit-content' }} onClick={() => onReauth(mount)}>
                  重新授权「{mount.displayName}」
                </button>
              )}
              <button className="btn btn-sm" style={{ width: 'fit-content' }} disabled={retrying} onClick={() => void retryMount()}>
                {retrying ? '重试中…' : '重试'}
              </button>
            </div>
          </div>
        ) : loading ? (
          <div aria-label="正在加载文件列表">
            <div style={{ display: 'flex', gap: 8, marginBottom: 8 }}>
              <Skeleton height={12} width={120} />
              <Skeleton height={12} width={80} />
              <Skeleton height={12} width={100} />
            </div>
            <div style={{ display: 'grid', gap: 8 }}>
              {[0, 1, 2, 3, 4, 5].map((i) => (
                <div key={i} style={{ display: 'flex', gap: 12, alignItems: 'center' }}>
                  <Skeleton height={16} width={16} />
                  <Skeleton height={14} width={`${55 - i * 5}%`} />
                  <span style={{ flex: 1 }} />
                  <Skeleton height={14} width={64} />
                </div>
              ))}
            </div>
          </div>
        ) : filter.trim() !== '' && visibleNodes.length === 0 ? (
          <div className="empty">
            <h2>没有匹配“{filter.trim()}”的文件</h2>
            <p>换个关键词试试，或清空筛选看全部 {nodes.length} 项。</p>
            <button
              type="button"
              className="btn btn-sm"
              style={{ width: 'fit-content' }}
              onClick={() => setFilter('')}
            >
              清除筛选
            </button>
          </div>
        ) : view === 'grid' ? (
          <FileGrid
            {...listProps}
            sortKey={sortKey}
            sortDir={sortDir}
            onSort={handleSort}
            allChecked={allChecked}
            someChecked={someChecked}
            onToggleCheckAll={toggleCheckAll}
            mountID={mount.id}
            thumbRefreshEpoch={thumbRefreshEpoch}
            favoriteRefs={favoriteRefs}
            onToggleFavorite={(n) => void toggleFavorite(n)}
            onDownload={(n) => void handleBatchDownload([nodeKey(n)])}
            onUploadFiles={() => void handlePickFiles()}
          />
        ) : (
          <FileTable
            {...listProps}
            sortKey={sortKey}
            sortDir={sortDir}
            onSort={handleSort}
            allChecked={allChecked}
            someChecked={someChecked}
            onToggleCheckAll={toggleCheckAll}
            favoriteRefs={favoriteRefs}
            onToggleFavorite={(n) => void toggleFavorite(n)}
            onUploadFiles={() => void handlePickFiles()}
          />
        )}
        {/* v0.60.0: 断点续播提示 — bottom of the file list, above
            the App-level Now Playing strip (which lives outside
            FileBrowser). */}
        {resumePrompt && (
          <ResumePrompt
            info={resumePrompt}
            kind={isAudioFile(resumePrompt.name) ? 'audio' : 'video'}
            onResume={() => void handleResumePlay()}
            onRestart={() => void handleResumeRestart()}
            onDismiss={() => setResumePrompt(null)}
          />
        )}
      </div>
      {/* 批4 批量栏浮层：绝对定位覆盖列表底部，不占文档流，
          勾选出现/消失列表不跳动。 */}
      <BulkBar
        checked={checked}
        mount={mount}
        mounts={mounts}
        batchBusy={batchBusy}
        handleBatchDownload={handleBatchDownload}
        checkedRefs={checkedRefs}
        setCopyRefs={setCopyRefs}
        setCopyMount={setCopyMount}
        setMoveRefs={setMoveRefs}
        setMoveMount={setMoveMount}
        resetDeleteClose={resetDeleteClose}
        setDeleteTargets={setDeleteTargets}
        nodes={nodes}
        nodeKey={nodeKey}
        setChecked={setChecked}
      />
      {dropHint && (
        <div className={`drop-hint${dropHint.valid ? '' : ' drop-hint-invalid'}`} role="status">
          {dropHint.text}
        </div>
      )}
      {selected && (
        <Inspector
          node={selected}
          mount={mount}
          dirRef={ref}
          closing={inspectorClosing}
          onClose={closeInspector}
          autoLoadVersions={versionsAutoLoad}
          onVersionsAutoLoaded={() => setVersionsAutoLoad(false)}
          onChanged={() => void load(true)}
          onToast={onToast}
          onFullscreen={() => openOverlay(selected)}
          // v0.32.0: Inspector 头部星星，与列表星星同义切换。
          isFavorite={favoriteRefs.has(nodeKey(selected))}
          onToggleFavorite={() => void toggleFavorite(selected)}
          // Inspector 操作按钮（v0.15.0）：全部复用右键菜单的
          // handler。打开：文件夹进目录、文件开全屏预览。
          onOpen={() => {
            if (selected.isDir) openDir(selected)
            else openFileDefault(selected)
          }}
          onDownload={() => void handleBatchDownload([nodeKey(selected)])}
          // 没有别的网盘时不传 onCopyTo，按钮直接不出现——
          // 不支持的能力不出现，而不是灰掉点不动。
          onCopyTo={
            mounts.some((m) => m.id !== mount.id)
              ? () => {
                  setCopyRefs([nodeKey(selected)])
                  const others = mounts.filter((m) => m.id !== mount.id)
                  if (others.length > 0) setCopyMount(others[0])
                }
              : undefined
          }
        />
      )}
      {pendingDropMove && (
        <Dialog busy={batchBusy} onClose={() => setPendingDropMove(null)}>
          <div className="dialog" role="alertdialog" aria-modal="true" aria-label="目标已有同名文件">
            <h1>目标已有同名文件</h1>
            <p style={{ margin: '0 0 12px' }}>
              「{mount.displayName}」的「{pendingDropMove.targetName}」里已经有：
              {pendingDropMove.collisions.join('、')}。继续移动可能覆盖同名文件（各网盘行为不同），
              覆盖后找不回来。
            </p>
            <div className="dialog-actions">
              <button type="button" className="btn" disabled={batchBusy} onClick={() => setPendingDropMove(null)}>
                取消，不移动
              </button>
              <button
                type="button"
                className="btn-danger"
                disabled={batchBusy}
                onClick={() => {
                  const p = pendingDropMove
                  setPendingDropMove(null)
                  void doMove(p.refs, mount, p.targetRef, p.targetName)
                }}
              >
                继续移动
              </button>
            </div>
          </div>
        </Dialog>
      )}
      <TargetDialogs
        copyMount={copyMount}
        mounts={mounts}
        mount={mount}
        copyRefs={copyRefs}
        setCopyMount={setCopyMount}
        handleBatchCopyConfirm={handleBatchCopyConfirm}
        setCopyRefs={setCopyRefs}
        transferMount={transferMount}
        transferRefs={transferRefs}
        setTransferMount={setTransferMount}
        handleTransferConfirm={handleTransferConfirm}
        setTransferRefs={setTransferRefs}
        moveMount={moveMount}
        moveRefs={moveRefs}
        setMoveMount={setMoveMount}
        currentRef={ref}
        handleMoveConfirm={handleMoveConfirm}
        setMoveRefs={setMoveRefs}
      />
      {renameTarget && (
        <RenameDialog
          renameClosing={renameClosing}
          requestRenameClose={requestRenameClose}
          renameValue={renameValue}
          setRenameValue={setRenameValue}
          setRenameError={setRenameError}
          handleRenameConfirm={handleRenameConfirm}
          mount={mount}
          renameError={renameError}
          batchBusy={batchBusy}
        />
      )}
      {newFolderOpen && (
        <NewFolderDialog
          newFolderClosing={newFolderClosing}
          requestNewFolderClose={requestNewFolderClose}
          crumbs={crumbs}
          mount={mount}
          newFolderName={newFolderName}
          setNewFolderName={setNewFolderName}
          setNewFolderError={setNewFolderError}
          handleNewFolderConfirm={handleNewFolderConfirm}
          newFolderError={newFolderError}
          newFolderBusy={newFolderBusy}
        />
      )}
      {deleteTargets && deleteTargets.length > 0 && (
        <DeleteDialog
          deleteClosing={deleteClosing}
          requestDeleteClose={requestDeleteClose}
          deleteTargets={deleteTargets}
          mount={mount}
          batchBusy={batchBusy}
          handleDeleteConfirm={handleDeleteConfirm}
        />
      )}
      {imageHostTarget && (
        <ImageHostDialog
          imageHostTarget={imageHostTarget}
          setImageHostTarget={setImageHostTarget}
          imageHostBusy={imageHostBusy}
          imageHostError={imageHostError}
          imageHostURL={imageHostURL}
          onToast={onToast}
        />
      )}
      {ctxMenu && <ContextMenu x={ctxMenu.x} y={ctxMenu.y} items={menuItems(ctxMenu.nodes)} onClose={() => setCtxMenu(null)} />}
      {decryptTargets && (
        <GPGDecryptDialog
          mode="remote"
          mountId={mount.id}
          files={decryptTargets.map((n) => ({ ref: nodeKey(n), name: n.name }))}
          onClose={() => setDecryptTargets(null)}
          onToast={onToast}
          onDone={() => {
            const doneRefs = new Set(decryptTargets.map(nodeKey))
            setChecked((prev) => {
              const next = new Set(prev)
              doneRefs.forEach((r) => next.delete(r))
              return next
            })
          }}
        />
      )}
      {pendingPaths && (
        <UploadTargetDialog
          mount={mount}
          initialRef={pendingUploadTarget?.ref ?? ref}
          initialCrumbs={pendingUploadTarget?.crumbs}
          fileCount={pendingPaths.length}
          itemLabel={pendingPathsKind === 'folders' ? '文件夹' : undefined}
          onConfirm={(targetRef) => {
            const paths = pendingPaths
            const folders = pendingPathsKind === 'folders'
            setPendingPaths(null)
            setPendingUploadTarget(null)
            dragEvent('pickerDone')
            void handleUpload(paths, targetRef, folders ? { folders: true } : undefined)
          }}
          onCancel={() => {
            setPendingPaths(null)
            setPendingUploadTarget(null)
            dragEvent('pickerDone')
          }}
        />
      )}
      {/* Fullscreen preview overlay (v0.14.0): files only, in
          current-directory order; switching files also moves the
          Inspector selection. Guarded: if a refresh shrank the
          list under the overlay, it simply doesn't render. */}
      {overlayIdx !== null && overlayFiles[overlayIdx] && (
        <PreviewOverlay
          mount={mount}
          files={overlayFiles}
          index={overlayIdx}
          dirRef={ref}
          onNavigate={(i) => {
            setOverlayIdx(i)
            setSelected(overlayFiles[i])
          }}
          onClose={() => setOverlayIdx(null)}
          onToast={onToast}
          onOpenMpvGuide={onOpenMpvGuide}
          onPlayerStarted={onPlayerStarted}
        />
      )}
    </div>
  )
}
