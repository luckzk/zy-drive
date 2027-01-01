// SPDX-License-Identifier: MIT
// SharePoint 独立盘（工作 / 学校账号）的前端纯规则。
//
// 类型来自生成的 RPC 客户端（../rpc.ts，make generate-rpc
// 从 Go 后端生成）：ProviderKind 已含 "sharepoint"，
// DesktopService 已含 ListSharePointSites /
// ResolveSharePointSite / ListSharePointDrives /
// GetSharePointBinding / RefreshSharePointToken，这里只留
// 向导的纯规则与 extra 载荷形状。
//
// 接口契约（与后端约定，勿改名）：
//   ListSharePointSites(accessToken, search)
//     → { sites: [{ id, displayName, webUrl, isRoot?,
//         followed? }], truncated?, notice? }
//     search 空 = 全租户搜索（根站点置顶、关注站点可选
//     分组、关注拉不到静默），非空 = 服务端按名字搜索。
//     truncated = 站点太多只列了前一部分（明说不静默截断），
//     notice = 列表不完整的说明（如只列了根站点）。
//   ResolveSharePointSite(accessToken, siteUrl)
//     → { site, driveId?, driveName? }（粘贴站点 URL 直达；
//       文档库链接解析到库时带 driveId 预选）
//   ListSharePointDrives(accessToken, siteId)
//     → { drives: [{ id, name, driveType, webUrl, alreadyAdded }] }
//   GetSharePointBinding(mountId)
//     → { driveId, siteId, siteName, driveName }（重新授权预选
//       原库 / 换绑确认用，Mount 上不带这些字段）
//   RefreshSharePointToken(clientId, clientSecret, refreshToken,
//     proxyRef) → { accessToken, refreshToken }（只粘贴
//       Refresh Token 时先换 Access Token 再拉站点）
//   建挂载走 AddMount，provider "sharepoint"，extra 带
//   { drive_id, site_id, site_name, drive_name }。
import type { AddMountInput, SharePointBinding, SharePointDrive, SharePointSite } from '../rpc'

export type {
  ProviderKind,
  SharePointBinding,
  SharePointDrive,
  SharePointDriveList,
  SharePointResolvedSite,
  SharePointSite,
  SharePointSiteList,
} from '../rpc'

// SharePointExtra — 建挂载时 extra 的形状（字段名与后端约定
// 的 snake_case，勿改）。site_name / drive_name 是非密钥的
// 显示名，后端存下来给侧栏 / 设置页标这个盘挂在哪个站点。
export interface SharePointExtra {
  drive_id: string
  site_id: string
  site_name: string
  drive_name: string
  // 生成类型里 extra 是 Record<string, string>，带索引签名
  // 才能直接赋给 AddMountInput，不用在调用点强转。
  [key: string]: string
}

// AddMountInputWithExtra — AddMountInput 把 extra 收窄成
// SharePoint 的形状（生成类型里 extra 是 Record<string,string>）。
// 其余厂商不带 extra，形状与原来完全一致。
export type AddMountInputWithExtra = Omit<AddMountInput, 'extra'> & { extra?: SharePointExtra }


// SHAREPOINT_PRIVATE_HINT — 选站点步的一句话说明（长说明进
// ? 悬停）：搜索只返回有权访问的站点，私有站点找不到时
// 粘贴 URL 是正路，不是让用户对着空列表猜。
export const SHAREPOINT_PRIVATE_HINT =
  '只显示你有权访问的站点；私有站点须是成员，找不到可粘贴站点 URL 直达。'

// createSharePointLoadingTracker owns the wizard's three
// loading flags (site list / paste-link resolve / drive list).
// The three chains share one generation guard for DATA (a slow
// earlier response must never overwrite a newer chain's state),
// but loading ownership is per chain: a chain superseded by a
// CROSS chain (list refreshing, user clicks 打开链接) still
// clears its own loading when it ends, while a chain superseded
// by a newer run of ITSELF leaves the flag to that newer run.
// Sharing the data guard for loading too left the superseded
// chain's flag set forever — every button disabled, only
// closing the wizard recovered (2026-12-30 audit).
export type SharePointChain = 'sites' | 'resolve' | 'drives'

// sharePointDrivesResponseCurrent: a drive-list response may
// install only when it is still the drives chain's newest run
// AND it was fetched for the site still selected. The race it
// kills (2026-12-31 audit): drives for site A slow-loading,
// user goes back, picks site B, clicks 下一步 — A's response
// landed under B's name, auto-picked A's first library, and
// saving produced a site_id/drive_id mismatched mount.
export function sharePointDrivesResponseCurrent(opts: {
  fetchGen: number
  currentGen: number
  fetchSiteId: string
  currentSiteId: string
}): boolean {
  return opts.fetchGen === opts.currentGen && opts.fetchSiteId !== '' && opts.fetchSiteId === opts.currentSiteId
}

// sharePointDrivesShouldAutoFetch: entering (or sitting on) the
// drive step with no list for the selected site must fetch by
// itself — a superseded chain clearing its loading used to
// leave the step silently blank until a manual 重新获取.
// An error state does NOT auto-retry (that would loop); it
// shows the inline error + retry instead.
export function sharePointDrivesShouldAutoFetch(opts: {
  step: number
  siteId: string
  drivesForSiteId: string
  loading: boolean
  hasError: boolean
}): boolean {
  return opts.step === 4 && opts.siteId !== '' && opts.drivesForSiteId !== opts.siteId && !opts.loading && !opts.hasError
}

// sharePointSelectionConsistent: save-time guard — the picked
// drive must come from the list fetched for the picked site.
// Anything else (stale list, cross-site pick) must go back to
// the drive step and refetch, never save a mismatched binding.
export function sharePointSelectionConsistent(opts: {
  siteId: string
  driveId: string
  drivesForSiteId: string
  drives: SharePointDrive[] | null
}): boolean {
  if (!opts.siteId || !opts.driveId || opts.drivesForSiteId !== opts.siteId || !opts.drives) return false
  return opts.drives.some((d) => d.id === opts.driveId)
}

export function createSharePointLoadingTracker() {
  const latest = new Map<SharePointChain, number>()
  return {
    // claim records gen as this chain's newest run (call with
    // the shared guard's begin() value when the chain starts).
    claim(chain: SharePointChain, gen: number) {
      latest.set(chain, gen)
    },
    // shouldClear: this run may clear its chain's loading flag
    // — true unless a newer run of the same chain claimed it.
    shouldClear(chain: SharePointChain, gen: number): boolean {
      return latest.get(chain) === gen
    },
  }
}

// groupSharePointSites splits the default list into its
// sections: root site pinned, followed shortcut group, the
// tenant-search rest. The backend already dedupes and
// orders; this only buckets by flag for rendering.
export function groupSharePointSites(sites: SharePointSite[]): {
  root: SharePointSite[]
  followed: SharePointSite[]
  rest: SharePointSite[]
} {
  return {
    root: sites.filter((x) => x.isRoot),
    followed: sites.filter((x) => !x.isRoot && x.followed),
    rest: sites.filter((x) => !x.isRoot && !x.followed),
  }
}

// visibleSharePointSites applies the search box's local
// filter to the already-loaded list while typing (instant,
// no network). When the box still holds exactly the keyword
// the server search ran with, results show unfiltered —
// Graph search is semantic and a hit's name/URL may not
// literally contain the keyword; hiding it locally would
// make the server search look broken.
export function visibleSharePointSites(
  sites: SharePointSite[],
  input: string,
  serverQuery: string,
): SharePointSite[] {
  const q = input.trim().toLowerCase()
  if (!q || q === serverQuery.trim().toLowerCase()) return sites
  return sites.filter((x) =>
    `${x.displayName ?? ''} ${x.webUrl ?? ''}`.toLowerCase().includes(q),
  )
}

// sitesTruncatedText — 站点太多只列了前一部分时明说，
// 并给出两条找全的路（服务端搜索 / 粘贴 URL），不静默截断。
export function sitesTruncatedText(count: number): string {
  return `这个组织的站点很多，下面列了 ${count} 个，还没列全。没找到要的站点时，在搜索框输入名字点“搜索全部站点”（到服务器按名字搜），或直接粘贴站点 URL 打开。`
}

// driveTypeLabel 把 Graph 的 driveType 翻成次行小字。未知值
// 原样透传（小字，仍是真话）；空值给「文档库」——能列出来
// 的本来就是文档库，不写假类型。
export function driveTypeLabel(driveType?: string): string {
  const t = (driveType ?? '').trim()
  if (!t) return '文档库'
  switch (t.toLowerCase()) {
    case 'documentlibrary':
      return '文档库'
    case 'personal':
      return '个人文档库'
    case 'business':
      return '工作文档库'
    default:
      return t
  }
}

// siteDisplayName — 站点名为空时用 webUrl 的主机名兜底，再
// 不行才说「未命名站点」；绝不把站点 ID 露到界面上。
export function siteDisplayName(site: SharePointSite): string {
  const name = (site.displayName ?? '').trim()
  if (name) return name
  const host = hostOf(site.webUrl)
  return host || '未命名站点'
}

// driveDisplayName — 文档库名为空时同理兜底，不露 drive ID。
export function driveDisplayName(drive: SharePointDrive): string {
  const name = (drive.name ?? '').trim()
  if (name) return name
  const host = hostOf(drive.webUrl)
  return host || '未命名文档库'
}

function hostOf(url?: string): string {
  const u = (url ?? '').trim()
  if (!u) return ''
  try {
    return new URL(u).hostname
  } catch {
    return ''
  }
}

// sharePointAutoMountName — 选完文档库后建议的网盘名
// 「站点名 · 库名」。向导只在名字框为空或还留着上次建议时
// 套用，用户手改过的不覆盖（与 Drime autoMountName 同规矩）。
export function sharePointAutoMountName(site: SharePointSite, drive: SharePointDrive): string {
  return `${siteDisplayName(site)} · ${driveDisplayName(drive)}`
}

// pickSharePointDrive decides the selection after a drive-list
// fetch. Returns "" when nothing may be auto-picked.
//
// Add mode: keep a still-selectable current pick, otherwise the
// first selectable drive (already-added drives are never
// auto-picked and stay disabled).
//
// Re-auth mode is the dangerous one: the mount already binds a
// library, and defaulting to the first drive in the list would
// silently rebind the mount (same name, sync / Finder mount /
// cache all pointing at the new library) when the user just
// clicks through. So re-auth NEVER defaults to the first drive:
// it preselects the bound library when it is in the list, keeps
// an explicit current pick, and otherwise selects nothing — the
// user must click a library themselves. When the binding is
// known, other already-added libraries (another mount's) are not
// selectable at all; when it is unknown (binding not loaded /
// load failed / empty), already-added drives stay selectable
// because one of them may be this mount's own, and saving then
// goes through the rebind confirmation (sharePointRebindDecision).
export function pickSharePointDrive(
  list: SharePointDrive[],
  opts: {
    reauth: boolean
    currentId: string
    binding: SharePointBinding | null
    bindingKnown: boolean
    // 亲手选的库刚被清掉（不在新列表/不可选）后抑制自动
    // 选回原库：Toast 已说「已清掉，请重新选」，界面再静
    // 默把原库选好与文案自相矛盾，等用户亲手选。
    suppressAutoPick?: boolean
  },
): string {
  const boundId = opts.bindingKnown ? (opts.binding?.driveId ?? '').trim() : ''
  const selectable = (d: SharePointDrive) => {
    if (!d.alreadyAdded) return true
    if (!opts.reauth) return false
    // Re-auth: an already-added drive is selectable only when it
    // is (or may be, binding unknown) this mount's own library.
    return boundId === '' || d.id === boundId
  }
  const current = list.find((d) => d.id === opts.currentId.trim())
  if (current && selectable(current)) return current.id
  if (opts.suppressAutoPick) return ''
  if (opts.reauth) {
    if (boundId === '') return ''
    const bound = list.find((d) => d.id === boundId)
    return bound && selectable(bound) ? bound.id : ''
  }
  const first = list.find(selectable)
  return first ? first.id : ''
}

// sharePointDriveSelectable mirrors pickSharePointDrive's
// selectability for the card rendering (disabled state): in
// re-auth with a known binding, another mount's library is
// disabled instead of selectable-then-rejected-at-save.
export function sharePointDriveSelectable(
  drive: SharePointDrive,
  opts: { reauth: boolean; binding: SharePointBinding | null; bindingKnown: boolean },
): boolean {
  if (!drive.alreadyAdded) return true
  if (!opts.reauth) return false
  const boundId = opts.bindingKnown ? (opts.binding?.driveId ?? '').trim() : ''
  return boundId === '' || drive.id === boundId
}

// SharePointDriveFetchSelection — 选库列表（重新）拉回来后
// 选择怎么定。explicit 是用户亲手点的库（响应回来那一刻
// 的最新选择，不是发请求时的旧闭包）：它在新列表里可选
// 就原样保留（换成新列表的对象），链接预选与自动选都不
// 许覆盖它——重新获取期间用户改选了库，慢响应回来却换
// 回旧选择，正是要防的（2026-12-31 审计）。explicit 不在
// 新列表 / 已不可选时明确报 unavailable，调用方清掉选择
// 并明说，绝不静默换成别的库。
export type SharePointDriveFetchSelection =
  | { action: 'keep-explicit'; drive: SharePointDrive }
  | { action: 'explicit-unavailable'; drive: null; explicitId: string; explicitName: string }
  | { action: 'apply-preferred'; drive: SharePointDrive }
  | { action: 'preferred-unavailable'; drive: null }
  | { action: 'auto-pick'; drive: SharePointDrive }
  | { action: 'none'; drive: null }

export function resolveSharePointDriveAfterFetch(
  list: SharePointDrive[],
  opts: {
    reauth: boolean
    binding: SharePointBinding | null
    bindingKnown: boolean
    // 响应回来时用户亲手选的库（没有亲手选过为 null）。
    explicitDrive: SharePointDrive | null
    // 粘贴链接预选的库（没有为 null）；explicit 优先于它。
    preferred: { id: string; name: string } | null
    // 非亲手选择的当前库 id（自动预选的），响应回来时的
    // 最新值，供 pickSharePointDrive 判断能不能保留。
    currentId: string
    // 亲手选的库刚被清掉（或保存一致性失败回选库步）后
    // 抑制自动选：重新获取/自动拉取都不许把原库（或上
    // 一个库）静默选回，等用户亲手选。亲手选择与链接预
    // 选不受抑制——那是用户明确的意思。
    suppressAutoPick?: boolean
  },
): SharePointDriveFetchSelection {
  const selectableOpts = { reauth: opts.reauth, binding: opts.binding, bindingKnown: opts.bindingKnown }
  if (opts.explicitDrive) {
    const kept = list.find((d) => d.id === opts.explicitDrive?.id) ?? null
    if (kept && sharePointDriveSelectable(kept, selectableOpts)) {
      return { action: 'keep-explicit', drive: kept }
    }
    return {
      action: 'explicit-unavailable',
      drive: null,
      explicitId: opts.explicitDrive.id,
      explicitName: driveDisplayName(opts.explicitDrive),
    }
  }
  if (opts.preferred) {
    const target = list.find((d) => d.id === opts.preferred?.id) ?? null
    if (target && sharePointDriveSelectable(target, selectableOpts)) {
      return { action: 'apply-preferred', drive: target }
    }
    return { action: 'preferred-unavailable', drive: null }
  }
  if (opts.suppressAutoPick) return { action: 'none', drive: null }
  const pickedId = pickSharePointDrive(list, {
    reauth: opts.reauth,
    currentId: opts.currentId,
    binding: opts.binding,
    bindingKnown: opts.bindingKnown,
    suppressAutoPick: opts.suppressAutoPick,
  })
  const picked = list.find((d) => d.id === pickedId) ?? null
  return picked ? { action: 'auto-pick', drive: picked } : { action: 'none', drive: null }
}

// sharePointBoundMissing: re-auth, binding known, and the bound
// library is not in this site's list (deleted, no permission, or
// the user picked a different site). The wizard says so inline
// and selects nothing by default.
export function sharePointBoundMissing(
  list: SharePointDrive[] | null,
  binding: SharePointBinding | null,
  bindingKnown: boolean,
): boolean {
  const boundId = bindingKnown ? (binding?.driveId ?? '').trim() : ''
  if (boundId === '' || !list) return false
  return !list.some((d) => d.id === boundId)
}

// sharePointBindingLabel names the bound library for humans:
// 站点「项目站」的文档库「文档」. Falls back per part, never to
// an internal id.
export function sharePointBindingLabel(binding: SharePointBinding | null): string {
  const site = (binding?.siteName ?? '').trim()
  const drive = (binding?.driveName ?? '').trim()
  if (site && drive) return `站点「${site}」的文档库「${drive}」`
  if (drive) return `文档库「${drive}」`
  if (site) return `站点「${site}」的文档库`
  return '原来的文档库'
}

// SharePointRebind is a pending re-auth save that would move the
// mount to a different library (or cannot prove it would not):
// the wizard must confirm it explicitly before saving.
export interface SharePointRebind {
  // True when the current binding could not be read, so the
  // wizard cannot tell whether the pick is the original library.
  unknownBinding: boolean
  fromLabel: string
  toLabel: string
}

// sharePointRebindDecision decides whether saving this pick in
// re-auth needs the explicit rebind confirmation. Picking the
// bound library back is the common path and never prompts;
// picking anything else — or any pick while the binding is
// unknown — does. Add mode never prompts.
export function sharePointRebindDecision(opts: {
  reauth: boolean
  binding: SharePointBinding | null
  bindingKnown: boolean
  site: SharePointSite | null
  drive: SharePointDrive | null
}): SharePointRebind | null {
  if (!opts.reauth || !opts.site || !opts.drive) return null
  const toLabel = `站点「${siteDisplayName(opts.site)}」的文档库「${driveDisplayName(opts.drive)}」`
  const boundId = opts.bindingKnown ? (opts.binding?.driveId ?? '').trim() : ''
  if (boundId === '') {
    return { unknownBinding: true, fromLabel: sharePointBindingLabel(opts.binding), toLabel }
  }
  if (opts.drive.id === boundId) return null
  return { unknownBinding: false, fromLabel: sharePointBindingLabel(opts.binding), toLabel }
}

// sharePointTokenPlan decides how the wizard's connection test
// gets an access token to list sites with: a pasted access token
// is used as-is; a lone pasted refresh token is first redeemed
// (RefreshSharePointToken with the currently chosen app) — that
// path used to be a dead end the form copy promised worked.
export function sharePointTokenPlan(accessToken: string, refreshToken: string): 'access' | 'refresh' | 'none' {
  if (accessToken.trim()) return 'access'
  if (refreshToken.trim()) return 'refresh'
  return 'none'
}

// SHAREPOINT_PASTE_HINT is the paste-fallback wording under the
// SharePoint form. It must stay true: a lone refresh token works
// (redeemed with the chosen app at test time), but only when the
// refresh token was issued by that same app.
export const SHAREPOINT_PASTE_HINT =
  '直接粘贴也可以：只粘贴 Refresh Token 也行，点“测试连接”会先用当前选的应用（官方一键应用，或你上面填的 Client ID）换出 Access Token 再拉站点——Refresh Token 必须是这个应用发出的，换了应用换不出来。只粘贴 Access Token 的话过期后需重新授权。'

// sharePointExtraOf builds the extra payload from the wizard's
// picks. Returns undefined until both a site and a drive are
// chosen — a half-built extra must never reach the save.
export function sharePointExtraOf(
  site: SharePointSite | null,
  drive: SharePointDrive | null,
): SharePointExtra | undefined {
  if (!site || !drive) return undefined
  return {
    drive_id: drive.id,
    site_id: site.id,
    site_name: siteDisplayName(site),
    drive_name: driveDisplayName(drive),
  }
}

// sitesEmptyText — 站点列表为空时的人话空状态。默认列表空
// 和搜索无结果是两回事，文案分开；两条都给粘贴 URL 直达
// 这条路，并明说需工作 / 学校账号。
export function sitesEmptyText(search: string): string {
  const q = search.trim()
  if (q) {
    return `没搜到叫「${q}」的站点。检查一下名字拼写，或者这个站点你没有访问权限（私有站点须是成员）；知道链接的话粘贴站点 URL 直达。SharePoint 需要工作 / 学校账号，个人 Microsoft 账号没有 SharePoint 站点。`
  }
  return '没列出站点。可以粘贴站点 URL 直达，或点“重新获取”再试；如果一直是空的，多半是账号问题：SharePoint 需要工作 / 学校账号（个人 Microsoft 账号没有 SharePoint），也可能需要组织管理员先同意 Sites 权限，同意后再回来重新获取。'
}

// drivesEmptyText — 站点下没有文档库时的人话空状态。
export function drivesEmptyText(siteName: string): string {
  return `「${siteName}」下面没有能添加的文档库：这个站点可能还没有文档库，或者你的账号对它的文档库没有访问权限。换一个站点，或找站点管理员确认权限后再回来重新获取。`
}

// sharePointFetchErrorText words a picker fetch failure as ONE
// sentence. Backend humanSharePointError replies already are
// complete sentences ("拉取站点列表失败：…") — pass them
// through untouched instead of wrapping them in another
// "没拉到：" prefix and re-appending the same admin-consent
// hint (the triple-repeat the user hit on 2026-12-30). Only
// generic friendlyError translations get the list context
// added, and permission-shaped ones are replaced outright:
// the generic 403 wording talks about folders, which is the
// wrong place here.
export function sharePointFetchErrorText(
  what: 'sites' | 'drives',
  friendly: string,
  siteName?: string,
): string {
  if (/^(拉取(站点|文档库)列表失败|解析站点链接失败)/.test(friendly)) return friendly
  const label =
    what === 'sites' ? 'SharePoint 站点列表' : `「${siteName ?? 'SharePoint'}」的文档库列表`
  if (/403|没权限|权限|consent|管理员|AADSTS|个人/.test(friendly)) {
    return `${label}没拉到：微软拒绝了这个账号访问 SharePoint。常见原因：账号没有 SharePoint 许可证或还没开通 OneDrive/SharePoint、组织策略拦截。请先在网页打开 SharePoint 确认这个账号能进，管理员确认许可证与 Sites 权限同意后点“重新获取”；个人 Microsoft 账号没有 SharePoint，须用工作/学校账号。`
  }
  if (/授权已过期|重新授权/.test(friendly)) {
    return `${label}没拉到：授权已过期，回上一步重新授权后再来选。`
  }
  return `${label}没拉到：${friendly}`
}
