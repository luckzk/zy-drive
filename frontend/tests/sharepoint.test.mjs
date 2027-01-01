// SharePoint wizard helpers: drive-type labels, display-name
// fallbacks (never an internal ID), auto mount name, drive pick
// (add mode defaults to the first selectable; re-auth preselects
// the bound library and NEVER defaults to the first drive),
// bound-missing detection, rebind confirmation decision, extra
// payload shape, empty-state and fetch-error wording, and the
// paste-a-refresh-token plan + hint.
// Run: node --test frontend/tests/sharepoint.test.mjs
import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  createSharePointLoadingTracker,
  SHAREPOINT_PASTE_HINT,
  SHAREPOINT_PRIVATE_HINT,
  driveDisplayName,
  groupSharePointSites,
  driveTypeLabel,
  drivesEmptyText,
  pickSharePointDrive,
  sharePointAutoMountName,
  sharePointBindingLabel,
  sharePointBoundMissing,
  sharePointDriveSelectable,
  sharePointDrivesResponseCurrent,
  sharePointDrivesShouldAutoFetch,
  sharePointExtraOf,
  sharePointSelectionConsistent,
  sharePointFetchErrorText,
  sharePointRebindDecision,
  resolveSharePointDriveAfterFetch,
  sharePointTokenPlan,
  siteDisplayName,
  sitesEmptyText,
  sitesTruncatedText,
  visibleSharePointSites,
} from '../src/lib/sharepoint.ts'

const site = { id: 'site-1', displayName: '项目组', webUrl: 'https://contoso.sharepoint.com/sites/proj' }
const drives = [
  { id: 'drv-a', name: '文档', driveType: 'documentLibrary', webUrl: 'https://contoso.sharepoint.com/sites/proj/Shared Documents', alreadyAdded: true },
  { id: 'drv-b', name: '合同库', driveType: 'documentLibrary', alreadyAdded: false },
  { id: 'drv-c', name: '归档', driveType: 'business', alreadyAdded: false },
]

test('drive type labels translate, unknown passes through, empty is 文档库', () => {
  assert.equal(driveTypeLabel('documentLibrary'), '文档库')
  assert.equal(driveTypeLabel('personal'), '个人文档库')
  assert.equal(driveTypeLabel('business'), '工作文档库')
  assert.equal(driveTypeLabel('somethingNew'), 'somethingNew')
  assert.equal(driveTypeLabel(''), '文档库')
  assert.equal(driveTypeLabel(undefined), '文档库')
})

test('display names fall back to host, never to the internal id', () => {
  assert.equal(siteDisplayName(site), '项目组')
  assert.equal(siteDisplayName({ id: 'x', displayName: ' ', webUrl: 'https://contoso.sharepoint.com/sites/a' }), 'contoso.sharepoint.com')
  assert.equal(siteDisplayName({ id: 'secret-id', displayName: '' }), '未命名站点')
  assert.equal(driveDisplayName(drives[1]), '合同库')
  assert.equal(driveDisplayName({ id: 'secret-id', name: '' }), '未命名文档库')
})

test('auto mount name is 站点名 · 库名', () => {
  assert.equal(sharePointAutoMountName(site, drives[1]), '项目组 · 合同库')
})

const binding = { driveId: 'drv-a', siteId: 'site-1', siteName: '项目组', driveName: '文档' }
const addPick = (list, currentId = '') =>
  pickSharePointDrive(list, { reauth: false, currentId, binding: null, bindingKnown: false })
const reauthPick = (list, currentId = '', b = binding, known = true) =>
  pickSharePointDrive(list, { reauth: true, currentId, binding: b, bindingKnown: known })

test('drive pick: add mode skips already-added, keeps valid current, defaults to first selectable', () => {
  assert.equal(addPick(drives), 'drv-b')
  assert.equal(addPick(drives, 'drv-c'), 'drv-c')
  // Current pick became already-added: not kept in add mode.
  assert.equal(addPick(drives, 'drv-a'), 'drv-b')
  assert.equal(addPick([{ ...drives[0] }]), '')
  assert.equal(addPick([]), '')
})

test('drive pick: re-auth preselects the bound library, not the first drive', () => {
  // Bound library is drv-a (already-added, first in list here)…
  assert.equal(reauthPick(drives), 'drv-a')
  // …and still wins when it is NOT first: this is the silent-
  // rebind case (multi-library site, click through 下一步).
  const reordered = [drives[1], drives[2], drives[0]]
  assert.equal(reauthPick(reordered), 'drv-a')
  // An explicit current pick is kept over the bound library.
  assert.equal(reauthPick(drives, 'drv-c'), 'drv-c')
})

test('drive pick: re-auth with the bound library missing selects nothing', () => {
  const withoutBound = [drives[1], drives[2]]
  assert.equal(reauthPick(withoutBound), '')
  assert.equal(sharePointBoundMissing(withoutBound, binding, true), true)
  assert.equal(sharePointBoundMissing(drives, binding, true), false)
  assert.equal(sharePointBoundMissing(null, binding, true), false)
  // Explicit pick in the missing case is kept (user chose it).
  assert.equal(reauthPick(withoutBound, 'drv-b'), 'drv-b')
})

test('drive pick: re-auth with unknown binding never defaults to the first drive', () => {
  // Binding still loading / load failed / empty stored binding.
  assert.equal(reauthPick(drives, '', null, false), '')
  assert.equal(reauthPick(drives, '', { driveId: '', siteId: '', siteName: '', driveName: '' }, true), '')
  assert.equal(sharePointBoundMissing(drives, null, false), false)
  // But an explicit pick — including an already-added drive that
  // may be this mount's own — is kept.
  assert.equal(reauthPick(drives, 'drv-a', null, false), 'drv-a')
})

test('drive selectable: another mount\u2019s library is disabled in re-auth once the binding is known', () => {
  const otherAdded = { id: 'drv-z', name: '别人的库', alreadyAdded: true }
  assert.equal(sharePointDriveSelectable(drives[0], { reauth: true, binding, bindingKnown: true }), true)
  assert.equal(sharePointDriveSelectable(otherAdded, { reauth: true, binding, bindingKnown: true }), false)
  // Binding unknown: already-added stays selectable (may be own).
  assert.equal(sharePointDriveSelectable(otherAdded, { reauth: true, binding: null, bindingKnown: false }), true)
  assert.equal(sharePointDriveSelectable(drives[0], { reauth: false, binding: null, bindingKnown: false }), false)
  assert.equal(sharePointDriveSelectable(drives[1], { reauth: false, binding: null, bindingKnown: false }), true)
  // A current pick that turns out to be another mount's library
  // is not kept once the binding is known.
  assert.equal(reauthPick([...drives, otherAdded], 'drv-z'), 'drv-a')
})

test('rebind decision: picking the bound library back never prompts', () => {
  assert.equal(
    sharePointRebindDecision({ reauth: true, binding, bindingKnown: true, site, drive: drives[0] }),
    null,
  )
  // Add mode never prompts.
  assert.equal(
    sharePointRebindDecision({ reauth: false, binding: null, bindingKnown: false, site, drive: drives[1] }),
    null,
  )
})

test('rebind decision: a different library prompts with both names, no internal ids', () => {
  const d = sharePointRebindDecision({ reauth: true, binding, bindingKnown: true, site, drive: drives[1] })
  assert.equal(d.unknownBinding, false)
  assert.equal(d.fromLabel, '站点「项目组」的文档库「文档」')
  assert.equal(d.toLabel, '站点「项目组」的文档库「合同库」')
  assert.ok(!d.fromLabel.includes('drv-a') && !d.toLabel.includes('drv-b'))
})

test('rebind decision: unknown binding prompts for any pick', () => {
  for (const [b, known] of [[null, false], [{ driveId: '', siteId: '', siteName: '', driveName: '' }, true]]) {
    const d = sharePointRebindDecision({ reauth: true, binding: b, bindingKnown: known, site, drive: drives[0] })
    assert.equal(d.unknownBinding, true)
    assert.equal(d.toLabel, '站点「项目组」的文档库「文档」')
  }
  assert.equal(sharePointBindingLabel(null), '原来的文档库')
  assert.equal(sharePointBindingLabel({ driveId: 'x', siteId: '', siteName: '', driveName: '文档' }), '文档库「文档」')
})

test('token plan: lone refresh token redeems, access token used as-is', () => {
  assert.equal(sharePointTokenPlan('at', 'rt'), 'access')
  assert.equal(sharePointTokenPlan('', 'rt'), 'refresh')
  assert.equal(sharePointTokenPlan('  ', ' rt '), 'refresh')
  assert.equal(sharePointTokenPlan('', ''), 'none')
})

test('paste hint says a lone refresh token works and must match the chosen app', () => {
  assert.match(SHAREPOINT_PASTE_HINT, /只粘贴 Refresh Token 也行/)
  assert.match(SHAREPOINT_PASTE_HINT, /测试连接/)
  assert.match(SHAREPOINT_PASTE_HINT, /必须是这个应用发出的/)
})

test('extra payload carries the contract field names, only when complete', () => {
  assert.deepEqual(sharePointExtraOf(site, drives[1]), {
    drive_id: 'drv-b',
    site_id: 'site-1',
    site_name: '项目组',
    drive_name: '合同库',
  })
  assert.equal(sharePointExtraOf(site, null), undefined)
  assert.equal(sharePointExtraOf(null, drives[1]), undefined)
})

test('empty states name the work/school account requirement and the paste-URL path', () => {
  assert.match(sitesEmptyText(''), /工作 \/ 学校账号/)
  assert.match(sitesEmptyText(''), /管理员/)
  assert.match(sitesEmptyText(''), /粘贴站点 URL 直达/)
  assert.match(sitesEmptyText('财务'), /没搜到叫「财务」的站点/)
  assert.match(sitesEmptyText('财务'), /私有站点须是成员/)
  assert.match(sitesEmptyText('财务'), /个人 Microsoft 账号没有 SharePoint/)
  assert.match(drivesEmptyText('项目组'), /「项目组」下面没有能添加的文档库/)
})

test('site list groups root pinned, followed shortcut, rest', () => {
  const root = { id: 'root', displayName: '根站点', isRoot: true }
  const followed = { id: 'f1', displayName: '关注站', followed: true }
  const rest = { id: 'a1', displayName: '普通站' }
  const g = groupSharePointSites([root, followed, rest])
  assert.deepEqual(g.root, [root])
  assert.deepEqual(g.followed, [followed])
  assert.deepEqual(g.rest, [rest])
  // No followed sites (403/empty is silent): group is just empty.
  assert.deepEqual(groupSharePointSites([root, rest]).followed, [])
})

test('search box filters locally, server results stay unfiltered for their keyword', () => {
  const list = [
    { id: '1', displayName: '项目组', webUrl: 'https://contoso.sharepoint.com/sites/proj' },
    { id: '2', displayName: '财务', webUrl: 'https://contoso.sharepoint.com/sites/fin' },
  ]
  assert.deepEqual(visibleSharePointSites(list, '', '').map((x) => x.id), ['1', '2'])
  assert.deepEqual(visibleSharePointSites(list, '项目', '').map((x) => x.id), ['1'])
  assert.deepEqual(visibleSharePointSites(list, 'FIN', '').map((x) => x.id), ['2'])
  // Server search ran with this exact keyword: Graph hits may
  // not literally contain it, never hide them locally.
  assert.deepEqual(visibleSharePointSites(list, 'proj', 'proj').map((x) => x.id), ['1', '2'])
  // Editing past the server keyword filters those results again.
  assert.deepEqual(visibleSharePointSites(list, '财务', 'proj').map((x) => x.id), ['2'])
})

test('truncation and private-site hints say how to find the rest', () => {
  assert.match(sitesTruncatedText(500), /列了 500 个，还没列全/)
  assert.match(sitesTruncatedText(500), /搜索全部站点/)
  assert.match(sitesTruncatedText(500), /粘贴站点 URL/)
  assert.match(SHAREPOINT_PRIVATE_HINT, /只显示你有权访问的站点/)
  assert.match(SHAREPOINT_PRIVATE_HINT, /私有站点须是成员/)
  assert.match(SHAREPOINT_PRIVATE_HINT, /粘贴站点 URL 直达/)
})

test('fetch errors are one sentence, never prefix-wrapped repeats', () => {
  // Backend humanSharePointError replies are complete sentences:
  // pass through untouched (2026-12-30 user hit the same
  // permission hint three times from prefix + backend + append).
  const backend =
    '拉取站点列表失败：这个账号没有权限，最可能是组织管理员还没同意 Sites 权限。请管理员在 Entra 管理中心为这个应用授予 Sites.ReadWrite.All 的管理员同意，同意后点“重新获取”；个人 Microsoft 账号没有 SharePoint，须用工作/学校账号。'
  assert.equal(sharePointFetchErrorText('sites', backend), backend)
  const backendDrives = '拉取文档库列表失败：授权已过期或无效，请重新授权。SharePoint 只支持工作/学校账号，个人 Microsoft 账号用不了'
  assert.equal(sharePointFetchErrorText('drives', backendDrives, '项目组'), backendDrives)
  const backendResolve = '解析站点链接失败：当前账号没有这个站点的访问权限。私有站点须是成员（或被单独共享）才能打开，请找站点管理员加权限，或换一个有权限的账号授权'
  assert.equal(sharePointFetchErrorText('sites', backendResolve), backendResolve)
  // Generic friendlyError translations get the list context once;
  // the folder-flavoured generic 403 is replaced, not appended to.
  const perm = sharePointFetchErrorText('sites', '没权限（403）：账号对这个文件夹没有写入/删除权限')
  assert.match(perm, /^SharePoint 站点列表没拉到：微软拒绝了这个账号/)
  assert.match(perm, /许可证/)
  assert.doesNotMatch(perm, /文件夹/)
  const expired = sharePointFetchErrorText('drives', '授权已过期，请重新授权后再试。', '项目组')
  assert.equal(expired, '「项目组」的文档库列表没拉到：授权已过期，回上一步重新授权后再来选。')
  const plain = sharePointFetchErrorText('sites', '连接超时：网络不通或对方没有响应。')
  assert.equal(plain, 'SharePoint 站点列表没拉到：连接超时：网络不通或对方没有响应。')
})

test('交叉操作 loading 清除：被别的链取代也清自己的，同链新跑接管', () => {
  const tracker = createSharePointLoadingTracker()
  // 列表刷新中（sites gen=1）点「打开链接」（resolve gen=2
  // 取代它的数据守卫）：sites 结束时仍清自己的 loading，
  // 不永久卡死；resolve 结束清自己的。
  tracker.claim('sites', 1)
  tracker.claim('resolve', 2)
  assert.equal(tracker.shouldClear('sites', 1), true)
  assert.equal(tracker.shouldClear('resolve', 2), true)
  // 选库链被回上一步的列表链取代，同理。
  tracker.claim('drives', 3)
  tracker.claim('sites', 4)
  assert.equal(tracker.shouldClear('drives', 3), true)
  assert.equal(tracker.shouldClear('sites', 4), true)
  // 同一条链连点两次：旧跑结束不清新跑的 loading，新跑
  // 结束才清。
  tracker.claim('sites', 5)
  tracker.claim('sites', 6)
  assert.equal(tracker.shouldClear('sites', 5), false)
  assert.equal(tracker.shouldClear('sites', 6), true)
})

test('选库竞态：旧站点慢响应丢弃，不装到新站点名下', () => {
  // A 站点选库慢拉中（gen=1）回上一步换 B 站点（代次失效
  // gen=2）再下一步：A 的响应回来必须整份丢弃。
  assert.equal(
    sharePointDrivesResponseCurrent({ fetchGen: 1, currentGen: 2, fetchSiteId: 'site-a', currentSiteId: 'site-b' }),
    false,
  )
  // 代次没失效但选中站点已换，同样丢弃。
  assert.equal(
    sharePointDrivesResponseCurrent({ fetchGen: 3, currentGen: 3, fetchSiteId: 'site-a', currentSiteId: 'site-b' }),
    false,
  )
  // 同代次同站点才装。
  assert.equal(
    sharePointDrivesResponseCurrent({ fetchGen: 3, currentGen: 3, fetchSiteId: 'site-b', currentSiteId: 'site-b' }),
    true,
  )
})

test('选库步自动拉：无当前站点列表就拉，错误态不自动重试', () => {
  const base = { step: 4, siteId: 'site-b', drivesForSiteId: '', loading: false, hasError: false }
  assert.equal(sharePointDrivesShouldAutoFetch(base), true)
  // 被取代的链清了 loading、列表还是旧站点的：补拉。
  assert.equal(sharePointDrivesShouldAutoFetch({ ...base, drivesForSiteId: 'site-a' }), true)
  // 已有当前站点列表 / 正在拉 / 不在选库步：不拉。
  assert.equal(sharePointDrivesShouldAutoFetch({ ...base, drivesForSiteId: 'site-b' }), false)
  assert.equal(sharePointDrivesShouldAutoFetch({ ...base, loading: true }), false)
  assert.equal(sharePointDrivesShouldAutoFetch({ ...base, step: 3 }), false)
  // 错误态行内报错+手动重试，自动重试会死循环。
  assert.equal(sharePointDrivesShouldAutoFetch({ ...base, hasError: true }), false)
})

test('保存一致性：选的库必须来自当前站点的列表', () => {
  assert.equal(
    sharePointSelectionConsistent({ siteId: 'site-b', driveId: 'drv-z', drivesForSiteId: 'site-b', drives }),
    false,
  )
  assert.equal(
    sharePointSelectionConsistent({ siteId: 'site-1', driveId: 'drv-b', drivesForSiteId: 'site-1', drives }),
    true,
  )
  // 列表是旧站点的（竞态残留）：不许保存。
  assert.equal(
    sharePointSelectionConsistent({ siteId: 'site-b', driveId: 'drv-b', drivesForSiteId: 'site-a', drives }),
    false,
  )
  assert.equal(
    sharePointSelectionConsistent({ siteId: 'site-1', driveId: '', drivesForSiteId: 'site-1', drives }),
    false,
  )
  assert.equal(
    sharePointSelectionConsistent({ siteId: 'site-1', driveId: 'drv-b', drivesForSiteId: 'site-1', drives: null }),
    false,
  )
})

test('重新获取期间亲手改选不被慢响应覆盖：explicit 优先于旧选择/链接预选/自动选', () => {
  // 发请求时选的是 drv-b（currentId 旧值），loading 期间
  // 用户亲手改选 drv-c；响应回来按最新 explicit 定，绝不
  // 换回 drv-b，也不套用链接预选的 drv-b。
  const freshList = drives.map((d) => ({ ...d }))
  const kept = resolveSharePointDriveAfterFetch(freshList, {
    reauth: false,
    binding: null,
    bindingKnown: false,
    explicitDrive: drives[2],
    preferred: { id: 'drv-b', name: '合同库' },
    currentId: 'drv-b',
  })
  assert.equal(kept.action, 'keep-explicit')
  assert.equal(kept.drive.id, 'drv-c')
  // 保留的是新列表里的对象（已添加标记等以最新为准）。
  assert.equal(kept.drive, freshList[2])
  // 重授权同理：亲手选的库优先于原绑定预选。
  const keptReauth = resolveSharePointDriveAfterFetch(freshList, {
    reauth: true,
    binding,
    bindingKnown: true,
    explicitDrive: drives[2],
    preferred: null,
    currentId: 'drv-a',
  })
  assert.deepEqual([keptReauth.action, keptReauth.drive.id], ['keep-explicit', 'drv-c'])
})

test('亲手选的库不在新列表/已不可选：明确清掉，不静默换别的库', () => {
  const gone = resolveSharePointDriveAfterFetch([drives[1], drives[2]], {
    reauth: false,
    binding: null,
    bindingKnown: false,
    explicitDrive: { id: 'drv-gone', name: '已删的库', alreadyAdded: false },
    preferred: { id: 'drv-b', name: '合同库' },
    currentId: 'drv-b',
  })
  assert.equal(gone.action, 'explicit-unavailable')
  assert.equal(gone.drive, null)
  assert.equal(gone.explicitName, '已删的库')
  // 还在列表里但变成已添加（不可选）：同样明确清掉。
  const nowAdded = resolveSharePointDriveAfterFetch(
    drives.map((d) => (d.id === 'drv-c' ? { ...d, alreadyAdded: true } : d)),
    {
      reauth: false,
      binding: null,
      bindingKnown: false,
      explicitDrive: drives[2],
      preferred: null,
      currentId: 'drv-c',
    },
  )
  assert.equal(nowAdded.action, 'explicit-unavailable')
  assert.equal(nowAdded.explicitName, '归档')
})

test('没有亲手选择时链接预选与自动选照旧', () => {
  const base = { reauth: false, binding: null, bindingKnown: false, explicitDrive: null, currentId: '' }
  const preferred = resolveSharePointDriveAfterFetch(drives, {
    ...base,
    preferred: { id: 'drv-c', name: '归档' },
  })
  assert.deepEqual([preferred.action, preferred.drive.id], ['apply-preferred', 'drv-c'])
  const preferredGone = resolveSharePointDriveAfterFetch(drives, {
    ...base,
    preferred: { id: 'drv-a', name: '文档' },
  })
  assert.equal(preferredGone.action, 'preferred-unavailable')
  const auto = resolveSharePointDriveAfterFetch(drives, { ...base, preferred: null })
  assert.deepEqual([auto.action, auto.drive.id], ['auto-pick', 'drv-b'])
  const none = resolveSharePointDriveAfterFetch([], { ...base, preferred: null })
  assert.equal(none.action, 'none')
})

test('亲手选的库被清掉后抑制自动选回原库，等用户亲手选', () => {
  // 重授权：原库 drv-a 在列表里，正常会预选；但亲手选的
  // 库刚被清掉并提示重新选时，suppressAutoPick 让界面与
  // Toast 一致，不静默选回 drv-a。
  assert.equal(reauthPick(drives), 'drv-a')
  assert.equal(
    pickSharePointDrive(drives, {
      reauth: true, currentId: '', binding, bindingKnown: true, suppressAutoPick: true,
    }),
    '',
  )
  // 已有有效当前选择时抑制不影响保留。
  assert.equal(
    pickSharePointDrive(drives, {
      reauth: true, currentId: 'drv-c', binding, bindingKnown: true, suppressAutoPick: true,
    }),
    'drv-c',
  )
})

test('抑制态重新获取/自动拉取不选回原库：resolve 透传 suppressAutoPick', () => {
  // 清选择后点重新获取：原库 drv-a 在列表里也不静默选回。
  const refetch = resolveSharePointDriveAfterFetch(drives, {
    reauth: true, binding, bindingKnown: true,
    explicitDrive: null, preferred: null, currentId: '',
    suppressAutoPick: true,
  })
  assert.deepEqual([refetch.action, refetch.drive], ['none', null])
  // 保存一致性失败回选库步后自动拉取：同样不自动选上一个库。
  const autoFetch = resolveSharePointDriveAfterFetch(drives, {
    reauth: true, binding, bindingKnown: true,
    explicitDrive: null, preferred: null, currentId: 'drv-a',
    suppressAutoPick: true,
  })
  assert.equal(autoFetch.action, 'none')
  // 首次添加抑制态也不默认选第一个。
  const addMode = resolveSharePointDriveAfterFetch(drives, {
    reauth: false, binding: null, bindingKnown: false,
    explicitDrive: null, preferred: null, currentId: '',
    suppressAutoPick: true,
  })
  assert.equal(addMode.action, 'none')
  // 抑制不挡亲手选择与链接预选（用户明确意思）。
  const explicit = resolveSharePointDriveAfterFetch(drives, {
    reauth: true, binding, bindingKnown: true,
    explicitDrive: drives[2], preferred: null, currentId: '',
    suppressAutoPick: true,
  })
  assert.deepEqual([explicit.action, explicit.drive.id], ['keep-explicit', 'drv-c'])
  const preferred = resolveSharePointDriveAfterFetch(drives, {
    reauth: true, binding, bindingKnown: true,
    explicitDrive: null, preferred: { id: 'drv-c', name: '归档' }, currentId: '',
    suppressAutoPick: true,
  })
  assert.deepEqual([preferred.action, preferred.drive.id], ['apply-preferred', 'drv-c'])
  // 无抑制时照旧预选原库。
  const normal = resolveSharePointDriveAfterFetch(drives, {
    reauth: true, binding, bindingKnown: true,
    explicitDrive: null, preferred: null, currentId: '',
  })
  assert.deepEqual([normal.action, normal.drive.id], ['auto-pick', 'drv-a'])
})
