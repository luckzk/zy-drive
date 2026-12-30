// SPDX-License-Identifier: MIT
// SharePoint 独立盘（工作 / 学校账号）的前端类型与纯规则。
//
// mygo.ts 是 `mygo generate` 的生成文件（DO NOT EDIT），后端
// SharePoint 批次重生成之前，ProviderKind 里还没有
// "sharepoint"、DesktopService 里还没有 ListSharePointSites /
// ListSharePointDrives。这里按 Gallery ThumbResult 的先例做
// 本地 widening：类型在本文件声明，调用走 mygo-runtime 的
// bind 直调（与生成代码同一机制、同名方法）。后端重生成后
// 这份 widening 与生成类型等价，可整段删掉改回生成类型，
// 调用方不用改。
//
// 接口契约（与后端约定，勿改名）：
//   ListSharePointSites(accessToken, search)
//     → { sites: [{ id, displayName, webUrl }] }
//     search 空 = 我关注的站点，非空 = 按名字搜索。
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
import type { AddMountInput, ProviderKind as GeneratedProviderKind } from '../mygo'

// ProviderKind — 生成类型 + sharepoint。凡向导 / 图标 / 选盘
// 处认 provider 的地方都用这个 widening，生成类型补上
// sharepoint 后它自动与生成类型一致。
export type ProviderKind = GeneratedProviderKind | 'sharepoint'

export interface SharePointSite {
  id: string
  displayName: string
  webUrl?: string
}

export interface SharePointSiteList {
  sites: SharePointSite[]
}

export interface SharePointDrive {
  id: string
  name: string
  // Graph driveType 原值：documentLibrary / personal / business
  // 等。次行小字翻成人话（driveTypeLabel），未知原样透传。
  driveType?: string
  webUrl?: string
  // 这个文档库已经添加为网盘：卡片置灰标「已添加」，不可选
  // （重新授权时例外，见向导 step 4 的说明）。
  alreadyAdded?: boolean
}

export interface SharePointDriveList {
  drives: SharePointDrive[]
}

// SharePointExtra — 建挂载时 extra 的形状（字段名与后端约定
// 的 snake_case，勿改）。site_name / drive_name 是非密钥的
// 显示名，后端存下来给侧栏 / 设置页标这个盘挂在哪个站点。
export interface SharePointExtra {
  drive_id: string
  site_id: string
  site_name: string
  drive_name: string
}

// AddMountInputWithExtra — AddMountInput + SharePoint 的 extra。
// 其余厂商不带 extra，形状与原来完全一致。
export type AddMountInputWithExtra = AddMountInput & { extra?: SharePointExtra }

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

// SharePointBinding is the library a saved SharePoint mount is
// bound to right now (from the stored non-secret config via
// GetSharePointBinding): ids for matching, names for wording.
// Empty driveId = the stored config carries no binding (legacy
// row / unreadable), which the wizard treats as "unknown", never
// as "no binding, pick anything".
export interface SharePointBinding {
  driveId: string
  siteId: string
  siteName: string
  driveName: string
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

// sitesEmptyText — 站点列表为空时的人话空状态。关注列表空
// 和搜索无结果是两回事，文案分开：前者多半是没关注过站点、
// 个人账号没有 SharePoint、或 Sites 权限还没被管理员同意；
// 后者先查拼写与权限。两条都明说需工作 / 学校账号。
export function sitesEmptyText(search: string): string {
  const q = search.trim()
  if (q) {
    return `没搜到叫「${q}」的站点。检查一下名字拼写，或者这个站点你没有访问权限；SharePoint 需要工作 / 学校账号，个人 Microsoft 账号没有 SharePoint 站点。`
  }
  return '你关注的站点是空的。可以在上面按名字搜索站点；如果搜不到，多半是账号问题：SharePoint 需要工作 / 学校账号（个人 Microsoft 账号没有 SharePoint），也可能需要组织管理员先同意 Sites 权限，同意后再回来重新获取。'
}

// drivesEmptyText — 站点下没有文档库时的人话空状态。
export function drivesEmptyText(siteName: string): string {
  return `「${siteName}」下面没有能添加的文档库：这个站点可能还没有文档库，或者你的账号对它的文档库没有访问权限。换一个站点，或找站点管理员确认权限后再回来重新获取。`
}

// sharePointFetchErrorText wraps a friendlyError message with
// the SharePoint context the user needs: which list failed,
// and — for permission-shaped failures — the work/school
// account + admin-consent hint. The drive/site name rides in
// the sentence; internal IDs never do.
export function sharePointFetchErrorText(
  what: 'sites' | 'drives',
  friendly: string,
  siteName?: string,
): string {
  const head =
    what === 'sites'
      ? `SharePoint 站点列表没拉到：${friendly}`
      : `「${siteName ?? 'SharePoint'}」的文档库列表没拉到：${friendly}`
  if (/403|没权限|权限|consent|管理员|AADSTS|个人/.test(friendly)) {
    return `${head} SharePoint 需要工作 / 学校账号；如果是组织账号，可能需要管理员先同意 Sites 权限，同意后点“重新获取”。`
  }
  if (/授权已过期|重新授权/.test(friendly)) {
    return `${head} 回上一步重新授权后再来选。`
  }
  return head
}
