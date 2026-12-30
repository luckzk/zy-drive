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
  SHAREPOINT_PASTE_HINT,
  driveDisplayName,
  driveTypeLabel,
  drivesEmptyText,
  pickSharePointDrive,
  sharePointAutoMountName,
  sharePointBindingLabel,
  sharePointBoundMissing,
  sharePointDriveSelectable,
  sharePointExtraOf,
  sharePointFetchErrorText,
  sharePointRebindDecision,
  sharePointTokenPlan,
  siteDisplayName,
  sitesEmptyText,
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

test('empty states name the work/school account requirement', () => {
  assert.match(sitesEmptyText(''), /工作 \/ 学校账号/)
  assert.match(sitesEmptyText(''), /管理员/)
  assert.match(sitesEmptyText('财务'), /没搜到叫「财务」的站点/)
  assert.match(sitesEmptyText('财务'), /个人 Microsoft 账号没有 SharePoint/)
  assert.match(drivesEmptyText('项目组'), /「项目组」下面没有能添加的文档库/)
})

test('fetch errors carry the drive/site name and the right hint', () => {
  const perm = sharePointFetchErrorText('sites', '没权限（403）：账号对这个文件夹没有写入/删除权限')
  assert.match(perm, /^SharePoint 站点列表没拉到：/)
  assert.match(perm, /管理员先同意 Sites 权限/)
  const expired = sharePointFetchErrorText('drives', '授权已过期，请重新授权后再试。', '项目组')
  assert.match(expired, /^「项目组」的文档库列表没拉到：/)
  assert.match(expired, /回上一步重新授权/)
  const plain = sharePointFetchErrorText('sites', '连接超时：网络不通或对方没有响应。')
  assert.equal(plain, 'SharePoint 站点列表没拉到：连接超时：网络不通或对方没有响应。')
})
