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
import type { ExternalPlayer, GalleryItem, GallerySource, GalleryThumbResult, Mount, Node } from '../rpc'
import { events } from '../rpc'
import { api, friendlyError } from '../api/client'
import { formatDurationSecs, formatSize, formatTime, providerLabel } from '../lib/format'
import { gridIndex } from '../lib/keyboard'
import { mapLimit } from '../lib/parallel'
import {
  appendGalleryPage,
  applyGalleryPage,
  batchSucceeded,
  cardAspect,
  createThumbQueue,
  clampColumns,
  filterChips,
  findGalleryOverlap,
  findScrollAncestor,
  galleryEmptyState,
  galleryLoadMorePlan,
  galleryPathsOverlap,
  groupByMonth,
  isRetryableThumbReason,
  nextOverlayKey,
  normalizeGalleryPath,
  parentRefOf,
  placeholderLabel,
  pruneChecked,
  shouldAdvanceOverlay,
  sourceColor,
  sourceLabel,
  thumbCacheCleared,
  thumbModeLabel,
  thumbNeedsUpgrade,
  thumbReasonFromError,
  thumbRequestWidth,
  thumbTier,
  type GalleryLayout,
  type ThumbPlaceholderReason,
  type ThumbQueueHandle,
} from '../lib/gallery'
import { buildFileContextMenuItems, type OpenWithMenuApp } from '../lib/contextMenu'
import { openInExternalPlayer, startOpenWithApp, startReveal } from '../lib/openActions'
import { decideVideoOpen } from '../lib/playerDefaults'
import { isVideoFileName } from '../lib/videoExt'
import type { LocateTarget } from '../lib/locate'
import { mountStillBuilding, seedMountFetchError } from '../lib/mountList'
import ContextMenu, { type ContextMenuEntry } from '../components/ContextMenu'
import PreviewOverlay from '../components/PreviewOverlay'
import UploadTargetDialog from '../components/UploadTargetDialog'
import { InspectorBasicInfo, InspectorDetails } from '../components/InspectorInfo'
import { Skeleton } from '../components/motion'
import { BrandLogo, FileTypeIcon, IconChevronDown, IconClose, IconGrid, IconImageLine, IconPlay, IconRefresh } from '../components/icons'
import type { ToastFn } from '../components/Toasts'
import Dialog from '../components/Dialog'

const PAGE_SIZE = 300

// Providers with an official thumbnail API (mirrors the
// backend's galleryThumbModeOf; the source card itself reads
// the backend's answer — this copy only labels the add-source
// dialog before a source exists).
const NATIVE_THUMB_PROVIDERS = new Set([
  'onedrive', 'sharepoint', 'drive', 'dropbox', 'drime', 'cloud189', 'box', 'pcloud',
])

function itemKey(it: GalleryItem): string {
  return `${it.sourceId}\n${it.ref}`
}

// The backend's placeholder reason (gallery_thumb.go) rides
// on the result as GalleryThumbResult.reason.
type ThumbResult = GalleryThumbResult

// Drives whose paths compare case-insensitively for source
// overlap (mirrors the backend's galleryCaseInsensitivePaths).
const CASE_INSENSITIVE_PATH_PROVIDERS = new Set(['dropbox', 'onedrive', 'sharepoint'])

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
  mountsLoading = false,
  pendingMountIds = [],
  onToast,
  onLocate,
}: {
  mounts: Mount[]
  mountsLoading?: boolean
  // 还没确认的种子盘：添加来源展开它先不拉文件夹，确认建好
  // 后自动拉，不报「可能已被移除」。
  pendingMountIds?: string[]
  onToast: ToastFn
  onLocate: (item: LocateTarget, openFile: boolean) => void
}) {
  const [sources, setSources] = useState<GallerySource[] | null>(null)
  const [items, setItems] = useState<GalleryItem[]>([])
  const [total, setTotal] = useState(0)
  const [filter, setFilter] = useState('')
  // 批4 布局持久化：瀑布流/等高网格记住选择。
  const [layout, setLayoutState] = useState<GalleryLayout>(() => {
    try {
      return window.localStorage.getItem('zydrive.galleryLayout') === 'grid' ? 'grid' : 'masonry'
    } catch {
      return 'masonry'
    }
  })
  const setLayout = (next: GalleryLayout) => {
    setLayoutState(next)
    try {
      window.localStorage.setItem('zydrive.galleryLayout', next)
    } catch {
      // storage blocked: 本次会话内仍生效
    }
  }
  // 批4 来源卡折叠持久化：来源多时收起不占首屏。
  const [sourcesCollapsed, setSourcesCollapsedState] = useState<boolean>(() => {
    try {
      return window.localStorage.getItem('zydrive.gallerySourcesCollapsed') === '1'
    } catch {
      return false
    }
  })
  const setSourcesCollapsed = (next: boolean) => {
    setSourcesCollapsedState(next)
    try {
      window.localStorage.setItem('zydrive.gallerySourcesCollapsed', next ? '1' : '0')
    } catch {
      // storage blocked
    }
  }
  // 展示视频 switch (persisted in settings, default on): off
  // leaves only photos in the stream; counts follow.
  const [showVideos, setShowVideos] = useState<boolean | null>(null)
  const [columns, setColumns] = useState(4)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<string | null>(null)
  const [checked, setChecked] = useState<Set<string>>(new Set())
  // 批2 画廊 roving 焦点落点（Tab 一次进卡片区）。
  const [galleryFocusKey, setGalleryFocusKey] = useState<string | null>(null)
  const [ctxMenu, setCtxMenu] = useState<{ x: number; y: number; targets: GalleryItem[] } | null>(null)
  // The fullscreen preview tracks the item by key, never by
  // index: a scan refresh reordering/shrinking the stream
  // must not silently swap the photo on screen.
  const [overlayKey, setOverlayKey] = useState<string | null>(null)
  const [loadingMore, setLoadingMore] = useState(false)
  // 切筛选/切视频开关时旧流还在屏上（批1）：streamSwitching
  // 期间旧照片只看不操作（不可勾选/右键/删除/打开），并有
  // 明确加载指示，新流到达才解除。
  const [streamSwitching, setStreamSwitching] = useState(false)
  const streamSwitchingRef = useRef(false)
  useEffect(() => { streamSwitchingRef.current = streamSwitching }, [streamSwitching])
  const [rescanAllBusy, setRescanAllBusy] = useState(false)
  const [rescanBusyIds, setRescanBusyIds] = useState<ReadonlySet<string>>(new Set())
  // Bumped when placeholders should retry: scan finished,
  // network back (online), window refocused (re-authorized
  // elsewhere). Only retryable placeholders react.
  const [thumbRetryEpoch, setThumbRetryEpoch] = useState({ n: 0, force: false })
  const [pendingSources, setPendingSources] = useState<Set<string>>(new Set())
  const [showVideosPending, setShowVideosPending] = useState(false)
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
  const pageRef = useRef<HTMLDivElement | null>(null)
  // Sequence guards: on a slow network, rapid filter/switch
  // clicks must land in click order — a stale response
  // arriving last used to overwrite the stream/sources with
  // the previous selection's data.
  const itemsSeqRef = useRef(0)
  const sourcesSeqRef = useRef(0)
  const loadMoreRef = useRef<Promise<GalleryItem[] | null> | null>(null)
  // Latest in-place refresh still running; loadMore waits for
  // it (and a refresh waits for loadMore) so the two never
  // fetch against different orderings and discard each other.
  const refreshRef = useRef<Promise<GalleryItem[] | null> | null>(null)
  // Raw server window offset for the next page. Advances by
  // raw page size, not items.length: scan inserts at the
  // front make a fetched window all-duplicates, and offset =
  // items.length would re-request it forever.
  const nextOffsetRef = useRef(0)
  // Context-menu generation: async app-list / favorite
  // answers only apply to the menu that asked for them.
  const ctxMenuGenRef = useRef(0)
  // Preview identity for boundary loadMore: key + generation
  // bumped on every open/close/navigate, so a page landing
  // after the user closed or arrowed away cannot reopen or
  // yank the preview.
  const scrollAnchorsRef = useRef<Set<{ dispose: () => void }>>(new Set())
  const overlayKeyRef = useRef<string | null>(null)
  const overlayGenRef = useRef(0)
  const updateOverlayKey = useCallback((key: string | null) => {
    overlayKeyRef.current = key
    overlayGenRef.current++
    setOverlayKey(key)
  }, [])
  const itemsRef = useRef<GalleryItem[]>([])
  const totalRef = useRef(0)
  const filterRef = useRef('')
  const showVideosRef = useRef<boolean | null>(null)
  // Optimistic source-switch flips still being saved; fetched
  // source rows are merged with these so a slow save cannot
  // flip a switch back under the user's finger.
  const pendingSourceEnabled = useRef<Map<string, boolean>>(new Map())
  useEffect(() => { itemsRef.current = items }, [items])
  useEffect(() => { totalRef.current = total }, [total])
  useEffect(() => { filterRef.current = filter }, [filter])
  useEffect(() => { showVideosRef.current = showVideos }, [showVideos])

  const mountOf = useCallback(
    (mountId: string) => mounts.find((m) => m.id === mountId),
    [mounts],
  )
  const sourceOf = useCallback(
    (sourceId: string) => (sources ?? []).find((s) => s.id === sourceId),
    [sources],
  )
  // 错误 Toast 带当前筛选来源名（全部来源时明说全部），切走画廊页也能分辨。
  const filterLabel = useCallback(() => {
    const src = filterRef.current ? sourceOf(filterRef.current) : undefined
    return src ? `「${sourceLabel(src)}」` : '全部来源'
  }, [sourceOf])

  const loadSources = useCallback(async () => {
    const seq = ++sourcesSeqRef.current
    const rows = await api.listGallerySources()
    if (seq !== sourcesSeqRef.current) return rows // stale: a newer load wins
    const merged = rows.map((r) => {
      const pending = pendingSourceEnabled.current.get(r.id)
      return pending === undefined ? r : { ...r, enabled: pending }
    })
    setSources(merged)
    return merged
  }, [])

  // One stream page. offset 0 replaces (limit may exceed
  // PAGE_SIZE to preserve the loaded count across a scan
  // refresh); offset > 0 appends de-duplicated. Returns the
  // applied items plus raw/fresh counts (drift detection),
  // or null when a newer load superseded this one (stale
  // response discarded, never applied).
  const loadItems = useCallback(
    async (sourceId: string, offset: number, videos = true, limit = PAGE_SIZE) => {
      const seq = ++itemsSeqRef.current
      const page = await api.listGalleryItems(sourceId, limit, offset, videos)
      if (seq !== itemsSeqRef.current) return null
      setTotal(page.total)
      totalRef.current = page.total
      const result = offset === 0
        ? {
            items: appendGalleryPage([], page.items, itemKey),
            freshCount: page.items.length,
            rawCount: page.items.length,
            nextOffset: page.items.length,
          }
        : applyGalleryPage(itemsRef.current, page.items, itemKey, offset)
      // The window advances by raw page size even when every
      // item was a duplicate (scan inserts shifted it).
      nextOffsetRef.current = result.nextOffset
      itemsRef.current = result.items
      setItems(result.items)
      // Selection only ever counts what is on screen now.
      setChecked((prev) => pruneChecked(prev, result.items.map(itemKey)))
      return result
    },
    [],
  )

  // Scroll anchor: remember the first card at/after the top
  // of the scroll container so a scan refresh can put the
  // user back on the same photo instead of jumping. The
  // scroller is App's anonymous overflowY:auto ancestor
  // (there is no '.main' element — the old closest('.main')
  // never matched, so the anchor never engaged). While the
  // refresh is in flight, real user scroll input (wheel /
  // touch / scroll keys) marks the anchor stale: a slow
  // refresh must not yank a user who already scrolled on.
  const captureScrollAnchor = useCallback(() => {
    const page = pageRef.current
    const scroller = findScrollAncestor<HTMLElement>(
      page,
      (node) => getComputedStyle(node).overflowY,
    )
    if (!page || !scroller) return null
    const top = scroller.getBoundingClientRect().top
    let key = ''
    let offset = 0
    for (const card of page.querySelectorAll<HTMLElement>('[data-gallery-key]')) {
      const rect = card.getBoundingClientRect()
      if (rect.bottom > top) {
        key = card.dataset.galleryKey ?? ''
        offset = rect.top - top
        break
      }
    }
    const anchor = {
      scroller, key, offset,
      scrollTop: scroller.scrollTop,
      userScrolled: false,
      dispose: () => {},
    }
    const mark = () => { anchor.userScrolled = true }
    const markKey = (e: KeyboardEvent) => {
      if (['PageDown', 'PageUp', 'Home', 'End', 'ArrowDown', 'ArrowUp', ' '].includes(e.key)) mark()
    }
    scroller.addEventListener('wheel', mark, { passive: true })
    scroller.addEventListener('touchmove', mark, { passive: true })
    window.addEventListener('keydown', markKey)
    anchor.dispose = () => {
      scroller.removeEventListener('wheel', mark)
      scroller.removeEventListener('touchmove', mark)
      window.removeEventListener('keydown', markKey)
      scrollAnchorsRef.current.delete(anchor)
    }
    scrollAnchorsRef.current.add(anchor)
    return anchor
  }, [])

  // Never leak anchor listeners past the page.
  useEffect(() => () => {
    for (const anchor of scrollAnchorsRef.current) anchor.dispose()
  }, [])

  const restoreScrollAnchor = useCallback(
    (anchor: ReturnType<typeof captureScrollAnchor>) => {
      if (!anchor) return
      requestAnimationFrame(() => {
        requestAnimationFrame(() => {
          try {
            if (anchor.userScrolled) return // user moved on; leave them there
            const page = pageRef.current
            const card = anchor.key && page
              ? page.querySelector<HTMLElement>(`[data-gallery-key="${CSS.escape(anchor.key)}"]`)
              : null
            if (card) {
              const top = anchor.scroller.getBoundingClientRect().top
              anchor.scroller.scrollTop += card.getBoundingClientRect().top - top - anchor.offset
            } else {
              anchor.scroller.scrollTop = anchor.scrollTop
            }
          } finally {
            anchor.dispose()
          }
        })
      })
    },
    [],
  )

  // Refresh core (no waiting): keep the loaded count and
  // the scroll position. Callers that must not race a
  // loadMore go through refreshItemsInPlace below; loadMore
  // itself calls this directly for a drift rebuild (waiting
  // for itself would deadlock).
  const refreshCore = useCallback(
    async (sourceId: string, videos: boolean): Promise<GalleryItem[] | null> => {
      // A refresh that waited behind loadMore must not land
      // after the user switched filter / video switch: its
      // seq would be newest and overwrite the new stream
      // with the old selection. The newer intent owns it.
      if (sourceId !== filterRef.current || videos !== (showVideosRef.current ?? true)) {
        return null
      }
      const anchor = captureScrollAnchor()
      const limit = Math.max(PAGE_SIZE, itemsRef.current.length)
      try {
        const result = await loadItems(sourceId, 0, videos, limit)
        if (result) restoreScrollAnchor(anchor)
        else anchor?.dispose()
        return result?.items ?? null
      } catch (e) {
        anchor?.dispose()
        throw e
      }
    },
    [captureScrollAnchor, loadItems, restoreScrollAnchor],
  )

  // Refresh the stream in place (scan finished, source
  // toggled). Waits for an in-flight loadMore first: racing
  // it used to discard one of the two responses (seq guard),
  // and a discarded refresh left scan inserts at the front
  // unseen while loadMore paged a shifted window.
  const refreshItemsInPlace = useCallback(
    (sourceId: string, videos: boolean): Promise<GalleryItem[] | null> => {
      const run = (async () => {
        if (loadMoreRef.current) await loadMoreRef.current.catch(() => null)
        return refreshCore(sourceId, videos)
      })()
      refreshRef.current = run
      void run.catch(() => {}).finally(() => {
        if (refreshRef.current === run) refreshRef.current = null
      })
      return run
    },
    [refreshCore],
  )

  // 加载更多 with an in-flight guard: double-taps join the
  // same request instead of appending the page twice, and a
  // failure Toasts instead of dying silently. Waits for an
  // in-flight refresh (recomputing the offset afterwards),
  // pages by the raw window offset, and rebuilds in place
  // when drift makes a window all-duplicates or walks past
  // the end with items still missing — never卡死 re-asking
  // for the same window.
  const loadMore = useCallback((): Promise<GalleryItem[] | null> => {
    if (loadMoreRef.current) return loadMoreRef.current
    if (galleryLoadMorePlan(itemsRef.current.length, totalRef.current, nextOffsetRef.current) === 'done') {
      return Promise.resolve(null)
    }
    setLoadingMore(true)
    const run = (async (): Promise<GalleryItem[] | null> => {
      try {
        // A refresh that started first wins the ordering.
        // Only that one: a refresh starting after us is
        // itself waiting for this loadMore, so waiting for
        // it too would deadlock.
        const pendingRefresh = refreshRef.current
        if (pendingRefresh) await pendingRefresh.catch(() => null)
        for (let attempt = 0; attempt < 3; attempt++) {
          const plan = galleryLoadMorePlan(
            itemsRef.current.length, totalRef.current, nextOffsetRef.current,
          )
          if (plan === 'done') return itemsRef.current
          if (plan === 'rebuild') {
            return await refreshCore(filterRef.current, showVideosRef.current ?? true)
          }
          const result = await loadItems(
            filterRef.current, nextOffsetRef.current, showVideosRef.current ?? true,
          )
          if (!result) return null // superseded (filter switch); caller re-asks
          if (result.freshCount > 0) return result.items
          if (result.rawCount === 0) {
            // Empty window but total says more exist: the
            // ordering shrank/shifted — rebuild from the top
            // rather than re-asking for the same empty page.
            return await refreshCore(filterRef.current, showVideosRef.current ?? true)
          }
          // All duplicates: the window shifted under us
          // (scan inserts). nextOffset already advanced past
          // it; one more window may reach fresh items, else
          // rebuild from the top to pick up the inserts.
          if (attempt === 2) {
            return await refreshCore(filterRef.current, showVideosRef.current ?? true)
          }
        }
        return itemsRef.current
      } catch (e) {
        onToast(`${filterLabel()}加载更多失败：${friendlyError(e)}`, 'error')
        return null
      } finally {
        loadMoreRef.current = null
        setLoadingMore(false)
      }
    })()
    loadMoreRef.current = run
    return run
  }, [loadItems, onToast, refreshCore, filterLabel])

  const reload = useCallback(async () => {
    const forFilter = filterRef.current
    if (itemsRef.current.length > 0) setStreamSwitching(true)
    setError(null)
    try {
      const videos = showVideosRef.current ?? (await api.getSettings().then((st) => st.galleryShowVideos ?? true).catch(() => true))
      if (showVideosRef.current === null) setShowVideos(videos)
      await loadSources()
      await loadItems(filterRef.current, 0, videos)
    } catch (e) {
      console.error('[gallery] load failed', e)
      // A failed refresh must not blank a stream the user is
      // looking at; only a first load shows the error state.
      if (itemsRef.current.length === 0) setError(friendlyError(e))
      else onToast(`${filterLabel()}画廊刷新失败：${friendlyError(e)}`, 'error')
    } finally {
      setLoading(false)
      if (filterRef.current === forFilter) setStreamSwitching(false)
    }
  }, [loadItems, loadSources, onToast, filterLabel])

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

  // A finished scan refreshes sources + stream in place —
  // loaded count and scroll position preserved, placeholders
  // retry (the rescan may be the re-authorize / network-back
  // recovery); the Toast itself is App-level (visible after
  // navigating away).
  useEffect(() => {
    let off: (() => void) | undefined
    try {
      off = events.zydriveAppEvent.on((ev) => {
        if (ev.type === 'gallery.scan-done' || ev.type === 'gallery.scan-failed') {
          // A completed scan cleared the backend's negative
          // markers: even definitive placeholders retry now.
          setThumbRetryEpoch((e) => ({ n: e.n + 1, force: ev.type === 'gallery.scan-done' }))
          void loadSources().catch(() => {})
          void refreshItemsInPlace(filterRef.current, showVideosRef.current ?? true).catch(() => {})
        }
      })
    } catch {
      // No event source outside the desktop window.
    }
    return () => off?.()
  }, [loadSources, refreshItemsInPlace])

  // Placeholders that failed for network/auth reasons retry
  // when the network returns or the window regains focus
  // (the user may have just re-authorized the drive).
  useEffect(() => {
    let last = 0
    const retry = () => {
      const now = Date.now()
      if (now - last < 15000) return // alt-tabbing must not hammer drives
      last = now
      setThumbRetryEpoch((e) => ({ n: e.n + 1, force: false }))
    }
    window.addEventListener('online', retry)
    window.addEventListener('focus', retry)
    return () => {
      window.removeEventListener('online', retry)
      window.removeEventListener('focus', retry)
    }
  }, [])

  // Clearing the thumbnail cache (sidebar card on this very
  // page, or Settings) emits no event, and definitive
  // placeholders would otherwise sit until a rescan. Poll
  // the cache info (the sidebar card already polls the same
  // endpoint) and force-retry placeholders when size/count
  // collapse in one step — the clear signature; routine
  // eviction only trims ~10% and never trips it.
  useEffect(() => {
    let prev: { sizeBytes: number; fileCount: number } | null = null
    let cancelled = false
    const poll = () => {
      void api.galleryThumbCacheInfo()
        .then((info) => {
          if (cancelled) return
          const next = { sizeBytes: info.sizeBytes, fileCount: info.fileCount }
          if (thumbCacheCleared(prev, next)) {
            setThumbRetryEpoch((e) => ({ n: e.n + 1, force: true }))
          }
          prev = next
        })
        .catch(() => {})
    }
    poll()
    const timer = window.setInterval(poll, 10000)
    return () => {
      cancelled = true
      window.clearInterval(timer)
    }
  }, [])

  // The previewed item vanished from the stream (deleted,
  // source hidden/removed, scan prune): close with a word,
  // never silently swap to whatever took its index.
  const overlayIdx = overlayKey === null
    ? -1
    : items.findIndex((x) => itemKey(x) === overlayKey)
  useEffect(() => {
    if (overlayKey !== null && !loading && items.length > 0 && overlayIdx < 0) {
      updateOverlayKey(null)
      onToast('这张已经不在画廊里了（可能被删除，或来源被关掉/移除），大图已关闭。')
    }
    if (overlayKey !== null && !loading && items.length === 0 && total === 0 && sources !== null) {
      updateOverlayKey(null)
      onToast('这张已经不在画廊里了（可能被删除，或来源被关掉/移除），大图已关闭。')
    }
  }, [overlayKey, overlayIdx, items.length, loading, total, sources, onToast, updateOverlayKey])

  // Arrow-keying near the end of the loaded page prefetches
  // the next one, so the boundary rarely stops the user.
  useEffect(() => {
    if (overlayIdx >= 0 && items.length - overlayIdx <= 5 && items.length < total) {
      void loadMore()
    }
  }, [overlayIdx, items.length, total, loadMore])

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
        onToast(`「${mountOf(it.mountId)?.displayName ?? '这个网盘'}」的「${it.name}」播放失败：${friendlyError(e)}`, 'error')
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
      if (streamSwitchingRef.current) return
      if (it.kind === 'video') {
        void openVideo(it)
        return
      }
      updateOverlayKey(itemKey(it))
    },
    [openVideo, updateOverlayKey],
  )

  // ---- source management ----

  const toggleSource = async (source: GallerySource) => {
    if (pendingSourceEnabled.current.has(source.id)) return
    const next = !source.enabled
    pendingSourceEnabled.current.set(source.id, next)
    setPendingSources(new Set(pendingSourceEnabled.current.keys()))
    // Optimistic: the switch flips now, not after a slow save.
    setSources((prev) => (prev ?? []).map((r) => (r.id === source.id ? { ...r, enabled: next } : r)))
    if (!next) {
      // Hiding a source drops its items from the selection at
      // once; the count must never promise hidden files.
      setChecked((prev) => new Set([...prev].filter((k) => !k.startsWith(`${source.id}\n`))))
      if (filterRef.current === source.id) {
        setFilter('')
        filterRef.current = ''
      }
    }
    try {
      await api.setGallerySourceEnabled(source.id, next)
    } catch (e) {
      // Roll back to the truth and say which drive failed.
      setSources((prev) => (prev ?? []).map((r) => (r.id === source.id ? { ...r, enabled: source.enabled } : r)))
      onToast(`「${sourceLabel(source)}」的开关没保存上：${friendlyError(e)}`, 'error')
      pendingSourceEnabled.current.delete(source.id)
      setPendingSources(new Set(pendingSourceEnabled.current.keys()))
      void loadSources().catch(() => {})
      return
    }
    pendingSourceEnabled.current.delete(source.id)
    setPendingSources(new Set(pendingSourceEnabled.current.keys()))
    // Only the last pending toggle reloads the stream, so two
    // slow toggles cannot interleave stale streams.
    if (pendingSourceEnabled.current.size === 0) {
      void loadSources().catch(() => {})
      await refreshItemsInPlace(filterRef.current, showVideosRef.current ?? true).catch((e) => {
        onToast(`「${sourceLabel(source)}」开关已保存，但画廊刷新失败：${friendlyError(e)}`, 'error')
      })
    }
  }

  const rescanSource = async (source: GallerySource) => {
    if (source.scanning || rescanBusyIds.has(source.id)) return
    setRescanBusyIds((prev) => new Set(prev).add(source.id))
    try {
      await api.rescanGallerySource(source.id)
      // keyed loading Toast：扫描完成/失败事件同 key 收尾。
      onToast(`正在重新扫描「${sourceLabel(source)}」…`, 'loading', undefined, `gallery:gallery:${source.id}`)
      await loadSources()
    } catch (e) {
      onToast(`「${sourceLabel(source)}」没能开始扫描：${friendlyError(e)}`, 'error')
    } finally {
      setRescanBusyIds((prev) => {
        const next = new Set(prev)
        next.delete(source.id)
        return next
      })
    }
  }

  const toggleShowVideos = async (next: boolean) => {
    if (showVideosPending) return
    const prev = showVideosRef.current ?? true
    setShowVideosPending(true)
    if (itemsRef.current.length > 0) setStreamSwitching(true)
    setShowVideos(next)
    showVideosRef.current = next
    if (!next) {
      // Keep photo selections, drop video selections.
      const videoKeys = new Set(itemsRef.current.filter((x) => x.kind === 'video').map(itemKey))
      setChecked((cur) => new Set([...cur].filter((k) => !videoKeys.has(k))))
    }
    try {
      const st = await api.getSettings()
      await api.saveSettings({ ...st, galleryShowVideos: next })
    } catch (e) {
      // Save failed: the switch goes back and the stream
      // follows it — screen and setting must agree.
      setShowVideos(prev)
      showVideosRef.current = prev
      onToast(`「展示视频」开关没保存上，已恢复：${friendlyError(e)}`, 'error')
      setShowVideosPending(false)
      await refreshItemsInPlace(filterRef.current, prev).catch(() => {})
      setStreamSwitching(false)
      return
    }
    setShowVideosPending(false)
    await refreshItemsInPlace(filterRef.current, next).catch((e) => {
      onToast(`${filterLabel()}画廊刷新失败：${friendlyError(e)}`, 'error')
    })
    setStreamSwitching(false)
  }

  const rescanAll = async () => {
    if (rescanAllBusy) return
    const enabled = (sources ?? []).filter((s) => s.enabled)
    if (enabled.length === 0) {
      onToast('还没有显示中的来源，先添加来源或打开来源开关。')
      return
    }
    if (enabled.every((s) => s.scanning)) {
      onToast('全部来源都正在扫描，等这一轮扫完就好。')
      return
    }
    setRescanAllBusy(true)
    try {
      await api.rescanGallerySource('')
      // 不用无 key 的 loading Toast（批1）：它永远等不到收尾
      // 事件会一直转圈。已开始用 ok Toast 报，逐来源进度由
      // 后端 keyed loading Toast 承载、完成时同 key 收尾。
      onToast('已开始重新扫描全部来源，进度见右上角。')
      await loadSources()
    } catch (e) {
      onToast(`全部来源重新扫描没能开始：${friendlyError(e)}`, 'error')
    } finally {
      setRescanAllBusy(false)
    }
  }

  const enableAllSources = async () => {
    const off = (sources ?? []).filter((s) => !s.enabled)
    for (const s of off) pendingSourceEnabled.current.set(s.id, true)
    setPendingSources(new Set(pendingSourceEnabled.current.keys()))
    setSources((prev) => (prev ?? []).map((r) => ({ ...r, enabled: true })))
    try {
      const settled = await mapLimit(off, 4, (src) => api.setGallerySourceEnabled(src.id, true))
      const failedNames = settled.flatMap((r, i) => (r.status === 'rejected' ? [sourceLabel(off[i])] : []))
      const failed = settled.find((r) => r.status === 'rejected')
      if (failed && failed.status === 'rejected') {
        onToast(
          failedNames.length >= off.length
            ? `开启全部来源失败：${failedNames.map((n) => `「${n}」`).join('、')}一个都没开启（${friendlyError(failed.reason)}）。`
            : `开启来源失败：${failedNames.map((n) => `「${n}」`).join('、')}没开启（${friendlyError(failed.reason)}），其余 ${off.length - failedNames.length} 个来源已开启。`,
          'error',
        )
      }
    } catch (e) {
      onToast(`开启全部来源时失败：${friendlyError(e)}`, 'error')
    } finally {
      for (const s of off) pendingSourceEnabled.current.delete(s.id)
      setPendingSources(new Set(pendingSourceEnabled.current.keys()))
    }
    await loadSources().catch(() => {})
    await refreshItemsInPlace(filterRef.current, showVideosRef.current ?? true).catch(() => {})
  }

  const confirmRemoveSource = async () => {
    if (!removeSource || busy) return
    const target = removeSource
    setBusy(true)
    try {
      await api.removeGallerySource(target.id)
    } catch (e) {
      onToast(`移除「${sourceLabel(target)}」失败：${friendlyError(e)}`, 'error')
      setBusy(false)
      return
    }
    onToast(
      target.scanning
        ? `已移除画廊来源「${sourceLabel(target)}」，正在跑的扫描已停下；网盘里的文件没动。`
        : `已移除画廊来源「${sourceLabel(target)}」，网盘里的文件没动。`,
    )
    setRemoveSource(null)
    // Local truth first: card, stream items and selection drop
    // the source immediately, even if the reload is slow.
    setSources((prev) => (prev ?? []).filter((r) => r.id !== target.id))
    const kept = itemsRef.current.filter((x) => x.sourceId !== target.id)
    // The server window shrank by the removed rows too.
    nextOffsetRef.current = Math.max(0, nextOffsetRef.current - (itemsRef.current.length - kept.length))
    itemsRef.current = kept
    setItems(kept)
    setChecked((prev) => pruneChecked(prev, kept.map(itemKey)))
    if (overlayKey && overlayKey.startsWith(`${target.id}\n`)) updateOverlayKey(null)
    if (filterRef.current === target.id) {
      setFilter('')
      filterRef.current = ''
    }
    setBusy(false)
    await loadSources().catch(() => {})
    await refreshItemsInPlace(filterRef.current, showVideosRef.current ?? true).catch(() => {})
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

  // The same file can sit in the stream twice only via
  // legacy overlapping sources (new overlaps are refused);
  // file operations must still touch it once.
  const dedupeTargets = (targets: GalleryItem[]) => {
    const seen = new Set<string>()
    return targets.filter((t) => {
      const key = `${t.mountId}\n${t.ref}`
      if (seen.has(key)) return false
      seen.add(key)
      return true
    })
  }

  // Uncheck succeeded files everywhere they appear (the
  // same file can be checked under two legacy overlapping
  // sources; dropping only the deduped target's key would
  // leave it selected). Skipped/failed items keep their
  // check so the user can retry exactly those.
  const dropChecked = (targets: GalleryItem[]) => {
    const files = new Set(targets.map((t) => `${t.mountId}\n${t.ref}`))
    const keys = new Set(
      itemsRef.current
        .filter((x) => files.has(`${x.mountId}\n${x.ref}`))
        .map(itemKey),
    )
    for (const t of targets) keys.add(itemKey(t))
    setChecked((prev) => new Set([...prev].filter((k) => !keys.has(k))))
  }

  // Skipped/failed wording by file name, never by ref (a
  // ref can be an opaque provider ID the user must not see).
  const skippedLabel = (
    group: GalleryItem[],
    sk: { path: string; reason: string },
  ) => `${group.find((t) => t.ref === sk.path)?.name ?? '一个文件'}（${sk.reason}）`

  const downloadTargets = async (rawTargets: GalleryItem[]) => {
    const targets = dedupeTargets(rawTargets)
    if (targets.length === 0) {
      onToast('没有可下载的已选文件：选择可能已随筛选变化清掉了，重新勾选后再下载。')
      setChecked(new Set())
      return
    }
    if (busy) {
      onToast('上一个操作还在进行，等它完成后再下载。')
      return
    }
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
      const failures: string[] = []
      const doneTargets: GalleryItem[] = []
      // Cross-drive groups run bounded-parallel (one call
      // per drive already batches its files); aggregation
      // stays in group order.
      const groups = groupByMount(targets)
      const settled = await mapLimit(groups, 3, ([mountId, group]) =>
        api.batchDownload(mountId, group.map((t) => t.ref), dir))
      settled.forEach((r, gi) => {
        const [mountId, group] = groups[gi]
        if (r.status === 'rejected') {
          failures.push(`「${mountOf(mountId)?.displayName ?? '这个网盘'}」：${friendlyError(r.reason)}`)
          return
        }
        const res = r.value
        queued += res?.transfers?.length ?? 0
        for (const sk of res?.skipped ?? []) skipped.push(skippedLabel(group, sk))
        // Only files that actually queued lose their
        // check; skipped ones stay checked for a retry.
        doneTargets.push(...batchSucceeded(group, (res?.transfers ?? []).map((t) => t?.srcRef)))
      })
      if (queued > 0) {
        onToast(
          `已把 ${queued} 个文件加入下载队列，进度见右下角传输胶囊${skipped.length ? `；${skipped.length} 个没下：${skipped.join('、')}` : ''}${failures.length ? `；失败：${failures.join('；')}` : ''}。`,
          failures.length ? 'error' : undefined,
        )
        dropChecked(doneTargets)
      } else {
        onToast(
          failures.length
            ? `下载没能开始：${failures.join('；')}`
            : `没有文件加入下载队列${skipped.length ? `：${skipped.join('、')}` : '，请重试。'}`,
          'error',
        )
      }
    } catch (e) {
      onToast(`下载没能开始（${[...new Set(targets.map((t) => mountOf(t.mountId)?.displayName ?? '这个网盘'))].map((n) => `「${n}」`).join('、')}）：${friendlyError(e)}`, 'error')
    } finally {
      setBusy(false)
    }
  }

  const confirmDelete = async () => {
    if (!deleteTargets || busy) return
    if (streamSwitching) {
      onToast('筛选还在切换，等新照片加载完再删除。')
      return
    }
    const targets = dedupeTargets(deleteTargets)
    if (targets.length === 0) {
      setDeleteTargets(null)
      onToast('没有可删除的已选文件：选择可能已随筛选变化清掉了。')
      return
    }
    setBusy(true)
    const deleted: GalleryItem[] = []
    const failures: string[] = []
    const groups = groupByMount(targets)
    const settled = await mapLimit(groups, 3, ([mountId, group]) =>
      api.deleteNodes(mountId, group.map((t) => t.ref)))
    settled.forEach((r, gi) => {
      const [mountId, group] = groups[gi]
      if (r.status === 'rejected') {
        failures.push(`「${mountOf(mountId)?.displayName ?? '这个网盘'}」：${friendlyError(r.reason)}`)
      } else {
        // Per-item failures inside a fulfilled call: only
        // refs the backend reports done leave the stream.
        const failedRefs = new Set((r.value?.failed ?? []).map((f) => f.path))
        const gone = group.filter((t) => !failedRefs.has(t.ref))
        deleted.push(...gone)
        for (const f of r.value?.failed ?? []) {
          failures.push(`「${mountOf(mountId)?.displayName ?? '这个网盘'}」：${f.reason}`)
        }
      }
    })
    setBusy(false)
    setDeleteTargets(null)
    if (deleted.length > 0) {
      const gone = new Set(deleted.map((t) => `${t.mountId}\n${t.ref}`))
      const kept = itemsRef.current.filter((x) => !gone.has(`${x.mountId}\n${x.ref}`))
      nextOffsetRef.current = Math.max(0, nextOffsetRef.current - (itemsRef.current.length - kept.length))
      itemsRef.current = kept
      setItems(kept)
      setTotal((n) => Math.max(0, n - deleted.length))
      totalRef.current = Math.max(0, totalRef.current - deleted.length)
      setChecked((prev) => pruneChecked(prev, kept.map(itemKey)))
      if (overlayKey && kept.every((x) => itemKey(x) !== overlayKey)) updateOverlayKey(null)
      rescanAffected(deleted)
      void loadSources().catch(() => {})
    }
    if (failures.length > 0) {
      onToast(
        deleted.length > 0
          ? `已删除 ${deleted.length} 个文件；${targets.length - deleted.length} 个没删掉：${failures.join('；')}`
          : `删除失败：${failures.join('；')}`,
        'error',
      )
    } else {
      onToast(`已删除 ${deleted.length} 个文件。`)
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
      onToast(`「${mountOf(renameTarget.mountId)?.displayName ?? '这个网盘'}」的「${renameTarget.name}」重命名失败：${friendlyError(e)}`, 'error')
    } finally {
      setBusy(false)
    }
  }

  const copyConfirm = async (targetRef: string) => {
    if (!copyState || busy) return
    const targets = dedupeTargets(copyState.targets)
    const dst = copyState.mount
    setCopyState(null)
    if (targets.length === 0) {
      onToast('没有可复制的已选文件：选择可能已随筛选变化清掉了。')
      return
    }
    setBusy(true)
    let queued = 0
    const skipped: string[] = []
    const failures: string[] = []
    const doneTargets: GalleryItem[] = []
    const groups = groupByMount(targets)
    const settled = await mapLimit(groups, 3, ([mountId, group]) =>
      api.batchCopy(mountId, group.map((t) => t.ref), dst.id, targetRef))
    settled.forEach((r, gi) => {
      const [mountId, group] = groups[gi]
      if (r.status === 'rejected') {
        failures.push(`「${mountOf(mountId)?.displayName ?? '这个网盘'}」：${friendlyError(r.reason)}`)
        return
      }
      const res = r.value
      queued += res?.transfers?.length ?? 0
      for (const sk of res?.skipped ?? []) skipped.push(skippedLabel(group, sk))
      doneTargets.push(...batchSucceeded(group, (res?.transfers ?? []).map((t) => t?.srcRef)))
    })
    setBusy(false)
    if (queued > 0) {
      onToast(
        `已把 ${queued} 个文件加入复制队列（→ ${dst.displayName}），进度见右下角传输胶囊${skipped.length ? `；${skipped.length} 个没复制：${skipped.join('、')}` : ''}${failures.length ? `；失败：${failures.join('；')}` : ''}。`,
        failures.length ? 'error' : undefined,
      )
      dropChecked(doneTargets)
    } else {
      onToast(
        `复制没能开始：${failures.join('；') || (skipped.length ? skipped.join('、') : '请重试。')}`,
        'error',
      )
    }
  }

  const moveConfirm = async (targetRef: string) => {
    if (!moveState || busy) return
    const targets = dedupeTargets(moveState.targets)
    const dst = moveState.mount
    setMoveState(null)
    if (targets.length === 0) {
      onToast('没有可移动的已选文件：选择可能已随筛选变化清掉了。')
      return
    }
    setBusy(true)
    let done = 0
    let queued = 0
    const failedItems: string[] = []
    const failures: string[] = []
    const moved: GalleryItem[] = []
    const groups = groupByMount(targets)
    const settled = await mapLimit(groups, 3, ([mountId, group]) =>
      api.moveNodes(mountId, group.map((t) => t.ref), dst.id, targetRef))
    settled.forEach((r, gi) => {
      const [mountId, group] = groups[gi]
      if (r.status === 'rejected') {
        failures.push(`「${mountOf(mountId)?.displayName ?? '这个网盘'}」：${friendlyError(r.reason)}`)
        return
      }
      const res = r.value
      done += res?.done?.length ?? 0
      queued += res?.transfers?.length ?? 0
      for (const sk of res?.failed ?? []) failedItems.push(skippedLabel(group, sk))
      // Done (same-drive) + queued (cross-drive) refs are
      // the successes; res.failed keeps its check.
      moved.push(...batchSucceeded(group, [
        ...(res?.done ?? []),
        ...(res?.transfers ?? []).map((t) => t?.srcRef),
      ]))
    })
    setBusy(false)
    if (moved.length > 0) {
      onToast(
        (queued > 0
          ? `已把 ${queued} 个文件加入移动队列（→ ${dst.displayName}），复制完成后自动删除源文件，进度见右下角传输胶囊`
          : `已移动 ${done} 个文件到 ${dst.displayName}`) +
          (failedItems.length ? `；${failedItems.length} 个没移动：${failedItems.join('、')}` : '') +
          (failures.length ? `；失败：${failures.join('；')}。` : '。'),
        failures.length ? 'error' : undefined,
      )
      dropChecked(moved)
      rescanAffected(moved)
    } else {
      onToast(
        `移动没能开始：${failures.join('；') || (failedItems.length ? failedItems.join('、') : '请重试。')}`,
        'error',
      )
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
      onToast(`「${mountOf(it.mountId)?.displayName ?? '这个网盘'}」的「${it.name}」${favorite ? '取消收藏' : '收藏'}失败：${friendlyError(e)}`, 'error')
    }
  }

  // ---- context menu ----

  const handleContextMenu = (it: GalleryItem, e: React.MouseEvent) => {
    e.preventDefault()
    if (streamSwitching) return // 旧流照片加载中不可操作（批1）
    const targets = checked.has(itemKey(it))
      ? items.filter((x) => checked.has(itemKey(x)))
      : [it]
    setCtxMenu({ x: e.clientX, y: e.clientY, targets })
    // Generation guard: right-clicking a .jpg then quickly
    // a .png must not let the slower .jpg answer overwrite
    // the .png menu's app list (same for the favorite flag).
    const gen = ++ctxMenuGenRef.current
    const single = targets.length === 1 ? targets[0] : null
    if (!single || isVideoFileName(single.name)) {
      setOpenWithApps(null)
    }
    if (single) {
      void api.isFavorite(single.mountId, single.ref)
        .then((fav) => { if (gen === ctxMenuGenRef.current) setFavorite(fav) })
        .catch(() => { if (gen === ctxMenuGenRef.current) setFavorite(false) })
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
              openWithCache.current.set(ext, apps) // cache is per-ext, always valid
              if (gen === ctxMenuGenRef.current) setOpenWithApps(apps)
            })
            .catch(() => {
              if (gen === ctxMenuGenRef.current) setOpenWithApps([])
            })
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
      openCoversPreview: true,
      actions: {
        open: () => single && openItem(single),
        preview: () => {
          // Same overlay as clicking; a video there plays in
          // the external player too (galleryExternalVideo).
          if (single) updateOverlayKey(itemKey(single))
        },
        playInPlayer: () => {},
        openExternal: (playerID) => {
          const player = (externalPlayers ?? []).find((pl) => pl.id === playerID)
          if (single && player) void openExternal(single, player)
        },
        download: () => void downloadTargets(targets),
        copyTo: () => {
          const others = mounts.filter((m) => !m.id.startsWith('vault:'))
          if (others.length > 0) setCopyState({ targets: dedupeTargets(targets), mount: others[0] })
        },
        moveTo: () => {
          const own = single ? mountOf(single.mountId) : mounts[0]
          if (own) setMoveState({ targets: dedupeTargets(targets), mount: own })
        },
        rename: () => {
          if (!single) return
          setRenameTarget(single)
          setRenameValue(single.name)
        },
        toggleFavorite: () => single && void toggleFavorite(single),
        remove: () => setDeleteTargets(dedupeTargets(targets)),
        reveal: () => single && void startReveal(onToast, single.mountId, single.ref, single.name),
        openWithApp: (app) =>
          single && void startOpenWithApp(onToast, single.mountId, single.ref, single.name, app),
        details: () => single && setDetailsTarget(single),
        versions: () => single && setDetailsTarget(single),
      },
    })
  }

  const toggleChecked = (it: GalleryItem) => {
    if (streamSwitching) return
    setChecked((prev) => {
      const next = new Set(prev)
      const key = itemKey(it)
      if (next.has(key)) next.delete(key)
      else next.add(key)
      return next
    })
  }

  const videosOn = showVideos ?? true
  // Actionable selection: checked items still in the loaded
  // stream, de-duplicated by file. The bar counts this, and
  // download/delete act on exactly this.
  const selectedItems = dedupeTargets(items.filter((x) => checked.has(itemKey(x))))
  const overlayItem = overlayIdx >= 0 ? items[overlayIdx] : null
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
    <div className="gallery-page" ref={pageRef}>
      <div className="gallery-head">
        <div>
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
            disabled={showVideosPending}
            style={showVideosPending ? { opacity: 0.55 } : undefined}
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
            <button
              type="button"
              className="gallery-ghost-btn"
              aria-expanded={!sourcesCollapsed}
              onClick={() => setSourcesCollapsed(!sourcesCollapsed)}
            >
              {sourcesCollapsed ? `展开 ${sources.length} 个来源` : '收起来源'}
            </button>
            <button
              className="gallery-ghost-btn"
              disabled={rescanAllBusy || ((sources ?? []).some((s) => s.enabled) && (sources ?? []).filter((s) => s.enabled).every((s) => s.scanning))}
              onClick={() => void rescanAll()}
            >
              <IconRefresh size={15} /> {rescanAllBusy ? '正在开始扫描…' : '重新扫描'}
            </button>
          </div>
          {!sourcesCollapsed && (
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
                    disabled={source.scanning || rescanBusyIds.has(source.id)}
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
                    disabled={pendingSources.has(source.id)}
                    style={pendingSources.has(source.id) ? { opacity: 0.55 } : undefined}
                    onClick={() => void toggleSource(source)}
                  >
                    <span className="gallery-switch-knob" />
                  </button>
                </div>
              </div>
            ))}
          </div>
          )}
        </>
      )}

      {sources && enabledCount > 0 && (
        <div className="gallery-chips" role="group" aria-label="按来源筛选">
          {chips.map((chip) => (
            <button
              key={chip.id || '__all__'}
              className={`gallery-chip${filter === chip.id ? ' active' : ''}`}
              aria-pressed={filter === chip.id}
              onClick={() => {
                if (filter === chip.id) return
                // Selection belongs to the old filter's stream;
                // carrying it over made the count lie.
                setChecked(new Set())
                setFilter(chip.id)
                filterRef.current = chip.id
              }}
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

      {streamSwitching && (
        <div className="gallery-selection-bar" role="status" aria-busy="true">
          <span className="toast-spinner" aria-hidden="true" />
          <span>正在切换筛选…下面还是上一个筛选的照片，加载完才能操作。</span>
        </div>
      )}
      {selectedItems.length > 0 && !streamSwitching && (
        <div className="gallery-selection-bar">
          <span>已选 {selectedItems.length} 个</span>
          <button
            className="btn btn-sm"
            disabled={busy}
            onClick={() => void downloadTargets(selectedItems)}
          >
            下载
          </button>
          <button
            className="btn btn-sm"
            disabled={busy}
            onClick={() => setDeleteTargets(selectedItems)}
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
        <div aria-busy={streamSwitching || undefined} style={streamSwitching ? { opacity: 0.55, pointerEvents: 'none' } : undefined}>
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
                    tabIndex={galleryFocusKey === itemKey(it) || (galleryFocusKey === null && it === groups[0]?.items[0]) ? 0 : -1}
                    onCardFocus={() => setGalleryFocusKey(itemKey(it))}
                    retryEpoch={thumbRetryEpoch}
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
                disabled={loadingMore || streamSwitching}
                onClick={() => void loadMore()}
              >
                {loadingMore
                  ? '正在加载…'
                  : `加载更多（已显示 ${items.length} / ${total}）`}
              </button>
            </div>
          )}
        </div>
      )}


      {ctxMenu && (
        <ContextMenu
          x={ctxMenu.x}
          y={ctxMenu.y}
          items={menuItems(ctxMenu.targets)}
          onClose={() => setCtxMenu(null)}
        />
      )}

      {overlayItem && (
        <PreviewOverlay
          mount={mountOf(overlayItem.mountId) ?? mounts[0]}
          fileMounts={items.map((it) => mountOf(it.mountId))}
          files={items.map(toNode)}
          index={overlayIdx}
          dirRef={parentRefOf(overlayItem.ref)}
          onNavigate={(i) => {
            const next = items[i]
            if (next) updateOverlayKey(itemKey(next))
          }}
          onClose={() => updateOverlayKey(null)}
          onToast={onToast}
          galleryExternalVideo
          canLoadMore={items.length < total}
          loadingMore={loadingMore}
          onLoadMore={() => {
            // Capture who asked: if the user closes the
            // preview or arrows away while the page loads,
            // completion must not reopen it or yank them
            // forward (generation/key check on landing).
            const captured = {
              key: overlayKeyRef.current ?? '',
              generation: overlayGenRef.current,
            }
            void loadMore().then((applied) => {
              if (!applied) return // failure already Toasted by loadMore
              if (!shouldAdvanceOverlay(captured, {
                key: overlayKeyRef.current,
                generation: overlayGenRef.current,
              })) return
              const next = nextOverlayKey(applied.map(itemKey), captured.key)
              if (next) updateOverlayKey(next)
              else onToast('已经是最后一张了。')
            })
          }}
          navHint={
            loadingMore
              ? `第 ${overlayIdx + 1} 张 · 正在加载更多…`
              : total > items.length
                ? `第 ${overlayIdx + 1} 张 · 已加载 ${items.length} / 共 ${total}，翻到最后会自动加载更多`
                : `第 ${overlayIdx + 1} / ${total} 张`
          }
          topbarExtra={
            sourceOf(overlayItem.sourceId) ? (
              <>
                <span className="preview-gallery-pill">
                  <span
                    className="gallery-chip-dot"
                    style={{ background: sourceColor(overlayItem.sourceId) }}
                  />
                  {sourceLabel(sourceOf(overlayItem.sourceId)!)}
                </span>
                <span className="preview-gallery-pill">
                  {thumbModeLabel(sourceOf(overlayItem.sourceId)!.thumbMode)}
                </span>
              </>
            ) : undefined
          }
        />
      )}

      {addOpen && (
        <AddSourceDialog
          mounts={mounts.filter((m) => !m.id.startsWith('vault:'))}
          mountsLoading={mountsLoading}
          pendingMountIds={pendingMountIds}
          existing={sources ?? []}
          onCancel={() => setAddOpen(false)}
          onConfirm={async (inputs) => {
            try {
              await api.addGallerySources(inputs)
            } catch (e) {
              // Stay open with the picks intact (e.g. an
              // overlap the backend caught): fixing the pick
              // beats re-picking from scratch.
              onToast(`添加画廊来源失败（${[...new Set(inputs.map((x) => mountOf(x.mountId)?.displayName ?? '这个网盘'))].map((n) => `「${n}」`).join('、')}）：${friendlyError(e)}`, 'error')
              return false
            }
            setAddOpen(false)
            onToast('来源已添加，正在后台扫描，进度看右上角。')
            await loadSources().catch(() => {})
            return true
          }}
        />
      )}

      {removeSource && (
        <ConfirmDialog
          title="移除这个来源？"
          body={
            removeSource.scanning
              ? `「${sourceLabel(removeSource)}」正在扫描。移除后扫描会停下，本地索引一起删掉；网盘里的照片和视频不会动。`
              : `「${sourceLabel(removeSource)}」会从画廊移除，本地索引一起删掉；网盘里的照片和视频不会动。`
          }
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
        <Dialog busy={busy} onClose={() => setRenameTarget(null)}>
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
        </Dialog>
      )}

      {detailsTarget && (
        <Dialog onClose={() => setDetailsTarget(null)}>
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
        </Dialog>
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
type CardThumb =
  | { url: string; generated: boolean }
  | { placeholder: true; reason: ThumbPlaceholderReason }
  | null

function GalleryCard({
  item,
  layout,
  columns,
  sourceName,
  selected,
  tabIndex,
  onCardFocus,
  retryEpoch,
  onOpen,
  onToggleSelect,
  onContextMenu,
}: {
  item: GalleryItem
  layout: GalleryLayout
  columns: number
  sourceName: string
  selected: boolean
  tabIndex: number
  onCardFocus: () => void
  retryEpoch: { n: number; force: boolean }
  onOpen: () => void
  onToggleSelect: () => void
  onContextMenu: (e: React.MouseEvent) => void
}) {
  const ref = useRef<HTMLDivElement | null>(null)
  const [thumb, setThumb] = useState<CardThumb>(null)
  const seenRetryEpoch = useRef(retryEpoch)
  const [dims, setDims] = useState<{ w: number; h: number } | null>(
    item.width && item.height ? { w: item.width, h: item.height } : null,
  )
  // Tier the loaded thumbnail was fetched at (320/640/960);
  // growing the card into a higher tier re-fetches sharper.
  const loadedTierRef = useRef(0)

  // Recovery retry: scan finished / network back / window
  // refocused. Only retryable placeholders re-ask; a loaded
  // thumbnail and a definitive placeholder (HEIC, broken
  // file) stay put. A rescan also clears the backend's
  // negative markers, so definitive ones retry then via the
  // manual button below or the next page entry.
  useEffect(() => {
    if (retryEpoch.n === seenRetryEpoch.current.n) return
    seenRetryEpoch.current = retryEpoch
    setThumb((prev) =>
      prev && 'placeholder' in prev &&
        (retryEpoch.force || isRetryableThumbReason(prev.reason))
        ? null
        : prev,
    )
  }, [retryEpoch])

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
          .then((raw) => {
            if (cancelled) return
            const res = raw as ThumbResult
            if (res.placeholder || !res.url) {
              setThumb({
                placeholder: true,
                reason: (res.reason as ThumbPlaceholderReason) ||
                  (item.kind === 'video' ? 'no-cover' : 'unsupported'),
              })
            } else {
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
            setThumb({
              placeholder: true,
              reason: thumbReasonFromError(e instanceof Error ? e.message : String(e)),
            })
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
    if (!thumb || 'placeholder' in thumb) return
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
  const placeholderReason = thumb && 'placeholder' in thumb ? thumb.reason : undefined
  return (
    <div
      ref={ref}
      data-gallery-key={itemKey(item)}
      className={`gallery-card${selected ? ' selected' : ''}`}
      style={{ aspectRatio: String(aspect) }}
      onClick={(e) => {
        if (e.metaKey || e.ctrlKey) onToggleSelect()
        else onOpen()
      }}
      onContextMenu={onContextMenu}
      title={item.name}
      role="button"
      tabIndex={tabIndex}
      aria-pressed={selected}
      aria-label={`${item.name}，${item.kind === 'video' ? '视频' : '照片'}${selected ? '，已勾选' : ''}`}
      onFocus={onCardFocus}
      onKeyDown={(e) => {
        // Keys aimed at an inner button （勾选/重试） belong
        // to that button: Enter/Space there must not also
        // open the card or toggle selection via bubbling.
        if (e.target !== e.currentTarget) return
        if (e.key === 'Enter') onOpen()
        else if (e.key === ' ') {
          e.preventDefault()
          onToggleSelect()
        } else if (e.key.startsWith('Arrow') || e.key === 'Home' || e.key === 'End') {
          // 批2 roving：方向键在卡片间走（网格按列数跳，
          // 瀑布流列数近似），Tab 只进一次。
          e.preventDefault()
          const cards = [...document.querySelectorAll<HTMLElement>('[data-gallery-key]')]
          const idx = cards.indexOf(e.currentTarget)
          const next = cards[gridIndex(idx, e.key, Math.max(1, columns), cards.length)]
          next?.focus()
          next?.scrollIntoView({ block: 'nearest' })
        } else if (e.key === 'ContextMenu' || (e.shiftKey && e.key === 'F10')) {
          e.preventDefault()
          const r = e.currentTarget.getBoundingClientRect()
          onContextMenu({
            preventDefault: () => {},
            clientX: r.left + 24,
            clientY: r.bottom,
          } as React.MouseEvent)
        }
      }}
    >
      {thumb && !('placeholder' in thumb) ? (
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
          onError={() => {
            // A native provider link that will not load
            // (expired, offline) must not leave a broken-image
            // icon: fall back to the labelled placeholder,
            // retryable on reconnect/rescan/manual retry.
            setThumb({ placeholder: true, reason: 'network' })
          }}
        />
      ) : (
        <div
          className="gallery-placeholder"
          title={
            placeholderReason
              ? `${sourceName ? `${sourceName}：` : ''}${placeholderLabel(item.name, item.kind, placeholderReason)}`
              : undefined
          }
        >
          <FileTypeIcon name={item.name} isDir={false} size={36} />
          <span>
            {placeholderReason
              ? placeholderLabel(item.name, item.kind, placeholderReason)
              : '加载中…'}
          </span>
          {placeholderReason && (
            <button
              type="button"
              className="gallery-source-rescan"
              aria-label={`重试加载 ${item.name} 的缩略图`}
              onKeyDown={(e) => e.stopPropagation()}
              onClick={(e) => {
                e.stopPropagation()
                setThumb(null)
              }}
            >
              重试
            </button>
          )}
        </div>
      )}
      {item.kind === 'video' && (
        <span className="gallery-play-badge" aria-hidden>
          <IconPlay size={14} />
          {item.durationSec ? formatDurationSecs(item.durationSec) : ''}
        </span>
      )}
      {thumb && !('placeholder' in thumb) && thumb.generated && (
        <span className="gallery-generated-badge" title="这个网盘没有原生缩略图，缩略图在本机生成">
          本机生成
        </span>
      )}
      <button
        type="button"
        tabIndex={-1}
        className={`gallery-check${selected ? ' on' : ''}`}
        aria-label={selected ? `取消选择 ${item.name}` : `选择 ${item.name}`}
        aria-pressed={selected}
        onKeyDown={(e) => e.stopPropagation()}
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
    <Dialog busy={busy} onClose={onCancel}>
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
    </Dialog>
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
  mountsLoading = false,
  pendingMountIds = [],
  existing,
  onCancel,
  onConfirm,
}: {
  mounts: Mount[]
  mountsLoading?: boolean
  pendingMountIds?: string[]
  existing: GallerySource[]
  onCancel: () => void
  onConfirm: (inputs: { mountId: string; ref: string; path: string }[]) => Promise<boolean>
}) {
  const [picked, setPicked] = useState<Map<string, { mountId: string; ref: string; path: string }>>(
    new Map(),
  )
  const [expanded, setExpanded] = useState<Set<string>>(new Set())
  const [overlapNotice, setOverlapNotice] = useState<string | null>(null)
  const [submitting, setSubmitting] = useState(false)
  const knownCount = useCallback(
    (mountId: string, path: string) =>
      existing.find(
        (src) => src.mountId === mountId &&
          normalizeGalleryPath(src.path) === normalizeGalleryPath(path),
      )?.itemCount,
    [existing],
  )

  const labelFor = (mount: Mount, path: string) =>
    normalizeGalleryPath(path) === '/'
      ? `${mount.displayName} · 整个网盘`
      : `${mount.displayName} · ${normalizeGalleryPath(path).replace(/^\//, '')}`

  // Why a candidate cannot be picked: it is already a source,
  // overlaps an existing source, or overlaps a folder ticked
  // in this dialog (whole drive vs folder, parent vs child).
  // Overlapping sources would show every photo twice.
  const overlapInfo = useCallback(
    (mount: Mount, path: string): { pill: string; notice: string } | null => {
      const ci = CASE_INSENSITIVE_PATH_PROVIDERS.has(mount.provider)
      const candidate = { mountId: mount.id, path: normalizeGalleryPath(path) }
      const exactExisting = existing.find((src) => {
        if (src.mountId !== mount.id) return false
        const a = normalizeGalleryPath(src.path)
        return ci ? a.toLowerCase() === candidate.path.toLowerCase() : a === candidate.path
      })
      if (exactExisting) return { pill: '已添加', notice: '' }
      const hitExisting = findGalleryOverlap(candidate, existing, ci)
      if (hitExisting) {
        const other = labelFor(mount, hitExisting.path)
        return {
          pill: `与已添加的「${other}」重叠`,
          notice: `「${labelFor(mount, path)}」和已添加的「${other}」重叠，同一批照片会重复出现。先移除已添加的来源，或只选不重叠的文件夹。`,
        }
      }
      const pickedList = [...picked.values()].filter(
        (v) => !(v.mountId === mount.id &&
          normalizeGalleryPath(v.path) === candidate.path),
      )
      const hitPicked = findGalleryOverlap(candidate, pickedList, ci)
      if (hitPicked) {
        const other = labelFor(mount, hitPicked.path)
        return {
          pill: `与已选的「${other}」重叠`,
          notice: `「${labelFor(mount, path)}」和已选的「${other}」重叠，同一批照片会重复出现。先取消勾选其中一个。`,
        }
      }
      return null
    },
    // labelFor is a pure formatter over its arguments.
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [existing, picked],
  )

  const togglePick = (mount: Mount, input: { mountId: string; ref: string; path: string }) => {
    const normalized = { ...input, path: normalizeGalleryPath(input.path) }
    const key = `${normalized.mountId}\n${normalized.path}`
    if (picked.has(key)) {
      setOverlapNotice(null)
      setPicked((prev) => {
        const next = new Map(prev)
        next.delete(key)
        return next
      })
      return
    }
    const overlap = overlapInfo(mount, normalized.path)
    if (overlap) {
      if (overlap.notice) setOverlapNotice(overlap.notice)
      return
    }
    setOverlapNotice(null)
    setPicked((prev) => new Map(prev).set(key, normalized))
  }

  const pickedKnown = [...picked.values()].map((v) => knownCount(v.mountId, v.path))
  const pickedTotal = pickedKnown.every((n) => n !== undefined)
    ? pickedKnown.reduce((a, b) => a + (b ?? 0), 0)
    : null

  return (
    <Dialog
      busy={submitting}
      dirty={picked.size > 0}
      dirtyMessage={`已勾选 ${picked.size} 个来源，还没添加。关掉就会清掉这些勾选，要重新选。`}
      onClose={onCancel}
    >
      {(guardedClose) => (
      <div
        className="dialog dialog-flex gallery-add-dialog"
        role="dialog"
        aria-modal="true"
        aria-label="添加画廊来源"
        onClick={(e) => e.stopPropagation()}
      >
        <div className="gallery-add-head">
          <div>
            <h1>添加画廊来源</h1>
            <p>
              勾选整个网盘，或展开选具体文件夹。每个盘标注了缩略图方式：没有原生接口的盘，缩略图在本机生成并缓存。保险库不进画廊。
            </p>
          </div>
          <button className="gallery-add-close" aria-label="关闭" disabled={submitting} onClick={guardedClose}>
            <IconClose size={16} />
          </button>
        </div>
        <div className="dialog-body">
          {mounts.length === 0 ? (
            <p className="muted">{mountsLoading ? '网盘列表加载中…' : '还没有挂载网盘，先在左侧添加网盘。'}</p>
          ) : (
            <div className="gallery-add-list">
              {mounts.map((mount) => {
                const wholeKey = `${mount.id}\n/`
                const wholeOverlap = overlapInfo(mount, '/')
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
                        <label className={`gallery-add-option whole${wholeOverlap ? ' already' : ''}`}>
                          <input
                            type="checkbox"
                            disabled={!!wholeOverlap}
                            checked={picked.has(wholeKey)}
                            onChange={() =>
                              togglePick(mount, { mountId: mount.id, ref: mount.rootRef, path: '/' })
                            }
                          />
                          <span className="gallery-add-option-label">
                            整个网盘（全部图片和视频）
                          </span>
                          {wholeOverlap ? (
                            <span className="gallery-added-pill">{wholeOverlap.pill}</span>
                          ) : knownCount(mount.id, '/') !== undefined ? (
                            <span className="gallery-add-count">
                              约 {knownCount(mount.id, '/')!.toLocaleString()} 张
                            </span>
                          ) : null}
                        </label>
                        <FolderPicker
                          mount={mount}
                          mountsLoading={mountsLoading}
                          pendingMountIds={pendingMountIds}
                          refPath={mount.rootRef}
                          depth={0}
                          picked={picked}
                          overlapInfo={overlapInfo}
                          knownCount={knownCount}
                          onToggle={(input) => togglePick(mount, input)}
                        />
                      </div>
                    )}
                  </div>
                )
              })}
            </div>
          )}
        </div>
        {overlapNotice && (
          <div
            role="alert"
            style={{
              margin: '0 4px 8px', padding: '8px 12px', fontSize: 13,
              color: 'var(--pill-amber-ink)', background: 'var(--pill-amber-bg)', borderRadius: 8,
            }}
          >
            {overlapNotice}
          </div>
        )}
        <div className="gallery-add-foot">
          <span className="gallery-add-summary">
            {picked.size === 0
              ? '还没选'
              : `已选 ${picked.size} 个来源${pickedTotal !== null ? ` · 约 ${pickedTotal.toLocaleString()} 张` : ''}`}
          </span>
          <span style={{ flex: 1 }} />
          <button className="gallery-ghost-btn" disabled={submitting} onClick={guardedClose}>
            取消
          </button>
          <button
            className="gallery-add-btn"
            disabled={picked.size === 0 || submitting}
            onClick={() => {
              setSubmitting(true)
              void onConfirm([...picked.values()]).finally(() => setSubmitting(false))
            }}
          >
            {submitting ? '添加中…' : '添加并扫描'}
          </button>
        </div>
      </div>
      )}
    </Dialog>
  )
}

// FolderPicker lazily lists subfolders of one ref; ticking a
// folder picks it recursively.
function FolderPicker({
  mount,
  mountsLoading = false,
  pendingMountIds = [],
  refPath,
  depth,
  picked,
  overlapInfo,
  knownCount,
  onToggle,
}: {
  mount: Mount
  mountsLoading?: boolean
  pendingMountIds?: string[]
  refPath: string
  depth: number
  picked: Map<string, { mountId: string; ref: string; path: string }>
  overlapInfo: (mount: Mount, path: string) => { pill: string; notice: string } | null
  knownCount: (mountId: string, path: string) => number | undefined
  onToggle: (input: { mountId: string; ref: string; path: string }) => void
}) {
  const [dirs, setDirs] = useState<Node[] | null>(null)
  const [error, setError] = useState<string | null>(null)
  const [expanded, setExpanded] = useState<Set<string>>(new Set())
  const [reloadNonce, setReloadNonce] = useState(0)
  // 种子盘还在建：先不拉文件夹（早拉报 unknown mount 落
  // 「可能已被移除」、id 不变不自愈）；确认建好或启动加载
  // 结束时 building 翻转自动拉。竞态撞 unknown mount 同理
  // 按加载中显示，加载结束后自动重试一次。
  const building = mountStillBuilding(mount.id, pendingMountIds, mountsLoading)
  const retryWhenLoadedRef = useRef(false)
  useEffect(() => {
    if (!mountsLoading && retryWhenLoadedRef.current) {
      retryWhenLoadedRef.current = false
      setReloadNonce((n) => n + 1)
    }
  }, [mountsLoading])

  useEffect(() => {
    if (building) return
    let cancelled = false
    api
      .browse(mount.id, refPath)
      .then((rows) => {
        if (!cancelled) setDirs(rows.filter((n) => n.isDir))
      })
      .catch((e) => {
        if (cancelled) return
        const verdict = seedMountFetchError(e, mount.displayName, mountsLoading, friendlyError(e))
        if (verdict.waiting) {
          retryWhenLoadedRef.current = true
          return
        }
        setError(verdict.text)
      })
    return () => {
      cancelled = true
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [mount.id, refPath, building, reloadNonce])

  if (building) {
    return (
      <p className="muted" style={{ marginLeft: depth * 18, fontSize: 13 }}>
        「{mount.displayName}」还在加载中，加载好后会自动显示文件夹…
      </p>
    )
  }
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
        const path = normalizeGalleryPath(dir.path)
        const key = `${mount.id}\n${path}`
        const overlap = overlapInfo(mount, path)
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
              <label className={`gallery-add-option${overlap ? ' already' : ''}`}>
                <input
                  type="checkbox"
                  disabled={!!overlap}
                  checked={picked.has(key)}
                  onChange={() => onToggle({ mountId: mount.id, ref: dir.ref, path })}
                />
                <FileTypeIcon name={dir.name} isDir size={16} />
                <span className="gallery-add-option-label">{dir.name}</span>
                {overlap ? (
                  <span className="gallery-added-pill">{overlap.pill}</span>
                ) : count !== undefined ? (
                  <span className="gallery-add-count">约 {count.toLocaleString()} 张</span>
                ) : null}
              </label>
            </div>
            {expanded.has(path) && (
              <FolderPicker
                mount={mount}
                mountsLoading={mountsLoading}
                pendingMountIds={pendingMountIds}
                refPath={dir.ref}
                depth={depth + 1}
                picked={picked}
                overlapInfo={overlapInfo}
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
