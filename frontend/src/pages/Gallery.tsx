// SPDX-License-Identifier: MIT
// Gallery page （画廊， user decision 2026-12-26 after the
// ZFile comparison): an independent page where whole drives or
// folders are picked as sources and managed in one place —
// not a file-list view mode, never switched by image ratio.
// Photos and videos from every enabled source stream together
// newest-first, grouped by month, masonry or equal-height
// grid. Thumbnails come from the unified backend service
// (native provider API / locally generated / placeholder) and
// are only requested for cards near the viewport. Videos open
// in the external player (default-player logic shared with
// the file list); images open in the fullscreen preview with
// left/right limited to the current filter. Right-click menu,
// multi-select and download match the file list. Vaults never
// appear as sources.
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import type { ExternalPlayer, GalleryItem, GallerySource, GalleryThumbResult, Mount, Node } from '../mygo'
import { events } from '../mygo'
import { api, friendlyError } from '../api/client'
import { formatDurationSecs, formatSize, formatTime, providerLabel } from '../lib/format'
import {
  cardAspect,
  createThumbQueue,
  clampColumns,
  filterChips,
  galleryEmptyState,
  groupByMonth,
  parentRefOf,
  placeholderLabel,
  sourceColor,
  sourceLabel,
  thumbModeLabel,
  thumbNeedsUpgrade,
  thumbRequestWidth,
  thumbTier,
  type GalleryLayout,
  type ThumbQueueHandle,
} from '../lib/gallery'
import { buildFileContextMenuItems, type OpenWithMenuApp } from '../lib/contextMenu'
import { openInExternalPlayer, startOpenWithApp, startReveal } from '../lib/openActions'
import { decideVideoOpen } from '../lib/playerDefaults'
import { isVideoFileName } from '../lib/videoExt'
import type { LocateTarget } from '../lib/locate'
import ContextMenu, { type ContextMenuEntry } from '../components/ContextMenu'
import PreviewOverlay from '../components/PreviewOverlay'
import UploadTargetDialog from '../components/UploadTargetDialog'
import { InspectorBasicInfo, InspectorDetails } from '../components/InspectorInfo'
import { Skeleton } from '../components/motion'
import { BrandLogo, FileTypeIcon, IconChevronDown, IconClose, IconGrid, IconImageLine, IconPlay, IconRefresh } from '../components/icons'
import type { ToastFn } from '../components/Toasts'

const PAGE_SIZE = 300

// Providers with an official thumbnail API (mirrors the
// backend's galleryThumbModeOf; the source card itself reads
// the backend's answer — this copy only labels the add-source
// dialog before a source exists).
const NATIVE_THUMB_PROVIDERS = new Set([
  'onedrive', 'drive', 'dropbox', 'drime', 'cloud189', 'box', 'pcloud',
])

function itemKey(it: GalleryItem): string {
  return `${it.sourceId}\n${it.ref}`
}

function toNode(it: GalleryItem): Node {
  return {
    ref: it.ref,
    path: it.path,
    name: it.name,
    isDir: false,
    size: it.size,
    modTime: it.modTime,
  } as Node
}

export default function GalleryPage({
  mounts,
  onToast,
  onLocate,
}: {
  mounts: Mount[]
  onToast: ToastFn
  onLocate: (item: LocateTarget, openFile: boolean) => void
}) {
  const [sources, setSources] = useState<GallerySource[] | null>(null)
  const [items, setItems] = useState<GalleryItem[]>([])
  const [total, setTotal] = useState(0)
  const [filter, setFilter] = useState('')
  const [layout, setLayout] = useState<GalleryLayout>('masonry')
  // 展示视频 switch (persisted in settings, default on): off
  // leaves only photos in the stream; counts follow.
  const [showVideos, setShowVideos] = useState<boolean | null>(null)
  const [columns, setColumns] = useState(4)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<string | null>(null)
  const [checked, setChecked] = useState<Set<string>>(new Set())
  const [ctxMenu, setCtxMenu] = useState<{ x: number; y: number; targets: GalleryItem[] } | null>(null)
  const [overlayIdx, setOverlayIdx] = useState<number | null>(null)
  const [addOpen, setAddOpen] = useState(false)
  const [removeSource, setRemoveSource] = useState<GallerySource | null>(null)
  const [deleteTargets, setDeleteTargets] = useState<GalleryItem[] | null>(null)
  const [renameTarget, setRenameTarget] = useState<GalleryItem | null>(null)
  const [renameValue, setRenameValue] = useState('')
  const [detailsTarget, setDetailsTarget] = useState<GalleryItem | null>(null)
  const [copyState, setCopyState] = useState<{ targets: GalleryItem[]; mount: Mount } | null>(null)
  const [moveState, setMoveState] = useState<{ targets: GalleryItem[]; mount: Mount } | null>(null)
  const [busy, setBusy] = useState(false)
  const [externalPlayers, setExternalPlayers] = useState<ExternalPlayer[] | null>(null)
  const [openWithApps, setOpenWithApps] = useState<OpenWithMenuApp[] | null>(null)
  const [favorite, setFavorite] = useState(false)
  const playerReadyRef = useRef<Promise<{ players: ExternalPlayer[]; defaultPlayer: string }> | null>(null)
  const extInFlight = useRef<Set<string>>(new Set())
  const openWithCache = useRef<Map<string, OpenWithMenuApp[]>>(new Map())

  const mountOf = useCallback(
    (mountId: string) => mounts.find((m) => m.id === mountId),
    [mounts],
  )
  const sourceOf = useCallback(
    (sourceId: string) => (sources ?? []).find((s) => s.id === sourceId),
    [sources],
  )

  const loadSources = useCallback(async () => {
    const rows = await api.listGallerySources()
    setSources(rows)
    return rows
  }, [])

  const loadItems = useCallback(async (sourceId: string, offset: number, videos = true) => {
    const page = await api.listGalleryItems(sourceId, PAGE_SIZE, offset, videos)
    setTotal(page.total)
    setItems((prev) => (offset === 0 ? page.items : [...prev, ...page.items]))
    return page
  }, [])

  const reload = useCallback(async () => {
    setError(null)
    try {
      const videos = showVideos ?? (await api.getSettings().then((st) => st.galleryShowVideos ?? true).catch(() => true))
      if (showVideos === null) setShowVideos(videos)
      await loadSources()
      await loadItems(filter, 0, videos)
    } catch (e) {
      console.error('[gallery] load failed', e)
      setError(friendlyError(e))
    } finally {
      setLoading(false)
    }
  }, [filter, loadItems, loadSources, showVideos])

  useEffect(() => {
    setLoading(true)
    void reload()
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [filter])

  // Freshness: entering the gallery background-rescans
  // sources not scanned in 30 minutes. The old index shows
  // first; a changed source refreshes via gallery.scan-done.
  useEffect(() => {
    void api.maybeRefreshGallerySources().catch(() => {})
  }, [])

  // A finished scan refreshes sources + stream in place; the
  // Toast itself is App-level (visible after navigating away).
  useEffect(() => {
    let off: (() => void) | undefined
    try {
      off = events.zydriveAppEvent.on((ev) => {
        if (ev.type === 'gallery.scan-done' || ev.type === 'gallery.scan-failed') {
          void loadSources().catch(() => {})
          void loadItems(filter, 0, showVideos ?? true).catch(() => {})
        }
      })
    } catch {
      // No event source outside the desktop window.
    }
    return () => off?.()
  }, [filter, loadItems, loadSources, showVideos])

  // External players + default setting, awaited before any
  // video-open decision (same discipline as the file list).
  useEffect(() => {
    let cancelled = false
    const ready = Promise.all([
      api.listExternalPlayers().catch(() => [] as ExternalPlayer[]),
      api.getSettings().then((st) => st.defaultPlayer ?? '').catch(() => ''),
    ]).then(([players, def]) => {
      if (!cancelled) setExternalPlayers(players)
      return { players, defaultPlayer: def }
    })
    playerReadyRef.current = ready
    return () => {
      cancelled = true
    }
  }, [])

  const openVideo = useCallback(
    async (it: GalleryItem) => {
      const ready = playerReadyRef.current ?? { players: [] as ExternalPlayer[], defaultPlayer: '' }
      const { players, defaultPlayer } = await ready
      const decision = decideVideoOpen({
        defaultPlayer, players, isVault: false, fileName: it.name,
      })
      if (decision.kind === 'external') {
        if (decision.note) onToast(decision.note)
        const player = players.find((pl) => pl.id === decision.player.id)
        if (player) void openExternal(it, player)
        return
      }
      onToast(
        decision.reason === 'quicktime-format'
          ? 'QuickTime Player 打不开这个格式，已用内置播放器播放。'
          : '没有检测到外部播放器，已用内置播放器播放。装好 Movist Pro / Infuse / IINA / VLC 后会自动改用它。',
      )
      try {
        await api.playerPlay(it.mountId, it.ref, parentRefOf(it.ref), false)
      } catch (e) {
        onToast(friendlyError(e), 'error')
      }
    },
    // openExternal is stable enough via refs; see below.
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [onToast],
  )

  const openExternal = useCallback(
    async (it: GalleryItem, player: ExternalPlayer) => {
      const key = itemKey(it)
      if (extInFlight.current.has(key)) return
      extInFlight.current.add(key)
      try {
        const ok = await openInExternalPlayer(
          onToast, it.mountId, it.ref, parentRefOf(it.ref), it.name, player,
        )
        if (ok) {
          void api.recordRecent(it.mountId, it.ref, it.name, 'open', it.size, false).catch(() => {})
        }
      } finally {
        extInFlight.current.delete(key)
      }
    },
    [onToast],
  )

  const openItem = useCallback(
    (it: GalleryItem) => {
      if (it.kind === 'video') {
        void openVideo(it)
        return
      }
      const i = items.findIndex((x) => itemKey(x) === itemKey(it))
      if (i >= 0) setOverlayIdx(i)
    },
    [items, openVideo],
  )

  // ---- source management ----

  const toggleSource = async (source: GallerySource) => {
    try {
      await api.setGallerySourceEnabled(source.id, !source.enabled)
      await loadSources()
      await loadItems(filter, 0, showVideos ?? true)
    } catch (e) {
      onToast(friendlyError(e), 'error')
    }
  }

  const rescanSource = async (source: GallerySource) => {
    try {
      await api.rescanGallerySource(source.id)
      onToast(`正在重新扫描「${sourceLabel(source)}」…`, 'loading', undefined, `gallery:gallery:${source.id}`)
      await loadSources()
    } catch (e) {
      onToast(friendlyError(e), 'error')
    }
  }

  const toggleShowVideos = async (next: boolean) => {
    setShowVideos(next)
    setChecked(new Set())
    try {
      const st = await api.getSettings()
      await api.saveSettings({ ...st, galleryShowVideos: next })
    } catch (e) {
      onToast(friendlyError(e), 'error')
    }
    await loadItems(filter, 0, next).catch(() => {})
  }

  const rescanAll = async () => {
    const enabled = (sources ?? []).filter((s) => s.enabled)
    if (enabled.length === 0) {
      onToast('还没有显示中的来源，先添加来源或打开来源开关。')
      return
    }
    try {
      await api.rescanGallerySource('')
      onToast('正在重新扫描全部来源…', 'loading')
      await loadSources()
    } catch (e) {
      onToast(friendlyError(e), 'error')
    }
  }

  const enableAllSources = async () => {
    try {
      for (const s of sources ?? []) {
        if (!s.enabled) await api.setGallerySourceEnabled(s.id, true)
      }
      await loadSources()
      await loadItems(filter, 0, showVideos ?? true)
    } catch (e) {
      onToast(friendlyError(e), 'error')
    }
  }

  const confirmRemoveSource = async () => {
    if (!removeSource || busy) return
    setBusy(true)
    try {
      await api.removeGallerySource(removeSource.id)
      onToast(`已移除画廊来源「${sourceLabel(removeSource)}」，网盘里的文件没动。`)
      setRemoveSource(null)
      if (filter === removeSource.id) setFilter('')
      await loadSources()
      await loadItems(filter === removeSource.id ? '' : filter, 0, showVideos ?? true)
    } catch (e) {
      onToast(friendlyError(e), 'error')
    } finally {
      setBusy(false)
    }
  }

  // ---- file actions (shared with the file list) ----

  const groupByMount = (targets: GalleryItem[]) => {
    const groups = new Map<string, GalleryItem[]>()
    for (const it of targets) {
      const arr = groups.get(it.mountId) ?? []
      arr.push(it)
      groups.set(it.mountId, arr)
    }
    return [...groups.entries()]
  }

  const rescanAffected = (targets: GalleryItem[]) => {
    const ids = [...new Set(targets.map((t) => t.sourceId))]
    for (const id of ids) void api.rescanGallerySource(id).catch(() => {})
  }

  const downloadTargets = async (targets: GalleryItem[]) => {
    if (busy || targets.length === 0) return
    setBusy(true)
    try {
      const settings = await api.getSettings()
      const dir = settings.downloadDir?.trim()
      if (!dir) {
        onToast('还没有设置默认下载文件夹：先去设置 → 通用里填一个，下载会下到那里。')
        return
      }
      let queued = 0
      const skipped: string[] = []
      for (const [mountId, group] of groupByMount(targets)) {
        const res = await api.batchDownload(mountId, group.map((t) => t.ref), dir)
        queued += res?.transfers?.length ?? 0
        for (const s of res?.skipped ?? []) skipped.push(`${s.path}（${s.reason}）`)
      }
      onToast(
        `已把 ${queued} 个文件加入下载队列，进度见右下角传输胶囊${skipped.length ? `；${skipped.length} 个没下：${skipped.join('、')}` : ''}。`,
      )
      setChecked(new Set())
    } catch (e) {
      onToast(friendlyError(e), 'error')
    } finally {
      setBusy(false)
    }
  }

  const confirmDelete = async () => {
    if (!deleteTargets || busy) return
    const targets = deleteTargets
    setBusy(true)
    try {
      for (const [mountId, group] of groupByMount(targets)) {
        await api.deleteNodes(mountId, group.map((t) => t.ref))
      }
      onToast(`已删除 ${targets.length} 个文件。`)
      setDeleteTargets(null)
      setChecked(new Set())
      setItems((prev) => prev.filter((x) => !targets.some((t) => itemKey(t) === itemKey(x))))
      setTotal((n) => Math.max(0, n - targets.length))
      rescanAffected(targets)
      void loadSources().catch(() => {})
    } catch (e) {
      onToast(friendlyError(e), 'error')
    } finally {
      setBusy(false)
    }
  }

  const confirmRename = async () => {
    if (!renameTarget || busy) return
    const name = renameValue.trim()
    if (!name || name === renameTarget.name) {
      setRenameTarget(null)
      return
    }
    setBusy(true)
    try {
      await api.renameNode(renameTarget.mountId, renameTarget.ref, name)
      onToast(`已重命名为 ${name}。`)
      setRenameTarget(null)
      rescanAffected([renameTarget])
    } catch (e) {
      onToast(friendlyError(e), 'error')
    } finally {
      setBusy(false)
    }
  }

  const copyConfirm = async (targetRef: string) => {
    if (!copyState || busy) return
    const { targets, mount: dst } = copyState
    setCopyState(null)
    setBusy(true)
    try {
      let queued = 0
      for (const [mountId, group] of groupByMount(targets)) {
        const res = await api.batchCopy(mountId, group.map((t) => t.ref), dst.id, targetRef)
        queued += res?.transfers?.length ?? 0
      }
      onToast(`已把 ${queued} 个文件加入复制队列（→ ${dst.displayName}），进度见右下角传输胶囊。`)
      setChecked(new Set())
    } catch (e) {
      onToast(friendlyError(e), 'error')
    } finally {
      setBusy(false)
    }
  }

  const moveConfirm = async (targetRef: string) => {
    if (!moveState || busy) return
    const { targets, mount: dst } = moveState
    setMoveState(null)
    setBusy(true)
    try {
      let done = 0
      let queued = 0
      for (const [mountId, group] of groupByMount(targets)) {
        const res = await api.moveNodes(mountId, group.map((t) => t.ref), dst.id, targetRef)
        done += res?.done?.length ?? 0
        queued += res?.transfers?.length ?? 0
      }
      onToast(
        queued > 0
          ? `已把 ${queued} 个文件加入移动队列（→ ${dst.displayName}），复制完成后自动删除源文件，进度见右下角传输胶囊。`
          : `已移动 ${done} 个文件到 ${dst.displayName}。`,
      )
      setChecked(new Set())
      rescanAffected(targets)
    } catch (e) {
      onToast(friendlyError(e), 'error')
    } finally {
      setBusy(false)
    }
  }

  const toggleFavorite = async (it: GalleryItem) => {
    try {
      if (favorite) {
        await api.unfavorite(it.mountId, it.ref)
        setFavorite(false)
        onToast('已取消收藏')
      } else {
        await api.favorite(it.mountId, it.ref)
        setFavorite(true)
        onToast('已收藏')
      }
    } catch (e) {
      onToast(friendlyError(e), 'error')
    }
  }

  // ---- context menu ----

  const handleContextMenu = (it: GalleryItem, e: React.MouseEvent) => {
    e.preventDefault()
    const targets = checked.has(itemKey(it))
      ? items.filter((x) => checked.has(itemKey(x)))
      : [it]
    setCtxMenu({ x: e.clientX, y: e.clientY, targets })
    const single = targets.length === 1 ? targets[0] : null
    if (single) {
      void api.isFavorite(single.mountId, single.ref).then(setFavorite).catch(() => setFavorite(false))
      if (!isVideoFileName(single.name)) {
        const ext = single.name.split('.').pop()?.toLowerCase() ?? ''
        const cached = openWithCache.current.get(ext)
        if (cached) {
          setOpenWithApps(cached)
        } else {
          setOpenWithApps(null)
          void api
            .listOpenWithApps(single.name)
            .then((apps) => {
              openWithCache.current.set(ext, apps)
              setOpenWithApps(apps)
            })
            .catch(() => setOpenWithApps([]))
        }
      }
    }
  }

  const menuItems = (targets: GalleryItem[]): ContextMenuEntry[] => {
    const single = targets.length === 1 ? targets[0] : null
    const mount = single ? mountOf(single.mountId) : mountOf(targets[0]?.mountId ?? '')
    const isVideo = single?.kind === 'video'
    return buildFileContextMenuItems({
      targets: targets.map((t) => ({ ref: t.ref, name: t.name, isDir: false })),
      favorite,
      canRename: !!mount?.caps.canRename,
      canDelete: !!mount?.caps.canDelete,
      supportsVersions: !!mount?.caps.supportsVersions,
      canPlayInPlayer: false,
      canPlayExternal: !!isVideo,
      canOpenWithApp: true,
      isVideo: !!isVideo,
      openWithApps,
      revealLabel: '在 Finder 中显示',
      externalPlayers: externalPlayers ?? [],
      externalPlayersReady: externalPlayers !== null,
      actions: {
        open: () => single && openItem(single),
        preview: () => {
          if (!single) return
          const i = items.findIndex((x) => itemKey(x) === itemKey(single))
          if (i >= 0) setOverlayIdx(i)
        },
        playInPlayer: () => {},
        openExternal: (playerID) => {
          const player = (externalPlayers ?? []).find((pl) => pl.id === playerID)
          if (single && player) void openExternal(single, player)
        },
        download: () => void downloadTargets(targets),
        copyTo: () => {
          const others = mounts.filter((m) => !m.id.startsWith('vault:'))
          if (others.length > 0) setCopyState({ targets, mount: others[0] })
        },
        moveTo: () => {
          const own = single ? mountOf(single.mountId) : mounts[0]
          if (own) setMoveState({ targets, mount: own })
        },
        rename: () => {
          if (!single) return
          setRenameTarget(single)
          setRenameValue(single.name)
        },
        toggleFavorite: () => single && void toggleFavorite(single),
        remove: () => setDeleteTargets(targets),
        reveal: () => single && void startReveal(onToast, single.mountId, single.ref, single.name),
        openWithApp: (app) =>
          single && void startOpenWithApp(onToast, single.mountId, single.ref, single.name, app),
        details: () => single && setDetailsTarget(single),
        versions: () => single && setDetailsTarget(single),
      },
    })
  }

  const toggleChecked = (it: GalleryItem) => {
    setChecked((prev) => {
      const next = new Set(prev)
      const key = itemKey(it)
      if (next.has(key)) next.delete(key)
      else next.add(key)
      return next
    })
  }

  const videosOn = showVideos ?? true
  const chips = useMemo(() => filterChips(sources ?? [], videosOn), [sources, videosOn])
  const groups = useMemo(() => groupByMonth(items), [items])
  const emptyState = galleryEmptyState(sources ?? [], total, filter)
  const enabledCount = (sources ?? []).filter((s) => s.enabled).length
  const streamTotal = chips[0]?.count ?? 0
  const scanLabel = (source: GallerySource) =>
    source.scanning
      ? source.scanningMode === 'delta'
        ? '增量更新中…'
        : source.scanningMode === 'full'
          ? '全量扫描中…'
          : '扫描中…'
      : source.lastScanAt
        ? `上次扫描 ${formatTime(source.lastScanAt)}${source.lastScanMode === 'delta' ? ' · 增量' : source.lastScanMode === 'full' ? ' · 全量' : ''}`
        : '还没扫描'

  return (
    <div className="gallery-page">
      <div className="gallery-head">
        <div>
          <h1 className="gallery-title">画廊</h1>
          {sources && (
            <div className="gallery-subtitle">
              {sources.length === 0 ? (
                '还没有来源'
              ) : (
                <>
                  <strong>{streamTotal.toLocaleString()} 张</strong>
                  {` · ${sources.length} 个来源`}
                  {enabledCount < sources.length ? `（${enabledCount} 个显示中）` : ''}
                  {!videosOn ? ' · 只看图片' : ''}
                </>
              )}
            </div>
          )}
        </div>
        <span style={{ flex: 1 }} />
        <label className="gallery-video-toggle" title="关掉后画廊里只显示图片，视频不进流">
          展示视频
          <button
            type="button"
            role="switch"
            aria-checked={videosOn}
            aria-label="展示视频"
            className={`gallery-switch${videosOn ? ' on' : ''}`}
            onClick={() => void toggleShowVideos(!videosOn)}
          >
            <span className="gallery-switch-knob" />
          </button>
        </label>
        <label className="gallery-columns">
          列数
          <input
            type="range"
            min={3}
            max={6}
            step={1}
            value={columns}
            aria-label="每行列数"
            onChange={(e) => setColumns(clampColumns(Number(e.target.value)))}
          />
          <span className="gallery-columns-value">{columns} 列</span>
        </label>
        <div className="gallery-segmented" role="group" aria-label="画廊布局">
          <button
            type="button"
            className={layout === 'masonry' ? 'active' : ''}
            aria-pressed={layout === 'masonry'}
            onClick={() => setLayout('masonry')}
          >
            <IconImageLine size={15} /> 瀑布流
          </button>
          <button
            type="button"
            className={layout === 'grid' ? 'active' : ''}
            aria-pressed={layout === 'grid'}
            onClick={() => setLayout('grid')}
          >
            <IconGrid size={15} /> 等高网格
          </button>
        </div>
        <button className="gallery-add-btn" onClick={() => setAddOpen(true)}>
          <span aria-hidden>+</span> 添加来源
        </button>
      </div>

      {sources && sources.length > 0 && (
        <>
          <div className="gallery-sources-head">
            <h2>画廊来源</h2>
            <span className="gallery-sources-desc">
              选网盘或网盘里的文件夹进来，在这里统一开关、移除、重新扫描
            </span>
            <span style={{ flex: 1 }} />
            <button className="gallery-ghost-btn" onClick={() => void rescanAll()}>
              <IconRefresh size={15} /> 重新扫描
            </button>
          </div>
          <div className="gallery-sources">
            {sources.map((source) => (
              <div key={source.id} className={`gallery-source${source.enabled ? '' : ' off'}`}>
                <div className="gallery-source-top">
                  <span className="gallery-source-icon">
                    <BrandLogo provider={(source.provider || 'local') as Mount['provider']} size={24} />
                  </span>
                  <div className="gallery-source-names">
                    <div className="gallery-source-name" title={sourceLabel(source)}>
                      {sourceLabel(source)}
                    </div>
                    <div className="gallery-source-path" title={`${source.mountName} ${source.path}`}>
                      {source.mountName} {source.path === '/' ? '/ 整个网盘' : source.path}
                    </div>
                  </div>
                  <button
                    className="gallery-source-remove"
                    title="移除来源（只删本地索引，不动网盘文件）"
                    aria-label={`移除来源 ${sourceLabel(source)}`}
                    onClick={() => setRemoveSource(source)}
                  >
                    <IconClose size={15} />
                  </button>
                </div>
                <div className="gallery-source-mid">
                  <span className="gallery-source-count">
                    {source.itemCount.toLocaleString()} 张
                    {source.videoCount > 0 && (
                      <span className="gallery-source-split">
                        （图片 {source.imageCount.toLocaleString()} · 视频 {source.videoCount.toLocaleString()}）
                      </span>
                    )}
                  </span>
                  <span className={`gallery-mode-pill ${source.thumbMode}`}>
                    {thumbModeLabel(source.thumbMode)}
                  </span>
                </div>
                <div className="gallery-source-foot">
                  <span>
                    {scanLabel(source)} · {source.enabled ? '显示中' : '已隐藏'}
                  </span>
                  <span style={{ flex: 1 }} />
                  <button
                    className="gallery-source-rescan"
                    disabled={source.scanning}
                    title="重新扫描这个来源"
                    onClick={() => void rescanSource(source)}
                  >
                    重扫
                  </button>
                  <button
                    type="button"
                    role="switch"
                    aria-checked={source.enabled}
                    aria-label={`在画廊显示「${sourceLabel(source)}」`}
                    title={source.enabled ? '在画廊显示' : '已隐藏'}
                    className={`gallery-switch${source.enabled ? ' on' : ''}`}
                    onClick={() => void toggleSource(source)}
                  >
                    <span className="gallery-switch-knob" />
                  </button>
                </div>
              </div>
            ))}
          </div>
        </>
      )}

      {sources && enabledCount > 0 && (
        <div className="gallery-chips" role="group" aria-label="按来源筛选">
          {chips.map((chip) => (
            <button
              key={chip.id || '__all__'}
              className={`gallery-chip${filter === chip.id ? ' active' : ''}`}
              aria-pressed={filter === chip.id}
              onClick={() => setFilter(chip.id)}
            >
              {chip.id && (
                <span className="gallery-chip-dot" style={{ background: sourceColor(chip.id) }} />
              )}
              {chip.label}
              <span className="gallery-chip-count">{chip.count.toLocaleString()}</span>
            </button>
          ))}
        </div>
      )}

      {checked.size > 0 && (
        <div className="gallery-selection-bar">
          <span>已选 {checked.size} 个</span>
          <button
            className="btn btn-sm"
            disabled={busy}
            onClick={() => void downloadTargets(items.filter((x) => checked.has(itemKey(x))))}
          >
            下载
          </button>
          <button
            className="btn btn-sm"
            disabled={busy}
            onClick={() => setDeleteTargets(items.filter((x) => checked.has(itemKey(x))))}
          >
            删除
          </button>
          <button className="btn btn-sm" onClick={() => setChecked(new Set())}>
            取消选择
          </button>
        </div>
      )}

      {loading && !sources ? (
        <div style={{ display: 'grid', gap: 8 }} aria-label="正在加载画廊">
          {[0, 1, 2].map((i) => (
            <Skeleton key={i} height={120} />
          ))}
        </div>
      ) : error ? (
        <div>
          <div className="error-box">{error}</div>
          <button className="btn" onClick={() => void reload()}>
            重试
          </button>
        </div>
      ) : emptyState === 'no-sources' ? (
        <div className="gallery-empty">
          <IconImageLine size={56} />
          <h2>画廊还是空的</h2>
          <p>
            把网盘或网盘里的文件夹添加为来源，所有图片就会汇到这里统一浏览。有原生缩略图的盘直接拉小图，没有的在本机生成并缓存。保险库不进画廊。
          </p>
          <div className="gallery-empty-actions">
            <button className="gallery-add-btn" onClick={() => setAddOpen(true)}>
              <span aria-hidden>+</span> 添加来源
            </button>
          </div>
        </div>
      ) : emptyState === 'all-off' ? (
        <div className="gallery-empty">
          <IconImageLine size={56} />
          <h2>来源都关掉了</h2>
          <p>已添加的来源都在上面，把开关打开就能看；也可以再添加新的网盘或文件夹进来。</p>
          <div className="gallery-empty-actions">
            <button className="gallery-ghost-btn" onClick={() => void enableAllSources()}>
              开启全部来源
            </button>
            <button className="gallery-add-btn" onClick={() => setAddOpen(true)}>
              <span aria-hidden>+</span> 添加来源
            </button>
          </div>
        </div>
      ) : emptyState ? (
        <div className="gallery-empty">
          <IconImageLine size={56} />
          <h2>{emptyState === 'filter-empty' ? '这个来源里还没有照片和视频' : '还没有照片和视频'}</h2>
          <p>来源扫描完成后，照片和视频会出现在这里；刚添加的来源可能还在扫描，看右上角进度。</p>
        </div>
      ) : (
        <>
          {groups.map((group) => (
            <section key={group.label} className="gallery-month-group">
              <h2 className="gallery-month">
                {group.label}
                <span className="gallery-month-count">{group.items.length} 张</span>
              </h2>
              <div
                className={layout === 'masonry' ? 'gallery-masonry' : 'gallery-grid'}
                style={{ columnCount: layout === 'masonry' ? columns : undefined, gridTemplateColumns: layout === 'grid' ? `repeat(${columns}, 1fr)` : undefined }}
              >
                {group.items.map((it) => (
                  <GalleryCard
                    key={`${itemKey(it)}\n${it.modTime}\n${it.size}`}
                    item={it}
                    layout={layout}
                    columns={columns}
                    sourceName={sourceOf(it.sourceId) ? sourceLabel(sourceOf(it.sourceId)!) : ''}
                    selected={checked.has(itemKey(it))}
                    onOpen={() => openItem(it)}
                    onToggleSelect={() => toggleChecked(it)}
                    onContextMenu={(e) => handleContextMenu(it, e)}
                  />
                ))}
              </div>
            </section>
          ))}
          {items.length < total && (
            <div style={{ textAlign: 'center', margin: '16px 0' }}>
              <button
                className="btn"
                disabled={busy}
                onClick={() => void loadItems(filter, items.length, videosOn)}
              >
                加载更多（已显示 {items.length} / {total}）
              </button>
            </div>
          )}
        </>
      )}


      {ctxMenu && (
        <ContextMenu
          x={ctxMenu.x}
          y={ctxMenu.y}
          items={menuItems(ctxMenu.targets)}
          onClose={() => setCtxMenu(null)}
        />
      )}

      {overlayIdx !== null && items[overlayIdx] && (
        <PreviewOverlay
          mount={mountOf(items[overlayIdx].mountId) ?? mounts[0]}
          fileMounts={items.map((it) => mountOf(it.mountId))}
          files={items.map(toNode)}
          index={overlayIdx}
          dirRef={parentRefOf(items[overlayIdx].ref)}
          onNavigate={setOverlayIdx}
          onClose={() => setOverlayIdx(null)}
          onToast={onToast}
          topbarExtra={
            sourceOf(items[overlayIdx].sourceId) ? (
              <>
                <span className="preview-gallery-pill">
                  <span
                    className="gallery-chip-dot"
                    style={{ background: sourceColor(items[overlayIdx].sourceId) }}
                  />
                  {sourceLabel(sourceOf(items[overlayIdx].sourceId)!)}
                </span>
                <span className="preview-gallery-pill">
                  {thumbModeLabel(sourceOf(items[overlayIdx].sourceId)!.thumbMode)}
                </span>
              </>
            ) : undefined
          }
        />
      )}

      {addOpen && (
        <AddSourceDialog
          mounts={mounts.filter((m) => !m.id.startsWith('vault:'))}
          existing={sources ?? []}
          onCancel={() => setAddOpen(false)}
          onConfirm={async (inputs) => {
            setAddOpen(false)
            try {
              await api.addGallerySources(inputs)
              onToast('来源已添加，正在后台扫描，进度看右上角。')
              await loadSources()
            } catch (e) {
              onToast(friendlyError(e), 'error')
            }
          }}
        />
      )}

      {removeSource && (
        <ConfirmDialog
          title="移除这个来源？"
          body={`「${sourceLabel(removeSource)}」会从画廊移除，本地索引一起删掉；网盘里的照片和视频不会动。`}
          confirmLabel="移除来源"
          busy={busy}
          onCancel={() => setRemoveSource(null)}
          onConfirm={() => void confirmRemoveSource()}
        />
      )}

      {deleteTargets && (
        <ConfirmDialog
          title={`删除这 ${deleteTargets.length} 个文件？`}
          body={
            deleteTargets.some((t) => mountOf(t.mountId)?.caps.deleteToTrash === false)
              ? '其中有网盘不支持回收站，删除后无法恢复。'
              : '文件会移到各自网盘的回收站，可以在回收站里恢复。'
          }
          confirmLabel="删除"
          danger
          busy={busy}
          onCancel={() => setDeleteTargets(null)}
          onConfirm={() => void confirmDelete()}
        />
      )}

      {renameTarget && (
        <div className="dialog-backdrop" onClick={() => setRenameTarget(null)}>
          <div className="dialog" onClick={(e) => e.stopPropagation()}>
            <h1>重命名</h1>
            <div className="field">
              <label>新名字</label>
              <input
                className="input"
                value={renameValue}
                autoFocus
                onChange={(e) => setRenameValue(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === 'Enter') void confirmRename()
                }}
              />
            </div>
            <div className="dialog-actions">
              <button className="btn" onClick={() => setRenameTarget(null)}>
                取消
              </button>
              <button className="btn-primary" disabled={busy} onClick={() => void confirmRename()}>
                重命名
              </button>
            </div>
          </div>
        </div>
      )}

      {detailsTarget && (
        <div className="dialog-backdrop" onClick={() => setDetailsTarget(null)}>
          <div className="dialog dialog-flex" onClick={(e) => e.stopPropagation()}>
            <h1 style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
              {detailsTarget.name}
            </h1>
            <div className="dialog-body">
              <InspectorBasicInfo
                node={toNode(detailsTarget)}
                mount={mountOf(detailsTarget.mountId) ?? null}
              />
              <InspectorDetails
                node={toNode(detailsTarget)}
                mount={mountOf(detailsTarget.mountId) ?? null}
                onToast={onToast}
              />
              <p className="muted" style={{ fontSize: 13 }}>
                来源：{sourceOf(detailsTarget.sourceId) ? sourceLabel(sourceOf(detailsTarget.sourceId)!) : '—'}
                {' · '}修改时间 {formatTime(detailsTarget.modTime)}
              </p>
            </div>
            <div className="dialog-actions">
              <button
                className="btn"
                onClick={() => {
                  const it = detailsTarget
                  setDetailsTarget(null)
                  onLocate({ mountId: it.mountId, ref: it.ref, path: it.path, isDir: false }, false)
                }}
              >
                所在位置
              </button>
              <button className="btn-primary" onClick={() => setDetailsTarget(null)}>
                关闭
              </button>
            </div>
          </div>
        </div>
      )}

      {copyState && (
        <UploadTargetDialog
          mount={copyState.mount}
          mounts={mounts.filter((m) => !m.id.startsWith('vault:'))}
          onMountChange={(m) => setCopyState({ ...copyState, mount: m })}
          initialRef={copyState.mount.rootRef}
          fileCount={copyState.targets.length}
          title="复制到哪里？"
          confirmLabel="复制到这里"
          verb="复制"
          onConfirm={(ref) => void copyConfirm(ref)}
          onCancel={() => setCopyState(null)}
        />
      )}
      {moveState && (
        <UploadTargetDialog
          mount={moveState.mount}
          mounts={mounts.filter((m) => !m.id.startsWith('vault:'))}
          onMountChange={(m) => setMoveState({ ...moveState, mount: m })}
          initialRef={moveState.mount.rootRef}
          fileCount={moveState.targets.length}
          title="移动到哪里？"
          confirmLabel="移动到这里"
          verb="移动"
          onConfirm={(ref) => void moveConfirm(ref)}
          onCancel={() => setMoveState(null)}
        />
      )}
    </div>
  )
}

// One queue for the whole page: at most 6 thumbnail RPCs in
// flight however fast the user scrolls (lib/gallery.ts).
const thumbQueue = createThumbQueue(6)

// GalleryCard: one photo/video. The thumbnail is requested
// only when the card nears the viewport; until then (and on
// placeholder answers) a labelled placeholder box holds the
// aspect ratio so the layout never jumps.
function GalleryCard({
  item,
  layout,
  columns,
  sourceName,
  selected,
  onOpen,
  onToggleSelect,
  onContextMenu,
}: {
  item: GalleryItem
  layout: GalleryLayout
  columns: number
  sourceName: string
  selected: boolean
  onOpen: () => void
  onToggleSelect: () => void
  onContextMenu: (e: React.MouseEvent) => void
}) {
  const ref = useRef<HTMLDivElement | null>(null)
  const [thumb, setThumb] = useState<{ url: string; generated: boolean } | 'placeholder' | null>(null)
  const [dims, setDims] = useState<{ w: number; h: number } | null>(
    item.width && item.height ? { w: item.width, h: item.height } : null,
  )
  // Tier the loaded thumbnail was fetched at (320/640/960);
  // growing the card into a higher tier re-fetches sharper.
  const loadedTierRef = useRef(0)

  useEffect(() => {
    const el = ref.current
    if (!el || thumb !== null) return
    let cancelled = false
    let handle: ThumbQueueHandle<GalleryThumbResult> | null = null
    const observer = new IntersectionObserver(
      (entries) => {
        const near = entries.some((en) => en.isIntersecting)
        if (!near) {
          // Scrolled past before the request started: drop it
          // from the queue so on-screen cards go first. It
          // re-queues if the card comes back.
          if (handle?.cancel()) handle = null
          return
        }
        if (handle) return
        // Measure the card when the request actually starts
        // (not when it queued): display width × DPR, so
        // Retina cards get 640/960-tier thumbnails instead of
        // an upscaled 320. Cards already loaded keep theirs —
        // a column/window change only affects new requests.
        let requestWidth = 320
        handle = thumbQueue.enqueue(() => {
          requestWidth = thumbRequestWidth(ref.current?.clientWidth ?? 0, window.devicePixelRatio)
          return api.galleryThumbnail(
            item.sourceId, item.mountId, item.ref, item.name, item.kind, item.size, item.modTime,
            requestWidth,
          )
        })
        handle.promise
          .then((res) => {
            if (cancelled) return
            if (res.placeholder || !res.url) setThumb('placeholder')
            else {
              loadedTierRef.current = thumbTier(requestWidth)
              setThumb({ url: res.url, generated: res.generated })
            }
            if (res.width && res.height) setDims({ w: res.width, h: res.height })
          })
          .catch((e) => {
            if (cancelled) return
            if (e instanceof Error && e.message === 'thumb-queue-cancelled') {
              handle = null
              return
            }
            setThumb('placeholder')
          })
      },
      { rootMargin: '400px' },
    )
    observer.observe(el)
    return () => {
      cancelled = true
      handle?.cancel()
      observer.disconnect()
    }
  }, [item, thumb])

  // Card grew (fewer columns / layout switch / wider
  // window) into a higher thumbnail tier: re-fetch sharper
  // through the same 6-concurrency queue, debounced so a
  // slider drag does not queue a fetch per step. The old
  // image stays on screen until the sharper one lands —
  // no placeholder flash, and a failed upgrade keeps it.
  useEffect(() => {
    if (!thumb || thumb === 'placeholder') return
    let cancelled = false
    let handle: ThumbQueueHandle<GalleryThumbResult> | null = null
    let timer = 0
    const schedule = () => {
      window.clearTimeout(timer)
      timer = window.setTimeout(check, 300)
    }
    const check = () => {
      const el = ref.current
      if (!el || cancelled) return
      if (!thumbNeedsUpgrade(loadedTierRef.current, el.clientWidth, window.devicePixelRatio)) return
      let requestWidth = 320
      handle = thumbQueue.enqueue(() => {
        requestWidth = thumbRequestWidth(ref.current?.clientWidth ?? 0, window.devicePixelRatio)
        return api.galleryThumbnail(
          item.sourceId, item.mountId, item.ref, item.name, item.kind, item.size, item.modTime,
          requestWidth,
        )
      })
      handle.promise
        .then((res) => {
          if (cancelled || res.placeholder || !res.url) return
          loadedTierRef.current = thumbTier(requestWidth)
          setThumb({ url: res.url, generated: res.generated })
          if (res.width && res.height) setDims({ w: res.width, h: res.height })
        })
        .catch(() => { /* keep the loaded image */ })
    }
    schedule()
    window.addEventListener('resize', schedule)
    return () => {
      cancelled = true
      window.clearTimeout(timer)
      window.removeEventListener('resize', schedule)
      handle?.cancel()
    }
  }, [columns, layout, item, thumb])

  const aspect = layout === 'grid' ? 4 / 3 : cardAspect(dims?.w, dims?.h)
  return (
    <div
      ref={ref}
      className={`gallery-card${selected ? ' selected' : ''}`}
      style={{ aspectRatio: String(aspect) }}
      onClick={(e) => {
        if (e.metaKey || e.ctrlKey) onToggleSelect()
        else onOpen()
      }}
      onContextMenu={onContextMenu}
      title={item.name}
      role="button"
      tabIndex={0}
      aria-label={`${item.name}，${item.kind === 'video' ? '视频' : '照片'}`}
      onKeyDown={(e) => {
        if (e.key === 'Enter') onOpen()
        if (e.key === ' ') {
          e.preventDefault()
          onToggleSelect()
        }
      }}
    >
      {thumb && thumb !== 'placeholder' ? (
        <img
          src={thumb.url}
          alt={item.name}
          loading="lazy"
          draggable={false}
          onLoad={(e) => {
            const img = e.currentTarget
            if (img.naturalWidth > 0 && img.naturalHeight > 0) {
              setDims({ w: img.naturalWidth, h: img.naturalHeight })
            }
          }}
        />
      ) : (
        <div className="gallery-placeholder">
          <FileTypeIcon name={item.name} isDir={false} size={36} />
          <span>{thumb === 'placeholder' ? placeholderLabel(item.name, item.kind) : '加载中…'}</span>
        </div>
      )}
      {item.kind === 'video' && (
        <span className="gallery-play-badge" aria-hidden>
          <IconPlay size={14} />
          {item.durationSec ? formatDurationSecs(item.durationSec) : ''}
        </span>
      )}
      {thumb && thumb !== 'placeholder' && thumb.generated && (
        <span className="gallery-generated-badge" title="这个网盘没有原生缩略图，缩略图在本机生成">
          本机生成
        </span>
      )}
      <button
        type="button"
        className={`gallery-check${selected ? ' on' : ''}`}
        aria-label={selected ? `取消选择 ${item.name}` : `选择 ${item.name}`}
        aria-pressed={selected}
        onClick={(e) => {
          e.stopPropagation()
          onToggleSelect()
        }}
      >
        {selected ? '✓' : ''}
      </button>
      <div className="gallery-card-hover">
        <span className="gallery-card-name">{item.name}</span>
        <span className="gallery-card-sub">
          {formatSize(item.size)}
          {sourceName ? ` · ${sourceName}` : ''}
        </span>
      </div>
    </div>
  )
}

function ConfirmDialog({
  title,
  body,
  confirmLabel,
  danger,
  busy,
  onCancel,
  onConfirm,
}: {
  title: string
  body: string
  confirmLabel: string
  danger?: boolean
  busy?: boolean
  onCancel: () => void
  onConfirm: () => void
}) {
  return (
    <div className="dialog-backdrop" onClick={onCancel}>
      <div className="dialog" onClick={(e) => e.stopPropagation()}>
        <h1>{title}</h1>
        <p className="muted" style={{ margin: '0 0 16px' }}>
          {body}
        </p>
        <div className="dialog-actions">
          <button className="btn" onClick={onCancel}>
            取消
          </button>
          <button
            className={danger ? 'btn-danger' : 'btn-primary'}
            disabled={busy}
            onClick={onConfirm}
          >
            {confirmLabel}
          </button>
        </div>
      </div>
    </div>
  )
}

// AddSourceDialog (design mockup): every mounted drive as a
// whole-row-expandable entry labelled with how its thumbnails
// are made; expand to pick the whole drive or folders
// (recursive). Whole-drive and same-drive folders are mutually
// exclusive. Counts （约 N 张） only show when an existing index
// already knows them — never invented. Vaults are not listed;
// a local mount, when the user has one, lists like any drive.
function AddSourceDialog({
  mounts,
  existing,
  onCancel,
  onConfirm,
}: {
  mounts: Mount[]
  existing: GallerySource[]
  onCancel: () => void
  onConfirm: (inputs: { mountId: string; ref: string; path: string }[]) => void
}) {
  const [picked, setPicked] = useState<Map<string, { mountId: string; ref: string; path: string }>>(
    new Map(),
  )
  const [expanded, setExpanded] = useState<Set<string>>(new Set())
  const existingKeys = useMemo(
    () => new Set(existing.map((s) => `${s.mountId}\n${s.path}`)),
    [existing],
  )
  const knownCount = useCallback(
    (mountId: string, path: string) =>
      existing.find((s) => s.mountId === mountId && s.path === path)?.itemCount,
    [existing],
  )

  const togglePick = (input: { mountId: string; ref: string; path: string }) => {
    const key = `${input.mountId}\n${input.path}`
    setPicked((prev) => {
      const next = new Map(prev)
      if (next.has(key)) {
        next.delete(key)
        return next
      }
      // Mutual exclusion: whole drive vs its folders.
      for (const [k, v] of next) {
        if (v.mountId !== input.mountId) continue
        if (input.path === '/' || v.path === '/') next.delete(k)
      }
      next.set(key, input)
      return next
    })
  }

  const pickedKnown = [...picked.values()].map((v) => knownCount(v.mountId, v.path))
  const pickedTotal = pickedKnown.every((n) => n !== undefined)
    ? pickedKnown.reduce((a, b) => a + (b ?? 0), 0)
    : null

  return (
    <div className="dialog-backdrop" onClick={onCancel}>
      <div
        className="dialog dialog-flex gallery-add-dialog"
        role="dialog"
        aria-modal="true"
        aria-label="添加画廊来源"
        onClick={(e) => e.stopPropagation()}
        onKeyDown={(e) => {
          if (e.key === 'Escape') onCancel()
        }}
      >
        <div className="gallery-add-head">
          <div>
            <h1>添加画廊来源</h1>
            <p>
              勾选整个网盘，或展开选具体文件夹。每个盘标注了缩略图方式：没有原生接口的盘，缩略图在本机生成并缓存。保险库不进画廊。
            </p>
          </div>
          <button className="gallery-add-close" aria-label="关闭" onClick={onCancel}>
            <IconClose size={16} />
          </button>
        </div>
        <div className="dialog-body">
          {mounts.length === 0 ? (
            <p className="muted">还没有挂载网盘，先在左侧添加网盘。</p>
          ) : (
            <div className="gallery-add-list">
              {mounts.map((mount) => {
                const wholeKey = `${mount.id}\n/`
                const already = existingKeys.has(wholeKey)
                const native = NATIVE_THUMB_PROVIDERS.has(mount.provider)
                const open = expanded.has(mount.id)
                const hint =
                  mount.provider === 'local'
                    ? mount.rootLabel || '这台电脑上的文件夹'
                    : providerLabel(mount.provider)
                return (
                  <div key={mount.id} className="gallery-add-mount">
                    <button
                      type="button"
                      className="gallery-add-mount-head"
                      aria-expanded={open}
                      onClick={() =>
                        setExpanded((prev) => {
                          const next = new Set(prev)
                          if (next.has(mount.id)) next.delete(mount.id)
                          else next.add(mount.id)
                          return next
                        })
                      }
                    >
                      <span className="gallery-source-icon">
                        <BrandLogo provider={mount.provider} size={24} />
                      </span>
                      <span className="gallery-add-mount-names">
                        <span className="gallery-add-mount-name">{mount.displayName}</span>
                        <span className="gallery-add-mount-hint">{hint}</span>
                      </span>
                      <span className={`gallery-mode-pill ${native ? 'native' : 'generated'}`}>
                        {native ? '原生缩略图' : '本机生成缩略图'}
                      </span>
                      <IconChevronDown size={17} open={open} />
                    </button>
                    {open && (
                      <div className="gallery-add-mount-body">
                        <label className={`gallery-add-option whole${already ? ' already' : ''}`}>
                          <input
                            type="checkbox"
                            disabled={already}
                            checked={picked.has(wholeKey)}
                            onChange={() =>
                              togglePick({ mountId: mount.id, ref: mount.rootRef, path: '/' })
                            }
                          />
                          <span className="gallery-add-option-label">
                            整个网盘（全部图片和视频）
                          </span>
                          {already ? (
                            <span className="gallery-added-pill">已添加</span>
                          ) : knownCount(mount.id, '/') !== undefined ? (
                            <span className="gallery-add-count">
                              约 {knownCount(mount.id, '/')!.toLocaleString()} 张
                            </span>
                          ) : null}
                        </label>
                        <FolderPicker
                          mount={mount}
                          refPath={mount.rootRef}
                          depth={0}
                          picked={picked}
                          existingKeys={existingKeys}
                          knownCount={knownCount}
                          onToggle={togglePick}
                        />
                      </div>
                    )}
                  </div>
                )
              })}
            </div>
          )}
        </div>
        <div className="gallery-add-foot">
          <span className="gallery-add-summary">
            {picked.size === 0
              ? '还没选'
              : `已选 ${picked.size} 个来源${pickedTotal !== null ? ` · 约 ${pickedTotal.toLocaleString()} 张` : ''}`}
          </span>
          <span style={{ flex: 1 }} />
          <button className="gallery-ghost-btn" onClick={onCancel}>
            取消
          </button>
          <button
            className="gallery-add-btn"
            disabled={picked.size === 0}
            onClick={() => onConfirm([...picked.values()])}
          >
            添加并扫描
          </button>
        </div>
      </div>
    </div>
  )
}

// FolderPicker lazily lists subfolders of one ref; ticking a
// folder picks it recursively.
function FolderPicker({
  mount,
  refPath,
  depth,
  picked,
  existingKeys,
  knownCount,
  onToggle,
}: {
  mount: Mount
  refPath: string
  depth: number
  picked: Map<string, { mountId: string; ref: string; path: string }>
  existingKeys: Set<string>
  knownCount: (mountId: string, path: string) => number | undefined
  onToggle: (input: { mountId: string; ref: string; path: string }) => void
}) {
  const [dirs, setDirs] = useState<Node[] | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [expanded, setExpanded] = useState<Set<string>>(new Set())

  useEffect(() => {
    let cancelled = false
    api
      .browse(mount.id, refPath)
      .then((rows) => {
        if (!cancelled) setDirs(rows.filter((n) => n.isDir))
      })
      .catch((e) => {
        if (!cancelled) setError(friendlyError(e))
      })
    return () => {
      cancelled = true
    }
  }, [mount.id, refPath])

  if (error) return <div className="error-box" style={{ marginLeft: depth * 18 }}>{error}</div>
  if (dirs === null) {
    return (
      <p className="muted" style={{ marginLeft: depth * 18, fontSize: 13 }}>
        正在读取文件夹…
      </p>
    )
  }
  if (dirs.length === 0) {
    return depth === 0 ? (
      <p className="muted" style={{ fontSize: 13, margin: '4px 8px' }}>
        没有子文件夹。
      </p>
    ) : null
  }
  return (
    <div style={{ marginLeft: depth * 18, display: 'grid', gap: 2 }}>
      {dirs.map((dir) => {
        const path = dir.path.startsWith('/') ? dir.path : `/${dir.path}`
        const key = `${mount.id}\n${path}`
        const already = existingKeys.has(key)
        const count = knownCount(mount.id, path)
        return (
          <div key={dir.ref || path}>
            <div className="gallery-add-folder-row">
              <button
                className="icon-btn"
                aria-label={`展开 ${dir.name}`}
                aria-expanded={expanded.has(path)}
                onClick={() =>
                  setExpanded((prev) => {
                    const next = new Set(prev)
                    if (next.has(path)) next.delete(path)
                    else next.add(path)
                    return next
                  })
                }
              >
                <IconChevronDown size={14} open={expanded.has(path)} />
              </button>
              <label className={`gallery-add-option${already ? ' already' : ''}`}>
                <input
                  type="checkbox"
                  disabled={already}
                  checked={picked.has(key)}
                  onChange={() => onToggle({ mountId: mount.id, ref: dir.ref, path })}
                />
                <FileTypeIcon name={dir.name} isDir size={16} />
                <span className="gallery-add-option-label">{dir.name}</span>
                {already ? (
                  <span className="gallery-added-pill">已添加</span>
                ) : count !== undefined ? (
                  <span className="gallery-add-count">约 {count.toLocaleString()} 张</span>
                ) : null}
              </label>
            </div>
            {expanded.has(path) && (
              <FolderPicker
                mount={mount}
                refPath={dir.ref}
                depth={depth + 1}
                picked={picked}
                existingKeys={existingKeys}
                knownCount={knownCount}
                onToggle={onToggle}
              />
            )}
          </div>
        )
      })}
    </div>
  )
}
