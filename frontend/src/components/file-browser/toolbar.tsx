// SPDX-License-Identifier: MIT
import { useEffect, useState, type Dispatch, type SetStateAction } from 'react'
import { isDesktopShell } from '../../rpc'
import type { Cloud189Family, Mount, Node } from '../../rpc'
import { api, friendlyError } from '../../api/client'
import { formatSize } from '../../lib/format'
import type { ToastAction } from '../Toasts'
import { IconClose, IconCopy, IconDownload, IconGrid, IconList, IconMove, IconNewFolder, IconRefresh, IconTrash, IconUpload, IconUploadFolder } from '../icons'
import ZySelect from '../ZySelect'
import type { Crumb } from './utils'

// ViewToggle — the list/grid segmented control (v0.13.0).
// Built in our own Drime tokens (see .view-toggle in tokens.css).
// The glyphs are flat-color-icons `list` / `grid` (v0.33.0,
// coloured — user decision: the whole header is colourful).
// The snippet's trailing info button is intentionally not built —
// there is nothing to explain about the toggle itself.
export function ViewToggle({ view, onChange }: { view: 'list' | 'grid'; onChange: (v: 'list' | 'grid') => void }) {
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

// （虚拟子挂载）：文件列表、容量、上传下载、同步任务天然
// 隔离，不动 provider；首次切到某家庭时自动建它的挂载，
// 之后直接切。已有家庭云独立挂载就是这里的家庭空间，兼容。
// 189 空间切换（v0.72.18）：个人云 / 各家庭云在文件列表顶部
// 切换，不必先单独添加家庭云挂载。底层仍是每空间一个挂载
// （虚拟子挂载）：文件列表、容量、上传下载、同步任务天然
// 隔离，不动 provider；首次切到某家庭时自动建它的挂载，
// 之后直接切。已有家庭云独立挂载就是这里的家庭空间，兼容。
const cloud189FamiliesCache = new Map<string, Cloud189Family[]>()

export function Cloud189SpaceSwitcher({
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
  // v0.73.6：ZySelect 自定义下拉，不用原生 <select>——原生
  // 菜单是 macOS 画的蓝色高亮，跟 ZyDrive 风格不搭（用户
  // 2026-12-21 截图指出）。菜单比触发器宽，家庭名（含手机号
  // 那种长名）尽量一行看全，实在太长省略 + title 看全名。
  return (
    <ZySelect
      fit
      ariaLabel="切换个人云 / 家庭云"
      style={{ maxWidth: 200, flexShrink: 0 }}
      menuMinWidth={240}
      value={current}
      busy={busy}
      onChange={(v) => void switchTo(v)}
      options={[
        { value: 'personal', label: '个人云' },
        ...families.map((f) => ({
          value: f.familyId,
          label: f.name ? `家庭云·${f.name}` : '家庭云',
        })),
      ]}
    />
  )
}

export function DropHighlight({ dragOver }: { dragOver: boolean }) {
  return (
    <>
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
        background: 'color-mix(in srgb, var(--brand) 12%, transparent)',
        border: '2px dashed var(--brand)',
        borderRadius: 'var(--radius)',
        opacity: dragOver ? 1 : 0,
        transform: dragOver ? 'scale(1)' : 'scale(0.98)',
        transition:
          'opacity 500ms cubic-bezier(0.22,1,0.36,1), transform 500ms cubic-bezier(0.22,1,0.36,1)',
      }}
    >
      <span style={{ fontSize: 14, fontWeight: 400, lineHeight: '20px', color: 'var(--ink)' }}>
        {isDesktopShell() ? '松开以选择上传文件夹' : '拖拽上传仅在 ZyDrive 桌面窗口中可用'}
      </span>
    </div>
    </>
  )
}

export function BrowserToolbar({
  mount,
  mounts,
  crumbs,
  setCrumbs,
  filter,
  setFilter,
  nodes,
  totalFileBytes,
  resetNewFolderClose,
  setNewFolderName,
  setNewFolderError,
  setNewFolderOpen,
  handlePickFiles,
  handlePickFolders,
  view,
  setView,
  loading,
  refreshing,
  setRefreshing,
  load,
  onSwitchMount,
  onMountsChanged,
  onToast,
  onOpenSearch,
}: {
  mount: Mount
  mounts: Mount[]
  crumbs: Crumb[]
  setCrumbs: Dispatch<SetStateAction<Crumb[]>>
  filter: string
  setFilter: Dispatch<SetStateAction<string>>
  nodes: Node[]
  totalFileBytes: number
  resetNewFolderClose: () => void
  setNewFolderName: Dispatch<SetStateAction<string>>
  setNewFolderError: Dispatch<SetStateAction<string | null>>
  setNewFolderOpen: Dispatch<SetStateAction<boolean>>
  handlePickFiles: () => Promise<void>
  handlePickFolders: () => Promise<void>
  view: 'list' | 'grid'
  setView: Dispatch<SetStateAction<'list' | 'grid'>>
  loading: boolean
  refreshing: boolean
  setRefreshing: Dispatch<SetStateAction<boolean>>
  load: (quiet?: boolean) => Promise<void>
  onSwitchMount?: (m: Mount) => void
  onMountsChanged?: () => void
  onToast?: (message: string, tone?: 'ok' | 'error', action?: ToastAction) => void
  onOpenSearch?: () => void
}) {
  return (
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
      {onOpenSearch && (
        <button type="button" className="search-capsule" onClick={onOpenSearch} aria-label="搜索全部网盘">
          <svg aria-hidden width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round"><circle cx="11" cy="11" r="7" /><line x1="21" y1="21" x2="16.5" y2="16.5" /></svg>
          <span>搜索全部网盘</span><kbd>⌘K</kbd>
        </button>
      )}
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
  )
}

export function BulkBar({
  checked,
  mount,
  mounts,
  batchBusy,
  handleBatchDownload,
  checkedRefs,
  setCopyRefs,
  setCopyMount,
  setMoveRefs,
  setMoveMount,
  resetDeleteClose,
  setDeleteTargets,
  nodes,
  nodeKey,
  setChecked,
}: {
  checked: Set<string>
  mount: Mount
  mounts: Mount[]
  batchBusy: boolean
  handleBatchDownload: (refs: string[]) => Promise<void>
  checkedRefs: () => string[]
  setCopyRefs: Dispatch<SetStateAction<string[]>>
  setCopyMount: Dispatch<SetStateAction<Mount | null>>
  setMoveRefs: Dispatch<SetStateAction<string[]>>
  setMoveMount: Dispatch<SetStateAction<Mount | null>>
  resetDeleteClose: () => void
  setDeleteTargets: Dispatch<SetStateAction<Node[] | null>>
  nodes: Node[]
  nodeKey: (n: Node) => string
  setChecked: Dispatch<SetStateAction<Set<string>>>
}) {
  return (
    <>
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
    </>
  )
}
