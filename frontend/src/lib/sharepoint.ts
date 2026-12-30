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

// pickDefaultDrive decides the selection after a drive-list
// fetch: keep the current id when it is still in the list and
// selectable; otherwise the first selectable drive. Already-
// added drives are never auto-picked in add mode (allowAdded
// false); in re-auth mode they are selectable (the mount's own
// drive is in that set and re-auth must be able to pick it
// back), so they count as selectable there. Returns "" when
// nothing is selectable.
export function pickDefaultDrive(
  list: SharePointDrive[],
  currentId: string,
  allowAdded: boolean,
): string {
  const selectable = (d: SharePointDrive) => allowAdded || !d.alreadyAdded
  const current = list.find((d) => d.id === currentId.trim())
  if (current && selectable(current)) return current.id
  const first = list.find(selectable)
  return first ? first.id : ''
}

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
