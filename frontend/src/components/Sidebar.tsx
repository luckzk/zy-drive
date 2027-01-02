// SPDX-License-Identifier: MIT
// Sidebar — left navigation, kept on every page (the full-screen
// dual-pane must never hide it). Sections: pages (browse/sync) at
// the top, mounts grouped by Group, Agent summary card at the
// bottom, and Settings below the Agent card (v0.17.1: moved out of
// the top nav). Group name is followed directly by its
// count badge ("工作 2"); edit/delete only appear on hover, delete
// needs a second confirmation, and deleting a non-empty group forces
// a migration destination first — mounts are never deleted with a
// group.
//
// Mounts and their groups are persisted in SQLite (internal/cache):
// they survive a restart. Removing a mount deletes only the local
// record (mount row, cached listings, encrypted credential blob);
// cloud files are never touched.
import { useEffect, useRef, useState } from 'react'
import { flushSync } from 'react-dom'
import { isDesktopShell, type Cloud189Family, type FPDomainStatus, type Mount, type MountQuota, type MountSummary } from '../rpc'
import { api, friendlyError } from '../api/client'
import { t, type Lang } from '../lib/i18n'
import { Skeleton, staggerStyle, useClosing } from '../components/motion'
import { BrandLogo, IconPencil, IconRefresh, IconTrash, NavIcon } from './icons'
import { HelpTip } from './AddMountDialog'
import { formatQuotaAbbrev, formatQuotaPair, formatQuotaSize, formatSize, mountStatusLabel, providerLabel } from '../lib/format'
import type { VaultInfo } from '../lib/vault'
import VaultSection from './VaultSection'
import ZySelect from './ZySelect'
import Dialog from './Dialog'
import { useMenuKeyboard } from './menuKeyboard'
import { stepIndex } from '../lib/keyboard'
import { ZY_DRAG_TYPE } from './file-browser/utils'

export type Page = 'browse' | 'sync' | 'agents' | 'shares' | 'favorites' | 'recents' | 'trash' | 'imagehost' | 'gallery' | 'settings'

const UNGROUPED = ''

// MountFPIcon — 网盘第一行尾的挂载状态图标（v0.73.65，用户
// 要求网盘保持双行并用图标表示挂载状态）。真实来源是
// GetFPStatus 的 state（与设置 → 挂载同一接口），不是
// fpEnabled 开关意图：已挂载实心绿、只读绿+锁角标、未挂载
// 灰色空心、已注册未启用/后台未运行琥珀、失败/授权过期红、
// 读取中灰色脉冲。不支持 File Provider 的盘不渲染（能力缺失
// 不出现，不拿灰图标冒充未挂载）；状态还没读到时只说读取中，
// 不编已挂载/未挂载。
// v0.73.66：侧栏第二行宽度有限，出错 pill 用短标签保容量
// 数字（全文在 title 悬停里）。
function shortStatusLabel(st: string): string {
  if (st === '需要重新授权') return '重新授权'
  if (st === '需要重新扫码') return '重新扫码'
  return st
}

// mountFPLabel — 挂载状态人话（卡片 aria-label 用，与图标
// title 同口径；不支持 File Provider 的盘不说挂载状态）。
function mountFPLabel(mount: Mount, fp?: FPDomainStatus): string {
  if (!mount.caps?.supportsFileProvider) return ''
  if (!fp) return '挂载状态读取中'
  switch (fp.state) {
    case 'on': return '已挂载到 Finder'
    case 'on_readonly': return '已挂载到 Finder，只读'
    case 'enabling': return '正在开启挂载'
    case 'system_disabled': return fp.stateText || '已注册，未在 Finder 启用'
    case 'auth_expired': return fp.stateText || '挂载授权已过期'
    case 'daemon_offline': return fp.stateText || '挂载后台未运行'
    case 'error': return fp.stateText || '挂载开启失败'
    case 'loading': return '正在读取挂载状态'
    case 'unknown': return fp.stateText || '挂载状态未知（系统没响应）'
    case 'disconnected': return fp.stateText || '已与系统断开连接'
    default: return '未挂载到 Finder'
  }
}

function MountFPIcon({ mount, fp, staleNote }: { mount: Mount; fp?: FPDomainStatus; staleNote?: string }) {
  // v0.73.68：不支持 File Provider 的盘留同宽空位，右列对齐，
  // 不再时有时无（空位不表状态、不冒充未挂载）。
  if (!mount.caps?.supportsFileProvider) return <span className="mount-fp-slot" aria-hidden />
  let cls = 'is-unknown'
  let title = '挂载状态读取中…'
  if (fp) {
    switch (fp.state) {
      case 'on':
        cls = 'is-on'
        title = '已挂载到 Finder'
        break
      case 'on_readonly':
        cls = 'is-on is-readonly'
        title = '已挂载到 Finder · 只读（免费版前 3 个挂载可读写）'
        break
      case 'enabling':
        cls = 'is-busy'
        title = '正在开启挂载…'
        break
      case 'system_disabled':
        cls = 'is-warn'
        title = fp.stateText || '已注册 · 未在 Finder 启用'
        break
      case 'auth_expired':
        cls = 'is-error'
        title = fp.stateText || '挂载授权已过期'
        break
      case 'daemon_offline':
        cls = 'is-warn'
        title = fp.stateText || '挂载后台未运行'
        break
      case 'error':
        cls = 'is-error'
        title = fp.stateText || '挂载开启失败'
        break
      case 'loading':
        cls = 'is-unknown'
        title = '正在读取挂载状态…'
        break
      case 'unknown':
        // v0.73.66：系统实况查不到（报错/超时/域不在系统
        // 列表）后端降级 unknown，不冒充已挂载。
        cls = 'is-unknown'
        title = fp.stateText || '挂载状态未知（系统没响应）'
        break
      case 'disconnected':
        cls = 'is-warn'
        title = fp.stateText || '已与系统断开连接'
        break
      default:
        cls = 'is-off'
        title = '未挂载到 Finder（可在设置 → 挂载开启）'
    }
  }
  if (staleNote) title = `${title}（${staleNote}）`
  return (
    // v0.73.66：悬停读状态说明；v0.73.70 批2：图标移出 Tab
    // 序（roving 内），状态说明并入网盘卡片 aria-label，键盘
    // 落在卡片上就能读到。悬停操作浮层已避开图标位。
    <span className={`mount-fp-icon ${cls}`} title={title} role="img" aria-label={title} tabIndex={-1} onClick={(e) => e.stopPropagation()}>
      {/* v0.73.67：外置硬盘形态（盘体+分隔槽+指示灯），已挂载
          是绿描边+浅绿填充+实心灯，不再是看不出含义的小绿块。 */}
      <svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="1.7" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
        <rect className="fp-body" x="2.5" y="6.5" width="19" height="11" rx="2.5" />
        <path className="fp-slot" d="M2.5 13.5h19" />
        <circle className="fp-dot" cx="18" cy="15.8" r="1.15" fill="currentColor" stroke="none" />
        <path d="M6 15.8h6" />
      </svg>
      {fp?.state === 'on_readonly' && (
        <span className="mount-fp-lock" aria-hidden="true">
          <svg width="8" height="8" viewBox="0 0 24 24" fill="none" stroke="currentColor" strokeWidth="2.6" strokeLinecap="round" strokeLinejoin="round">
            <rect x="5" y="11" width="14" height="9" rx="2" />
            <path d="M8 11V8a4 4 0 0 1 8 0v3" />
          </svg>
        </span>
      )}
    </span>
  )
}

// totalNote 字段随容量口径批进 rpc.ts 类型；在此之前本地
// 交叉类型先行，后端给了就显、没给 undefined 不影响。
type QuotaWithNote = MountQuota & { totalNote?: string }

// quotaTitle — 第二行容量截断时的悬停全文（QuotaBar 不改，
// 视觉与截断走 tokens.css；这里只给包裹层 title）。
function quotaTitle(q: QuotaWithNote | undefined): string | undefined {
  if (!q) return undefined
  if (q.error) return `容量暂不可用：${q.error}`
  if (q.unlimited) return '不限量'
  const note = q.totalNote ? ` · ${q.totalNote}` : ''
  if (q.total > 0)
    return q.orgUsed && q.orgUsed > 0
      ? `已用 ${formatQuotaSize(q.used)} · 组织 ${formatQuotaSize(q.orgUsed)} / ${formatQuotaSize(q.total)}${note}`
      : `已用 ${formatQuotaSize(q.used)} / ${formatQuotaSize(q.total)}${q.isLocalDisk ? '（本机磁盘）' : ''}${note}`
  return `已用 ${formatQuotaSize(q.used)}${note}`
}

// MountQuotaCell — 侧栏第二行容量格（批3 优先级排版）：
// 厂商列已去掉（官方图标已标识厂商，厂商名进卡片 aria-label
// 与工作区悬停；旧排版厂商列只剩 13–33px「Drop…/天…」、
// Drime 工作区只剩「·」、SharePoint 双 0px）。第二行只留
// 工作区（左，Drime 次行展示口径）+ 容量缩写（右成列，
// 「8.1/10G」）+ 出错/授权 pill。有 pill 时容量降百分比
// 让位（数字不假，悬停 title 全文）；查不到只显「—」原因
// 进悬停。QuotaBar.tsx 不编辑，缩写在此自渲染，细条同口径
// （沉行底、>90% 红）。设置 → 网盘仍显全文。
function MountQuotaCell({ quota, pctOnly = false }: { quota: QuotaWithNote | undefined; pctOnly?: boolean }) {
  if (!quota) return <span className="quota-placeholder" aria-hidden />
  if (quota.error) {
    const reason = `容量暂不可用：${quota.error}`
    return (
      <span className="mount-quota mount-quota-unavailable" title={reason} aria-label={reason}>
        —
      </span>
    )
  }
  const title = quotaTitle(quota)
  if (quota.r2) {
    const r2 = quota.r2
    const pct = Math.max(
      r2.storageFreeBytes > 0 ? (r2.storageBytes / r2.storageFreeBytes) * 100 : 0,
      r2.classAFree > 0 ? (r2.classA / r2.classAFree) * 100 : 0,
      r2.classBFree > 0 ? (r2.classB / r2.classBFree) * 100 : 0,
    )
    return (
      <span className="mount-quota" title="R2 免费额度：存储 10 GB、Class A 100 万次、Class B 1000 万次（账号本月），这里是三项里最高的一项">
        <span className="quota-abbr">R2 {pct >= 100 ? Math.round(pct) : pct.toFixed(pct < 10 ? 1 : 0)}%</span>
      </span>
    )
  }
  if (quota.unlimited) {
    return (
      <span className="mount-quota" title={quota.r2Error || 'S3 / R2 没有配额接口'}>
        <span className="quota-abbr">不限量</span>
      </span>
    )
  }
  // totalNote 存在时 total 是站点上限/组织池口径（SharePoint
  // 25T 天花板），不装真配额：只显已用、不显 /25T、不画
  // 占比条，说明进 title，设置→网盘 QuotaBar 有全文行。
  if (quota.total <= 0 || quota.totalNote) {
    return (
      <span className="mount-quota" title={title}>
        <span className="quota-abbr">已用 {formatQuotaAbbrev(quota.used)}</span>
      </span>
    )
  }
  const org = quota.orgUsed && quota.orgUsed > 0
  const usedForPct = org ? quota.orgUsed! : quota.used
  const pct = Math.min(100, Math.max(0, (usedForPct / quota.total) * 100))
  const text = pctOnly
    ? `${Math.round(pct)}%`
    : `${org ? '组织 ' : ''}${formatQuotaPair(usedForPct, quota.total)}${quota.isLocalDisk ? ' 本机' : ''}`
  return (
    <span className="mount-quota" title={title}>
      <span className="quota-abbr">{text}</span>
      <span className="quota-track" role="progressbar" aria-valuenow={Math.round(pct)} aria-valuemin={0} aria-valuemax={100} aria-label={`已用 ${Math.round(pct)}%`}>
        <span className={`quota-fill${pct > 90 ? ' hot' : ''}`} style={{ width: `${pct}%`, display: 'block' }} />
      </span>
    </span>
  )
}

// MountRailBadge — 窄窗图标轨（<1100px）盘名首字 + 状态角点
// （批3 二选一落实：保留图标轨补状态，不改可收起侧栏——
// 960–1100px 是分屏常用宽，收起会多一次操作才看得到盘；
// 角点补回出错红/授权·未验证·离线琥珀/已挂载绿，首字区分
// 同厂商多盘，悬停 title 仍是盘名全文）。宽窗不渲染可见。
function MountRailBadge({ name, tone }: { name: string; tone: 'error' | 'warn' | 'on' | null }) {
  return (
    <span className="mount-rail-badge" aria-hidden>
      <span className="mount-rail-initial">{[...name.trim()][0] ?? '?'}</span>
      {tone && <span className={`mount-rail-dot is-${tone}`} />}
    </span>
  )
}

export default function Sidebar({
  page,
  lang,
  loading,
  mountsLoading,
  onNavigate,
  mounts,
  quotas,
  activeMountId,
  onSelectMount,
  // v0.40.0: saved-mount summaries for the loading skeletons —
  // one SQLite read at startup (App). Null until fetched (or on
  // failure): then no skeletons, today's behaviour. Only used
  // while mountsLoading is true and no mountFilter is set.
  mountSummaries,
  pendingMountIds,
  onGroupsChanged,
  onAddMount,
  onRemoveMount,
  onRefreshQuota,
  onMountsReordered,
  onToast,
  // v0.26.0：分享页只列支持列分享的盘（caps.supportsShareList）。
  // 传了它就只渲染通过的盘（分组、计数、分组头点选都按可见
  // 的算），没传就是全部——浏览页不受影响。拖拽排序在过滤
  // 时禁用：按可见子集算出的新顺序回写会丢掉被滤掉的盘。
  mountFilter,
  // v0.32.0：过滤后一张盘都没留下时侧栏里的弱提示（默认是
  // 分享页那句；回收站页传自己的）。
  mountFilterEmptyNote,
  // v0.70.0：端到端加密保险库分组（挂载分组之后）。状态在
  // App 层（浏览态与 activeMount 互斥）；分享 / 回收站页
  // （mountFilter 生效时）不渲染这一组。
  vaults,
  activeVaultId,
  onOpenVault,
  onVaultsChanged,
  onVaultGone,
}: {
  page: Page
  lang: Lang
  loading?: boolean
  // v0.18.0: the backend is still building mounts — the empty
  // state then shows "正在加载网盘…" instead of looking done.
  mountsLoading?: boolean
  onNavigate: (p: Page) => void
  mounts: Mount[]
  quotas?: Record<string, MountQuota>
  activeMountId: string | null
  onSelectMount: (m: Mount) => void
  mountSummaries?: MountSummary[] | null
  // 首屏缓存：还没被本次刷新确认的盘 id。卡片照常渲染（名
  // 称/图标/配额都在），不整卡骨架；更新状态只在底部状态栏
  // 一处显示（v0.73.67 去重），卡片标题仍标注正在更新。
  pendingMountIds?: string[]
  // v0.73.67：「正在更新…上次更新」侧栏一行已去掉（与顶栏、
  // 状态栏三处重复），只留底部状态栏一处带上次更新时间；
  // 刷新失败警告也在状态栏整句可见。侧栏不再占这一行高。
  // v0.73.68：底部 Agent 行已删（与顶部 Agent 管理导航、状态栏在线数三处重复），底部只留设置。
  onGroupsChanged: () => void
  onAddMount: () => void
  onRemoveMount: (id: string) => void
  // v0.13.0：悬停卡片上的“刷新容量”（批量重拉全部容量；主
  // 面板里的重复容量行已删，这里是唯一的容量刷新入口）。
  onRefreshQuota?: () => void
  // v0.11.0：拖拽排序松手后乐观更新顺序。App 把 setMounts
  // 直接传进来；后端确认后 Sidebar 仍调 onGroupsChanged 重拉。
  onMountsReordered?: (next: Mount[]) => void
  // v0.73.65：同步任务计数只留底部状态栏一处，侧栏导航不
  // 再重复 pill（用户截图：侧栏/状态栏数字堆叠）。
  // v0.65.0：右键菜单里的“改名”——只改名字/分组的轻量弹窗
  // （RenameMountDialog），不碰凭证。以前这里打开的是重新
  // 填写凭证弹窗（名字就在里面改），改个名字也要重填账号
  // 密码；现在改名直接调 UpdateMountMeta，换凭证走设置 →
  // “重新授权”，两者分开。
  onToast?: (message: string, tone?: 'ok' | 'error') => void
  mountFilter?: (m: Mount) => boolean
  mountFilterEmptyNote?: string
  vaults?: VaultInfo[]
  activeVaultId?: string | null
  onOpenVault?: (vault: VaultInfo) => void
  onVaultsChanged?: () => void
  onVaultGone?: (vaultId: string) => void
}) {
  const [extraGroups, setExtraGroups] = useState<string[]>([])
  const [addingGroup, setAddingGroup] = useState(false)
  // 网盘标题旁的 + 菜单：新建网盘 / 新建分组。点其他地方、按 Esc、
  // 或选完一项后收起。
  const [menuOpen, setMenuOpen] = useState(false)
  const drivesHeadRef = useRef<HTMLDivElement | null>(null)
  useEffect(() => {
    if (!menuOpen) return
    const onPointer = (e: MouseEvent) => {
      if (drivesHeadRef.current && !drivesHeadRef.current.contains(e.target as Node)) setMenuOpen(false)
    }
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setMenuOpen(false)
    }
    document.addEventListener('mousedown', onPointer)
    document.addEventListener('keydown', onKey)
    return () => {
      document.removeEventListener('mousedown', onPointer)
      document.removeEventListener('keydown', onKey)
    }
  }, [menuOpen])
  const [renaming, setRenaming] = useState<string | null>(null)
  const [renameValue, setRenameValue] = useState('')
  // v0.65.0：网盘改名弹窗（名字 + 分组，不碰凭证）。
  const [renamingMount, setRenamingMount] = useState<Mount | null>(null)
  const [renameName, setRenameName] = useState('')
  const [renameGroup, setRenameGroup] = useState('')
  const [renameError, setRenameError] = useState<string | null>(null)
  const [renameBusy, setRenameBusy] = useState(false)
  // v0.67.0：添加家庭云确认弹窗（AddFamilyMountDialog）。
  // 不重新登录——用已保存的会话直接建家庭云挂载；账号没
  // 有家庭云空间时后端报错，错误留在弹窗里的 error-box。
  const [addingFamilyMount, setAddingFamilyMount] = useState<Mount | null>(null)
  const [familyError, setFamilyError] = useState<string | null>(null)
  const [familyBusy, setFamilyBusy] = useState(false)
  const [deleting, setDeleting] = useState<string | null>(null)
  const [removingMount, setRemovingMount] = useState<string | null>(null)
  const [removingBusy, setRemovingBusy] = useState(false)
  // 分组折叠（v0.53.0）：状态按组名存 localStorage，点分组
  // 标题折叠/展开；折叠时该组的卡片不渲染。空分组也一样。
  const [collapsedGroups, setCollapsedGroups] = useState<string[]>(() => {
    try {
      const raw = localStorage.getItem('zydrive.groups.collapsed')
      const parsed = raw ? (JSON.parse(raw) as unknown) : []
      return Array.isArray(parsed) ? parsed.filter((x): x is string => typeof x === 'string') : []
    } catch {
      return []
    }
  })
  const toggleGroupCollapsed = (g: string) => {
    setCollapsedGroups((prev) => {
      const next = prev.includes(g) ? prev.filter((x) => x !== g) : [...prev, g]
      try {
        localStorage.setItem('zydrive.groups.collapsed', JSON.stringify(next))
      } catch {
        // 隐私模式之类写不进去时，折叠只在本次会话生效。
      }
      return next
    })
  }
  // 网盘卡片右键菜单（v0.53.0）：fixed 定位在指针处，点别
  // 处 / 按 Esc / 选完一项后收起。
  const [menuMount, setMenuMount] = useState<{ mount: Mount; x: number; y: number } | null>(null)
  useEffect(() => {
    if (!menuMount) return
    const onPointer = (e: MouseEvent) => {
      // 点菜单本身不关——mousedown 先于 click，关早了 click
      // 收不到，菜单项就点不动。
      if ((e.target as HTMLElement).closest?.('.sidebar-menu')) return
      setMenuMount(null)
    }
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setMenuMount(null)
    }
    document.addEventListener('mousedown', onPointer)
    document.addEventListener('keydown', onKey)
    return () => {
      document.removeEventListener('mousedown', onPointer)
      document.removeEventListener('keydown', onKey)
    }
  }, [menuMount])
  // 批2 菜单键盘：+ 菜单与网盘右键菜单打开移焦点到首项、
  // 方向键移动、Esc 关闭回焦（menuKeyboard 统一）。
  const addMenuKb = useMenuKeyboard(menuOpen, () => setMenuOpen(false))
  const mountMenuKb = useMenuKeyboard(menuMount !== null, () => setMenuMount(null))
  // 批2 侧栏 roving：Tab 一次进网盘列表，方向键上下选盘、
  // 回车打开；roving 落点默认当前盘。
  const [rovingMountId, setRovingMountId] = useState<string | null>(null)
  // 长按拖拽排序（v0.11.0，重写 v0.10.0 的换组拖拽；v0.12.0
  // 分组标题跟随 + 丝滑化）：按住卡片 400ms 且移动 ≤6px 进入
  // 拖拽；拖拽中原卡片留在原位（visibility: hidden 占位），一
  // 个 fixed 克隆跟随指针；其余卡片与落在原位↔插入点之间的
  // 分组标题按插入点用 transform 平移让位（200ms 过渡，走
  // .mount-card / .group-row 已有的 transition，改目标值即平
  // 滑改向、不瞬跳），插入点处画一条 2px 品牌绿插入线（top
  // 也走 200ms 过渡、随插入点滑动）；松手时克隆先动画落进最
  // 终位置，再乐观更新顺序并调 MoveMount 提交。位置更新走
  // rAF 节流 + 直接写 DOM style，拖拽中不经过 React state——
  // v0.10.0 每 mousemove 都 setState 是“不丝滑”最可能的根因。
  // 几何只量未位移坐标（滚动重测时减掉已有 shift），否则滚
  // 动中插入点会跳。原生 draggable 做不了长按启动，所以用指
  // 针事件自实现；克隆是 fixed 定位，侧栏滚动也不影响跟手，
  // 几何在滚动时重测。
  const LONG_PRESS_MS = 400
  const DRAG_TOLERANCE_PX = 6
  const CARD_GAP_PX = 2 // .mount-card 的 margin-bottom（v0.73.68 定版行距）
  const DROP_ANIM_MS = 200
  const EDGE_SCROLL_PX = 48
  const EDGE_SCROLL_STEP = 12

  type DragTarget = { group: string; index: number; newFlat: number }
  type CardGeom = { id: string; group: string; top: number; bottom: number; mid: number; left: number; width: number }
  type GroupSpan = { group: string; top: number; bottom: number; headerBottom: number }
  type DragGeom = { cards: CardGeom[]; spans: GroupSpan[]; flatOrder: string[] }
  type DragInfo = {
    mountId: string
    origGroup: string
    origIndex: number
    startX: number
    startY: number
    pointerX: number
    pointerY: number
    grabDX: number
    grabDY: number
    cardEl: HTMLElement
    clone: HTMLElement | null
    dragging: boolean
    dropping: boolean
    timer: ReturnType<typeof setTimeout>
    raf: number | null
    geom: DragGeom
    target: DragTarget | null
    shifts: Map<string, number>
    // 分组标题的位移（v0.12.0）：与 shifts 同理，key 是组名；
    // applyInsertion 里按插入点算，clearShifts 时一并清掉。
    headerShifts: Map<string, number>
    // 插入线是否已定位过：第一次定位不走 transition（从 auto
    // 的 top 过渡会让线从页面顶部扫过来），之后 top 变化走
    // 200ms 过渡、线随插入点滑动而不是瞬跳。
    linePlaced: boolean
    cardHeight: number
    cardLeft: number
    cardWidth: number
    lastScrollTop: number
    cancel: () => void
  }

  const sidebarRef = useRef<HTMLElement | null>(null)
  const navRef = useRef<HTMLElement | null>(null)
  const [navPill, setNavPill] = useState<{ top: number; height: number } | null>(null)
  useEffect(() => {
    const measure = () => {
      const nav = navRef.current
      const btn = nav?.querySelector<HTMLElement>(`[data-nav="${page}"]`)
      if (!nav || !btn) { setNavPill(null); return }
      setNavPill({ top: btn.offsetTop, height: btn.offsetHeight })
    }
    measure()
    window.addEventListener('resize', measure)
    return () => window.removeEventListener('resize', measure)
  }, [page])
  // v0.73.65：挂载状态图标的数据源——GetFPStatus（设置 →
  // 挂载同一真实接口）。进页/盘集合变化时拉，20 秒低频刷新
  // + 窗口聚焦补拉（在设置里开关挂载后切回来即更新）；失败
  // 保留上次结果，从没读到就保持未知，不编状态。
  const [fpStatus, setFpStatus] = useState<Record<string, FPDomainStatus> | null>(null)
  const [fpStaleNote, setFpStaleNote] = useState('')
  const mountIdsKey = mounts.map((m) => m.id).join(',')
  useEffect(() => {
    let cancelled = false
    // v0.73.66：在途守卫+序号——慢旧响应不覆盖新状态；
    // 后端非 light 全量较重，间隔 20s→60s，聚焦/切页仍补拉
    // （守卫保证不叠发）；失败保留上次结果并标记新鲜度。
    let inFlight = false
    let seq = 0
    let lastOkAt = 0
    const load = () => {
      if (inFlight) return
      inFlight = true
      const mySeq = ++seq
      api
        .getFPStatus()
        .then((rows) => {
          if (cancelled || mySeq !== seq) return
          lastOkAt = Date.now()
          setFpStaleNote('')
          setFpStatus(Object.fromEntries(rows.map((r) => [r.mountId, r])))
        })
        .catch(() => {
          if (cancelled || mySeq !== seq) return
          // 保留上次结果；null = 还没读到，图标显示读取中。
          if (lastOkAt) {
            const t = new Date(lastOkAt)
            setFpStaleNote(`状态更新失败，上次确认 ${String(t.getHours()).padStart(2, '0')}:${String(t.getMinutes()).padStart(2, '0')}`)
          }
        })
        .finally(() => {
          inFlight = false
        })
    }
    load()
    const timer = setInterval(load, 60000)
    window.addEventListener('focus', load)
    return () => {
      cancelled = true
      clearInterval(timer)
      window.removeEventListener('focus', load)
    }
  }, [mountIdsKey, page])
  // v0.33.0：网盘列表区的滚动容器（设置与 Agent 卡片固定在左下角，
  // 列表自己滚）。拖拽边缘自动滚动读它的 scrollTop / rect，
  // 不再读 aside（aside 本身不再滚动）。
  const scrollRef = useRef<HTMLDivElement | null>(null)
  // v0.73.68 滚动裁切修复：上下沿渐隐提示可滚（canScroll 状态
  // 驱动遮罩显隐）；选中盘变化/分组折叠后把选中行滚到完整
  // 可见（block nearest + CSS scroll-padding），永不半截——
  // 截图里 zk-dropbox 只剩「Dropbox —」灰条就是首行被切。
  const [scrollFade, setScrollFade] = useState({ up: false, down: false })
  const updateScrollFade = () => {
    const el = scrollRef.current
    if (!el) return
    const up = el.scrollTop > 2
    const down = el.scrollTop + el.clientHeight < el.scrollHeight - 2
    setScrollFade((prev) => (prev.up === up && prev.down === down ? prev : { up, down }))
  }
  useEffect(() => {
    updateScrollFade()
    window.addEventListener('resize', updateScrollFade)
    return () => window.removeEventListener('resize', updateScrollFade)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [mounts.length, collapsedGroups])
  const lineRef = useRef<HTMLDivElement | null>(null)
  const [dragMountId, setDragMountId] = useState<string | null>(null)
  useEffect(() => {
    if (!activeMountId || dragMountId) return
    const raf = requestAnimationFrame(() => {
      const el = scrollRef.current?.querySelector<HTMLElement>(`[data-mount-id="${CSS.escape(activeMountId)}"]`)
      el?.scrollIntoView({ block: 'nearest' })
      updateScrollFade()
    })
    return () => cancelAnimationFrame(raf)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [activeMountId, collapsedGroups])
  const [pressMountId, setPressMountId] = useState<string | null>(null)
  const dragRef = useRef<DragInfo | null>(null)
  // 拖拽结束后的 click 会落在卡片上：拦截掉，否则刚拖完又
  // 触发一次选中。普通单击不经过这里，不受影响。
  const suppressClickRef = useRef(false)

  // 侧栏几何：卡片按渲染顺序、分组按渲染顺序。拖拽开始时量
  // 一次，滚动时重测（rect 是视口坐标，滚了就变）。重测发生
  // 在拖拽中时卡片/标题可能正带着位移 transform：量出来的是
  // 视觉位置，必须减掉已有的 shift 才能回到“未位移坐标”，
  // 否则 computeTarget 拿带位移的中点算插入点，滚着滚着目标
  // 就跳了（FLIP 的 measure 必须是同一坐标系）。
  const measureGeometry = (shifts?: Map<string, number>, headerShifts?: Map<string, number>): DragGeom | null => {
    const aside = sidebarRef.current
    if (!aside) return null
    const groupOf = (id: string) => mounts.find((m) => m.id === id)?.group ?? ''
    const cards: CardGeom[] = [...aside.querySelectorAll<HTMLElement>('[data-mount-id]')].map((el) => {
      const r = el.getBoundingClientRect()
      const id = el.getAttribute('data-mount-id') ?? ''
      const shift = shifts?.get(id) ?? 0
      return { id, group: groupOf(id), top: r.top - shift, bottom: r.bottom - shift, mid: (r.top + r.bottom) / 2 - shift, left: r.left, width: r.width }
    })
    const spans: GroupSpan[] = orderedGroups.map((g) => {
      const header = aside.querySelector<HTMLElement>(`[data-group-header="${CSS.escape(g)}"]`)
      const hr = header?.getBoundingClientRect()
      const hShift = headerShifts?.get(g) ?? 0
      const members = cards.filter((c) => c.group === g)
      return {
        group: g,
        top: hr ? hr.top - hShift : (members[0]?.top ?? 0),
        bottom: members.length > 0 ? members[members.length - 1].bottom : (hr ? hr.bottom - hShift + 12 : 0),
        headerBottom: hr ? hr.bottom - hShift : 0,
      }
    })
    return { cards, spans, flatOrder: cards.map((c) => c.id) }
  }

  // 指针 Y → 插入点：先定分组（Y 落在哪个分组的纵向范围内，
  // 上下越界时夹到首/末组），再数该组里中点在指针上方的卡片
  // （不含被拖的）得组内 index；newFlat 是扁平列表里插入点前
  // 不含被拖卡片的张数（后端 MoveMount 的 index 语义与之一致）。
  const computeTarget = (geom: DragGeom, pointerY: number, dragId: string): DragTarget => {
    const { cards, spans } = geom
    let ti = 0
    for (let i = 0; i < spans.length; i++) {
      if (pointerY >= spans[i].top) ti = i
      else break
    }
    const targetGroup = spans[ti]?.group ?? ''
    const inGroup = cards.filter((c) => c.group === targetGroup && c.id !== dragId)
    let index = 0
    for (const c of inGroup) if (c.mid < pointerY) index++
    let newFlat = index
    for (let i = 0; i < ti; i++) {
      newFlat += cards.filter((c) => c.group === spans[i].group && c.id !== dragId).length
    }
    return { group: targetGroup, index, newFlat }
  }

  // 按插入点让位：被拖卡片仍占着原位（hidden），所以
  // 下移时 (oldFlat, newFlat] 的卡片上移填原位，上移时
  // [newFlat, oldFlat) 的卡片下移让出插入点；其余不动。
  // 分组标题跟卡片一起走（v0.12.0）：标题是视觉序列里的
  // 一项，落在“原位 ↔ 插入点”之间的标题跟同一方向的卡片
  // 平移同一个 h（卡高 + 间距），标题才不会跟成员脱节。
  // 用两套扁平坐标判定：firstFlat 是原顺序里该组首张卡的
  // 序号（定标题在被拖卡片之前还是之后），rFirst 是去掉被
  // 拖卡片后该组首张剩余卡的序号（定标题在插入缝之前还是
  // 之后）——只用一套会在跨组 index 0 处差一张卡。
  // 让位只改 shift 变化了的元素：transform 已有 200ms 过渡，
  // 改目标值就是平滑改向，不会瞬跳；插入线 top 同样走 200ms
  // 过渡（见 tokens.css 的 .insert-line），第一次定位除外。
  // 插入线画在插入缝隙中点（上下两张卡视觉边沿的中点）。
  const applyInsertion = (d: DragInfo, target: DragTarget) => {
    const { cards, flatOrder } = d.geom
    const oldFlat = flatOrder.indexOf(d.mountId)
    const h = d.cardHeight + CARD_GAP_PX
    const aside = sidebarRef.current
    if (aside) {
      for (let f = 0; f < cards.length; f++) {
        const c = cards[f]
        if (c.id === d.mountId) continue
        let shift = 0
        if (target.newFlat > oldFlat && f > oldFlat && f <= target.newFlat) shift = -h
        else if (target.newFlat < oldFlat && f >= target.newFlat && f < oldFlat) shift = h
        if ((d.shifts.get(c.id) ?? 0) !== shift) {
          d.shifts.set(c.id, shift)
          const el = aside.querySelector<HTMLElement>(`[data-mount-id="${CSS.escape(c.id)}"]`)
          if (el) el.style.transform = shift ? `translateY(${shift}px)` : ''
        }
      }
      // 分组标题：下移时标题在被拖卡片之后（firstFlat >
      // oldFlat）且在插入缝之前（rFirst <= newFlat）才上移；
      // 上移时标题在插入缝之后（rFirst > newFlat）且在被拖
      // 卡片之前（firstFlat <= oldFlat）才下移。目标组自己
      // 的标题不动（缝就在它下面），被拖卡片所在组的标题在
      // 下移出组时不动——缝不在它下面。
      let acc = 0
      for (const s of d.geom.spans) {
        const firstFlat = acc
        acc += cards.filter((c) => c.group === s.group).length
        const rFirst = firstFlat - (firstFlat > oldFlat ? 1 : 0)
        let shift = 0
        if (target.newFlat > oldFlat && firstFlat > oldFlat && rFirst <= target.newFlat) shift = -h
        else if (target.newFlat < oldFlat && rFirst > target.newFlat && firstFlat <= oldFlat) shift = h
        if ((d.headerShifts.get(s.group) ?? 0) !== shift) {
          d.headerShifts.set(s.group, shift)
          const el = aside.querySelector<HTMLElement>(`[data-group-header="${CSS.escape(s.group)}"]`)
          if (el) el.style.transform = shift ? `translateY(${shift}px)` : ''
        }
      }
    }
    const line = lineRef.current
    if (line) {
      const inGroup = cards.filter((c) => c.group === target.group && c.id !== d.mountId)
      let y: number
      if (inGroup.length === 0) {
        const span = d.geom.spans.find((s) => s.group === target.group)
        y = (span?.headerBottom ?? 0) + (d.headerShifts.get(target.group) ?? 0) + 6
      } else if (target.index === 0) {
        const next = inGroup[0]
        y = next.top + (d.shifts.get(next.id) ?? 0) - CARD_GAP_PX / 2
      } else if (target.index >= inGroup.length) {
        const prev = inGroup[inGroup.length - 1]
        y = prev.bottom + (d.shifts.get(prev.id) ?? 0) + CARD_GAP_PX / 2
      } else {
        const prev = inGroup[target.index - 1]
        const next = inGroup[target.index]
        y = (prev.bottom + (d.shifts.get(prev.id) ?? 0) + next.top + (d.shifts.get(next.id) ?? 0)) / 2
      }
      if (!d.linePlaced) line.style.transition = 'none'
      line.style.top = `${y - 1}px`
      line.style.left = `${d.cardLeft}px`
      line.style.width = `${d.cardWidth}px`
      if (!d.linePlaced) {
        void line.offsetHeight
        line.style.transition = ''
        d.linePlaced = true
      }
    }
    d.target = target
  }

  const clearShifts = () => {
    const aside = sidebarRef.current
    if (!aside) return
    aside.querySelectorAll<HTMLElement>('[data-mount-id]').forEach((el) => {
      el.style.transform = ''
    })
    aside.querySelectorAll<HTMLElement>('[data-group-header]').forEach((el) => {
      el.style.transform = ''
    })
  }

  // 乐观重排：按渲染顺序（分组顺序 × 组内顺序）把被拖卡片
  // 插到 (group, index) 处。返回的新数组直接交给 App 的
  // setMounts；后端确认后 onGroupsChanged 再从服务器重拉。
  const reorderMounts = (mountId: string, group: string, index: number): Mount[] => {
    const moving = mounts.find((m) => m.id === mountId)
    if (!moving) return mounts
    const renderOrder = orderedGroups.flatMap((g) => mountsOf(g))
    const rest = renderOrder.filter((m) => m.id !== mountId)
    let flat = 0
    for (const g of orderedGroups) {
      const members = rest.filter((m) => (m.group ?? '') === g)
      if (g === group) {
        flat += Math.min(index, members.length)
        break
      }
      flat += members.length
    }
    const next = [...rest]
    next.splice(flat, 0, { ...moving, group })
    return next
  }

  const frame = () => {
    const d = dragRef.current
    if (!d || !d.dragging || d.dropping || !d.clone) return
    const scroller = scrollRef.current
    if (scroller) {
      const r = scroller.getBoundingClientRect()
      if (d.pointerY < r.top + EDGE_SCROLL_PX && scroller.scrollTop > 0) scroller.scrollTop -= EDGE_SCROLL_STEP
      else if (d.pointerY > r.bottom - EDGE_SCROLL_PX) scroller.scrollTop += EDGE_SCROLL_STEP
      if (scroller.scrollTop !== d.lastScrollTop) {
        d.lastScrollTop = scroller.scrollTop
        const geom = measureGeometry(d.shifts, d.headerShifts)
        if (geom) d.geom = geom
      }
    }
    d.clone.style.transform = `translate(${d.pointerX - d.grabDX}px, ${d.pointerY - d.grabDY}px) scale(1.03)`
    const target = computeTarget(d.geom, d.pointerY, d.mountId)
    const prev = d.target
    if (!prev || prev.group !== target.group || prev.index !== target.index || prev.newFlat !== target.newFlat) {
      applyInsertion(d, target)
    }
  }

  // 拖拽期间 rAF 循环自续：只靠 pointermove 驱动的话，指针
  // 停在边缘等自动滚动时就没帧可跑、滚动会卡住。循环在松手
  // / 取消 / 落点动画开始时停（endTracking 取消待处理帧，
  // finishDrop 置 dropping 后 frame 自停）。
  const loop = () => {
    const d = dragRef.current
    if (d) d.raf = null
    frame()
    const dd = dragRef.current
    if (dd && dd.dragging && !dd.dropping) {
      dd.raf = requestAnimationFrame(loop)
    }
  }

  const scheduleFrame = () => {
    const d = dragRef.current
    if (!d || d.raf !== null) return
    d.raf = requestAnimationFrame(loop)
  }

  // 松手/取消：克隆先动画落进最终位置（无变化时回原位），
  // 再提交——先让 React 同步提交新顺序（flushSync），同一
  // 任务内清掉拖拽的全部内联 transform，中间没有一帧会画出
  // “旧顺序 + 已清 transform”的闪跳。失败时重拉回滚。
  const finishDrop = (d: DragInfo, cancelled: boolean) => {
    const target = cancelled ? null : d.target
    const noOp = !target || (target.group === d.origGroup && target.index === d.origIndex)
    let finalY = d.geom.cards.find((c) => c.id === d.mountId)?.top ?? 0
    if (!noOp && target) {
      const reduced = d.geom.cards.filter((c) => c.id !== d.mountId)
      if (target.newFlat < reduced.length) finalY = reduced[target.newFlat].top
      else if (reduced.length > 0) finalY = reduced[reduced.length - 1].bottom + CARD_GAP_PX
      else {
        const span = d.geom.spans.find((s) => s.group === target.group)
        finalY = (span?.headerBottom ?? finalY) + 6
      }
    }
    d.dropping = true
    const clone = d.clone
    if (clone) {
      clone.style.transition = 'transform 200ms cubic-bezier(0.22,1,0.36,1)'
      clone.style.transform = `translate(${d.cardLeft}px, ${finalY}px) scale(1)`
    }
    setTimeout(() => {
      if (!noOp && target && onMountsReordered) {
        const next = reorderMounts(d.mountId, target.group, target.index)
        flushSync(() => onMountsReordered(next))
      }
      if (clone) clone.remove()
      d.cardEl.classList.remove('drag-source')
      clearShifts()
      setDragMountId(null)
      if (noOp || !target) return
      setBusy(true)
      setError(null)
      api.moveMount(d.mountId, target.group, target.index).then(() => {
        onGroupsChanged()
      }).catch((err) => {
        setError(friendlyError(err))
        onGroupsChanged() // 回滚到服务器状态
      }).finally(() => setBusy(false))
    }, DROP_ANIM_MS + 30)
  }

  const onMountPointerDown = (m: Mount) => (e: React.PointerEvent) => {
    // v0.26.0：过滤时（分享页）禁用长按拖拽排序——按可见子集
    // 算出的新顺序回写会丢掉被滤掉的盘。单击选盘不受影响。
    if (mountFilter) return
    if (e.button !== 0) return
    if ((e.target as HTMLElement).closest('.mount-side-actions')) return
    if (dragRef.current) return
    const startX = e.clientX
    const startY = e.clientY
    const cardEl = e.currentTarget as HTMLElement
    const origIndex = mountsOf(m.group ?? '').findIndex((x) => x.id === m.id)
    const endTracking = (): DragInfo | null => {
      const dd = dragRef.current
      window.removeEventListener('pointermove', onMove)
      window.removeEventListener('pointerup', onUp)
      window.removeEventListener('pointercancel', onCancel)
      if (dd) {
        if (dd.timer) clearTimeout(dd.timer)
        if (dd.raf !== null) cancelAnimationFrame(dd.raf)
      }
      dragRef.current = null
      setPressMountId(null)
      return dd
    }
    const onMove = (ev: PointerEvent) => {
      const d = dragRef.current
      if (!d) return
      d.pointerX = ev.clientX
      d.pointerY = ev.clientY
      if (!d.dragging) {
        // 按住后先移动：这是点击/滚动，不是拖拽。
        if (Math.hypot(ev.clientX - startX, ev.clientY - startY) > DRAG_TOLERANCE_PX) endTracking()
        return
      }
      scheduleFrame()
    }
    const onUp = () => {
      const d = endTracking()
      if (!d || !d.dragging) return
      suppressClickRef.current = true
      finishDrop(d, false)
    }
    const onCancel = () => {
      const d = endTracking()
      if (!d || !d.dragging) return
      suppressClickRef.current = true
      finishDrop(d, true)
    }
    const cancel = () => {
      const d = endTracking()
      if (!d || !d.dragging) return
      suppressClickRef.current = true
      finishDrop(d, true)
    }
    setPressMountId(m.id)
    dragRef.current = {
      mountId: m.id,
      origGroup: m.group ?? '',
      origIndex,
      startX,
      startY,
      pointerX: startX,
      pointerY: startY,
      grabDX: 0,
      grabDY: 0,
      cardEl,
      clone: null,
      dragging: false,
      dropping: false,
      timer: setTimeout(() => {
        const d = dragRef.current
        if (!d) return
        const geom = measureGeometry()
        if (!geom) return
        const cardGeom = geom.cards.find((c) => c.id === m.id)
        if (!cardGeom) return
        d.geom = geom
        d.cardHeight = cardGeom.bottom - cardGeom.top
        d.cardLeft = cardGeom.left
        d.cardWidth = cardGeom.width
        d.grabDX = d.pointerX - cardGeom.left
        d.grabDY = d.pointerY - cardGeom.top
        d.lastScrollTop = scrollRef.current?.scrollTop ?? 0
        const clone = cardEl.cloneNode(true) as HTMLElement
        clone.classList.add('dragging')
        clone.style.position = 'fixed'
        clone.style.left = '0px'
        clone.style.top = '0px'
        clone.style.width = `${cardGeom.width}px`
        clone.style.margin = '0'
        clone.style.transition = 'none'
        clone.style.transform = `translate(${d.pointerX - d.grabDX}px, ${d.pointerY - d.grabDY}px) scale(1.03)`
        clone.style.pointerEvents = 'none'
        clone.setAttribute('aria-hidden', 'true')
        document.body.appendChild(clone)
        d.clone = clone
        cardEl.classList.add('drag-source')
        d.dragging = true
        setPressMountId(null)
        setDragMountId(m.id)
        scheduleFrame()
      }, LONG_PRESS_MS),
      raf: null,
      geom: { cards: [], spans: [], flatOrder: [] },
      target: null,
      shifts: new Map(),
      headerShifts: new Map(),
      linePlaced: false,
      cardHeight: 0,
      cardLeft: 0,
      cardWidth: 0,
      lastScrollTop: 0,
      cancel,
    }
    window.addEventListener('pointermove', onMove)
    window.addEventListener('pointerup', onUp)
    window.addEventListener('pointercancel', onCancel)
  }
  // Esc 取消拖拽（正在按住时）；卸载时清掉未触发的计时器与克隆。
  useEffect(() => {
    if (!dragMountId) return
    const onKey = (ev: KeyboardEvent) => {
      if (ev.key === 'Escape') dragRef.current?.cancel()
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [dragMountId])
  useEffect(
    () => () => {
      const d = dragRef.current
      if (d) {
        if (d.timer) clearTimeout(d.timer)
        if (d.raf !== null) cancelAnimationFrame(d.raf)
        if (d.clone) d.clone.remove()
        d.cardEl.classList.remove('drag-source')
      }
      dragRef.current = null
    },
    [],
  )
  const [migrateTo, setMigrateTo] = useState<string>('__ungrouped__')
  const [newMigrateGroup, setNewMigrateGroup] = useState('')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)

  // v0.26.0：mountFilter 生效时只渲染通过的盘；分组、计数、
  // 分组头点选都按可见的算。空的 session-only 分组在过滤时
  // 不占位置（只留有可见成员的分组）。
  const visibleMounts = mountFilter ? mounts.filter(mountFilter) : mounts
  // v0.40.0: loading skeletons, grouped like the real cards.
  // showSkeletons is true only during the startup load, with
  // summaries in hand, and without a mountFilter (filtered pages
  // list by caps, which summaries don't carry — those pages keep
  // today's behaviour). Summary groups join groupsInUse so a
  // group whose mounts haven't arrived yet still shows its
  // header + skeletons instead of vanishing until loaded.
  const showSkeletons = mountsLoading === true && !mountFilter && mountSummaries !== null && mountSummaries !== undefined
  const pendingIds = new Set(pendingMountIds ?? [])
  const groupsInUse = Array.from(new Set([
    ...visibleMounts.map((m) => m.group ?? ''),
    ...(showSkeletons ? (mountSummaries ?? []).map((s) => s.group ?? '') : []),
  ]))
  const allGroups = mountFilter ? groupsInUse : Array.from(new Set([...groupsInUse, ...extraGroups]))
  const orderedGroups = [...allGroups.filter((g) => g !== UNGROUPED).sort(), ...(allGroups.includes(UNGROUPED) ? [UNGROUPED] : [])]
  const groupLabel = (g: string) => (g === UNGROUPED ? '未分组' : g)
  const mountsOf = (g: string) => visibleMounts.filter((m) => (m.group ?? '') === g)
  // v0.40.0: one group's display rows in sidebar order. Rows
  // come from the summaries (SQLite order): a row is the real
  // card once its mount has loaded, a skeleton while it hasn't.
  // Loaded mounts missing from the summaries (added mid-load)
  // are appended to their group. When skeletons are off, this
  // is exactly mountsOf(g) — the rendering below is unchanged.
  const skeletonRows = (g: string): Array<{ mount: Mount } | { summary: MountSummary }> => {
    if (!showSkeletons) return mountsOf(g).map((m) => ({ mount: m }))
    const seen = new Set<string>()
    const rows: Array<{ mount: Mount } | { summary: MountSummary }> = []
    for (const s of (mountSummaries ?? []).filter((x) => (x.group ?? '') === g)) {
      const m = visibleMounts.find((x) => x.id === s.id)
      rows.push(m ? { mount: m } : { summary: s })
      seen.add(s.id)
    }
    for (const m of mountsOf(g)) {
      if (!seen.has(m.id)) rows.push({ mount: m })
    }
    return rows
  }

  // v0.41.0：新建分组走弹窗（NewGroupDialog，和新增网盘一样
  // 的 .dialog-backdrop + .dialog 声明式弹窗）。空名与重名在
  // 弹窗里拦住并给人话提示；这里只负责收下合法的名字。
  const createGroup = (name: string) => {
    setExtraGroups([...extraGroups, name])
    setAddingGroup(false)
  }

  const commitRename = async (oldName: string) => {
    const name = renameValue.trim()
    if (!name || name === oldName) {
      setRenaming(null)
      return
    }
    setBusy(true)
    setError(null)
    try {
      // 全量 mounts，不是 mountsOf：过滤时只改可见的盘会把
      // 分组改劈叉（一半新名一半旧名）。
      for (const m of mounts.filter((x) => (x.group ?? '') === oldName)) await api.updateMountGroup(m.id, name)
      setExtraGroups(extraGroups.map((g) => (g === oldName ? name : g)))
      setRenaming(null)
      onGroupsChanged()
    } catch (e) {
      setError(friendlyError(e))
    } finally {
      setBusy(false)
    }
  }

  const commitDelete = async (g: string) => {
    // 同 commitRename：按全量 mounts 算成员，过滤时不丢盘。
    const members = mounts.filter((m) => (m.group ?? '') === g)
    let dest = migrateTo
    if (members.length > 0) {
      if (dest === '__new__') {
        dest = newMigrateGroup.trim()
        if (!dest) return
        setExtraGroups([...extraGroups, dest])
      } else if (dest === '__ungrouped__') {
        dest = UNGROUPED
      }
    }
    setBusy(true)
    setError(null)
    try {
      for (const m of members) await api.updateMountGroup(m.id, dest)
      setExtraGroups(extraGroups.filter((x) => x !== g))
      setDeleting(null)
      onGroupsChanged()
    } catch (e) {
      setError(friendlyError(e))
    } finally {
      setBusy(false)
    }
  }

  // roving 落点：上次键盘停留的盘 > 当前盘 > 第一张可见盘
  // （折叠分组里的盘不在 DOM 里，跳过）。
  const rovingCandidates = orderedGroups
    .filter((g) => !collapsedGroups.includes(g))
    .flatMap((g) => mountsOf(g))
    .filter((m) => !pendingIds.has(m.id))
  const rovingId =
    rovingCandidates.find((m) => m.id === rovingMountId)?.id ??
    rovingCandidates.find((m) => m.id === activeMountId)?.id ??
    rovingCandidates[0]?.id ??
    null
  const onMountCardKeyDown = (m: Mount) => (e: React.KeyboardEvent<HTMLDivElement>) => {
    if (e.target !== e.currentTarget) return
    const cards = [...(sidebarRef.current?.querySelectorAll<HTMLElement>('[data-mount-id][tabindex]') ?? [])]
      .filter((el) => el.getAttribute('data-pending') !== '1')
    const idx = cards.findIndex((el) => el.getAttribute('data-mount-id') === m.id)
    if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
      e.preventDefault()
      const next = cards[stepIndex(idx, e.key === 'ArrowDown' ? 1 : -1, cards.length, false)]
      if (next) {
        setRovingMountId(next.getAttribute('data-mount-id'))
        next.focus()
      }
    } else if (e.key === 'Home' || e.key === 'End') {
      e.preventDefault()
      const next = e.key === 'Home' ? cards[0] : cards[cards.length - 1]
      if (next) {
        setRovingMountId(next.getAttribute('data-mount-id'))
        next.focus()
      }
    } else if (e.key === 'Enter' || e.key === ' ') {
      e.preventDefault()
      onSelectMount(m)
    } else if (e.key === 'ArrowRight') {
      // 进悬停操作（改名/刷新/移除）：它们移出了 Tab 序，
      // 靠右键进、左键回卡片（见 mount-side-actions 处理）。
      e.preventDefault()
      e.currentTarget.querySelector<HTMLElement>('.mount-side-actions button')?.focus()
    } else if (e.key === 'ContextMenu' || (e.shiftKey && e.key === 'F10')) {
      e.preventDefault()
      const r = e.currentTarget.getBoundingClientRect()
      setMenuMount({ mount: m, x: r.left + 24, y: r.bottom })
    }
  }

  return (
    <aside ref={sidebarRef} className={`sidebar${dragMountId ? ' dragging' : ''}`}>
      {/* v0.73.66：桌面壳内 Logo/字标与红绿灯同行（壳层 fullSizeContentView+透明标题栏），品牌行预留红绿灯宽度；非壳环境保持原位。 */}
      <div className={`sidebar-brand${isDesktopShell() ? ' in-shell' : ''}`}>
        <img className="app-logo" src="/logo.svg" alt="ZyDrive" />
        <span>ZyDrive</span>
      </div>
      <nav ref={navRef} className="sidebar-nav">
        {navPill && <span className="nav-pill" aria-hidden style={{ transform: `translateY(${navPill.top}px)`, height: navPill.height }} />}
        {(['browse', 'sync', 'agents', 'shares', 'favorites', 'recents', 'trash', 'imagehost', 'gallery'] as const).map((p, i) => {
          // v0.53.0：导航快捷键（⌘1 文件浏览 / ⌘2 同步任务 /
          // ⌘3 分享，见 App 的 keydown）。只有这三项有快捷键，
          // 其余项 title 就是名字本身。
          const label = t(lang, p)
          const shortcut = p === 'browse' ? '⌘1' : p === 'sync' ? '⌘2' : p === 'shares' ? '⌘3' : ''
          return (
            <button
              key={p}
              data-nav={p}
              className={`nav-item nav-enter${page === p ? ' active' : ''}`}
              style={staggerStyle(i)}
              title={shortcut ? `${label} (${shortcut})` : label}
              onClick={() => onNavigate(p)}
              aria-current={page === p ? 'page' : undefined}
            >
              <span className="nav-icon"><NavIcon page={p} size={16} /></span> <span className="nav-label">{label}</span>
            </button>
          )
        })}
      </nav>

      {/* v0.33.0：网盘列表区——自己滚动（.sidebar-scroll，flex:1 +
          min-height:0），设置与 Agent 卡片固定在左下角；网盘再多
          也不把它们挤下去。导航栏留在滚动区外面，始终可见。 */}
      <div className="drives-head" ref={drivesHeadRef}>
        <span className="nav-section" style={{ margin: 0, flex: 1 }}>
          {t(lang, 'drives')}
        </span>
        {/* v0.53.0：长按拖拽的可见提示（不加握手柄，用户已否决）。
            卡片上另有 title="长按拖动可排序 / 换组"。 */}
        <HelpTip text="长按网盘卡片可以拖动排序、换分组。" portal />
        <button
          className="icon-btn"
          title="添加网盘或分组"
          aria-label="添加网盘或分组"
          aria-expanded={menuOpen}
          onClick={() => setMenuOpen((v) => !v)}
        >
          +
        </button>
        {menuOpen && (
          <div className="sidebar-menu" role="menu" ref={addMenuKb.ref} onKeyDown={addMenuKb.onKeyDown}>
            <button
              role="menuitem"
              onClick={() => {
                setMenuOpen(false)
                onAddMount()
              }}
            >
              新建网盘
            </button>
            <button
              role="menuitem"
              onClick={() => {
                setMenuOpen(false)
                setAddingGroup(true)
              }}
            >
              新建分组
            </button>
          </div>
        )}
      </div>
      <div className={`sidebar-scroll-wrap${scrollFade.up ? ' fade-up' : ''}${scrollFade.down ? ' fade-down' : ''}`}>
      <div ref={scrollRef} className="sidebar-scroll" onScroll={updateScrollFade}>
      {error && <div className="error-box">{error}</div>}
      {loading && mounts.length === 0 && !(mountSummaries && mountSummaries.length > 0) ? (
        <div style={{ display: 'grid', gap: 8, padding: '4px 0' }}>
          {[0, 1, 2].map((i) => (
            <Skeleton key={i} height={46} radius={8} />
          ))}
        </div>
      ) : mounts.length === 0 && !(showSkeletons && (mountSummaries?.length ?? 0) > 0) ? (
        <div style={{ padding: '4px 4px 8px' }}>
          {mountsLoading ? (
            // v0.52.0: 加载中只留骨架，不写“正在加载网盘…”文字
            // （与设置页“加载态只用骨架”的规范一致）。
            <div style={{ display: 'grid', gap: 8, padding: '4px 0' }} aria-label="正在加载网盘">
              {[0, 1, 2].map((i) => (
                <Skeleton key={i} height={46} radius={8} />
              ))}
            </div>
          ) : (
            <p className="muted" style={{ fontSize: 13, margin: '0 0 8px' }}>
              还没有网盘，点上面网盘旁边的 + 添加一个才能浏览和同步。
            </p>
          )}
        </div>
      ) : visibleMounts.length === 0 ? (
        // v0.26.0：过滤后一张盘都没留下（分享页、且没有
        // Dropbox/pCloud；回收站页、且没有 Drive/OneDrive）。
        // 主区有完整空态，这里只留一行弱提示。
        <div style={{ padding: '4px 4px 8px' }}>
          <p className="muted" style={{ fontSize: 13, margin: '0 0 8px' }}>
            {mountFilterEmptyNote ?? '没有支持列出分享的网盘。'}
          </p>
        </div>
      ) : null}
      {/* 首屏加载时序（2026-11-25 修复）：骨架与网盘行绝不同时
          出现。loading 为真时只渲染上面的骨架块，分组列表与
          新建分组输入框都要等加载完成再渲染——之前分组列表
          在三元表达式之外无条件渲染，网盘先出来了、骨架还在
          上面转。 */}
      {(!loading || mounts.length > 0 || (mountSummaries?.length ?? 0) > 0) && orderedGroups.map((g) => {
        const members = mountsOf(g)
        // v0.40.0: display rows — real cards + skeletons for
        // mounts that haven't arrived yet (see skeletonRows).
        // `members` stays the loaded-only list: the delete /
        // rename flows below keep operating on loaded mounts.
        const rows = skeletonRows(g)
        const isDeleting = deleting === g
        // v0.53.0：分组折叠——点标题折叠/展开，不再选盘。
        const collapsed = collapsedGroups.includes(g)
        return (
          <div
            key={g || '__ungrouped__'}
            data-group={g}
          >
            <div
              className="group-row"
              data-group-header={g}
              onKeyDown={(e) => {
                // 批2：分组改名/删除移出 Tab 序，靠左右键在
                // 折叠钮与操作钮之间走（折叠钮是 Tab 落点）。
                if (e.key !== 'ArrowRight' && e.key !== 'ArrowLeft') return
                const btns = [...e.currentTarget.querySelectorAll<HTMLElement>('button:not([disabled])')]
                const cur = btns.indexOf(document.activeElement as HTMLElement)
                if (cur < 0) return
                e.preventDefault()
                btns[stepIndex(cur, e.key === 'ArrowRight' ? 1 : -1, btns.length, false)]?.focus()
              }}
            >
              <button
                type="button"
                className="group-chevron"
                aria-label={collapsed ? `展开分组 ${groupLabel(g)}` : `折叠分组 ${groupLabel(g)}`}
                aria-expanded={!collapsed}
                onClick={() => toggleGroupCollapsed(g)}
              >
                {collapsed ? '▸' : '▾'}
              </button>
              <span
                onClick={() => toggleGroupCollapsed(g)}
                style={{ display: 'flex', alignItems: 'center', gap: 6, flex: 1, minWidth: 0, cursor: 'pointer' }}
              >
                {renaming === g ? (
                  <input
                    className="input"
                    style={{ padding: '2px 6px', flex: 1, minWidth: 0 }}
                    value={renameValue}
                    autoFocus
                    onChange={(e) => setRenameValue(e.target.value)}
                    onBlur={() => void commitRename(g)}
                    onKeyDown={(e) => {
                      if (e.key === 'Enter') void commitRename(g)
                      if (e.key === 'Escape') setRenaming(null)
                    }}
                    onClick={(e) => e.stopPropagation()}
                  />
                ) : (
                  <>
                    <span className="group-name" title={groupLabel(g)}>{groupLabel(g)}</span>
                    <span className="group-count">{rows.length}</span>
                  </>
                )}
              </span>
              <span className="group-actions">
                {/* v0.53.0：给“未分组”改名等于把一批无组网盘批量
                    改组，删它等于批量迁移——语义不清，入口直接
                    隐藏。 */}
                {g !== UNGROUPED && (
                  <>
                    <button
                      className="icon-btn"
                      tabIndex={-1}
                      title="改名"
                      aria-label="改名"
                      onClick={() => {
                        setRenaming(g)
                        setRenameValue(g)
                      }}
                    >
                      <IconPencil />
                    </button>
                    <button className="icon-btn" tabIndex={-1} title="删除分组" aria-label="删除分组" onClick={() => setDeleting(g)}>
                      <IconTrash />
                    </button>
                  </>
                )}
              </span>
            </div>
            {isDeleting && (
              <div className="card" style={{ padding: 12, margin: '4px 0 8px 12px' }}>
                <p style={{ margin: '0 0 8px' }}>
                  <strong>删除分组“{groupLabel(g)}”？</strong>
                </p>
                {members.length === 0 ? (
                  <p className="muted" style={{ margin: '0 0 8px' }}>
                    里面没有网盘，直接删除。
                  </p>
                ) : (
                  <>
                    <p className="muted" style={{ margin: '0 0 8px' }}>
                      里面有 {members.length} 个网盘（{members.map((m) => m.displayName).join('、')}），先选一个去处，网盘本身不会被删除：
                    </p>
                    <ZySelect
                      ariaLabel="网盘移到哪个分组"
                      value={migrateTo}
                      onChange={setMigrateTo}
                      options={[
                        { value: '__ungrouped__', label: '移到“未分组”' },
                        ...orderedGroups
                          .filter((x) => x !== g && x !== UNGROUPED)
                          .map((x) => ({ value: x, label: `移到“${x}”` })),
                        { value: '__new__', label: '新建一个分组…' },
                      ]}
                    />
                    {migrateTo === '__new__' && (
                      <input
                        className="input"
                        style={{ marginTop: 8 }}
                        placeholder="新分组名"
                        value={newMigrateGroup}
                        onChange={(e) => setNewMigrateGroup(e.target.value)}
                      />
                    )}
                  </>
                )}
                <div style={{ display: 'flex', gap: 8, marginTop: 12 }}>
                  <button
                    className="btn-danger"
                    disabled={busy || (members.length > 0 && migrateTo === '__new__' && !newMigrateGroup.trim())}
                    onClick={() => void commitDelete(g)}
                  >
                    确认删除
                  </button>
                  <button className="btn" onClick={() => setDeleting(null)}>
                    取消
                  </button>
                </div>
              </div>
            )}
            {/* v0.53.0：空分组的提示行（折叠时不显示）。 */}
            {!collapsed && rows.length === 0 && (
              <p className="group-empty-note">空分组，把盘拖到这里</p>
            )}
            {!collapsed &&
              rows.map((row, mi) => {
              // 还没建完的盘也渲染真实卡片：摘要（SQLite 直
              // 读）带名称/厂商/工作区，配额用首屏缓存的数
              // 字——不再是空白骨
              // 架。建完后同一位置换成真实卡片，高度一致不
              // 跳动。加载失败的盘在 mounts 里（带错误状态），
              // 走下面真实卡片的失败行。
              if (!('mount' in row)) {
                const s = row.summary
                return (
                  <div key={`sk-${s.id}`} className="mount-card" style={{ cursor: 'default' }} title={s.displayName} aria-label={`${s.displayName} 加载中`}>
                    <BrandLogo provider={s.provider} endpointHost={s.endpointHost} size={18} />
                    <MountRailBadge name={s.displayName} tone={!s.verified ? 'warn' : null} />
                    <div className="mount-card-text" style={{ flex: 1, minWidth: 0 }}>
                      <div className="mount-line1">
                        <span className="mount-name" title={s.displayName}>{s.displayName}</span>
                      </div>
                      <div className="mount-line2">
                        {s.workspaceLabel ? <span className="mount-workspace" title={`${providerLabel(s.provider)} · ${s.workspaceLabel}`}>{s.workspaceLabel}</span> : null}
                        <MountQuotaCell quota={quotas?.[s.id]} pctOnly={!s.verified} />
                        {!s.verified && <span className="badge badge-amber">未验证</span>}
                      </div>
                    </div>
                  </div>
                )
              }
              const m = row.mount
              const isPending = pendingIds.has(m.id)
              const st = mountStatusLabel(m.status, m.provider)
              // 主页卡片不写挂载状态词。st 只剩授权/离线/出错这类
              // 异常提示（ok 时为空），照常保留；v0.52.0：未验
              // 证的盘只留“未验证”徽章，状态词不再并排出现——
              // 具体原因仍在设置 → 网盘列表里看得到。
              return (
                <div key={m.id}>
                  <div
                    data-mount-id={m.id}
                    data-pending={isPending ? '1' : undefined}
                    role="button"
                    aria-current={m.id === activeMountId ? 'true' : undefined}
                    aria-label={`${m.displayName}，${providerLabel(m.provider)}${mountFPLabel(m, fpStatus?.[m.id]) ? `，${mountFPLabel(m, fpStatus?.[m.id])}` : ''}`}
                    tabIndex={!isPending && m.id === rovingId ? 0 : -1}
                    onFocus={() => setRovingMountId(m.id)}
                    onKeyDown={onMountCardKeyDown(m)}
                    className={`mount-card stagger-item${m.id === activeMountId ? ' active' : ''}${pressMountId === m.id ? ' pressing' : ''}${isPending ? ' pending' : ''}`}
                    style={staggerStyle(mi)}
                    title={
                      isPending
                        ? `${m.displayName}（正在更新状态…）`
                        : `${m.displayName}（长按拖动可排序 / 换组）`
                    }
                    onClick={() => {
                      if (suppressClickRef.current) {
                        suppressClickRef.current = false
                        return
                      }
                      onSelectMount(m)
                    }}
                    // v0.53.0：右键开卡片菜单（刷新容量 / 改名 /
                    // 打开所在分组 / 移除），不再静默吞掉。
                    // 长按拖拽期间仍不弹浏览器原生菜单。
                    onContextMenu={(e) => {
                      e.preventDefault()
                      if (isPending) return
                      if (pressMountId === m.id) return
                      setMenuMount({ mount: m, x: e.clientX, y: e.clientY })
                    }}
                    onPointerDown={isPending ? undefined : onMountPointerDown(m)}
                    // 批4 跨盘拖放明确拒绝：文件拖到侧栏盘名不
                    // 静默复制/移动，明示走复制到/移动到对话框。
                    onDragOver={(e) => {
                      if (!e.dataTransfer.types.includes(ZY_DRAG_TYPE)) return
                      e.preventDefault()
                      e.dataTransfer.dropEffect = 'none'
                      e.currentTarget.classList.add('drop-invalid')
                    }}
                    onDragLeave={(e) => e.currentTarget.classList.remove('drop-invalid')}
                    onDrop={(e) => {
                      if (!e.dataTransfer.types.includes(ZY_DRAG_TYPE)) return
                      e.preventDefault()
                      e.currentTarget.classList.remove('drop-invalid')
                      onToast?.(
                        `跨网盘拖拽暂不支持，这次没有复制也没有移动。要把文件放到「${m.displayName}」，请用右键「复制到…」或「移动到…」选目标文件夹。`,
                        'error',
                      )
                    }}
                  >
                    <BrandLogo provider={m.provider} endpointHost={m.endpointHost} size={18} />
                    <MountRailBadge
                      name={m.displayName}
                      tone={
                        m.loadError || m.status === 'auth_expired' || m.status === 'error'
                          ? 'error'
                          : !m.verified || m.status === 'offline'
                            ? 'warn'
                            : fpStatus?.[m.id]?.state === 'on' || fpStatus?.[m.id]?.state === 'on_readonly'
                              ? 'on'
                              : null
                      }
                    />
                    <div className="mount-card-text" style={{ flex: 1, minWidth: 0 }}>
                      {/* v0.73.65 双行（用户否决单行）：第一行官方
                          图标+盘名+挂载状态图标，出错 pill 不再挤
                          盘名，挪到第二行尾；第二行工作区+容量缩写/错误 pill（批3 去厂商列）。 */}
                      <div className="mount-line1">
                        <span className="mount-name" title={m.displayName}>{m.displayName}</span>
                        <MountFPIcon mount={m} fp={fpStatus?.[m.id]} staleNote={fpStaleNote || undefined} />
                      </div>
                      {m.loadError ? (
                        // v0.73.68 错误单报 + 批3 去厂商列：第二
                        // 行只留工作区（有才显）+ 彩色 pill 短
                        // 标签，原因全文进悬停，不再双报双截断。
                        <div className="mount-line2 mount-error-line">
                          {m.workspaceLabel ? <span className="mount-workspace" title={`${providerLabel(m.provider)} · ${m.workspaceLabel}`}>{m.workspaceLabel}</span> : null}
                          {m.verified ? (
                            <span
                              className={`status-pill ${m.status === 'auth_expired' || m.status === 'error' || !st ? 'status-pill-red' : 'status-pill-amber'}`}
                              title={`${m.displayName} 加载失败：${m.loadError.replace(/^加载失败[：:]\s*/, '')}`}
                            >
                              {st ? shortStatusLabel(st) : '出错'}
                            </span>
                          ) : (
                            <span className="badge badge-amber" title={`${m.displayName} 加载失败：${m.loadError.replace(/^加载失败[：:]\s*/, '')}`}>未验证</span>
                          )}
                        </div>
                      ) : (
                        <div className="mount-line2">
                          {m.workspaceLabel ? <span className="mount-workspace" title={`${providerLabel(m.provider)} · ${m.workspaceLabel}`}>{m.workspaceLabel}</span> : null}
                          <MountQuotaCell quota={quotas?.[m.id]} pctOnly={!!(st && m.verified) || !m.verified} />
                          {st && m.verified && (
                            <span className={`status-pill ${m.status === 'auth_expired' || m.status === 'error' ? 'status-pill-red' : 'status-pill-amber'}`} title={st}>{shortStatusLabel(st)}</span>
                          )}
                          {!m.verified && <span className="badge badge-amber">未验证</span>}
                        </div>
                      )}
                    </div>
                    {/* v0.26.0 右端操作列（tokens.css
                        .mount-side-actions）：挂载开关已搬去
                        设置 → 挂载专页，这里只剩刷新容量 + 移除
                        （悬停才出现）。点按不选中卡片、不触发
                        长按拖拽。 */}
                    {!isPending && (
                    <div
                      className="mount-side-actions"
                      onPointerDown={(e) => e.stopPropagation()}
                      onKeyDown={(e) => {
                        if (e.key !== 'ArrowRight' && e.key !== 'ArrowLeft' && e.key !== 'Escape') return
                        const btns = [...e.currentTarget.querySelectorAll<HTMLElement>('button:not([disabled])')]
                        const cur = btns.indexOf(document.activeElement as HTMLElement)
                        e.preventDefault()
                        e.stopPropagation()
                        if (e.key === 'Escape' || (e.key === 'ArrowLeft' && cur <= 0)) {
                          e.currentTarget.closest<HTMLElement>('[data-mount-id]')?.focus()
                        } else {
                          btns[stepIndex(cur, e.key === 'ArrowRight' ? 1 : -1, btns.length, false)]?.focus()
                        }
                      }}
                    >
                      {/* v0.72.18：改名给可见入口（悬停铅笔），
                          不再只有右键菜单——家庭云挂载同款。 */}
                      <button
                        className="icon-btn mount-side-hover"
                        tabIndex={-1}
                        title="改名"
                        aria-label="改名"
                        onClick={(e) => {
                          e.stopPropagation()
                          setRenamingMount(m)
                          setRenameName(m.displayName)
                          setRenameGroup(m.group ?? '')
                          setRenameError(null)
                        }}
                      >
                        <IconPencil />
                      </button>
                      <button
                        className="icon-btn mount-refresh mount-side-hover"
                        tabIndex={-1}
                        title="刷新全部容量"
                        aria-label="刷新全部容量"
                        onClick={(e) => {
                          e.stopPropagation()
                          onRefreshQuota?.()
                        }}
                      >
                        <IconRefresh />
                      </button>
                      <button
                        className="icon-btn mount-remove mount-side-hover"
                        tabIndex={-1}
                        title="移除网盘"
                        aria-label="移除网盘"
                        onClick={(e) => {
                          e.stopPropagation()
                          setRemovingMount(m.id)
                        }}
                      >
                        <IconTrash />
                      </button>
                    </div>
                    )}
                  </div>
                  {removingMount === m.id && (
                    <div className="card" style={{ padding: 12, margin: '4px 0 8px 12px' }}>
                      <p style={{ margin: '0 0 8px' }}>
                        <strong>移除“{m.displayName}”？</strong>
                      </p>
                      <p className="muted" style={{ margin: '0 0 8px' }}>
                        只删本地记录和保存的凭证，云端 / 本地文件夹里的文件不动。
                      </p>
                      <div style={{ display: 'flex', gap: 8 }}>
                        <button
                          className="btn-danger"
                          disabled={removingBusy}
                          onClick={async () => {
                            setRemovingBusy(true)
                            setError(null)
                            try {
                              await api.removeMount(m.id)
                              setRemovingMount(null)
                              onRemoveMount(m.id)
                            } catch (e) {
                              setError(friendlyError(e))
                            } finally {
                              setRemovingBusy(false)
                            }
                          }}
                        >
                          确认移除
                        </button>
                        <button className="btn" onClick={() => setRemovingMount(null)}>
                          取消
                        </button>
                      </div>
                    </div>
                  )}
                </div>
              )
            })}
          </div>
        )
      })}
      {/* v0.70.0：保险库分组，排在全部挂载分组之后。分享 /
          回收站页（mountFilter 生效）不显示——那两页的侧栏
          只列支持对应能力的盘，保险库两者都不支持。 */}
      {!loading && !mountFilter && vaults && onOpenVault && onVaultsChanged && onVaultGone && (
        <VaultSection
          vaults={vaults}
          mounts={mounts}
          activeVaultId={activeVaultId ?? null}
          onOpenVault={onOpenVault}
          onVaultsChanged={onVaultsChanged}
          onVaultGone={onVaultGone}
          onToast={onToast}
        />
      )}
      {/* v0.11.0 插入线：拖拽中由 JS 直接写 style 定位（top/left/
          width），平时不渲染。fixed 定位，不随侧栏滚动走。 */}
      {dragMountId && <div ref={lineRef} className="insert-line" aria-hidden />}

      {/* 分组本身是 session-only 的 extraGroups（V0.1 既有行为），
          这里不改持久化。新建分组的输入框在 v0.41.0 之前是这
          里的行内输入，现已改成底部的 NewGroupDialog 弹窗。 */}
      </div>

      </div>

      {page === 'gallery' && <GalleryCacheCard onToast={onToast} />}

      {/* 底部只留设置（v0.73.68 去重：底部 Agent 行与顶部
          Agent 管理导航、状态栏在线数三处重复，已删）。区界
          整宽线在 .sidebar-bottom 上。 */}
      <div className="sidebar-bottom">
        <button
          className={`nav-item nav-item-bottom nav-enter${page === 'settings' ? ' active' : ''}`}
          style={staggerStyle(6)}
          title={t(lang, 'settings')}
          onClick={() => onNavigate('settings')}
          aria-current={page === 'settings' ? 'page' : undefined}
        >
          <span className="nav-icon"><NavIcon page="settings" size={16} /></span> <span className="nav-label">{t(lang, 'settings')}</span>
        </button>
      </div>

      {/* 新建分组弹窗（v0.41.0）：和新增网盘一样的声明式
          .dialog-backdrop + .dialog，不再是行内输入。 */}
      {addingGroup && (
        <NewGroupDialog
          existing={allGroups}
          onCreate={createGroup}
          onClose={() => setAddingGroup(false)}
        />
      )}

      {/* 网盘卡片右键菜单（v0.53.0）：fixed 定位在指针处，
          超出视口时往里收。 */}
      {menuMount && (
        <div
          className="sidebar-menu"
          role="menu"
          ref={mountMenuKb.ref}
          onKeyDown={mountMenuKb.onKeyDown}
          style={{
            position: 'fixed',
            left: Math.min(menuMount.x, window.innerWidth - 180),
            top: Math.min(menuMount.y, window.innerHeight - 190),
            right: 'auto',
            zIndex: 60,
          }}
        >
          <button
            role="menuitem"
            onClick={() => {
              setMenuMount(null)
              onRefreshQuota?.()
            }}
          >
            刷新容量
          </button>
          <button
            role="menuitem"
            onClick={() => {
              const m = menuMount.mount
              setMenuMount(null)
              // v0.65.0：改名只改名字/分组，不碰凭证——开轻量
              // 改名弹窗，不再打开重新填写凭证那套向导。
              setRenamingMount(m)
              setRenameName(m.displayName)
              setRenameGroup(m.group ?? '')
              setRenameError(null)
            }}
          >
            改名
          </button>
          {/* v0.67.0：家庭云——只在天翼云盘个人挂载上出现；
              家庭云挂载本身、其他厂商的盘都不显示（不支持的
              能力不出现，而不是灰掉点不动）。 */}
          {menuMount.mount.provider === 'cloud189' && !menuMount.mount.familyCloud && (
            <button
              role="menuitem"
              onClick={() => {
                const m = menuMount.mount
                setMenuMount(null)
                setAddingFamilyMount(m)
                setFamilyError(null)
              }}
            >
              添加家庭云
            </button>
          )}
          <button
            role="menuitem"
            onClick={() => {
              const m = menuMount.mount
              setMenuMount(null)
              // 所在分组：先展开（折叠时卡片不在 DOM 里），再
              // 滚到卡片处。
              setCollapsedGroups((prev) => prev.filter((x) => x !== (m.group ?? '')))
              requestAnimationFrame(() => {
                document.querySelector(`[data-mount-id="${m.id}"]`)?.scrollIntoView({ block: 'nearest' })
              })
            }}
          >
            打开所在分组
          </button>
          <button
            role="menuitem"
            onClick={() => {
              const m = menuMount.mount
              setMenuMount(null)
              setRemovingMount(m.id)
            }}
          >
            移除
          </button>
        </div>
      )}
      {/* v0.65.0：网盘改名弹窗——只改名字/分组，不碰凭证；
          凭证不动，所以会话失效的盘也能改名。 */}
      {renamingMount && (
        <RenameMountDialog
          mount={renamingMount}
          groups={Array.from(new Set(mounts.map((m) => m.group ?? '').filter((g) => g !== '')))}
          initialName={renameName}
          initialGroup={renameGroup}
          error={renameError}
          busy={renameBusy}
          onNameChange={(v) => {
            setRenameName(v)
            setRenameError(null)
          }}
          onGroupChange={(v) => {
            setRenameGroup(v)
            setRenameError(null)
          }}
          onClose={() => {
            if (!renameBusy) setRenamingMount(null)
          }}
          onConfirm={async () => {
            const name = renameName.trim()
            if (!name) {
              setRenameError('请给网盘起个名字。')
              return
            }
            setRenameBusy(true)
            setRenameError(null)
            try {
              await api.updateMountMeta(renamingMount.id, name, renameGroup.trim())
              setRenamingMount(null)
              onGroupsChanged()
              onToast?.(`已把网盘改名为“${name}”。`)
            } catch (e) {
              setRenameError(friendlyError(e))
            } finally {
              setRenameBusy(false)
            }
          }}
        />
      )}
      {/* v0.67.0：添加家庭云确认弹窗——不重新登录，用已保存
          的会话直接建家庭云挂载；成功走右上角 Toast，失败留
          在行内 error-box（账号没有家庭云空间时后端直接报
          人话，见 docs/189-family-cloud.md）。 */}
      {addingFamilyMount && (
        <AddFamilyMountDialog
          mount={addingFamilyMount}
          error={familyError}
          busy={familyBusy}
          onClose={() => {
            if (!familyBusy) setAddingFamilyMount(null)
          }}
          onConfirm={async (familyID) => {
            setFamilyBusy(true)
            setFamilyError(null)
            try {
              const created = await api.addCloud189FamilyMount(addingFamilyMount.id, familyID)
              setAddingFamilyMount(null)
              onGroupsChanged()
              onToast?.(`已添加家庭云挂载“${created.displayName}”。`)
            } catch (e) {
              setFamilyError(friendlyError(e))
            } finally {
              setFamilyBusy(false)
            }
          }}
        />
      )}
    </aside>
  )
}

// AddFamilyMountDialog — 添加家庭云弹窗（v0.67.0，v0.72.18
// 多家庭可选）。列出账号全部家庭，已添加的禁用标记；不填
// 任何凭证，复用个人挂载已保存的会话，不用重新扫码。文件
// 列表顶部的空间切换也能直接切到家庭云，这里保留手动添加。
function AddFamilyMountDialog({
  mount,
  error,
  busy,
  onClose,
  onConfirm,
}: {
  mount: Mount
  error: string | null
  busy: boolean
  onClose: () => void
  onConfirm: (familyID: string) => void
}) {
  const [closing, requestClose] = useClosing(onClose)
  const [families, setFamilies] = useState<Cloud189Family[] | null>(null)
  const [loadError, setLoadError] = useState<string | null>(null)
  const [selected, setSelected] = useState('')
  useEffect(() => {
    let cancelled = false
    api
      .listCloud189Families(mount.id)
      .then((rows) => {
        if (cancelled) return
        setFamilies(rows)
        setSelected(rows.find((f) => !f.added)?.familyId ?? '')
      })
      .catch((e) => {
        if (!cancelled) setLoadError(friendlyError(e))
      })
    return () => {
      cancelled = true
    }
  }, [mount.id])
  return (
    <Dialog closing={closing} busy={busy} onClose={requestClose}>
      <div className={`dialog${closing ? ' closing' : ''}`} onClick={(e) => e.stopPropagation()}>
        <h1>添加家庭云</h1>
        <p className="muted" style={{ margin: '0 0 12px' }}>
          为「{mount.displayName}」添加家庭云挂载，不用重新登录。账号有多个家庭时选一个，每个家庭独立一个挂载；也可以直接在文件列表顶部切换个人云 / 家庭云。
        </p>
        {families === null && !loadError && <p className="muted">正在读取家庭列表…</p>}
        {families && families.length > 0 && (
          <div style={{ display: 'grid', gap: 8, marginBottom: 12 }}>
            {families.map((f) => (
              <label
                key={f.familyId}
                style={{
                  display: 'flex',
                  alignItems: 'center',
                  gap: 8,
                  opacity: f.added ? 0.55 : 1,
                  cursor: f.added ? 'default' : 'pointer',
                }}
              >
                <input
                  type="radio"
                  name="cloud189-family"
                  value={f.familyId}
                  checked={selected === f.familyId}
                  disabled={f.added || busy}
                  onChange={() => setSelected(f.familyId)}
                />
                <span>{f.name ? `家庭云·${f.name}` : '家庭云'}</span>
                {f.added && <span className="badge badge-green">已添加{f.mountName ? `（${f.mountName}）` : ''}</span>}
              </label>
            ))}
          </div>
        )}
        {(loadError || error) && <div className="error-box">{loadError ?? error}</div>}
        <div className="dialog-actions">
          <button className="btn" disabled={busy} onClick={requestClose}>
            取消
          </button>
          <button className="btn-primary" disabled={busy || !selected} onClick={() => onConfirm(selected)}>
            {busy ? '添加中…' : '添加'}
          </button>
        </div>
      </div>
    </Dialog>
  )
}

// RenameMountDialog — 网盘改名弹窗（v0.65.0）。只改名字和
// 分组，不碰凭证：保存直接调 UpdateMountMeta，不校验、不要求
// 填账号密码；已保存的凭证原样保留。分组用文本输入 + 已有分组
// 的 datalist 提示，留空就是“未分组”。错误留在行内 error-box，
// 成功走右上角 Toast（调用方负责）。
function RenameMountDialog({
  mount,
  groups,
  initialName,
  initialGroup,
  error,
  busy,
  onNameChange,
  onGroupChange,
  onClose,
  onConfirm,
}: {
  mount: Mount
  groups: string[]
  initialName: string
  initialGroup: string
  error: string | null
  busy: boolean
  onNameChange: (v: string) => void
  onGroupChange: (v: string) => void
  onClose: () => void
  onConfirm: () => void
}) {
  const [closing, requestClose] = useClosing(onClose)
  const unchanged = initialName.trim() === mount.displayName && initialGroup.trim() === (mount.group ?? '')
  return (
    <Dialog closing={closing} busy={busy} onClose={requestClose}>
      <div className={`dialog${closing ? ' closing' : ''}`} onClick={(e) => e.stopPropagation()}>
        <h1>改名：{mount.displayName}</h1>
        <p className="muted" style={{ margin: '0 0 12px' }}>
          只改名字和分组，账号密码不动，不用重新填写凭证。
        </p>
        <div className="field">
          <label>名字</label>
          <input
            className="input"
            value={initialName}
            autoFocus
            onChange={(e) => onNameChange(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === 'Enter') onConfirm()
              if (e.key === 'Escape') requestClose()
            }}
          />
        </div>
        <div className="field">
          <label>分组</label>
          <input
            className="input"
            list="zydrive-rename-groups"
            placeholder="未分组"
            value={initialGroup}
            onChange={(e) => onGroupChange(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === 'Enter') onConfirm()
              if (e.key === 'Escape') requestClose()
            }}
          />
          <datalist id="zydrive-rename-groups">
            {groups.map((g) => (
              <option key={g} value={g} />
            ))}
          </datalist>
        </div>
      {error && <div className="error-box">{error}</div>}
        <div className="dialog-actions">
          <button className="btn" disabled={busy} onClick={requestClose}>
            取消
          </button>
          <button className="btn-primary" disabled={busy || !initialName.trim() || unchanged} onClick={onConfirm}>
            保存
          </button>
        </div>
      </div>
    </Dialog>
  )
}

// NewGroupDialog — 新建分组弹窗（v0.41.0）。和新增网盘一样的
// .dialog-backdrop + .dialog 声明式弹窗（ExitDialog 同款结构，
// useClosing 做退出动画）。空名字不让保存（确定按钮置灰，
// 回车也拦）；重名给人话提示，不裸报错。
function NewGroupDialog({
  existing,
  onCreate,
  onClose,
}: {
  existing: string[]
  onCreate: (name: string) => void
  onClose: () => void
}) {
  const [closing, requestClose] = useClosing(onClose)
  const [name, setName] = useState('')
  const [error, setError] = useState<string | null>(null)
  const confirm = () => {
    const n = name.trim()
    if (!n) {
      setError('分组名不能为空。')
      return
    }
    if (existing.includes(n)) {
      setError(`已经有“${n}”这个分组了，换个名字。`)
      return
    }
    onCreate(n)
  }
  return (
    <Dialog closing={closing} onClose={requestClose}>
      <div className={`dialog${closing ? ' closing' : ''}`} onClick={(e) => e.stopPropagation()}>
        <h1>新建分组</h1>
        <div className="field">
          <label>分组名</label>
          <input
            className="input"
            placeholder="例如：工作、个人"
            value={name}
            autoFocus
            onChange={(e) => {
              setName(e.target.value)
              setError(null)
            }}
            onKeyDown={(e) => {
              if (e.key === 'Enter') confirm()
              if (e.key === 'Escape') requestClose()
            }}
          />
        </div>
      {error && <div className="error-box">{error}</div>}
        <div className="dialog-actions">
          <button className="btn" onClick={requestClose}>
            取消
          </button>
          <button className="btn-primary" disabled={!name.trim()} onClick={confirm}>
            确定
          </button>
        </div>
      </div>
    </Dialog>
  )
}

// GalleryCacheCard — 设计稿侧栏底部缩略图缓存卡（仅画廊页）：
// 真实占用/上限 + 进度条 + 清理（带确认）；设置 → 缓存的
// 上限与按来源明细保留，这里只是速览入口。
function GalleryCacheCard({
  onToast,
}: {
  onToast?: (message: string, tone?: 'ok' | 'error') => void
}) {
  const [info, setInfo] = useState<{ sizeBytes: number; limitMB: number } | null>(null)
  const [confirming, setConfirming] = useState(false)
  const [clearing, setClearing] = useState(false)
  const load = () => {
    api.galleryThumbCacheInfo().then(setInfo).catch(() => setInfo(null))
  }
  useEffect(() => {
    load()
    const timer = setInterval(load, 20000)
    return () => clearInterval(timer)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])
  if (!info) return null
  const limitBytes = info.limitMB * 1024 * 1024
  const pct = limitBytes > 0 ? Math.min(100, (info.sizeBytes / limitBytes) * 100) : 0
  const clear = async () => {
    setClearing(true)
    try {
      setInfo(await api.clearGalleryThumbCache())
      onToast?.('画廊缩略图缓存已清理，打开画廊时会重新生成。')
      setConfirming(false)
    } catch (e) {
      onToast?.(`画廊缩略图缓存清理失败：${friendlyError(e)}`, 'error')
    } finally {
      setClearing(false)
    }
  }
  return (
    <div className="gallery-cache-card">
      <div className="gallery-cache-head">
        <span>缩略图缓存</span>
        {confirming ? (
          <span style={{ display: 'inline-flex', gap: 6 }}>
            <button className="gallery-cache-clear" disabled={clearing} onClick={() => void clear()}>
              {clearing ? '清理中…' : '确认清理'}
            </button>
            <button className="gallery-cache-clear" disabled={clearing} onClick={() => setConfirming(false)}>
              取消
            </button>
          </span>
        ) : (
          <button
            className="gallery-cache-clear"
            disabled={info.sizeBytes === 0}
            onClick={() => setConfirming(true)}
          >
            清理
          </button>
        )}
      </div>
      <div className="gallery-cache-bar" role="progressbar" aria-valuenow={Math.round(pct)} aria-valuemin={0} aria-valuemax={100}>
        <div className="gallery-cache-bar-fill" style={{ width: `${pct}%` }} />
      </div>
      <div className="gallery-cache-meta">
        已用 {formatSize(info.sizeBytes)} / 上限 {formatSize(limitBytes)}
        <br />
        超限自动淘汰最久未看的
      </div>
    </div>
  )
}
