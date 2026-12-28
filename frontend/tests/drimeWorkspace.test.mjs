// Drime workspace picker helpers: role translation, default
// selection (no silent personal-space fallthrough), already-added
// marking, auto display name.
// Run: node --test frontend/tests/drimeWorkspace.test.mjs
import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  addedWorkspaceMounts,
  autoMountName,
  pickDefaultWorkspace,
  workspaceDisplayName,
  workspaceRoleLabel,
} from '../src/lib/drimeWorkspace.ts'

const list = [
  { id: 0, name: '个人空间' },
  { id: 8717, name: 'Isekai', role: 'Workspace Owner' },
  { id: 8822, name: 'Xypass', role: 'Workspace Owner' },
]

test('role labels translate, unknown passes through', () => {
  assert.equal(workspaceRoleLabel('Workspace Owner'), '所有者')
  assert.equal(workspaceRoleLabel('Member'), '成员')
  assert.equal(workspaceRoleLabel('Admin'), '管理员')
  assert.equal(workspaceRoleLabel('Viewer'), 'Viewer')
  assert.equal(workspaceRoleLabel(''), '')
  assert.equal(workspaceRoleLabel(undefined), '')
})

test('display name: id 0 is 个人空间', () => {
  assert.equal(workspaceDisplayName({ id: 0, name: 'whatever' }), '个人空间')
  assert.equal(workspaceDisplayName({ id: 8822, name: 'Xypass' }), 'Xypass')
  assert.equal(autoMountName({ id: 8822, name: 'Xypass' }), 'Drime · Xypass')
})

test('added map excludes the re-auth mount and unknown bindings', () => {
  const mounts = [
    { id: 'a', displayName: 'drime xypass', workspaceId: '8822' },
    { id: 'b', displayName: 'old', workspaceId: '' },
  ]
  const added = addedWorkspaceMounts(mounts)
  assert.equal(added.get('8822')?.displayName, 'drime xypass')
  assert.equal(added.size, 1)
  assert.equal(addedWorkspaceMounts(mounts, 'a').size, 0)
})

test('default pick: personal highlighted, never silent', () => {
  assert.equal(pickDefaultWorkspace(list, '', new Map()), '0')
})

test('default pick keeps a still-valid current selection (refresh)', () => {
  assert.equal(pickDefaultWorkspace(list, '8717', new Map()), '8717')
})

test('default pick skips already-added workspaces', () => {
  const added = addedWorkspaceMounts([{ id: 'a', displayName: 'p', workspaceId: '0' }])
  assert.equal(pickDefaultWorkspace(list, '', added), '8717')
  const allAdded = addedWorkspaceMounts([
    { id: 'a', displayName: 'p', workspaceId: '0' },
    { id: 'b', displayName: 'i', workspaceId: '8717' },
    { id: 'c', displayName: 'x', workspaceId: '8822' },
  ])
  assert.equal(pickDefaultWorkspace(list, '8822', allAdded), '')
})
