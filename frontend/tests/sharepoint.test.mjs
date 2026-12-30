// SharePoint wizard helpers: drive-type labels, display-name
// fallbacks (never an internal ID), auto mount name, default
// drive pick (already-added never auto-picked in add mode,
// selectable in re-auth), extra payload shape, empty-state and
// fetch-error wording.
// Run: node --test frontend/tests/sharepoint.test.mjs
import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  driveDisplayName,
  driveTypeLabel,
  drivesEmptyText,
  pickDefaultDrive,
  sharePointAutoMountName,
  sharePointExtraOf,
  sharePointFetchErrorText,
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

test('default drive: add mode skips already-added, keeps valid current', () => {
  assert.equal(pickDefaultDrive(drives, '', false), 'drv-b')
  assert.equal(pickDefaultDrive(drives, 'drv-c', false), 'drv-c')
  // Current pick became already-added: not kept in add mode.
  assert.equal(pickDefaultDrive(drives, 'drv-a', false), 'drv-b')
  assert.equal(pickDefaultDrive([{ ...drives[0] }], '', false), '')
  assert.equal(pickDefaultDrive([], '', false), '')
})

test('default drive: re-auth mode may pick the already-added own drive', () => {
  assert.equal(pickDefaultDrive(drives, 'drv-a', true), 'drv-a')
  assert.equal(pickDefaultDrive([{ ...drives[0] }], '', true), 'drv-a')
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
