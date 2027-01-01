// SPDX-License-Identifier: MIT
// FileTable — the middle file list. Rows come from the backend via
// api.browse; this component never invents rows. Click selects (and
// opens the Inspector), double-click enters a folder, checkbox
// toggles multi-select. Clicking an already-selected row deselects it.
//
// v0.15.0: sortable column headers （名称/大小/修改时间；文件夹
// 永远置顶，Finder 习惯）and a select-all checkbox in the header
// row (Demo v8 #checkAll). The rows arrive already sorted from the
// parent — sorting state lives in FileBrowser so the grid view
// shares the same order; this component only renders the headers
// and reports header clicks back.
import type { Node } from '../rpc'
import { formatSize, formatTime } from '../lib/format'
import { storageClassBadge, storageClassLabel } from '../lib/storageClass'
import { useListKeyboard } from '../lib/useListKeyboard'
import { staggerStyle } from './motion'
import { FileTypeIcon, IconPlay, IconShare } from './icons'
import StarButton from './StarButton'
import TypePill from './TypePill'
import { tierOf } from './previewShared'
import type { FileDnd } from './file-browser/utils'
import { EqualizerBars } from './musicShared'

export type SortKey = 'name' | 'size' | 'modTime'
export type SortDir = 'asc' | 'desc'

export default function FileTable({
  nodes,
  selectedId,
  checked,
  onSelect,
  onToggleCheck,
  onOpen,
  onContextMenu,
  onPreview,
  sortKey,
  sortDir,
  onSort,
  allChecked,
  someChecked,
  onToggleCheckAll,
  // v0.32.0: favorite stars — the parent owns the set (one
  // listFavorites call per directory load, never one isFavorite
  // per row). Absent = no star column (grid view, dialogs).
  favoriteRefs,
  onToggleFavorite,
  // v0.53.0: empty-state upload button (the parent's
  // handlePickFiles). Absent = the plain empty state.
  onUploadFiles,
  // v0.62.0 (M1): the playing audio row — ref of the track in
  // this directory (null when no audio session here), whether
  // it is currently playing (the EQ bars animate), and the ▶
  // button handler for audio rows. Absent = no audio
  // affordances (dialogs that reuse this table).
  playingRef,
  playing,
  onPlayAudio,
  onRowClick,
  onExtendSelect,
  dnd,
}: {
  nodes: Node[]
  selectedId: string | null
  checked: Set<string>
  onSelect: (n: Node | null) => void
  onToggleCheck: (n: Node) => void
  onOpen: (n: Node) => void
  // Right-click menu (v0.10.0): the parent decides whether the
  // row acts alone or as part of the checked set.
  onContextMenu?: (n: Node, e: React.MouseEvent) => void
  // Fullscreen preview (v0.14.0): double-click / Space on a file.
  onPreview?: (n: Node) => void
  // Sorting (v0.15.0): the active key/direction, and the header
  // click callback. The parent owns the state (and persists it).
  sortKey?: SortKey
  sortDir?: SortDir
  onSort?: (key: SortKey) => void
  // Select-all (v0.15.0): whether every visible row is checked,
  // whether some are (indeterminate), and the header toggle.
  allChecked?: boolean
  someChecked?: boolean
  onToggleCheckAll?: () => void
  favoriteRefs?: Set<string>
  onToggleFavorite?: (n: Node) => void
  // v0.53.0: empty-state upload button (the parent's
  // handlePickFiles). Absent = the plain empty state.
  onUploadFiles?: () => void
  // v0.62.0 (M1): the playing audio row — ref of the track in
  // this directory (null when no audio session here), whether
  // it is currently playing (the EQ bars animate), and the ▶
  // button handler for audio rows. Absent = no audio
  // affordances (dialogs that reuse this table).
  playingRef?: string | null
  playing?: boolean
  onPlayAudio?: (n: Node) => void
  // 批2：Shift 点选范围 / ⌘点选多选由父级处理；不传走原
  // 单击选中/取消。
  onRowClick?: (n: Node, e: React.MouseEvent, isSelected: boolean) => void
  onExtendSelect?: (index: number) => void
  // 批4 拖拽移动：行可拖、文件夹行是落点（父级持有状态）。
  dnd?: FileDnd
}) {
  // Arrow-key navigation (v0.53.0, shared with the grid):
  // ↑/↓ moves the selection, Enter / Space activates the row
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
    <button type="button" className="sort-btn" onClick={() => onSort?.(key)} aria-label={`按${label}排序`}>
      {label}
      {sortKey === key ? (sortDir === 'asc' ? ' ↑' : ' ↓') : ''}
    </button>
  )
  return (
    <table className="file-table">
      {/* 批3 列宽：名称列吃满全部可用宽（旧封顶 clamp +
          spacer 平分，1440 宽名称与 spacer 各 414、长名
          373 截断右侧空 414）。类型/大小/时间/星标定宽
          靠右，窄窗名称缩、截断带 title。 */}
      <colgroup>
        <col style={{ width: 32 }} />
        <col className="col-name" />
        <col className="col-type" />
        <col className="col-size" />
        <col className="col-time" />
        {favoriteRefs && <col style={{ width: 32 }} />}
      </colgroup>
      <thead>
        <tr>
          <th className="check-cell" style={{ width: 32 }}>
            <input
              className="row-check-all"
              type="checkbox"
              checked={allChecked ?? false}
              ref={(el) => {
                if (el) el.indeterminate = !allChecked && !!someChecked
              }}
              onChange={() => onToggleCheckAll?.()}
              aria-label="全选"
            />
          </th>
          <th>{sortLabel('name', '名称')}</th>
          <th>类型</th>
          <th className="num">{sortLabel('size', '大小')}</th>
          <th>{sortLabel('modTime', '修改时间')}</th>
          {favoriteRefs && <th style={{ width: 32 }} aria-label="收藏" />}
        </tr>
      </thead>
      <tbody>
        {nodes.map((n, i) => {
          const key = n.ref || n.path
          const isSelected = selectedId === key
          const isChecked = checked.has(key)
          // v0.62.0 (M1): the row of the track the music session
          // is playing (this mount, this directory). It gets the
          // "正在播放" badge + EQ bars while playing; every other
          // audio row gets a ▶ button instead.
          const isPlayingRow = !n.isDir && playingRef != null && playingRef === key
          const isAudio = !n.isDir && tierOf(n) === 'audio'
          return (
            <tr
              key={key}
              className={`file-row stagger-item${isSelected ? ' selected' : ''}${isChecked ? ' checked' : ''}${isPlayingRow ? ' playing' : ''}${n.isDir && dnd?.dropKey === key ? (dnd.dropValid ? ' drop-target' : ' drop-invalid') : ''}`}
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
              <td className="check-cell" onClick={(e) => e.stopPropagation()}>
                <input
                  className="row-check"
                  type="checkbox"
                  checked={isChecked}
                  onChange={() => onToggleCheck(n)}
                  aria-label={`选择 ${n.name}`}
                />
              </td>
              <td>
                <span className="row-name">
                  <span className="file-icon" aria-hidden>
                    <FileTypeIcon name={n.name} isDir={n.isDir} />
                  </span>
                  <span className="row-name-text" title={n.name}>{n.name}</span>
                  {n.isDir && <span className="muted">›</span>}
                  {/* v0.72.10: S3 非标准存储类型小徽标（IA/GIR/GDA…），
                      标准不显示免噪音；flex:none 不挤压文件名。 */}
                  {!n.isDir && storageClassBadge(n.storageClass) && (
                    <span className="badge badge-cyan storage-badge" title={`存储类型：${storageClassLabel(n.storageClass)}`}>
                      {storageClassBadge(n.storageClass)}
                    </span>
                  )}
                  {/* v0.72.10: 已分享小图标（node.shared，有才显示；
                      只读共享再加「只读」徽标）。 */}
                  {n.shared && (
                    <span className="row-shared" title={n.sharedReadOnly ? '已分享（只读）' : '已分享'} aria-label={n.sharedReadOnly ? '已分享（只读）' : '已分享'}>
                      <IconShare size={12} />
                    </span>
                  )}
                  {n.sharedReadOnly && (
                    <span className="badge badge-amber storage-badge" title="别人分享给你的，只读，不能改">
                      只读
                    </span>
                  )}
                  {/* v0.72.10: Dropbox 不可下载（只读共享文件）。 */}
                  {n.notDownloadable && (
                    <span className="badge badge-amber storage-badge" title="这个文件被设为不可下载">
                      不可下载
                    </span>
                  )}
                  {isPlayingRow && (
                    <span className="row-eq-slot" aria-hidden>
                      {playing && <EqualizerBars color="var(--success)" />}
                    </span>
                  )}
                  {isPlayingRow && <span className="now">正在播放</span>}
                  {isAudio && !isPlayingRow && onPlayAudio && (
                    <button
                      type="button"
                      className="row-play"
                      aria-label={`播放 ${n.name}`}
                      title="播放"
                      onClick={(e) => {
                        e.stopPropagation()
                        onPlayAudio(n)
                      }}
                    >
                      <IconPlay size={11} />
                    </button>
                  )}
                </span>
              </td>
              <td>{!n.isDir && <TypePill name={n.name} isDir={false} />}</td>
              <td className="num">{n.isDir ? '—' : formatSize(n.size)}</td>
              <td className="muted">{formatTime(n.modTime)}</td>
              {favoriteRefs && (
                <td onClick={(e) => e.stopPropagation()}>
                  <StarButton faved={favoriteRefs.has(key)} onToggle={() => onToggleFavorite?.(n)} />
                </td>
              )}
            </tr>
          )
        })}
      </tbody>
    </table>
  )
}
