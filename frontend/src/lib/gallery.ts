// SPDX-License-Identifier: MIT
// gallery — pure helpers for the gallery page (source labels,
// month grouping, layout math, empty-state decisions), split
// out so node:test covers them without rendering React.
// No imports: this file must stay loadable by the Node tests.

export type GalleryThumbMode = 'native' | 'generated'
export type GalleryLayout = 'masonry' | 'grid'

export interface GallerySourceLike {
  id: string
  mountName: string
  path: string
  enabled: boolean
  itemCount: number
  imageCount?: number
  videoCount?: number
  thumbMode: GalleryThumbMode
}

export interface GalleryItemLike {
  sourceId: string
  modTime: string
  kind: string
}

/** How a source's thumbnails are made, in plain words. The
 * backend decides the mode; the UI only words it. */
export function thumbModeLabel(mode: GalleryThumbMode): string {
  return mode === 'native' ? '原生缩略图' : '本机生成缩略图'
}

/** Source card title: "OneDrive · 照片" / "OneDrive · 整个网盘"
 * (no nested brackets when a Toast wraps it in 「…」). */
export function sourceLabel(source: Pick<GallerySourceLike, 'mountName' | 'path'>): string {
  const path = source.path.replace(/^\/+|\/+$/g, '')
  return path ? `${source.mountName} · ${path}` : `${source.mountName} · 整个网盘`
}

/** Month bucket label for an ISO time: "2026年12月". Invalid
 * times land in 未知时间 rather than a made-up month. */
export function monthLabel(iso: string): string {
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return '未知时间'
  return `${d.getFullYear()} 年 ${d.getMonth() + 1} 月`
}

export interface MonthGroup<T> {
  label: string
  items: T[]
}

/** Group an already newest-first stream by month, preserving
 * order. Consecutive same-month items share one group. */
export function groupByMonth<T extends GalleryItemLike>(items: T[]): MonthGroup<T>[] {
  const groups: MonthGroup<T>[] = []
  for (const item of items) {
    const label = monthLabel(item.modTime)
    const last = groups[groups.length - 1]
    if (last && last.label === label) last.items.push(item)
    else groups.push({ label, items: [item] })
  }
  return groups
}

/** Count a source contributes to the stream under the
 * 展示视频 switch: videos hidden = photos only. Falls back to
 * itemCount when the split is unknown (old payloads). */
export function streamCount(source: GallerySourceLike, showVideos: boolean): number {
  if (showVideos) return source.itemCount
  return source.imageCount ?? Math.max(0, source.itemCount - (source.videoCount ?? 0))
}

/** Filter chips: 全部 + one per enabled source. A disabled
 * source never appears (its items are not in the stream).
 * Counts follow the 展示视频 switch, same as the stream. */
export function filterChips(
  sources: GallerySourceLike[],
  showVideos = true,
): { id: string; label: string; count: number }[] {
  const enabled = sources.filter((s) => s.enabled)
  const total = enabled.reduce((n, s) => n + streamCount(s, showVideos), 0)
  return [
    { id: '', label: '全部', count: total },
    ...enabled.map((s) => ({ id: s.id, label: sourceLabel(s), count: streamCount(s, showVideos) })),
  ]
}

/** Stable per-source colour (design mockup chips/cards carry a
 * source dot): hashed from the source id into a fixed palette,
 * so a source keeps its colour across sessions and surfaces. */
const SOURCE_COLORS = [
  '#22a35a', '#2f7fd0', '#e08a1e', '#c2507a',
  '#7a5fd0', '#1f9e9a', '#d05a3a', '#5a7d2a',
]
export function sourceColor(sourceId: string): string {
  let h = 0
  for (let i = 0; i < sourceId.length; i++) h = (h * 31 + sourceId.charCodeAt(i)) >>> 0
  return SOURCE_COLORS[h % SOURCE_COLORS.length]
}

/** Which empty state the page shows, or null when there is
 * content. Sources exist but all switched off is its own
 * state — telling the user to add a source would be wrong. */
export function galleryEmptyState(
  sources: GallerySourceLike[],
  totalItems: number,
  filterSourceId: string,
): 'no-sources' | 'all-off' | 'no-items' | 'filter-empty' | null {
  if (sources.length === 0) return 'no-sources'
  if (sources.every((s) => !s.enabled)) return 'all-off'
  if (totalItems > 0) return null
  return filterSourceId ? 'filter-empty' : 'no-items'
}

/** Pixel width to request for a card's thumbnail: the card's
 * actual display width × devicePixelRatio (capped at 2 —
 * Retina is 2, beyond that is bytes nobody can see), so a
 * 300px card on a Retina screen asks for 600 and the backend
 * serves its 640 tier instead of upscaling 320. Measured per
 * card at request time; loaded cards re-fetch only when a
 * column-count/window change grows them into a higher tier
 * (thumbNeedsUpgrade).
 * Unknown width (not laid out yet) falls back to 320. */
export function thumbRequestWidth(displayWidth: number, devicePixelRatio: number): number {
  if (!Number.isFinite(displayWidth) || displayWidth <= 0) return 320
  const dpr = Number.isFinite(devicePixelRatio) && devicePixelRatio > 0
    ? Math.min(devicePixelRatio, 2)
    : 1
  return Math.ceil(displayWidth * dpr)
}

/** Backend tier a request width lands in (mirrors
 * galleryThumbWidth in gallery_thumb.go: >800 → 960,
 * >400 → 640, else 320). */
export function thumbTier(requestWidth: number): number {
  if (!Number.isFinite(requestWidth) || requestWidth <= 400) return 320
  return requestWidth > 800 ? 960 : 640
}

/** A loaded card needs a sharper thumbnail when its display
 * size grew into a higher tier (fewer columns / wider
 * window): the loaded tier no longer covers card × DPR.
 * Same or lower tier keeps the loaded image — no refetch
 * churn when cards shrink. */
export function thumbNeedsUpgrade(loadedTier: number, displayWidth: number, devicePixelRatio: number): boolean {
  if (!loadedTier) return false
  return thumbTier(thumbRequestWidth(displayWidth, devicePixelRatio)) > loadedTier
}

/** Identity of one file version for thumbnail invalidation:
 * the same fields the backend cache key carries (mount, ref,
 * size, modTime — galleryThumbKey), plus kind. A same-path
 * replacement changes size and/or modTime, so its fingerprint
 * changes and the card re-asks instead of keeping the old
 * cover; an untouched file keeps its fingerprint across
 * refreshes and never re-fetches. */
export function thumbFingerprint(
  mountID: string,
  ref: string,
  kind: string,
  size: number,
  modTime: string,
): string {
  return [mountID, ref, kind, String(size), modTime].join('\n')
}

/** What a grid card remembers about its last thumbnail ask:
 * which file version it asked for, how that ended, and the
 * listing-refresh epoch the failure belongs to. */
export interface GridThumbState {
  fingerprint: string
  status: 'loaded' | 'failed'
  /** Refresh epoch at failure time; meaningless when loaded. */
  epoch: number
}

/** Should a grid card (re)ask for its thumbnail?
 * - never asked: yes
 * - fingerprint changed (same path, new size/modTime, or a
 *   different mount/ref/kind): yes, loaded or failed alike —
 *   the old cover/placeholder describes a file that is gone
 * - same version, loaded: no — a refresh, scroll or re-render
 *   must not refetch (and flicker) covers that are still right
 * - same version, failed: only when the listing has refreshed
 *   since the failure (epoch moved) — offline/auth-expired
 *   placeholders retry on refresh instead of sticking until
 *   the user leaves the folder, while scrolling past a failed
 *   card within one listing never re-hammers the drive. */
export function gridThumbNeedsFetch(
  state: GridThumbState | null,
  fingerprint: string,
  refreshEpoch: number,
): boolean {
  if (!state) return true
  if (state.fingerprint !== fingerprint) return true
  if (state.status === 'loaded') return false
  return state.epoch !== refreshEpoch
}

/** Density slider is 3–6 columns; anything else clamps. */
export function clampColumns(n: number): number {
  if (!Number.isFinite(n)) return 4
  return Math.min(6, Math.max(3, Math.round(n)))
}

/** Card aspect ratio for the masonry layout from known
 * dimensions; unknown dimensions get a 4:3 photo-ish box so
 * the layout does not jump when the thumbnail lands. Very
 * tall/wide images clamp so one panorama cannot wreck a
 * column. */
export function cardAspect(width?: number, height?: number): number {
  if (!width || !height || width <= 0 || height <= 0) return 4 / 3
  return Math.min(2.2, Math.max(0.45, width / height))
}

/** Why a card has no thumbnail, as the backend reports it
 * (GalleryThumbResult.reason) or the frontend infers from a
 * failed request / broken <img>. Retryable reasons (network,
 * auth, rate limit, transient) must never stick forever: the
 * card retries on reconnect / refocus / rescan / manual tap.
 * Definitive ones (broken file, unsupported format, no video
 * cover) only retry after a rescan clears the negative cache. */
export type ThumbPlaceholderReason =
  | 'network' | 'auth' | 'rate-limit' | 'transient'
  | 'broken' | 'missing' | 'unsupported' | 'no-cover' | 'too-large'

export function isRetryableThumbReason(reason: string | undefined): boolean {
  return reason === 'network' || reason === 'auth' ||
    reason === 'rate-limit' || reason === 'transient'
}

/** Classify a failed thumbnail request into a placeholder
 * reason. The backend's human sentences are the input (auth /
 * network wording from humanCloudError), never raw codes shown
 * to the user. Unknown failures are transient: retrying later
 * is the honest default, a permanent placeholder is not. */
export function thumbReasonFromError(message: string): ThumbPlaceholderReason {
  const m = message.toLowerCase()
  if (/授权已过期|重新授权|unauthorized|invalid_grant|invalid_token|401/.test(m)) return 'auth'
  if (/限流|429|rate.?limit|too many requests/.test(m)) return 'rate-limit'
  if (/网络不通|连接超时|connection|no such host|timed out|timeout|network|load failed|failed to fetch/.test(m)) return 'network'
  if (/找不到|404|not found|no such file/.test(m)) return 'missing'
  if (/没权限|403|permission denied|access denied/.test(m)) return 'auth'
  return 'transient'
}

/** Placeholder wording for a card with no thumbnail. The
 * reason wins over the format guess: an expired-authorization
 * HEIC says 授权已过期 (actionable), not HEIC 暂不支持. HEIC and
 * friends say why, videos on generated-tier drives say the
 * cover is missing (local frame extraction is not bundled). */
export function placeholderLabel(name: string, kind: string, reason?: string): string {
  switch (reason) {
    case 'auth': return '授权已过期，重新授权后重试'
    case 'network': return '网络不通，恢复后重试'
    case 'rate-limit': return '被网盘限流，稍后重试'
    case 'transient': return '缩略图暂时拿不到，稍后重试'
    case 'broken': return '文件可能已损坏'
    case 'missing': return '文件已不在网盘里'
    case 'too-large': return '文件太大，暂无缩略图'
    case 'no-cover': return '暂无封面'
    case 'unsupported': break // fall through to the format wording
    default: break
  }
  if (kind === 'video') return '暂无封面'
  const ext = name.split('.').pop()?.toLowerCase() ?? ''
  if (['heic', 'heif'].includes(ext)) return 'HEIC 暂不支持预览'
  if (['raw', 'cr2', 'cr3', 'nef', 'arw', 'dng', 'orf', 'rw2'].includes(ext)) {
    return 'RAW 暂不支持预览'
  }
  return '暂无缩略图'
}

/** Canonical gallery source path: leading slash, no trailing
 * slash (root stays "/"), duplicate slashes collapsed. The
 * picker, stored sources and overlap checks all speak this
 * form so "/照片/" and "照片" cannot slip past each other. */
export function normalizeGalleryPath(path: string): string {
  const parts = path.split('/').filter((p) => p !== '' && p !== '.')
  return parts.length === 0 ? '/' : `/${parts.join('/')}`
}

/** Do two source paths on the same drive overlap (equal, or
 * one containing the other)? Whole drive "/" contains every
 * folder; "/照片" contains "/照片/2026" but not "/照片备份".
 * Case-insensitive only for drives whose paths are
 * (Dropbox / OneDrive — the backend applies the same rule). */
export function galleryPathsOverlap(a: string, b: string, caseInsensitive = false): boolean {
  let x = normalizeGalleryPath(a)
  let y = normalizeGalleryPath(b)
  if (caseInsensitive) {
    x = x.toLowerCase()
    y = y.toLowerCase()
  }
  if (x === y || x === '/' || y === '/') return true
  return x.startsWith(`${y}/`) || y.startsWith(`${x}/`)
}

export interface GallerySourcePathLike {
  mountId: string
  path: string
}

/** First existing/picked source on the same drive that a
 * candidate would overlap, or null. Exact re-picks count as
 * overlap here; callers that allow idempotent re-add check
 * exactness first. */
export function findGalleryOverlap<T extends GallerySourcePathLike>(
  candidate: GallerySourcePathLike,
  others: T[],
  caseInsensitive = false,
): T | null {
  for (const other of others) {
    if (other.mountId !== candidate.mountId) continue
    if (galleryPathsOverlap(candidate.path, other.path, caseInsensitive)) return other
  }
  return null
}

/** Selection keys that are still actionable: present in the
 * currently loaded stream. Checked items that left the stream
 * (filter switch, source hidden/removed, scan prune) drop out
 * so the selection bar count always matches what download /
 * delete would actually touch. */
export function pruneChecked(checked: Set<string>, itemKeys: Iterable<string>): Set<string> {
  const present = new Set(itemKeys)
  const next = new Set<string>()
  for (const key of checked) {
    if (present.has(key)) next.add(key)
  }
  return next
}

/** Append a page without duplicating items already shown
 * (double-tapped 加载更多, or a scan shifting offsets between
 * pages). Order is preserved; first occurrence wins. */
export function appendGalleryPage<T>(
  existing: T[],
  page: T[],
  keyOf: (item: T) => string,
): T[] {
  const seen = new Set(existing.map(keyOf))
  const fresh = page.filter((item) => {
    const key = keyOf(item)
    if (seen.has(key)) return false
    seen.add(key)
    return true
  })
  return fresh.length === 0 ? existing : [...existing, ...fresh]
}

/** Apply one fetched page and advance the server window.
 * nextOffset moves by the RAW page size, never by how many
 * items survived de-duplication: when a scan inserts a page
 * worth of photos at the front between two fetches, the next
 * window is all duplicates — advancing by items.length would
 * re-request that same window forever （分页卡死）, while the
 * raw advance walks past it. freshCount 0 with rawCount > 0
 * is the drift signal the caller rebuilds from. */
export function applyGalleryPage<T>(
  existing: T[],
  page: T[],
  keyOf: (item: T) => string,
  requestedOffset: number,
): { items: T[]; freshCount: number; rawCount: number; nextOffset: number } {
  const items = appendGalleryPage(existing, page, keyOf)
  return {
    items,
    freshCount: items.length - existing.length,
    rawCount: page.length,
    nextOffset: requestedOffset + page.length,
  }
}

/** What 加载更多 should do next, given the loaded count, the
 * server total and the raw window offset. 'rebuild' = the
 * window already walked past the end yet items are missing
 * (front inserts the loaded stream never saw): an in-place
 * refresh re-reads from the top instead of fetching an
 * offset that can only return duplicates or nothing. */
export function galleryLoadMorePlan(
  loadedCount: number,
  total: number,
  nextOffset: number,
): 'fetch' | 'done' | 'rebuild' {
  if (loadedCount >= total) return 'done'
  if (nextOffset >= total) return 'rebuild'
  return 'fetch'
}

/** The real scroll container above an element: the first
 * ancestor whose computed overflow-y scrolls. The gallery
 * page lives inside App's anonymous overflowY:auto div —
 * there is no '.main' ancestor to closest() to, which is
 * why the old anchor silently never engaged. Structural
 * typing so node:test can drive it with fake nodes. */
export interface ScrollAncestorLike<T> {
  parentElement: T | null
}
export function findScrollAncestor<T extends ScrollAncestorLike<T>>(
  el: T | null,
  overflowYOf: (node: T) => string,
): T | null {
  let node = el?.parentElement ?? null
  while (node) {
    const overflow = overflowYOf(node)
    if (overflow === 'auto' || overflow === 'scroll' || overflow === 'overlay') {
      return node
    }
    node = node.parentElement
  }
  return null
}

/** May a finished boundary loadMore move the preview? Only
 * when the user is still on the exact item that asked, in
 * the same open session (generation unchanged): closing the
 * preview or arrowing away while the page loads must not
 * reopen it or yank the user forward on completion. */
export function shouldAdvanceOverlay(
  captured: { key: string; generation: number },
  current: { key: string | null; generation: number },
): boolean {
  return current.key === captured.key && current.generation === captured.generation
}

/** Key after `boundaryKey` in the applied stream, or null
 * when the boundary item is last (or gone). Advancing by
 * key, not by remembered index, stays right when a drift
 * rebuild reorders the stream under the preview. */
export function nextOverlayKey(keys: string[], boundaryKey: string): string | null {
  const i = keys.indexOf(boundaryKey)
  return i >= 0 && i + 1 < keys.length ? keys[i + 1] : null
}

/** Targets a batch operation actually succeeded on, matched
 * by the refs the backend reports back (transfer srcRefs /
 * move done refs). Skipped and failed items are absent, so
 * their checkboxes survive for a retry; a group where one
 * file queued and one was skipped unchecks only the queued
 * one. Null/empty success refs (null transfer rows) match
 * nothing. */
export function batchSucceeded<T extends { ref: string }>(
  targets: T[],
  successRefs: Iterable<string | null | undefined>,
): T[] {
  const ok = new Set<string>()
  for (const ref of successRefs) {
    if (ref) ok.add(ref)
  }
  return targets.filter((t) => ok.has(t.ref))
}

/** Did the thumbnail cache get wiped between two info
 * polls? A clear drops size and file count to ~0 in one
 * step; routine eviction only trims to ~90% of the limit,
 * and ordinary browsing grows the cache. A drop past half
 * (with something there before) is the clear signal the
 * gallery uses to retry placeholders — there is no backend
 * event for a sidebar/settings cache clear. */
export function thumbCacheCleared(
  prev: { sizeBytes: number; fileCount: number } | null,
  next: { sizeBytes: number; fileCount: number },
): boolean {
  if (!prev || prev.fileCount <= 0 || prev.sizeBytes <= 0) return false
  return next.fileCount * 2 < prev.fileCount && next.sizeBytes * 2 < prev.sizeBytes
}

/** Parent ref of a gallery item, for the external player's
 * subtitle lookup (dirRef). Display-path refs only; an
 * ID-shaped ref yields '' (unknown), never a guess. */
export function parentRefOf(ref: string): string {
  const clean = ref.replace(/\/+$/, '')
  const i = clean.lastIndexOf('/')
  return i > 0 ? clean.slice(0, i) : ''
}

/** Thumbnail request queue: at most `limit` galleryThumbnail
 * calls in flight, the rest wait. Fast scrolling used to fire
 * hundreds of concurrent RPCs (one per card entering the
 * 400px margin). A queued task can be cancelled when its card
 * leaves the viewport or unmounts, so scrolling past a month
 * does not leave its thumbnails queued ahead of the ones now
 * on screen; a started task cannot be aborted (the RPC bridge
 * has no signal), it just finishes into the backend cache. */
export interface ThumbQueueHandle<T> {
  promise: Promise<T>
  /** True when the task was still queued and got dropped. */
  cancel: () => boolean
}

export function createThumbQueue(limit: number) {
  let active = 0
  type Entry = {
    task: () => Promise<unknown>
    resolve: (v: never) => void
    reject: (e: unknown) => void
    started: boolean
    cancelled: boolean
  }
  const waiting: Entry[] = []
  const pump = () => {
    while (active < limit && waiting.length > 0) {
      const entry = waiting.shift()!
      if (entry.cancelled) continue
      entry.started = true
      active++
      entry.task().then(
        (v) => { active--; entry.resolve(v as never); pump() },
        (e) => { active--; entry.reject(e); pump() },
      )
    }
  }
  return {
    enqueue<T>(task: () => Promise<T>): ThumbQueueHandle<T> {
      let entry!: Entry
      const promise = new Promise<T>((resolve, reject) => {
        entry = {
          task: task as () => Promise<unknown>,
          resolve: resolve as (v: never) => void,
          reject,
          started: false,
          cancelled: false,
        }
        waiting.push(entry)
      })
      pump()
      return {
        promise,
        cancel: () => {
          if (entry.started || entry.cancelled) return false
          entry.cancelled = true
          const i = waiting.indexOf(entry)
          if (i >= 0) waiting.splice(i, 1)
          entry.reject(new Error('thumb-queue-cancelled'))
          return true
        },
      }
    },
  }
}
