// SPDX-License-Identifier: MIT
import { useEffect, useLayoutEffect, useRef, useState, type Dispatch, type SetStateAction } from 'react'
import { createPortal } from 'react-dom'
import { isDesktopShell } from '../../rpc'
import type { Cloud189Family, Mount, Node } from '../../rpc'
import { api, friendlyError } from '../../api/client'
import { formatSize } from '../../lib/format'
import type { ToastAction } from '../Toasts'
import { IconCopy, IconDownload, IconFilterLine, IconFolderPlusLine, IconGridLine, IconListLine, IconMove, IconPlusLine, IconRefreshLine, IconTrash, IconUploadFolderLine, IconUploadLine } from '../icons'
import ZySelect from '../ZySelect'
import { useMenuKeyboard } from '../menuKeyboard'
import type { Crumb, CrumbDnd } from './utils'

// ViewToggle — the list/grid segmented control (v0.13.0).
// v0.73.65：改单色线性图标（用户截图：蓝色分段太花），
// 激活态只靠底色区分，不再蓝色。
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
        <IconListLine size={15} />
      </button>
      <button
        type="button"
        className={view === 'grid' ? 'active' : ''}
        aria-pressed={view === 'grid'}
        aria-label="网格视图"
        title="网格视图"
        onClick={() => onChange('grid')}
      >
        <IconGridLine size={15} />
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
      onToast?.(`「${source.displayName}」添加家庭云「${fam.name}」失败：${friendlyError(e)}`, 'error')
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

// CrumbTrail — 面包屑（批3 深层折叠）：超过 3 层时中间段
// 折叠成「…」下拉，保根（盘名不被挤成「我…」）+ 父级 +
// 当前级；下拉走批2 菜单规范（useMenuKeyboard：打开聚焦
// 首项、上下/Home/End、Esc 关闭回焦、点外关闭）。折叠段
// 在菜单里按原顺序列全，点哪层回哪层。
function CrumbTrail({
  mountName,
  rootRef,
  crumbs,
  setCrumbs,
  crumbDnd,
}: {
  mountName: string
  rootRef: string
  crumbs: Crumb[]
  setCrumbs: (next: Crumb[]) => void
  crumbDnd?: CrumbDnd
}) {
  // 批4：面包屑段是拖拽移动落点（拖到父级/根目录）；外部文件
  // 拖到段上由 FileBrowser 的原生 drop 坐标定位（data-drop-*）。
  const crumbDropProps = (ref: string, name: string, path: string) => ({
    'data-drop-ref': ref,
    'data-drop-name': name,
    'data-drop-path': path,
    className: crumbDnd?.dropKey === `crumb:${ref}` ? (crumbDnd.dropValid ? 'crumb-drop-target' : 'crumb-drop-invalid') : undefined,
    onDragOver: crumbDnd ? (e: React.DragEvent) => crumbDnd.onDragOverCrumb(ref, name, path, e) : undefined,
    onDragLeave: crumbDnd ? () => crumbDnd.onDragLeaveCrumb() : undefined,
    onDrop: crumbDnd
      ? (e: React.DragEvent) => {
          setOpen(false)
          crumbDnd.onDropCrumb(ref, name, path, e)
        }
      : undefined,
  })
  const [open, setOpen] = useState(false)
  const menuKb = useMenuKeyboard(open, () => setOpen(false))
  // 外部文件原生 drop 落在菜单项上（FileBrowser 按坐标接受
  // 并预选该层）：菜单随即关闭，不留在上传目标框上面。
  useEffect(() => {
    const close = () => setOpen(false)
    window.addEventListener('zy-crumb-menu-close', close)
    return () => window.removeEventListener('zy-crumb-menu-close', close)
  }, [])
  const wrapRef = useRef<HTMLSpanElement | null>(null)
  const triggerRef = useRef<HTMLButtonElement | null>(null)
  // 菜单 portal 到 body + fixed 定位（量「…」按钮 rect、clamp
  // 到视口）：菜单若留在 .crumbs-left 里，会被它的 overflow:
  // hidden 按 36px 工具栏高裁掉——71 引入时菜单不可见不可点、
  // 键盘焦点却进了被裁的菜单项。portal 后完整可见，焦点与
  // 可见一致；滚动/缩放时跟随触发按钮重测。
  const [menuPos, setMenuPos] = useState<{ left: number; top: number; maxHeight: number } | null>(null)
  useLayoutEffect(() => {
    if (!open) return
    const measure = () => {
      const el = triggerRef.current
      if (!el) return
      const r = el.getBoundingClientRect()
      const top = r.bottom + 6
      setMenuPos({
        left: Math.max(8, Math.min(r.left, window.innerWidth - 308)),
        top,
        maxHeight: Math.max(120, window.innerHeight - top - 8),
      })
    }
    measure()
    window.addEventListener('resize', measure)
    document.addEventListener('scroll', measure, true)
    return () => {
      window.removeEventListener('resize', measure)
      document.removeEventListener('scroll', measure, true)
    }
  }, [open])
  useEffect(() => {
    if (!open) return
    const onPointer = (e: MouseEvent) => {
      const t = e.target as HTMLElement
      if (!wrapRef.current?.contains(t) && !menuKb.ref.current?.contains(t)) setOpen(false)
    }
    document.addEventListener('mousedown', onPointer)
    return () => document.removeEventListener('mousedown', onPointer)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open])
  const collapsed = crumbs.length > 3
  const hidden = collapsed ? crumbs.slice(0, crumbs.length - 2) : []
  const visible = collapsed ? crumbs.slice(crumbs.length - 2) : crumbs
  const visibleStart = crumbs.length - visible.length
  return (
    <>
      <button
        type="button"
        {...crumbDropProps(rootRef, '根目录', '/')}
        className={`crumb-root${crumbDnd?.dropKey === `crumb:${rootRef}` ? (crumbDnd.dropValid ? ' crumb-drop-target' : ' crumb-drop-invalid') : ''}`}
        onClick={() => setCrumbs([])}
        title={mountName}
      >
        {mountName}
      </button>
      {collapsed && (
        <span className="crumb-item crumb-collapse" ref={wrapRef}>
          <span className="crumb-sep">/</span>
          <button
            ref={triggerRef}
            type="button"
            className="crumb-ellipsis"
            aria-haspopup="menu"
            aria-expanded={open}
            aria-label={`中间 ${hidden.length} 层文件夹：${hidden.map((c) => c.name).join(' / ')}`}
            title={hidden.map((c) => c.name).join(' / ')}
            onClick={() => setOpen((v) => !v)}
          >
            …
          </button>
          {open && menuPos && createPortal(
            <div
              className="sidebar-menu crumb-menu"
              role="menu"
              ref={menuKb.ref}
              onKeyDown={menuKb.onKeyDown}
              style={{ left: menuPos.left, top: menuPos.top, maxHeight: menuPos.maxHeight }}
            >
              {hidden.map((c, i) => (
                <button
                  key={`${c.ref}-${i}`}
                  type="button"
                  role="menuitem"
                  title={c.name}
                  {...crumbDropProps(c.ref, c.name, `/${crumbs.slice(0, i + 1).map((x) => x.name).join('/')}`)}
                  onClick={() => {
                    setOpen(false)
                    setCrumbs(crumbs.slice(0, i + 1))
                  }}
                >
                  {c.name}
                </button>
              ))}
            </div>,
            document.body,
          )}
        </span>
      )}
      {visible.map((c, vi) => {
        const i = visibleStart + vi
        return (
          <span key={`${c.ref}-${i}`} className="crumb-item">
            <span className="crumb-sep">/</span>
            <button
              type="button"
              {...crumbDropProps(c.ref, c.name, `/${crumbs.slice(0, i + 1).map((x) => x.name).join('/')}`)}
              onClick={() => setCrumbs(crumbs.slice(0, i + 1))}
              title={c.name}
            >
              {c.name}
            </button>
          </span>
        )
      })}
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
  visibleCount,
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
  staleNote,
  staleTitle,
  crumbDnd,
}: {
  mount: Mount
  mounts: Mount[]
  crumbs: Crumb[]
  // 换文件夹统一入口（FileBrowser.navigate）：清勾选/选中/筛选后才换目录。
  setCrumbs: (next: Crumb[]) => void
  filter: string
  setFilter: Dispatch<SetStateAction<string>>
  nodes: Node[]
  // 筛选后实际显示的行数：顶栏项数必须与列表一致（批1）。
  visibleCount: number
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
  // v0.73.67：「正在更新」去重后顶栏只留项数统计，更新状态
  // 只在底部状态栏一处。staleNote 只剩警告语义（只显示了部
  // 分文件）：整句 pill 可见不截断，staleTitle 带上次更新时
  // 间全文。刷新失败仍在列表上方整行，带重试/重新授权。
  staleNote?: string | null
  staleTitle?: string | null
  crumbDnd?: CrumbDnd
}) {
  // 「+」菜单（新建文件夹/上传文件/上传文件夹）与筛选漏斗：
  // 点外/Esc/选完收起；筛选有词时输入框保持展开且漏斗亮点。
  const [plusOpen, setPlusOpen] = useState(false)
  const plusMenuKb = useMenuKeyboard(plusOpen, () => setPlusOpen(false))
  const [filterOpen, setFilterOpen] = useState(false)
  const filterInputRef = useRef<HTMLInputElement | null>(null)
  const plusBtnRef = useRef<HTMLButtonElement | null>(null)
  const filterActive = filter.trim() !== ''
  useEffect(() => {
    if (!plusOpen) return
    const onPointer = (e: MouseEvent) => {
      if (!(e.target as HTMLElement).closest?.('.toolbar-plus')) setPlusOpen(false)
    }
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        setPlusOpen(false)
        // v0.73.66：Esc 后焦点回触发按钮，不落 body。
        plusBtnRef.current?.focus()
      }
    }
    document.addEventListener('mousedown', onPointer)
    document.addEventListener('keydown', onKey)
    return () => {
      document.removeEventListener('mousedown', onPointer)
      document.removeEventListener('keydown', onKey)
    }
  }, [plusOpen])
  useEffect(() => {
    if (filterOpen) filterInputRef.current?.focus()
  }, [filterOpen])
  return (
    <div className="crumbs browser-toolbar">
      {/* v0.73.65 顶栏构成（用户截图后改版）：面包屑靠左，
          项数作面包屑右侧小字（v0.73.67 更新中小字已去掉，
          只留状态栏一处）；右侧只留「+」菜单（新建/上传）、
          筛选漏斗、搜索 ⌘K 胶囊、单色视图分段、刷新。原有
          入口一个不丢。 */}
      <div className="crumbs-left">
        {mount.provider === 'cloud189' && (
          <Cloud189SpaceSwitcher
            mount={mount}
            mounts={mounts}
            onSwitchMount={onSwitchMount}
            onMountsChanged={onMountsChanged}
            onToast={onToast}
          />
        )}
        <CrumbTrail mountName={mount.displayName} rootRef={mount.rootRef} crumbs={crumbs} setCrumbs={setCrumbs} crumbDnd={crumbDnd} />
        <span
          className="toolbar-meta"
          title={
            filterActive
              ? `筛选后显示 ${visibleCount} 项，本文件夹共 ${nodes.length} 项${totalFileBytes > 0 ? ` · 共 ${formatSize(totalFileBytes)}` : ''}`
              : `${nodes.length} 项${totalFileBytes > 0 ? ` · 共 ${formatSize(totalFileBytes)}` : ''}`
          }
        >
          <span className="toolbar-count">
            {filterActive
              ? `显示 ${visibleCount} / 共 ${nodes.length} 项`
              : `${nodes.length} 项${totalFileBytes > 0 ? ` · 共 ${formatSize(totalFileBytes)}` : ''}`}
          </span>
        </span>
        {staleNote && (
          <span className="toolbar-warning" role="status" title={staleTitle || staleNote}>
            {staleNote}
          </span>
        )}
      </div>
      <span style={{ flex: 1 }} />
      <div className="toolbar-actions">
        <span className="toolbar-plus">
          <button
            ref={plusBtnRef}
            type="button"
            className={`toolbar-icon-btn${plusOpen ? ' active' : ''}`}
            title="新建 / 上传"
            aria-label="新建 / 上传"
            aria-haspopup="menu"
            aria-expanded={plusOpen}
            onClick={() => setPlusOpen((v) => !v)}
          >
            <IconPlusLine size={16} />
          </button>
          {plusOpen && (
            <div className="sidebar-menu toolbar-plus-menu" role="menu" ref={plusMenuKb.ref} onKeyDown={plusMenuKb.onKeyDown}>
              <button
                role="menuitem"
                onClick={() => {
                  setPlusOpen(false)
                  resetNewFolderClose()
                  setNewFolderName('')
                  setNewFolderError(null)
                  setNewFolderOpen(true)
                }}
              >
                <IconFolderPlusLine size={15} /> 新建文件夹
              </button>
              <button
                role="menuitem"
                onClick={() => {
                  setPlusOpen(false)
                  void handlePickFiles()
                }}
              >
                <IconUploadLine size={15} /> 上传文件
              </button>
              <button
                role="menuitem"
                onClick={() => {
                  setPlusOpen(false)
                  void handlePickFolders()
                }}
              >
                <IconUploadFolderLine size={15} /> 上传文件夹
              </button>
            </div>
          )}
        </span>
        <span className={`toolbar-filter${filterOpen || filterActive ? ' open' : ''}`}>
          {(filterOpen || filterActive) && (
            <span className="toolbar-filter-box">
              <input
                ref={filterInputRef}
                className="input filter-input"
                placeholder="在当前文件夹筛选"
                value={filter}
                onChange={(e) => setFilter(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === 'Escape') {
                    setFilter('')
                    setFilterOpen(false)
                    filterInputRef.current?.blur()
                  }
                }}
                aria-label="在当前文件夹筛选"
              />
              {filterActive && (
                <button
                  type="button"
                  className="toolbar-filter-clear"
                  title="清除筛选"
                  aria-label="清除筛选"
                  onClick={() => {
                    setFilter('')
                    setFilterOpen(false)
                  }}
                >
                  ×
                </button>
              )}
            </span>
          )}
          <button
            type="button"
            className={`toolbar-icon-btn${filterActive ? ' active' : ''}`}
            title={filterActive ? `筛选中：${filter.trim()}（点开可改，Esc 清除）` : '在当前文件夹筛选'}
            aria-label="在当前文件夹筛选"
            aria-expanded={filterOpen || filterActive}
            onClick={() => {
              if (filterOpen && !filterActive) setFilterOpen(false)
              else setFilterOpen(true)
            }}
          >
            <IconFilterLine size={15} />
            {filterActive && <span className="toolbar-filter-dot" aria-hidden />}
          </button>
        </span>
        {onOpenSearch && (
          <button type="button" className="search-capsule" onClick={onOpenSearch} aria-label="搜索全部网盘">
            <svg aria-hidden width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2" strokeLinecap="round"><circle cx="11" cy="11" r="7" /><line x1="21" y1="21" x2="16.5" y2="16.5" /></svg>
            <span>搜索全部网盘</span><kbd>⌘K</kbd>
          </button>
        )}
        <ViewToggle view={view} onChange={setView} />
        <button
          type="button"
          className="toolbar-icon-btn"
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
            <IconRefreshLine size={15} />
          </span>
        </button>
      </div>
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
  // 批量栏只认当前目录里真实存在的勾选（批1）：残留的上一
  // 文件夹勾选不计数、不进任何批量动作，删除目标为空时
  // 整个栏不出现、确认框更不会打开。
  const liveRefs = [...checked].filter((r) => nodes.some((n) => nodeKey(n) === r))
  return (
    <>
    {/* 批量操作栏（批4 改浮层）：悬浮在列表底部中央覆盖显示，
        勾选出现/消失不改变列表布局（旧版在文档流里顶列表
        47px 跳动）。按钮图标+文字标签（不再纯图标靠猜），
        取消选择是中性文字按钮（不用红色禁止符号）。结果消息
        走右上角 Toast。 */}
    {liveRefs.length > 0 && (
      <div className="bulkbar" role="toolbar" aria-label="批量操作">
        <span className="bulkbar-count">已选 {liveRefs.length} 个</span>
        <button className="bulkbar-btn" title="下载到默认文件夹" aria-label="下载到默认文件夹" disabled={batchBusy} onClick={() => void handleBatchDownload(checkedRefs())}>
          <IconDownload size={16} /> 下载
        </button>
        {/* 没有别的网盘时不渲染“复制到…”——不支持的能力不
            出现，而不是灰掉点不动（与 Inspector 的 onCopyTo
            为空时不渲染一致）。 */}
        {mounts.some((m) => m.id !== mount.id) && (
          <button
            className="bulkbar-btn"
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
            <IconCopy size={16} /> 复制到…
          </button>
        )}
        <button
          className="bulkbar-btn"
          title="移动到…"
          aria-label="移动到…"
          disabled={batchBusy}
          onClick={() => {
            setMoveRefs(checkedRefs())
            setMoveMount(mount)
          }}
        >
          <IconMove size={16} /> 移动到…
        </button>
        {mount.caps.canDelete && (
          <button
            className="bulkbar-btn bulkbar-btn-danger"
            title="删除"
            aria-label="删除"
            disabled={batchBusy}
            onClick={() => {
              const targets = liveRefs
                .map((k) => nodes.find((x) => nodeKey(x) === k))
                .filter((x): x is Node => !!x)
              if (targets.length === 0) return
              resetDeleteClose()
              setDeleteTargets(targets)
            }}
          >
            <IconTrash size={16} /> 删除
          </button>
        )}
        <button className="bulkbar-btn bulkbar-btn-cancel" title="取消选择" aria-label="取消选择" disabled={batchBusy} onClick={() => setChecked(new Set())}>
          取消选择
        </button>
      </div>
    )}
    </>
  )
}
