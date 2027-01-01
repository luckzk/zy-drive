// SPDX-License-Identifier: MIT
// FileGrid — the grid file view (v0.13.0). Same data and same
// behaviour as FileTable (list view), only the layout differs:
// cards with a thumbnail (when the node has one) or a large
// type icon, name, and size + modification time. Click selects
// (and opens the Inspector), double-click / Enter enters a
// folder, checkbox toggles multi-select, right-click opens the
// same context menu as the table. The parent (FileBrowser)
// switches between the two views; the choice persists in
// localStorage (key zydrive.view, default list).
import { useEffect, useRef, useState } from 'react'
import type { Node } from '../rpc'
import { formatSize, formatTime } from '../lib/format'
import { useListKeyboard } from '../lib/useListKeyboard'
import { staggerStyle } from './motion'
import type { SortDir, SortKey } from './FileTable'
import { FileTypeIcon, IconDownload, IconExpand, IconPlay } from './icons'
import StarButton from './StarButton'
import TypePill from './TypePill'
import { tierOf } from './previewShared'
import type { FileDnd } from './file-browser/utils'
import { api } from '../api/client'
import {
  createThumbQueue,
  gridThumbNeedsFetch,
  thumbFingerprint,
  thumbRequestWidth,
  type GridThumbState,
  type ThumbQueueHandle,
} from '../lib/gallery'
import type { GalleryThumbResult } from '../rpc'
import { EqualizerBars } from './musicShared'

// GridThumb: image/video card cover from the unified gallery
// thumbnail service (sourceID "" = shared bucket) — native-tier
// drives answer with their official thumbnail, the rest are
// generated locally and cached; vault mounts get a placeholder
// from the backend, never a plaintext cache. This replaces the
// old image-only fallback that loaded the ORIGINAL via the
// preview URL (slow, and videos got nothing at all — no driver
// ever filled Node.thumbUrl). Same discipline as the gallery:
// only near-viewport cards ask, at most 6 in flight, queued
// asks cancel when scrolled past, failure falls back to the
// big type icon.
//
// Invalidation: the card key is the file ref, so a refresh
// reuses this component with a fresh Node object — the ask
// state must therefore be keyed by the file VERSION
// (thumbFingerprint: mount/ref/kind/size/modTime, the backend
// cache key's fields), never terminal. Same path replaced
// (size/modTime moved) re-asks and shows the new cover; a
// failure retries when the listing refreshes (refreshEpoch
// bumped by FileBrowser on every successful re-list); an
// unchanged loaded cover is never re-asked, so refresh and
// scrolling cause no refetch flicker. Decision logic is the
// pure gridThumbNeedsFetch in lib/gallery.ts.
const gridThumbQueue = createThumbQueue(6)

type GridThumbAsk = GridThumbState & {
  url: string | null
  // mount+ref+kind the url belongs to: while a replaced file
  // re-asks, its old cover stays up (no icon flash); a cover
  // from a different mount/ref is never shown for this card.
  identity: string
}

function GridThumb({
  mountID,
  node,
  kind,
  refreshEpoch,
}: {
  mountID: string
  node: Node
  kind: 'image' | 'video'
  refreshEpoch: number
}) {
  const ref = useRef<HTMLSpanElement>(null)
  const [ask, setAsk] = useState<GridThumbAsk | null>(null)
  const fingerprint = thumbFingerprint(mountID, node.ref, kind, node.size, node.modTime)
  const identity = [mountID, node.ref, kind].join('\n')
  const needsFetch = gridThumbNeedsFetch(ask, fingerprint, refreshEpoch)
  // One effect run per distinct ask: unchanged loaded covers
  // keep fetchKey '' across refreshes/scrolls (no observer, no
  // refetch); a changed version or a post-refresh failure
  // retry gets a new key and re-asks (still only near the
  // viewport, still through the 6-wide queue).
  const fetchKey = needsFetch ? `${fingerprint}\n${refreshEpoch}` : ''
  // Latest node fields for the ask, without making the effect
  // depend on the Node object identity (a refresh replaces
  // every Node; only fingerprint/epoch changes may re-ask).
  const askRef = useRef({ mountID, node, kind, fingerprint, identity, refreshEpoch })
  askRef.current = { mountID, node, kind, fingerprint, identity, refreshEpoch }
  useEffect(() => {
    const el = ref.current
    if (!el || !fetchKey) return
    let cancelled = false
    let handle: ThumbQueueHandle<GalleryThumbResult> | null = null
    const observer = new IntersectionObserver(
      (entries) => {
        const near = entries.some((en) => en.isIntersecting)
        if (!near) {
          if (handle?.cancel()) handle = null
          return
        }
        if (handle) return
        const a = askRef.current
        handle = gridThumbQueue.enqueue(() =>
          api.galleryThumbnail(
            '', a.mountID, a.node.ref, a.node.name, a.kind, a.node.size, a.node.modTime,
            thumbRequestWidth(ref.current?.clientWidth ?? 0, window.devicePixelRatio),
          ),
        )
        const settle = (url: string | null) => {
          if (cancelled) return
          setAsk({
            fingerprint: a.fingerprint,
            identity: a.identity,
            status: url ? 'loaded' : 'failed',
            epoch: a.refreshEpoch,
            url,
          })
        }
        handle.promise
          .then((res) => settle(res.placeholder || !res.url ? null : res.url))
          .catch((e) => {
            if (cancelled) return
            if (e instanceof Error && e.message === 'thumb-queue-cancelled') {
              handle = null
              return
            }
            settle(null)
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
  }, [fetchKey])
  const url = ask?.identity === identity ? ask.url : null
  if (!url) {
    // Loading and placeholder share the big-icon look: no broken
    // image box, no layout jump when the cover lands.
    return (
      <span ref={ref} className="file-grid-thumb-inner">
        <FileTypeIcon name={node.name} isDir={node.isDir} size={72} />
      </span>
    )
  }
  return (
    <span ref={ref} className="file-grid-thumb-inner">
      <img draggable={false}
        src={url}
        alt=""
        onError={() => {
          // A native link that will not load (expired, offline)
          // falls back to the icon, retryable on the next
          // listing refresh. Only the CURRENT version's cover
          // may fail the card: a stale cover erroring while its
          // replacement is already being asked must not cancel
          // that ask.
          setAsk((prev) =>
            prev && prev.fingerprint === fingerprint && prev.url === url
              ? { ...prev, status: 'failed', epoch: refreshEpoch, url: null }
              : prev,
          )
        }}
      />
      {kind === 'video' && (
        <span className="file-grid-play-badge" aria-hidden="true">
          <IconPlay size={18} />
        </span>
      )}
    </span>
  )
}

export default function FileGrid({
  nodes,
  mountID,
  thumbRefreshEpoch = 0,
  selectedId,
  checked,
  onSelect,
  onToggleCheck,
  onOpen,
  onContextMenu,
  onPreview,
  onDownload,
  favoriteRefs,
  onToggleFavorite,
  onUploadFiles,
  // v0.62.0 (M1): same playing-row contract as FileTable.
  playingRef,
  playing,
  onPlayAudio,
  onRowClick,
  onExtendSelect,
  dnd,
  // 批3：网格补排序/全选入口（与列表表头同一状态，父级传入）。
  sortKey,
  sortDir,
  onSort,
  allChecked,
  someChecked,
  onToggleCheckAll,
}: {
  nodes: Node[]
  // v0.53.0: the thumbnail fallback needs the mount to ask
  // for a preview URL. Absent = no fallback, big icon only.
  mountID?: string
  // Bumped by FileBrowser on every successful re-list (manual
  // refresh, background refresh, navigation): failed covers
  // retry then, unchanged loaded covers do not re-ask.
  thumbRefreshEpoch?: number
  selectedId: string | null
  checked: Set<string>
  onSelect: (n: Node | null) => void
  onToggleCheck: (n: Node) => void
  onOpen: (n: Node) => void
  // Right-click menu (v0.10.0): the parent decides whether the
  // card acts alone or as part of the checked set.
  onContextMenu?: (n: Node, e: React.MouseEvent) => void
  // Fullscreen preview (v0.14.0): double-click / Space on a file.
  onPreview?: (n: Node) => void
  // v0.53.0: hover quick action — download this one file.
  onDownload?: (n: Node) => void
  // v0.53.0: favorite stars — same StarButton show/hide rules
  // as the table (hover the card, or already starred). Absent =
  // no star on the card.
  favoriteRefs?: Set<string>
  onToggleFavorite?: (n: Node) => void
  // v0.53.0: empty-state upload button (the parent's
  // handlePickFiles). Absent = the plain empty state.
  onUploadFiles?: () => void
  playingRef?: string | null
  playing?: boolean
  onPlayAudio?: (n: Node) => void
  onRowClick?: (n: Node, e: React.MouseEvent, isSelected: boolean) => void
  onExtendSelect?: (index: number) => void
  dnd?: FileDnd
  sortKey?: SortKey
  sortDir?: SortDir
  onSort?: (key: SortKey) => void
  allChecked?: boolean
  someChecked?: boolean
  onToggleCheckAll?: () => void
}) {
  // Arrow-key navigation (v0.53.0, shared with the table):
  // ↑/↓ moves the selection, Enter / Space activates the card
  // (folder → enter, file → fullscreen preview, same as
  // double-click).
  const { getRowProps } = useListKeyboard({
    items: nodes,
    keyOf: (n) => n.ref || n.path,
    selectedKey: selectedId,
    onSelect,
    onActivate: (n) => {
      if (n.isDir) onOpen(n)
      else onPreview?.(n)
    },
    grid: true,
    onExtendSelect,
    onMenuKey: onContextMenu
      ? (n, x, y) =>
          onContextMenu(n, { preventDefault: () => {}, clientX: x, clientY: y } as React.MouseEvent)
      : undefined,
  })
  if (nodes.length === 0) {
    return (
      <div className="empty">
        <h2>这个文件夹是空的</h2>
        <p>把文件拖进来，或点上传文件按钮。</p>
        {onUploadFiles && (
          <button type="button" className="btn" onClick={onUploadFiles}>
            上传文件
          </button>
        )}
      </div>
    )
  }
  const sortLabel = (key: SortKey, label: string) => (
    <button
      type="button"
      className={`grid-sort-btn${sortKey === key ? ' active' : ''}`}
      onClick={() => onSort?.(key)}
      aria-label={`按${label}排序`}
      aria-pressed={sortKey === key}
    >
      {label}
      {sortKey === key ? (sortDir === 'asc' ? ' ↑' : ' ↓') : ''}
    </button>
  )
  return (
    <>
      {(onSort || onToggleCheckAll) && (
        <div className="file-grid-head">
          {onToggleCheckAll && (
            <label className="file-grid-checkall">
              <input
                type="checkbox"
                checked={allChecked ?? false}
                ref={(el) => {
                  if (el) el.indeterminate = !allChecked && !!someChecked
                }}
                onChange={() => onToggleCheckAll()}
                aria-label="全选"
              />
              全选
            </label>
          )}
          {onSort && (
            <span className="file-grid-sorts" role="group" aria-label="排序">
              {sortLabel('name', '名称')}
              {sortLabel('size', '大小')}
              {sortLabel('modTime', '修改时间')}
            </span>
          )}
        </div>
      )}
    <div className="file-grid">
      {nodes.map((n, i) => {
        const key = n.ref || n.path
        const isSelected = selectedId === key
        const isChecked = checked.has(key)
        // v0.62.0 (M1): same playing-row contract as FileTable.
        const isPlayingRow = !n.isDir && playingRef != null && playingRef === key
        const isAudio = !n.isDir && tierOf(n) === 'audio'
        return (
          <div
            key={key}
            className={`file-grid-card stagger-item${isSelected ? ' selected' : ''}${isChecked ? ' checked' : ''}${isPlayingRow ? ' playing' : ''}${n.isDir && dnd?.dropKey === key ? (dnd.dropValid ? ' drop-target' : ' drop-invalid') : ''}`}
            style={staggerStyle(i)}
            draggable={!!dnd}
            data-drop-ref={n.isDir ? key : undefined}
            data-drop-name={n.isDir ? n.name : undefined}
            data-drop-path={n.isDir ? n.path : undefined}
            onDragStart={dnd ? (e) => dnd.onDragStart(n, e) : undefined}
            onDragEnd={dnd ? () => dnd.onDragEnd() : undefined}
            onDragOver={dnd && n.isDir ? (e) => dnd.onDragOverFolder(n, e) : undefined}
            onDragLeave={dnd && n.isDir ? (e) => dnd.onDragLeaveFolder(n, e) : undefined}
            onDrop={dnd && n.isDir ? (e) => dnd.onDropFolder(n, e) : undefined}
            {...getRowProps(i, n)}
            aria-label={n.name}
            onClick={(e) => (onRowClick ? onRowClick(n, e, isSelected) : onSelect(isSelected ? null : n))}
            onDoubleClick={() => {
              if (n.isDir) onOpen(n)
              else onPreview?.(n)
            }}
            onContextMenu={(e) => {
              e.preventDefault()
              onContextMenu?.(n, e)
            }}
          >
            <span className="file-grid-check" onClick={(e) => e.stopPropagation()}>
              <input
                type="checkbox"
                checked={isChecked}
                onChange={() => onToggleCheck(n)}
                aria-label={`选择 ${n.name}`}
              />
            </span>
            {favoriteRefs && (
              <span className="file-grid-star" onClick={(e) => e.stopPropagation()}>
                <StarButton faved={favoriteRefs.has(key)} onToggle={() => onToggleFavorite?.(n)} />
              </span>
            )}
            <span className="file-grid-thumb">
              {mountID && !n.isDir && (tierOf(n) === 'image' || tierOf(n) === 'video' || tierOf(n) === 'video-unplayable') ? (
                <GridThumb mountID={mountID} node={n} kind={tierOf(n) === 'image' ? 'image' : 'video'} refreshEpoch={thumbRefreshEpoch} />
              ) : (
                <FileTypeIcon name={n.name} isDir={n.isDir} size={72} />
              )}
              <span className="file-grid-quick">
                {!n.isDir && (
                  <>
                    {isAudio && !isPlayingRow ? (
                      <button
                        type="button"
                        className="icon-btn"
                        title="播放"
                        aria-label={`播放 ${n.name}`}
                        onClick={(e) => {
                          e.stopPropagation()
                          if (onPlayAudio) onPlayAudio(n)
                          else onPreview?.(n)
                        }}
                      >
                        <IconPlay size={16} />
                      </button>
                    ) : (
                      !isPlayingRow && (
                        <button
                          type="button"
                          className="icon-btn"
                          title="预览"
                          aria-label={`预览 ${n.name}`}
                          onClick={(e) => {
                            e.stopPropagation()
                            onPreview?.(n)
                          }}
                        >
                          <IconExpand size={16} />
                        </button>
                      )
                    )}
                  </>
                )}
                <button
                  type="button"
                  className="icon-btn"
                  title="下载"
                  aria-label={`下载 ${n.name}`}
                  onClick={(e) => {
                    e.stopPropagation()
                    onDownload?.(n)
                  }}
                >
                  <IconDownload size={16} />
                </button>
              </span>
            </span>
            <span className="file-grid-name" title={n.name}>
              {n.name}
            </span>
            <span className="file-grid-meta">
              {!n.isDir && <TypePill name={n.name} isDir={false} />}
              <span className="file-grid-meta-text">{n.isDir ? '—' : formatSize(n.size)} · {formatTime(n.modTime)}</span>
              {isPlayingRow && (
                <>
                  {' · '}
                  <span className="now">正在播放</span> {playing && <EqualizerBars color="var(--success)" />}
                </>
              )}
            </span>
          </div>
        )
      })}
    </div>
    </>
  )
}
