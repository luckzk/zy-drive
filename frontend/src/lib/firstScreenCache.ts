// SPDX-License-Identifier: MIT
// firstScreenCache — 首屏缓存（stale-while-revalidate）。
//
// 首屏慢的根源不在渲染：后端逐个建网盘（有的驱动在 New 里走
// 网络登录）、配额逐个探，前端只能轮询着等，侧栏于是逐个出
// 卡片、没轮到的还是空白骨架。这一层把上次确认过的数据落
// localStorage：启动先用缓存把全部网盘卡片（含配额）、上次
// 打开的盘与文件夹列表一次渲染出来，后台刷新原地纠正；刷新
// 失败保留缓存并标注「上次更新 HH:MM」，不清空、不闪骨架。
//
// 为什么放 localStorage 而不是核心侧：网盘行、文件夹列表在
// 核心 SQLite 里本来就有（MountSummaries / Browse 的 DB 缓
// 存），缺的是「窗口刚打开、核心还没回话」这一瞬的渲染数
// 据，以及配额这类核心不落盘的数字。前端已有 localStorage
// 先例（分组折叠、视图、排序、图床目标镜像），且缓存只服务
// 首屏渲染，真相永远以核心刷新结果为准。
//
// 前提：页面源必须跨启动稳定。核心默认绑固定回环端口
// （cmd/core/listen.go preferredAddr），源不变 localStorage
// 才读得回；随机端口时代每次启动都是新源，这份缓存（含配
// 额）从没命中过——卡片靠 SQLite 摘要出现，容量却要等探
// 针。固定端口被占用回退随机时，那一次启动缓存未命中。
//
// 安全：白名单字段逐个挑，绝不整对象落盘——Mount 的
// accountId（凭证引用）、cloudflareAccountId、publicDomain
// 不进缓存；Node 的 thumbUrl/webUrl（短时效签名链接）、
// version（乐观并发令牌）、extra 不进缓存。没有任何 token。
//
// 版本：结构变了就 bump FIRST_SCREEN_CACHE_VERSION，旧缓存
// 读时直接作废（返回 null，走首次启动的骨架路径），不做迁
// 移——它只是首屏加速，丢了重建即可。
import type { AgentStatus, Mount, MountQuota, Node } from '../mygo'

export const FIRST_SCREEN_CACHE_VERSION = 1
export const FIRST_SCREEN_CACHE_KEY = 'zydrive.firstScreen.v1'
// 文件夹列表只缓存上次打开的那一个，且封顶：localStorage 配
// 额约 5MB，一个几万项的目录不该把缓存撑爆。超限截断并标
// 记 truncated，刷新回来即纠正；截断的列表只用于首屏占位。
export const MAX_CACHED_NODES = 1000

export interface CachedCrumb {
  name: string
  ref: string
}

export interface CachedListing {
  mountId: string
  ref: string
  crumbs: CachedCrumb[]
  nodes: Node[]
  truncated: boolean
  savedAt: number
}

export interface FirstScreenCache {
  version: number
  // savedAt 是最近一次「核心确认过」的时间（网盘列表或配额
  // 刷新成功），不是写缓存的时间——标注过期程度靠它。
  savedAt: number
  mounts: Mount[]
  quotas: Record<string, MountQuota>
  activeMountId: string | null
  agentStatus: AgentStatus | null
  syncJobCount: number
  theme: string
  lang: string
  listing: CachedListing | null
}

// ---- 白名单脱敏 ----

export function sanitizeMount(m: Mount): Mount {
  return {
    id: m.id,
    displayName: m.displayName,
    provider: m.provider,
    accountId: '',
    rootRef: m.rootRef,
    rootLabel: m.rootLabel,
    workspaceLabel: m.workspaceLabel,
    workspaceId: m.workspaceId,
    // Drime 账号标识是非敏感的账号 id（mygo 注释明说
    // non-secret）：不进缓存的话添加向导的「已添加」种子标
    // 记永远对不上账号、第一帧不生效。凭证引用 accountId
    // 仍剥掉，两者不是一回事。
    drimeAccountId: m.drimeAccountId,
    familyCloud: m.familyCloud,
    familySourceMountId: m.familySourceMountId,
    endpointHost: m.endpointHost,
    group: m.group,
    sortOrder: m.sortOrder,
    caps: m.caps,
    status: m.status,
    loadError: m.loadError,
    proxyRef: '',
    fpEnabled: m.fpEnabled,
    searchLive: m.searchLive,
    verified: m.verified,
    createdAt: m.createdAt,
    updatedAt: m.updatedAt,
  }
}

// 只缓存查成功的配额：失败的错误文案不落盘，免得下次启动先
// 显示一句过期的「容量暂不可用」；没缓存就先不显示配额行。
export function sanitizeQuotas(quotas: Record<string, MountQuota>): Record<string, MountQuota> {
  const out: Record<string, MountQuota> = {}
  for (const [id, q] of Object.entries(quotas)) {
    if (!q || q.error) continue
    out[id] = {
      mountId: q.mountId,
      used: q.used,
      total: q.total,
      orgUsed: q.orgUsed,
      unlimited: q.unlimited,
      isLocalDisk: q.isLocalDisk,
      r2: q.r2,
      r2Hint: q.r2Hint,
    }
  }
  return out
}

export function sanitizeNode(n: Node): Node {
  return {
    ref: n.ref,
    stableId: n.stableId,
    path: n.path,
    name: n.name,
    isDir: n.isDir,
    size: n.size,
    modTime: n.modTime,
    hash: n.hash,
    hashKind: n.hashKind,
    mime: n.mime,
    width: n.width,
    height: n.height,
    durationSec: n.durationSec,
    storageClass: n.storageClass,
    createdAt: n.createdAt,
    shared: n.shared,
    sharedReadOnly: n.sharedReadOnly,
    notDownloadable: n.notDownloadable,
  }
}

export function makeCachedListing(
  mountId: string,
  ref: string,
  crumbs: CachedCrumb[],
  nodes: Node[],
  savedAt: number,
): CachedListing {
  return {
    mountId,
    ref,
    crumbs: crumbs.map((c) => ({ name: c.name, ref: c.ref })),
    nodes: nodes.slice(0, MAX_CACHED_NODES).map(sanitizeNode),
    truncated: nodes.length > MAX_CACHED_NODES,
    savedAt,
  }
}

// ---- 读 / 写 ----

type StorageLike = Pick<Storage, 'getItem' | 'setItem' | 'removeItem'>

function defaultStorage(): StorageLike | null {
  try {
    return window.localStorage
  } catch {
    return null
  }
}

function isRecord(v: unknown): v is Record<string, unknown> {
  return typeof v === 'object' && v !== null && !Array.isArray(v)
}

// parseFirstScreenCache 校验版本与基本形状：版本不对、JSON
// 损坏、字段形状不对一律返回 null（自动失效，走无缓存路
// 径），绝不把半坏的数据渲染出来。
export function parseFirstScreenCache(raw: string | null): FirstScreenCache | null {
  if (!raw) return null
  let p: unknown
  try {
    p = JSON.parse(raw)
  } catch {
    return null
  }
  if (!isRecord(p)) return null
  if (p.version !== FIRST_SCREEN_CACHE_VERSION) return null
  if (typeof p.savedAt !== 'number' || !Number.isFinite(p.savedAt)) return null
  if (!Array.isArray(p.mounts)) return null
  const mounts: Mount[] = []
  for (const m of p.mounts) {
    if (!isRecord(m) || typeof m.id !== 'string' || typeof m.displayName !== 'string' || typeof m.provider !== 'string') {
      return null
    }
    if (!isRecord(m.caps)) return null
    mounts.push(sanitizeMount(m as unknown as Mount))
  }
  const quotas: Record<string, MountQuota> = {}
  if (isRecord(p.quotas)) {
    for (const [id, q] of Object.entries(p.quotas)) {
      if (isRecord(q) && typeof q.used === 'number' && typeof q.total === 'number') {
        quotas[id] = { ...(q as unknown as MountQuota), mountId: id, error: undefined }
      }
    }
  }
  let listing: CachedListing | null = null
  if (isRecord(p.listing)) {
    const l = p.listing
    if (
      typeof l.mountId === 'string' &&
      typeof l.ref === 'string' &&
      Array.isArray(l.crumbs) &&
      Array.isArray(l.nodes) &&
      typeof l.savedAt === 'number'
    ) {
      const crumbs = l.crumbs.filter(
        (c): c is CachedCrumb => isRecord(c) && typeof c.name === 'string' && typeof c.ref === 'string',
      )
      const nodes = (l.nodes as unknown[])
        .filter((n): n is Node => isRecord(n) && typeof n.name === 'string' && typeof n.ref === 'string')
        .slice(0, MAX_CACHED_NODES)
        .map(sanitizeNode)
      listing = {
        mountId: l.mountId,
        ref: l.ref,
        crumbs,
        nodes,
        truncated: l.truncated === true,
        savedAt: l.savedAt,
      }
    }
  }
  return {
    version: FIRST_SCREEN_CACHE_VERSION,
    savedAt: p.savedAt,
    mounts,
    quotas,
    activeMountId: typeof p.activeMountId === 'string' ? p.activeMountId : null,
    agentStatus:
      isRecord(p.agentStatus) && typeof p.agentStatus.total === 'number' && typeof p.agentStatus.online === 'number'
        ? (p.agentStatus as unknown as AgentStatus)
        : null,
    syncJobCount: typeof p.syncJobCount === 'number' && p.syncJobCount > 0 ? p.syncJobCount : 0,
    theme: p.theme === 'dark' ? 'dark' : 'light',
    lang: p.lang === 'en' ? 'en' : 'zh',
    listing,
  }
}

export function loadFirstScreenCache(storage: StorageLike | null = defaultStorage()): FirstScreenCache | null {
  if (!storage) return null
  try {
    return parseFirstScreenCache(storage.getItem(FIRST_SCREEN_CACHE_KEY))
  } catch {
    return null
  }
}

// saveFirstScreenCache 合并写入：调用方只给自己更新的那部
// 分，其余字段保留已有缓存（App 写网盘/配额，FileBrowser 写
// 文件夹列表，互不覆盖）。写失败（配额满/隐私模式）静默——
// 缓存只是加速，不能影响正常使用。
export function saveFirstScreenCache(
  patch: Partial<Omit<FirstScreenCache, 'version'>>,
  storage: StorageLike | null = defaultStorage(),
): void {
  if (!storage) return
  try {
    const prev = loadFirstScreenCache(storage)
    // 只带 quotas 的空 patch 不许抹掉已有配额：启动早期
    // loadQuotas 可能在网盘还没建完时拿到空结果，此时内存里
    // 的配额表是空的，照写就把上次缓存的容量全清了，下次打
    // 开又是有盘没容量。删盘清理的 patch 同时带 mounts，走
    // 正常替换不受影响。
    const quotasPatch =
      patch.quotas && Object.keys(patch.quotas).length === 0 && !patch.mounts
        ? undefined
        : patch.quotas
    const next: FirstScreenCache = {
      version: FIRST_SCREEN_CACHE_VERSION,
      savedAt: patch.savedAt ?? prev?.savedAt ?? Date.now(),
      mounts: patch.mounts ?? prev?.mounts ?? [],
      quotas: quotasPatch ?? prev?.quotas ?? {},
      activeMountId: patch.activeMountId !== undefined ? patch.activeMountId : (prev?.activeMountId ?? null),
      agentStatus: patch.agentStatus !== undefined ? patch.agentStatus : (prev?.agentStatus ?? null),
      syncJobCount: patch.syncJobCount ?? prev?.syncJobCount ?? 0,
      theme: patch.theme ?? prev?.theme ?? 'light',
      lang: patch.lang ?? prev?.lang ?? 'zh',
      listing: patch.listing !== undefined ? patch.listing : (prev?.listing ?? null),
    }
    try {
      storage.setItem(FIRST_SCREEN_CACHE_KEY, JSON.stringify(next))
    } catch {
      // 多半是 listing 把 localStorage 撑满了：丢掉列表重试，
      // 网盘卡片+配额（首屏最要紧的）必须保住，不能整包陪葬。
      try {
        storage.setItem(FIRST_SCREEN_CACHE_KEY, JSON.stringify({ ...next, listing: null }))
      } catch {
        // 还写不进去就下次启动走无缓存路径，不打扰用户。
      }
    }
  } catch {
    // 读旧缓存失败等异常：不打扰用户。
  }
}

// ---- 刷新合并（stale-while-revalidate 的纠正规则） ----

// mergeMounts 把一次刷新结果并进当前列表：
// - complete=true（核心确认全部建完，或运行期手动刷新）：
//   以刷新结果为准整体替换——被删的盘消失、改名的盘纠正、
//   授权过期的状态更新，都在这一步落定，不留假状态。
// - complete=false（启动中途的部分列表）：已到的盘原地换成
//   新数据（位置不变，不跳动），还没到的缓存盘保留并标为
//   pending（卡片上轻量「更新中」标记），新出现的盘追加。
export function mergeMounts(
  current: Mount[],
  fresh: Mount[],
  complete: boolean,
): { mounts: Mount[]; pendingIds: string[] } {
  if (complete) return { mounts: fresh, pendingIds: [] }
  const freshById = new Map(fresh.map((m) => [m.id, m]))
  const seen = new Set<string>()
  const mounts: Mount[] = []
  const pendingIds: string[] = []
  for (const m of current) {
    const f = freshById.get(m.id)
    if (f) {
      mounts.push(f)
      seen.add(m.id)
    } else {
      mounts.push(m)
      pendingIds.push(m.id)
    }
  }
  for (const f of fresh) {
    if (!seen.has(f.id) && !current.some((m) => m.id === f.id)) mounts.push(f)
  }
  return { mounts, pendingIds }
}

// mergeQuotas：刷新成功的配额覆盖缓存；某个盘这次探失败
// （error）时保留它上次的数字（卡片不闪成「容量暂不可
// 用」），没有旧数字才把错误放出来。例外是授权过期：后端
// 探活发现凭证已死会把盘标 auth_expired，旧数字留着会让
// 卡片看起来一切正常——这类错误必须盖掉旧数字放出来
// （App 同时重拉网盘列表更新侧栏状态）。
export function isQuotaAuthExpiredError(error: string | undefined): boolean {
  return !!error && error.includes('授权已过期')
}

export function mergeQuotas(
  current: Record<string, MountQuota>,
  fresh: MountQuota[],
): Record<string, MountQuota> {
  const next = { ...current }
  for (const q of fresh) {
    if (!q || !q.mountId) continue
    const old = next[q.mountId]
    if (q.error && !isQuotaAuthExpiredError(q.error) && old && !old.error) continue
    // 「查到了但没数字」（used/total 都是 0、非不限量、无错
    // 误）不许盖掉缓存里的真实容量：那是未知，不是清零。
    // 确认不限量（unlimited）是真结论，照常覆盖。
    const freshUnknown = !q.error && !q.unlimited && q.used === 0 && q.total === 0
    const oldReal = old && !old.error && (old.unlimited || old.used > 0 || old.total > 0)
    if (freshUnknown && oldReal) continue
    next[q.mountId] = q
  }
  return next
}

// pruneCacheMounts 把已删盘在缓存里的残留清干净：网盘行、
// 配额、它那份文件夹列表、active 指向它时一并清。删盘后
// 若只靠下次完整刷新覆盖 mounts，listing/配额/active 会
// 留在 localStorage 里，下次启动可能把已删盘的列表当种子
// 渲染、或把 active 指到不存在的盘。keepIds 是仍存在的盘。
export function pruneCacheMounts(cache: FirstScreenCache, keepIds: readonly string[]): FirstScreenCache {
  const keep = new Set(keepIds)
  const quotas: Record<string, MountQuota> = {}
  for (const [id, q] of Object.entries(cache.quotas)) {
    if (keep.has(id)) quotas[id] = q
  }
  return {
    ...cache,
    mounts: cache.mounts.filter((m) => keep.has(m.id)),
    quotas,
    activeMountId: cache.activeMountId && keep.has(cache.activeMountId) ? cache.activeMountId : null,
    listing: cache.listing && keep.has(cache.listing.mountId) ? cache.listing : null,
  }
}

// staleLabel 把缓存时间说成人话：「上次更新 09:41」，不是今
// 天的带日期。savedAt 无效时返回空串（不编时间）。
export function staleLabel(savedAt: number, now: number = Date.now()): string {
  if (!savedAt || !Number.isFinite(savedAt)) return ''
  const d = new Date(savedAt)
  const n = new Date(now)
  const hh = String(d.getHours()).padStart(2, '0')
  const mm = String(d.getMinutes()).padStart(2, '0')
  const sameDay = d.getFullYear() === n.getFullYear() && d.getMonth() === n.getMonth() && d.getDate() === n.getDate()
  if (sameDay) return `上次更新 ${hh}:${mm}`
  return `上次更新 ${d.getMonth() + 1}月${d.getDate()}日 ${hh}:${mm}`
}
