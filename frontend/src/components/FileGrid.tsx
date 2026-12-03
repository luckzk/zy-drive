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
import { useState } from 'react'
import type { Node } from '../mygo'
import { formatSize, formatTime } from '../lib/format'
import { useListKeyboard } from '../lib/useListKeyboard'
import { staggerStyle } from './motion'
import { FileTypeIcon, IconDownload, IconExpand, IconPlay } from './icons'
import StarButton from './StarButton'
import { tierOf, usePreviewSource } from './previewShared'
import { EqualizerBars } from './musicShared'

// ImageThumb (v0.53.0): an image file with no driver thumbnail
// falls back to the preview URL as its thumbnail — the same
// usePreviewSource the fullscreen preview uses (DirectURL
// first, otherwise zydrive-preview://). A failed load falls
// back to the big type icon, so a broken preview never leaves
// a broken-image box on the card.
function ImageThumb({ mountID, node }: { mountID: string; node: Node }) {
  const [failed, setFailed] = useState(false)
  const source = usePreviewSource(mountID, node.ref, 'image', 0)
  if (failed || source.status !== 'ready' || !source.url) {
    return <FileTypeIcon name={node.name} isDir={node.isDir} size={40} />
  }
  return <img src={source.url} alt="" onError={() => setFailed(true)} />
}

export default function FileGrid({
  nodes,
  mountID,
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
}: {
  nodes: Node[]
  // v0.53.0: the thumbnail fallback needs the mount to ask
  // for a preview URL. Absent = no fallback, big icon only.
  mountID?: string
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
  return (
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
            className={`file-grid-card stagger-item${isSelected ? ' selected' : ''}${isChecked ? ' checked' : ''}${isPlayingRow ? ' playing' : ''}`}
            style={staggerStyle(i)}
            {...getRowProps(i, n)}
            aria-label={n.name}
            onClick={() => onSelect(isSelected ? null : n)}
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
              {n.thumbUrl ? (
                <img src={n.thumbUrl} alt="" />
              ) : mountID && tierOf(n) === 'image' ? (
                <ImageThumb mountID={mountID} node={n} />
              ) : (
                <FileTypeIcon name={n.name} isDir={n.isDir} size={40} />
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
              {n.isDir ? '—' : formatSize(n.size)} · {formatTime(n.modTime)}
              {isPlayingRow && (
                <>
                  {' · '}
                  <span className="now">正在播放</span> {playing && <EqualizerBars color="#16a34a" />}
                </>
              )}
            </span>
          </div>
        )
      })}
    </div>
  )
}
