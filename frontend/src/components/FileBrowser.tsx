// SPDX-License-Identifier: MIT
// FileBrowser — the browse page. Breadcrumbs + table, full width by
// default: the Inspector only mounts after the user clicks a file or
// folder, and hides on blank click / re-click / close. Double-click
// enters a folder without opening the Inspector.
//
// Drag-drop upload: the whole browse area is a drop zone. Real paths
// come from mygo-runtime onFileDrop (DOM File objects carry no path);
// the DOM drop handler only prevents the browser from navigating to
// the file, and in a plain browser it says honestly that drag upload
// needs the ZyDrive desktop window. Highlight + text use only the
// Drime tokens in tokens.css (pale green #f0fdf4 = the .file-table
// selected-row background, var(--brand) dashed border); progress
// lives in the TransferDock capsule (brand-green bar), which polls
// transfers() every 5s.
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { isMyGo, onFileDrop } from 'mygo-runtime'
import type { Cloud189Family, Mount, Node, PlayerResumeInfo, PlayerState, PlayerWatchItem, Transfer } from '../mygo'
import { events } from '../mygo'
import { api, friendlyError, isMpvMissingError, type UploadSkipped } from '../api/client'
import { formatSize, providerLabel } from '../lib/format'
import { Skeleton, useClosing } from './motion'
import ContextMenu, { type ContextMenuEntry } from './ContextMenu'
import FileTable, { type SortDir, type SortKey } from './FileTable'
import FileGrid from './FileGrid'
import Inspector from './Inspector'
import PreviewOverlay from './PreviewOverlay'
import ContinueWatching from './ContinueWatching'
import ResumePrompt from './ResumePrompt'
import type { ToastAction } from './Toasts'
import { revealLabel } from './PreviewPane'
import { isAudioFile, tierOf } from './previewShared'
import { buildFileContextMenuItems } from '../lib/contextMenu'
import { nameRuleHint, validateName } from '../lib/nameRules'
import { isVaultMountId } from '../lib/vault'
import UploadTargetDialog from './UploadTargetDialog'
import GPGDecryptDialog from './GPGDecryptDialog'
import { PlayerStartingPill, usePlayerStarting } from './PlayerStarting'
import { IconClose, IconCopy, IconDownload, IconGrid, IconList, IconMove, IconNewFolder, IconRefresh, IconTrash, IconUpload, IconUploadFolder } from './icons'

interface Crumb {
  name: string
  ref: string
}

// buildCrumbs — v0.43.0: rebuild the crumb stack for a directory
// from its (ref, display path). Path-based mounts get one crumb
// per path segment (so Back walks up the real hierarchy); Drive
// gets a single ID-addressed crumb (its refs are folder IDs,
// not paths, and its search results carry no parent path).
// Shared by the search-target effect and the browse-state
// restore, so both navigate identically.
function buildCrumbs(provider: string, dirRef: string, dirPath: string, dirName?: string): Crumb[] {
  if (!dirPath || dirPath === '/') return []
  const segments = dirPath.split('/').filter(Boolean)
  if (provider === 'drive') {
    return [{ name: dirName ?? segments[segments.length - 1] ?? '', ref: dirRef }]
  }
  const built: Crumb[] = []
  let acc = ''
  for (const seg of segments) {
    acc += `/${seg}`
    built.push({ name: seg, ref: acc })
  }
  return built
}

// Sorting preference (v0.15.0): stored per mount in localStorage
// (zydrive.sort.<mountId>), default name asc. A corrupt value
// falls back to the default — never crashes the page.
function readSortPref(mountId: string): { key: SortKey; dir: SortDir } {
  try {
    const raw = window.localStorage.getItem(`zydrive.sort.${mountId}`)
    if (raw) {
      const p = JSON.parse(raw) as { key?: unknown; dir?: unknown }
      if (p.key === 'name' || p.key === 'size' || p.key === 'modTime') {
        return { key: p.key, dir: p.dir === 'desc' ? 'desc' : 'asc' }
      }
    }
  } catch {
    // Corrupt value / storage blocked: fall through to default.
  }
  return { key: 'name', dir: 'asc' }
}

// sortNodes orders one directory listing: folders first (Finder
// habit), then each group sorted by the key. Sizes of folders
// count as 0 (their size is -1/unknown); modTime sorts by instant.
function sortNodes(nodes: Node[], key: SortKey, dir: SortDir): Node[] {
  const cmp = (a: Node, b: Node): number => {
    if (key === 'name') return a.name.localeCompare(b.name, 'zh')
    if (key === 'size') return Math.max(0, a.size) - Math.max(0, b.size)
    return new Date(a.modTime ?? '').getTime() - new Date(b.modTime ?? '').getTime()
  }
  const sign = dir === 'asc' ? 1 : -1
  const dirs = nodes.filter((n) => n.isDir).sort((a, b) => sign * cmp(a, b))
  const files = nodes.filter((n) => !n.isDir).sort((a, b) => sign * cmp(a, b))
  return [...dirs, ...files]
}

// ViewToggle — the list/grid segmented control (v0.13.0).
// Built in our own Drime tokens (see .view-toggle in tokens.css).
// The glyphs are flat-color-icons `list` / `grid` (v0.33.0,
// coloured — user decision: the whole header is colourful).
// The snippet's trailing info button is intentionally not built —
// there is nothing to explain about the toggle itself.
function ViewToggle({ view, onChange }: { view: 'list' | 'grid'; onChange: (v: 'list' | 'grid') => void }) {
  return (
    <div className="view-toggle" role="group" aria-label="视图切换">
      <button
        type="button"
        className={view === 'list' ? 'active' : ''}
        aria-pressed={view === 'list'}
        aria-label="列表视图"
        title="列表视图"
        onClick={() => onChange('list')}
      >
        <IconList size={16} />
      </button>
      <button
        type="button"
        className={view === 'grid' ? 'active' : ''}
        aria-pressed={view === 'grid'}
        aria-label="网格视图"
        title="网格视图"
        onClick={() => onChange('grid')}
      >
        <IconGrid size={16} />
      </button>
    </div>
  )
}

// SearchTarget — v0.25.0 #4: one search result to open, handed
// from App (which got the full palette result). dirRef is the List
// ref of the directory to open — a folder ID for Drive, a path for
// every other provider; dirPath is that directory's display path
// ("/" for the root); selectRef is the node to select once the
// directory loads (null when the hit IS the directory). nonce is a
// one-shot token: each pick gets a fresh one so the same file
// picked twice still navigates twice.
export interface SearchTarget {
  mountId: string
  dirRef: string
  dirPath: string
  dirName?: string
  selectRef?: string | null
  nonce: number
  // v0.32.0: open the selected file once its directory loads
  // (favorites / recents "打开") — previewable files open the
  // fullscreen overlay, the rest go to the system app.
  openFile?: boolean
}


// 189 空间切换（v0.72.18）：个人云 / 各家庭云在文件列表顶部
// 切换，不必先单独添加家庭云挂载。底层仍是每空间一个挂载
// （虚拟子挂载）：文件列表、容量、上传下载、同步任务天然
// 隔离，不动 provider；首次切到某家庭时自动建它的挂载，
// 之后直接切。已有家庭云独立挂载就是这里的家庭空间，兼容。
const cloud189FamiliesCache = new Map<string, Cloud189Family[]>()

function Cloud189SpaceSwitcher({
  mount,
  mounts,
  onSwitchMount,
  onMountsChanged,
  onToast,
}: {
  mount: Mount
  mounts: Mount[]
  onSwitchMount?: (m: Mount) => void
  onMountsChanged?: () => void
  onToast?: (message: string, tone?: 'ok' | 'error') => void
}) {
  const source = mount.familyCloud ? mounts.find((m) => m.id === mount.familySourceMountId) : mount
  const [families, setFamilies] = useState<Cloud189Family[] | null>(
    source ? (cloud189FamiliesCache.get(source.id) ?? null) : null,
  )
  const [busy, setBusy] = useState(false)
  useEffect(() => {
    if (!source || cloud189FamiliesCache.has(source.id)) return
    let cancelled = false
    api
      .listCloud189Families(source.id)
      .then((rows) => {
        cloud189FamiliesCache.set(source.id, rows)
        if (!cancelled) setFamilies(rows)
      })
      .catch(() => {
        // 没开通家庭云 / 会话失效：不显示切换器，不打扰浏览。
        if (!cancelled) setFamilies([])
      })
    return () => {
      cancelled = true
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [source?.id])
  if (!source || !families || families.length === 0) return null
  const current = mount.familyCloud
    ? (families.find((f) => f.mountId === mount.id)?.familyId ?? '')
    : 'personal'
  const switchTo = async (value: string) => {
    if (busy || value === current) return
    if (value === 'personal') {
      onSwitchMount?.(source)
      return
    }
    const fam = families.find((f) => f.familyId === value)
    if (!fam) return
    const existing = fam.mountId ? mounts.find((m) => m.id === fam.mountId) : undefined
    if (existing) {
      onSwitchMount?.(existing)
      return
    }
    setBusy(true)
    try {
      const created = await api.addCloud189FamilyMount(source.id, fam.familyId)
      cloud189FamiliesCache.delete(source.id)
      onMountsChanged?.()
      onSwitchMount?.(created)
    } catch (e) {
      onToast?.(friendlyError(e), 'error')
    } finally {
      setBusy(false)
    }
  }
  return (
    <select
      className="select"
      aria-label="切换个人云 / 家庭云"
      title="切换个人云 / 家庭云"
      style={{ width: 'auto', maxWidth: 200, flexShrink: 0 }}
      value={current}
      disabled={busy}
      onChange={(e) => void switchTo(e.target.value)}
    >
      <option value="personal">个人云</option>
      {families.map((f) => (
        <option key={f.familyId} value={f.familyId}>
          {f.name ? `家庭云·${f.name}` : '家庭云'}
        </option>
      ))}
    </select>
  )
}

export default function FileBrowser({
  mount,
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
}: {
  mount: Mount
  mounts: Mount[]
  onToast?: (message: string, tone?: 'ok' | 'error', action?: ToastAction) => void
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
  const [crumbs, setCrumbs] = useState<Crumb[]>([])
  const [nodes, setNodes] = useState<Node[]>([])
  const [loading, setLoading] = useState(true)
  // v0.54.0: 手动刷新是 quiet 的（不置 loading、不闪骨架），
  // 刷新按钮自己的转圈用这个状态，不再复用 loading。
  const [refreshing, setRefreshing] = useState(false)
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
  const [restoreDone, setRestoreDone] = useState(false)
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
      onToast?.(friendlyError(e), 'error')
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
    setBatchError(null)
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
      onToast?.(friendlyError(e), 'error')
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
  const [batchError, setBatchError] = useState<string | null>(null)
  const [copyMount, setCopyMount] = useState<Mount | null>(null)
  const [copyRefs, setCopyRefs] = useState<string[]>([])
  // v0.67.0 (Phase 7): 家庭云→个人云转存的目标框（UploadTargetDialog
  // 固定在对应的个人云挂载上，不能换盘）+ 正在转存的源。
  const [transferMount, setTransferMount] = useState<Mount | null>(null)
  const [transferRefs, setTransferRefs] = useState<string[]>([])
  // 右键菜单（v0.10.0）：菜单坐标 + 作用的目标（已选集合或单行）。
  const [ctxMenu, setCtxMenu] = useState<{ x: number; y: number; nodes: Node[] } | null>(null)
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

  const checkedRefs = () => [...checked]

  // refs 显式传入：右键菜单可能只作用于单行（不在已选集合
  // 里），只清掉实际操作过的那些，不动其余已选项。
  const handleBatchDownload = async (refsIn: string[]) => {
    if (refsIn.length === 0 || batchBusy) return
    // v0.72.10: 不可下载文件（Dropbox 只读共享）事前拦下并
    // 说明，其余照常下；全是不可下载时只提示不发请求。
    const blocked = refsIn.filter((r) => nodes.find((n) => nodeKey(n) === r)?.notDownloadable)
    const refs = refsIn.filter((r) => !blocked.includes(r))
    if (blocked.length > 0) {
      onToast?.(`${blocked.length} 个文件被设为不可下载，已跳过。`)
      if (refs.length === 0) return
    }
    setBatchBusy(true)
    setBatchError(null)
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
      setBatchError(friendlyError(e))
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
    setBatchError(null)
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
      setBatchError(friendlyError(e))
    } finally {
      setBatchBusy(false)
    }
  }

  // v0.67.0 (Phase 7): 家庭云→个人云服务端转存——一次一个文件/
  // 文件夹，不走本地下载；同名文件保留双方、永不覆盖（后端
  // dealWay 2）。成功走右上角 Toast，失败进 batchError
  // （行内 error-box）。目标文件夹在个人云里选。
  const handleTransferConfirm = async (targetRef: string) => {
    if (!transferMount || transferRefs.length === 0 || batchBusy) return
    const dst = transferMount
    const srcRef = transferRefs[0]
    const srcName = nodes.find((n) => nodeKey(n) === srcRef)?.name ?? srcRef
    setTransferMount(null)
    setTransferRefs([])
    setBatchBusy(true)
    setBatchError(null)
    try {
      await api.transferCloud189FamilyToPersonal(mount.id, srcRef, targetRef)
      onToast?.(`已把「${srcName}」转存到个人云「${dst.displayName}」。`)
    } catch (e) {
      setBatchError(friendlyError(e))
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
    const canPlayInPlayer = single ? tierOf(single) === 'video' || tierOf(single) === 'video-unplayable' : false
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
      canPlayAudio,
      canTransferToPersonal,
      canSystemOpen: !isVaultMountId(mount.id),
      canImageHost: !!mount.caps.supportsImageHost && !!single && !single.isDir && tierOf(single) === 'image',
      revealLabel: revealLabel(),
      actions: {
        open: () => {
          if (!single) return
          // v0.53.0：右键“打开”对文件开全屏预览，与双击一致；
          // “详情”仍只选中（见下面的 details）。
          if (single.isDir) openDir(single)
          else openOverlay(single)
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
          resetDeleteClose()
          setDeleteTargets(targets)
        },
        reveal: () => {
          if (single) void handleReveal(single)
        },
        systemOpen: () => {
          if (single) void handleSystemOpen(single)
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

  const handleReveal = async (n: Node) => {
    setBatchError(null)
    try {
      await api.revealInFinder(mount.id, nodeKey(n))
      // v0.13.0: this confirmation is a top-right toast now, not
      // an inline notice — the inline box pushed the file list down.
      onToast?.(`已在文件管理器中打开 ${n.name} 所在位置。`)
    } catch (e) {
      setBatchError(friendlyError(e))
    }
  }

  const handleSystemOpen = async (n: Node) => {
    setBatchError(null)
    try {
      await api.openWithSystemApp(mount.id, nodeKey(n))
      onToast?.(`已用系统应用打开 ${n.name}。`)
      // v0.32.0 最近文件：亲手打开算一条（失败静默，不打扰）。
      void api.recordRecent(mount.id, nodeKey(n), n.name, 'open', n.size, n.isDir).catch(() => {})
    } catch (e) {
      setBatchError(friendlyError(e))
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
    setBatchError(null)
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
    setBatchError(null)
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
      setBatchError(friendlyError(e))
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
    setBatchBusy(true)
    setBatchError(null)
    try {
      const res = await api.moveNodes(mount.id, refs, dst.id, targetRef)
      if (!res) throw new Error('移动没有返回结果。')
      const failed = res.failed?.length ? `；${res.failed.length} 个没移动：${res.failed.map((s) => `${s.path}（${s.reason}）`).join('、')}` : ''
      setChecked((prev) => {
        const next = new Set(prev)
        refs.forEach((r) => next.delete(r))
        return next
      })
      if (dst.id === mount.id) {
        // 同盘：Rename 已同步完成，刷新即可。
        onToast?.(`已移动 ${res.done?.length ?? 0} 个到 ${dst.displayName}${failed}。`, res.failed?.length ? 'error' : undefined)
        void load(true)
      } else {
        // 跨盘：文件在复制队列里跑，源文件由 worker 在各自复制
        // 成功后删除（复制失败的源文件绝不删）；现在不要 load()，
        // 列表里的源文件还真实存在，刷新后等收尾轮询处理。
        const queued = res.transfers?.length ?? 0
        onToast?.(
          `已把 ${queued} 个文件加入移动队列（${mount.displayName} → ${dst.displayName}），复制完成后自动删除源文件，进度见右下角传输胶囊${failed}。`,
        )
        startMoveCleanupPoll((res.transfers ?? []).filter((t): t is Transfer => !!t), refs)
      }
    } catch (e) {
      setBatchError(friendlyError(e))
    } finally {
      setBatchBusy(false)
    }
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
      const terminal = mine.filter((t) => t.status === 'completed' || t.status === 'failed' || t.status === 'cancelled')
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
    if (!quiet) setLoading(true)
    setError(null)
    try {
      const fresh = await api.browse(mount.id, ref)
      if (epoch !== loadQuietEpochRef.current) return
      setNodes(fresh)
    } catch (e) {
      if (epoch !== loadQuietEpochRef.current) return
      setNodes([])
      // v0.43.0: the remembered directory may have vanished
      // between restore and this load — re-validate; if the
      // backend now says the directory is gone, fall back to
      // the root instead of an error box for a folder that no
      // longer exists. Any other outcome keeps the error.
      if (ref !== mount.rootRef) {
        try {
          const st = await api.getBrowseState(mount.id)
          if (!st || !st.ref) {
            setCrumbs([])
            setError(null)
            return
          }
        } catch {
          // Re-validation itself failed: keep the error.
        }
      }
      setError(friendlyError(e))
    } finally {
      if (!quiet) setLoading(false)
    }
  }, [mount.id, ref])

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
      setNodes(fresh)
      setError(null)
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
        onToast?.('列表刷新失败，请手动刷新。', 'error')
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

  // Reset navigation when switching mounts.
  useEffect(() => {
    setCrumbs([])
    setSelected(null)
    setPendingSelectRef(null)
    setChecked(new Set())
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
  // read (dev shell, no mygo runtime) means root, never an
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
          setCrumbs(buildCrumbs(mount.provider, st.ref, st.path))
        }
      } catch {
        // No stored state / no backend: open at the root.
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
  // v0.32.0: openFile 标记时选中后直接打开文件（可预览的开
  // 全屏预览，其余走系统应用；文件夹则进入目录）。
  useEffect(() => {
    if (!pendingSelectRef || loading) return
    const hit = nodes.find((n) => nodeKey(n) === pendingSelectRef)
    const open = pendingSelectOpenRef.current
    pendingSelectOpenRef.current = false
    if (hit) {
      setSelected(hit)
      if (open) {
        if (hit.isDir) openDir(hit)
        else if (tierOf(hit) === 'system' || tierOf(hit) === 'video-unplayable') void handleSystemOpen(hit)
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

  // Background-refresh events (v0.22.0): Go forwards the EventBus
  // over the single "zydrive:app-event" mygo event
  // (cmd/desktop/mygo.go). Only the directory on screen reloads
  // (mount + ref must both match — ev.ref is absent when the ref
  // is the "" root, hence ?? ''); a refresh for another folder
  // never disturbs this view. browse.error toasts — it must not
  // setError, which would replace the still-usable cached listing
  // with the error box. Outside a mygo window (dev shell / plain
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
      // No mygo event source here; manual refresh stays.
    }
    return () => {
      off?.()
    }
  }, [mount.id, ref, loadQuiet, onToast])

  const openDir = (n: Node) => {
    setCrumbs([...crumbs, { name: n.name, ref: n.ref || n.path }])
  }

  // ---- Drag-drop upload ----
  const zoneRef = useRef<HTMLDivElement>(null)
  const dragCount = useRef(0)
  const pollTimer = useRef<ReturnType<typeof setTimeout> | null>(null)
  const [dragOver, setDragOver] = useState(false)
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

  // Unmount 时清掉两个轮询计时器（上传、跨盘移动收尾）。
  useEffect(
    () => () => {
      if (pollTimer.current) clearTimeout(pollTimer.current)
      if (movePollTimer.current) clearTimeout(movePollTimer.current)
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
        setUploadError(friendlyError(e))
        return
      }
      if (res.skipped.length > 0) setSkipped(res.skipped)
      const ids = new Set(res.transfers.map((t) => t.id))
      if (ids.size === 0) {
        return
      }
      // v0.52.0: 上传开始走右上角 Toast（通知类消息一律 Toast），
      // 不再用行内 notice-box 把列表往下顶；文件与文件夹两路文
      // 案统一，被默认排除规则跳过的只报数量，不逐条列出。
      const excludedNote = res.excluded > 0 ? `，跳过了 ${res.excluded} 个（默认排除规则）` : ''
      onToast?.(`已把 ${paths.length} 个${opts?.folders ? '文件夹' : '文件'}加入上传队列${excludedNote}。`)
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
        const terminal = mine.filter(
          (t) => t.status === 'completed' || t.status === 'failed' || t.status === 'cancelled',
        )
        const failed = mine.filter((t) => t.status === 'failed')
        if (mine.length > 0 && terminal.length >= mine.length) {
          if (failed.length > 0) {
            setFailedPaths(failed.map((t) => t.srcRef))
            setUploadError(`${failed.length} 个文件上传失败，可以只重试失败的文件。`)
          }
          void load(true)
          return
        }
        if (Date.now() - started > 30 * 60 * 1000) {
          // Give up watching (very large batch); the dock still
          // shows the transfers, and the user can refresh manually.
          void load(true)
          return
        }
        pollTimer.current = setTimeout(() => void tick(), 2000)
      }
      pollTimer.current = setTimeout(() => void tick(), 2000)
    },
    [mount.id, ref, load, onToast],
  )

  // 上传文件（v0.15.0）：原生文件选择器（mygo.Dialog.Open，
  // 经 DesktopService.PickFiles）。选中的路径走与拖拽完全相同
  // 的流程：先弹 UploadTargetDialog 选目标文件夹，再上传。
  // 取消选择返回空数组，什么都不发生；桌面窗口之外（浏览器、
  // dev shell）如实报错，绝不放一个点了没反应的假按钮。
  const handlePickFiles = async () => {
    if (!isMyGo()) {
      setUploadError('上传文件仅在 ZyDrive 桌面窗口中可用。在浏览器里打开时，请用桌面窗口拖拽上传。')
      return
    }
    try {
      const paths = await api.pickFiles()
      if (paths.length > 0) {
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
    if (!isMyGo()) {
      setUploadError('上传文件夹仅在 ZyDrive 桌面窗口中可用。在浏览器里打开时，请用桌面窗口拖拽上传。')
      return
    }
    try {
      const paths = await api.pickFolders()
      if (paths.length > 0) {
        setPendingPathsKind('folders')
        setPendingPaths(paths)
      }
    } catch (e) {
      setUploadError(friendlyError(e))
    }
  }

  // mygo gives real local paths via onFileDrop; register only inside
  // the desktop window (guarded by isMyGo, registration failure
  // never breaks the page). The drop is accepted only when it lands
  // inside this browser area. A drop only opens the target picker —
  // nothing uploads until the user confirms a folder there.
  useEffect(() => {
    if (!isMyGo()) return
    let unsubscribe: (() => void) | undefined
    try {
      unsubscribe = onFileDrop(({ paths, x, y }) => {
        const zone = zoneRef.current
        const el = document.elementFromPoint(x, y)
        if (!zone || !el || !zone.contains(el)) return
        if (paths.length > 0) setPendingPaths(paths)
      })
    } catch {
      unsubscribe = undefined
    }
    return () => {
      unsubscribe?.()
    }
  }, [])

  // List and grid views share exactly the same props (same data,
  // same selection, same context menu, same open behaviour) — one
  // object so the two can't drift apart.
  const listProps = {
    nodes: visibleNodes,
    selectedId: selected ? nodeKey(selected) : null,
    checked,
    onSelect: setSelected,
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
      else openOverlay(n)
    },
    // v0.62.0 (M1): the playing audio row + its ▶ button.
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
        e.preventDefault()
        dragCount.current += 1
        setDragOver(true)
      }}
      onDragOver={(e) => {
        e.preventDefault()
        e.dataTransfer.dropEffect = isMyGo() ? 'copy' : 'none'
      }}
      onDragLeave={() => {
        dragCount.current = Math.max(0, dragCount.current - 1)
        if (dragCount.current === 0) setDragOver(false)
      }}
      onDrop={(e) => {
        e.preventDefault()
        dragCount.current = 0
        setDragOver(false)
        if (!isMyGo()) {
          // Plain browser: DOM File objects carry no local path, so
          // say so instead of pretending the drop worked.
          setUploadError('拖拽上传仅在 ZyDrive 桌面窗口中可用。在浏览器里打开时，请用桌面窗口拖拽上传。')
          return
        }
        // In the desktop window the real paths arrive via onFileDrop;
        // nothing to do here besides stopping the navigation.
      }}
    >
      {/* Drop highlight: transform/opacity only, no layout change.
          Pale green #f0fdf4 + brand-green dashed border are the
          existing .file-table selected-row / brand tokens. */}
      <div
        aria-hidden
        style={{
          position: 'absolute',
          inset: 8,
          zIndex: 5,
          pointerEvents: 'none',
          display: 'flex',
          alignItems: 'center',
          justifyContent: 'center',
          background: '#f0fdf4',
          border: '2px dashed var(--brand)',
          borderRadius: 'var(--radius)',
          opacity: dragOver ? 1 : 0,
          transform: dragOver ? 'scale(1)' : 'scale(0.98)',
          transition:
            'opacity 500ms cubic-bezier(0.22,1,0.36,1), transform 500ms cubic-bezier(0.22,1,0.36,1)',
        }}
      >
        <span style={{ fontSize: 14, fontWeight: 400, lineHeight: '20px', color: 'var(--ink)' }}>
          {isMyGo() ? '松开以选择上传文件夹' : '拖拽上传仅在 ZyDrive 桌面窗口中可用'}
        </span>
      </div>
      <div
        style={{ flex: 1, minWidth: 0, padding: 16, overflowY: 'auto' }}
        onClick={(e) => {
          // Blank click hides the Inspector.
          if (e.target === e.currentTarget) closeInspector()
        }}
      >
        <div className="crumbs browser-toolbar">
          {mount.provider === 'cloud189' && (
            <Cloud189SpaceSwitcher
              mount={mount}
              mounts={mounts}
              onSwitchMount={onSwitchMount}
              onMountsChanged={onMountsChanged}
              onToast={onToast}
            />
          )}
          <button onClick={() => setCrumbs([])} style={{ fontWeight: 400 }} title={mount.displayName}>
            {mount.displayName}
          </button>
          {crumbs.map((c, i) => (
            <span key={`${c.ref}-${i}`} className="crumb-item" style={{ display: 'flex', alignItems: 'center', gap: 4 }}>
              <span className="crumb-sep">/</span>
              <button onClick={() => setCrumbs(crumbs.slice(0, i + 1))} title={c.name}>{c.name}</button>
            </span>
          ))}
          <span style={{ flex: 1 }} />
          {/* v0.53.0：当前文件夹内筛选（只对已加载 nodes 按名字
              过滤，纯前端）。 */}
          <input
            className="input filter-input"
            placeholder="在当前文件夹筛选"
            value={filter}
            onChange={(e) => setFilter(e.target.value)}
            aria-label="在当前文件夹筛选"
          />
          {/* 本文件夹条目数 + 文件总大小：nodes 已加载，本地算，
              无后端成本。 */}
          <span className="muted" style={{ fontSize: 13, whiteSpace: 'nowrap' }}>
            {nodes.length} 项{totalFileBytes > 0 ? ` · 共 ${formatSize(totalFileBytes)}` : ''}
          </span>
          {/* v0.31.0：图标按钮（用户明确要求；Demo v8 头栏是文字
              按钮“新建文件夹 / 上传文件”，这里与原型不一致）。
              title 保证可发现性。v0.33.0：刷新按钮也改图标按钮，
              loading 态图标转圈、不写“刷新中…”文字。 */}
          <button
            className="icon-btn"
            title="新建文件夹"
            aria-label="新建文件夹"
            onClick={() => {
              resetNewFolderClose()
              setNewFolderName('')
              setNewFolderError(null)
              setNewFolderOpen(true)
            }}
          >
            <IconNewFolder size={18} />
          </button>
          <button className="icon-btn" title="上传文件" aria-label="上传文件" onClick={() => void handlePickFiles()}>
            <IconUpload size={18} />
          </button>
          {/* v0.53.0：上传文件与上传文件夹之间加 1px 竖分隔，
              减少点错（不改回文字按钮）。 */}
          <span className="crumb-v-div" aria-hidden />
          {/* v0.32.0 上传文件夹：文件夹+上箭头（与新建文件夹的
              文件夹+加号、上传文件的单独上箭头区分），顺序在上传
              文件之后；演示页同款图标。 */}
          <button className="icon-btn" title="上传文件夹" aria-label="上传文件夹" onClick={() => void handlePickFolders()}>
            <IconUploadFolder size={18} />
          </button>
          <ViewToggle view={view} onChange={setView} />
          <button
            className="icon-btn"
            title="刷新"
            aria-label="刷新"
            disabled={loading || refreshing}
            onClick={() => {
              if (refreshing) return
              setRefreshing(true)
              void load(true).finally(() => setRefreshing(false))
            }}
          >
            <span className={loading || refreshing ? 'spin' : undefined} style={{ display: 'inline-flex' }}>
              <IconRefresh size={18} />
            </span>
          </button>
        </div>

        {/* 批量操作栏（v0.15.0）：挪到表格上方、随滚动固定在主区
            顶部（Demo v8 .bulkbar 淡绿条），不再是灰色的
            notice-box。只在有勾选时出现；结果消息走右上角
            Toast（v0.31.0），不写进栏里、也不留在表格下方。
            v0.33.0：图标优先、全部彩色——下载 / 复制 / 移动 /
            删除 / 取消选择都是图标按钮（title 与 aria-label
            保留原文字）；移动是文件夹+右箭头徽章（图标库没有
            移动图标，见 icons.tsx 的 FolderBadge）。 */}
        {checked.size > 0 && (
          <div className="bulkbar">
            <span>已选 {checked.size} 个</span>
            <button className="icon-btn" title="下载到默认文件夹" aria-label="下载到默认文件夹" disabled={batchBusy} onClick={() => void handleBatchDownload(checkedRefs())}>
              <IconDownload size={18} />
            </button>
            {/* 没有别的网盘时不渲染“复制到…”——不支持的能力不
                出现，而不是灰掉点不动（与 Inspector 的 onCopyTo
                为空时不渲染一致）。 */}
            {mounts.some((m) => m.id !== mount.id) && (
              <button
                className="icon-btn"
                title="复制到…"
                aria-label="复制到…"
                disabled={batchBusy}
                onClick={() => {
                  const others = mounts.filter((m) => m.id !== mount.id)
                  if (others.length > 0) {
                    setCopyRefs(checkedRefs())
                    setCopyMount(others[0])
                  }
                }}
              >
                <IconCopy size={18} />
              </button>
            )}
            <button
              className="icon-btn"
              title="移动到…"
              aria-label="移动到…"
              disabled={batchBusy}
              onClick={() => {
                setMoveRefs(checkedRefs())
                setMoveMount(mount)
              }}
            >
              <IconMove size={18} />
            </button>
            {mount.caps.canDelete && (
              <button
                className="icon-btn"
                title="删除"
                aria-label="删除"
                disabled={batchBusy}
                onClick={() => {
                  resetDeleteClose()
                  setDeleteTargets([...checked].map((k) => nodes.find((x) => nodeKey(x) === k)).filter((x): x is Node => !!x))
                }}
              >
                <IconTrash size={18} />
              </button>
            )}
            <button className="icon-btn" title="取消选择" aria-label="取消选择" disabled={batchBusy} onClick={() => setChecked(new Set())}>
              <IconClose size={18} />
            </button>
          </div>
        )}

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

        {error ? (
          <div className="error-box">
            {error}
            {mount.status === 'auth_expired' && <div style={{ marginTop: 8 }}>授权过期了，重新授权后就能继续浏览。</div>}
            <div style={{ marginTop: 8 }}>
              <button className="btn btn-sm" disabled={retrying} onClick={() => void retryMount()}>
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
            <p>换个关键词试试，或清空筛选。</p>
          </div>
        ) : view === 'grid' ? (
          <FileGrid
            {...listProps}
            mountID={mount.id}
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
        {batchError && <div className="error-box" style={{ marginTop: 8, fontSize: 13 }}>{batchError}</div>}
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
            else openOverlay(selected)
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
      {copyMount && (
        <UploadTargetDialog
          mount={copyMount}
          mounts={mounts.filter((m) => m.id !== mount.id)}
          onMountChange={setCopyMount}
          initialRef={copyMount.rootRef}
          fileCount={copyRefs.length}
          title="复制到哪里？"
          confirmLabel="复制到这里"
          onConfirm={(targetRef) => void handleBatchCopyConfirm(targetRef)}
          onCancel={() => {
            setCopyMount(null)
            setCopyRefs([])
          }}
        />
      )}
      {/* v0.67.0 (Phase 7): 家庭云→个人云转存——目标框固定在
          对应的个人云挂载上（mounts 只传它一个，不能换盘），
          在个人云里选目标文件夹；同名文件保留双方、不覆盖。 */}
      {transferMount && (
        <UploadTargetDialog
          mount={transferMount}
          mounts={[transferMount]}
          onMountChange={setTransferMount}
          initialRef={transferMount.rootRef}
          fileCount={transferRefs.length}
          title="转存到个人云哪里？"
          confirmLabel="转存到这里"
          verb="转存"
          onConfirm={(targetRef) => void handleTransferConfirm(targetRef)}
          onCancel={() => {
            setTransferMount(null)
            setTransferRefs([])
          }}
        />
      )}
      {moveMount && (
        <UploadTargetDialog
          mount={moveMount}
          mounts={mounts}
          onMountChange={setMoveMount}
          initialRef={moveMount.id === mount.id ? ref : moveMount.rootRef}
          fileCount={moveRefs.length}
          title="移动到哪里？"
          confirmLabel="移动到这里"
          verb="移动"
          onConfirm={(targetRef) => void handleMoveConfirm(targetRef)}
          onCancel={() => {
            setMoveMount(null)
            setMoveRefs([])
          }}
        />
      )}
      {renameTarget && (
        <div className={`dialog-backdrop${renameClosing ? ' closing' : ''}`} onClick={requestRenameClose}>
          <div className={`dialog${renameClosing ? ' closing' : ''}`} onClick={(e) => e.stopPropagation()}>
            <h1>重命名</h1>
            <input
              autoFocus
              className="input"
              value={renameValue}
              onChange={(e) => {
                setRenameValue(e.target.value)
                setRenameError(null)
              }}
              onKeyDown={(e) => {
                if (e.key === 'Enter') void handleRenameConfirm()
              }}
              placeholder="新名字（只填文件名，不能含 /）"
              aria-label="新名字"
            />
            {nameRuleHint(mount.caps) && <p className="muted" style={{ margin: '8px 0 0', fontSize: 13 }}>{nameRuleHint(mount.caps)}</p>}
            {renameError && <div className="error-box" style={{ marginTop: 8 }}>{renameError}</div>}
            <div className="dialog-actions">
              <button className="btn" onClick={requestRenameClose}>取消</button>
              <button className="btn-primary" disabled={batchBusy || renameValue.trim().length === 0} onClick={() => void handleRenameConfirm()}>
                {batchBusy ? '重命名中…' : '确定'}
              </button>
            </div>
          </div>
        </div>
      )}
      {newFolderOpen && (
        <div className={`dialog-backdrop${newFolderClosing ? ' closing' : ''}`} onClick={requestNewFolderClose}>
          <div className={`dialog${newFolderClosing ? ' closing' : ''}`} onClick={(e) => e.stopPropagation()}>
            <h1>新建文件夹</h1>
            <p className="muted" style={{ margin: '0 0 12px' }}>
              在{crumbs.length > 0 ? `“${crumbs[crumbs.length - 1].name}”` : `“${mount.displayName}”根目录`}里新建。
            </p>
            <input
              autoFocus
              className="input"
              value={newFolderName}
              onChange={(e) => {
                setNewFolderName(e.target.value)
                setNewFolderError(null)
              }}
              onKeyDown={(e) => {
                if (e.key === 'Enter') void handleNewFolderConfirm()
              }}
              placeholder="文件夹名（不能含 /）"
              aria-label="文件夹名"
            />
            {nameRuleHint(mount.caps) && <p className="muted" style={{ margin: '8px 0 0', fontSize: 13 }}>{nameRuleHint(mount.caps)}</p>}
            {newFolderError && <div className="error-box" style={{ marginTop: 8 }}>{newFolderError}</div>}
            <div className="dialog-actions">
              <button className="btn" onClick={requestNewFolderClose}>取消</button>
              <button className="btn-primary" disabled={newFolderBusy || newFolderName.trim().length === 0} onClick={() => void handleNewFolderConfirm()}>
                {newFolderBusy ? '新建中…' : '确定'}
              </button>
            </div>
          </div>
        </div>
      )}
      {deleteTargets && (
        <div className={`dialog-backdrop${deleteClosing ? ' closing' : ''}`} onClick={requestDeleteClose}>
          <div className={`dialog${deleteClosing ? ' closing' : ''}`} onClick={(e) => e.stopPropagation()}>
            <h1>{deleteTargets.length === 1 ? `删除“${deleteTargets[0].name}”？` : `删除 ${deleteTargets.length} 个文件？`}</h1>
            <p className="muted" style={{ margin: '0 0 8px', wordBreak: 'break-all' }}>
              {deleteTargets.slice(0, 5).map((n) => n.name).join('、')}
              {deleteTargets.length > 5 ? ` 等 ${deleteTargets.length} 个` : ''}
            </p>
            <p style={{ margin: '0 0 12px' }}>
              {mount.caps.deleteToTrash
                ? '将移入回收站，可在网盘回收站恢复。'
                : '将永久删除，无法恢复。'}
            </p>
            <div className="dialog-actions">
              <button className="btn" onClick={requestDeleteClose}>取消</button>
              <button className="btn-danger" disabled={batchBusy} onClick={() => void handleDeleteConfirm()}>
                {batchBusy ? '删除中…' : '删除'}
              </button>
            </div>
          </div>
        </div>
      )}
      {imageHostTarget && (
        <div className="dialog-backdrop" onClick={() => setImageHostTarget(null)}>
          <div className="dialog" onClick={(e) => e.stopPropagation()}>
            <h1>图床直链</h1>
            <p className="muted" style={{ margin: '0 0 10px', fontSize: 13 }}>
              {imageHostTarget.name} 已设为任何人可查看，拿到链接的人都能打开这张图；不用时可在详情里撤销分享。
            </p>
            {imageHostBusy && <p className="muted">生成中…</p>}
            {imageHostError && <div className="error-box">{imageHostError}</div>}
            {imageHostURL &&
              [
                { label: '直链', value: imageHostURL },
                { label: 'Markdown', value: `![${imageHostTarget.name}](${imageHostURL})` },
                { label: 'HTML', value: `<img src="${imageHostURL}" alt="${imageHostTarget.name}">` },
              ].map((row) => (
                <div key={row.label} style={{ display: 'flex', gap: 8, alignItems: 'center', marginBottom: 8 }}>
                  <span style={{ width: 72, flex: 'none', fontSize: 13 }}>{row.label}</span>
                  <input className="input" readOnly value={row.value} onFocus={(e) => e.target.select()} style={{ flex: 1 }} />
                  <button
                    className="btn btn-sm"
                    onClick={() => {
                      void navigator.clipboard.writeText(row.value).then(
                        () => onToast?.(`已复制${row.label}。`),
                        () => onToast?.('复制失败，请手动选中复制。'),
                      )
                    }}
                  >
                    复制
                  </button>
                </div>
              ))}
            <div className="dialog-actions">
              <button className="btn" onClick={() => setImageHostTarget(null)}>关闭</button>
            </div>
          </div>
        </div>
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
          initialRef={ref}
          fileCount={pendingPaths.length}
          itemLabel={pendingPathsKind === 'folders' ? '文件夹' : undefined}
          onConfirm={(targetRef) => {
            const paths = pendingPaths
            const folders = pendingPathsKind === 'folders'
            setPendingPaths(null)
            void handleUpload(paths, targetRef, folders ? { folders: true } : undefined)
          }}
          onCancel={() => setPendingPaths(null)}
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
