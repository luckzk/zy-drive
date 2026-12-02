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
import type { Node } from '../mygo'
import { formatSize, formatTime } from '../lib/format'
import { useListKeyboard } from '../lib/useListKeyboard'
import { staggerStyle } from './motion'
import { FileTypeIcon } from './icons'
import StarButton from './StarButton'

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
  onUploadFiles?: () => void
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
      <colgroup>
        <col style={{ width: 32 }} />
        <col />
        <col style={{ width: 96 }} />
        <col style={{ width: 160 }} />
        {favoriteRefs && <col style={{ width: 32 }} />}
      </colgroup>
      <thead>
        <tr>
          <th style={{ width: 32 }}>
            <input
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
          return (
            <tr
              key={key}
              className={`stagger-item${isSelected ? ' selected' : ''}${isChecked ? ' checked' : ''}`}
              style={staggerStyle(i)}
              {...getRowProps(i, n)}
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
              <td onClick={(e) => e.stopPropagation()}>
                <input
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
                  <span className="row-name-text">{n.name}</span>
                  {n.isDir && <span className="muted">›</span>}
                </span>
              </td>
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
