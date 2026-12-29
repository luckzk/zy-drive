// Drime workspace picker helpers: role translation, default
// selection (no silent personal-space fallthrough), already-added
// marking, auto display name.
// Run: node --test frontend/tests/drimeWorkspace.test.mjs
import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  addedWorkspaceMounts,
  autoMountName,
  createWorkspaceFetchGuard,
  mergeExistingDrimeMounts,
  normalizeWorkspaceId,
  pickDefaultWorkspace,
  reauthWorkspaceMove,
  workspaceDisplayName,
  workspaceLabelForId,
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
    { id: 'a', displayName: 'drime xypass', workspaceId: '8822', accountId: '42' },
    { id: 'b', displayName: 'old', workspaceId: '', accountId: '42' },
  ]
  const added = addedWorkspaceMounts(mounts, undefined, '42')
  assert.equal(added.get('8822')?.displayName, 'drime xypass')
  assert.equal(added.size, 1)
  assert.equal(addedWorkspaceMounts(mounts, 'a', '42').size, 0)
})

test('added map is per account: second account personal space not greyed', () => {
  const mounts = [
    { id: 'a', displayName: '账号一', workspaceId: '0', accountId: '42' },
    { id: 'legacy', displayName: '老盘', workspaceId: '0' },
  ]
  // Same account: its personal space is taken.
  assert.equal(addedWorkspaceMounts(mounts, undefined, '42').get('0')?.id, 'a')
  // Second account: personal space id 0 is ITS OWN space, and the
  // legacy mount (account unknown) must not grey it either.
  assert.equal(addedWorkspaceMounts(mounts, undefined, '77').size, 0)
  // Current account unknown: grey nothing rather than guess.
  assert.equal(addedWorkspaceMounts(mounts).size, 0)
  assert.equal(addedWorkspaceMounts(mounts, undefined, '').size, 0)
})

test('default pick: personal highlighted, never silent', () => {
  assert.equal(pickDefaultWorkspace(list, '', new Map()), '0')
})

test('default pick keeps a still-valid current selection (refresh)', () => {
  assert.equal(pickDefaultWorkspace(list, '8717', new Map()), '8717')
})

test('default pick skips already-added workspaces', () => {
  const added = addedWorkspaceMounts([{ id: 'a', displayName: 'p', workspaceId: '0', accountId: '42' }], undefined, '42')
  assert.equal(pickDefaultWorkspace(list, '', added), '8717')
  const allAdded = addedWorkspaceMounts(
    [
      { id: 'a', displayName: 'p', workspaceId: '0', accountId: '42' },
      { id: 'b', displayName: 'i', workspaceId: '8717', accountId: '42' },
      { id: 'c', displayName: 'x', workspaceId: '8822', accountId: '42' },
    ],
    undefined,
    '42',
  )
  assert.equal(pickDefaultWorkspace(list, '8822', allAdded), '')
})

test('re-auth keeps current workspace: no move prompt when selection kept', () => {
  const current = { workspaceId: '8822', workspaceLabel: 'Xypass' }
  // Token pasted, selection retained (the fix): same id, no prompt.
  assert.equal(reauthWorkspaceMove(current, '8822', 'Xypass'), null)
  // Personal-space mount, untouched/empty selection: no prompt.
  assert.equal(reauthWorkspaceMove({ workspaceId: '0' }, ''), null)
  assert.equal(normalizeWorkspaceId(''), '0')
  assert.equal(workspaceLabelForId('8822', 'Xypass'), 'Xypass')
  assert.equal(workspaceLabelForId('8822'), '工作区 8822')
})

test('re-auth save onto another workspace needs move confirmation', () => {
  const current = { workspaceId: '8822', workspaceLabel: 'Xypass' }
  // Cleared selection = personal space: the old silent slide.
  assert.deepEqual(reauthWorkspaceMove(current, ''), {
    fromId: '8822',
    fromName: 'Xypass',
    toId: '0',
    toName: '个人空间',
  })
  // Explicitly picked another team workspace.
  assert.deepEqual(reauthWorkspaceMove(current, '8717', 'Isekai'), {
    fromId: '8822',
    fromName: 'Xypass',
    toId: '8717',
    toName: 'Isekai',
  })
})

test('fetch guard: stale fetch and token edit lose to the latest', async () => {
  const guard = createWorkspaceFetchGuard()
  const deferred = () => {
    let resolve
    const promise = new Promise((res) => {
      resolve = res
    })
    return { promise, resolve }
  }
  // Two overlapping fetches resolve out of order: only the newer applies.
  const applied = []
  const applyIfCurrent = async (mine, d) => {
    const value = await d.promise
    if (guard.isCurrent(mine)) applied.push(value)
  }
  const d1 = deferred()
  const d2 = deferred()
  const p1 = applyIfCurrent(guard.begin(), d1)
  const p2 = applyIfCurrent(guard.begin(), d2)
  d2.resolve('new-token list')
  await p2
  d1.resolve('old-token list')
  await p1
  assert.deepEqual(applied, ['new-token list'])
  // Token edit invalidates an in-flight fetch outright.
  const d3 = deferred()
  const p3 = applyIfCurrent(guard.begin(), d3)
  guard.invalidate()
  d3.resolve('pre-edit list')
  await p3
  assert.deepEqual(applied, ['new-token list'])
})

test('mergeExistingDrimeMounts: 部分列表不抹慢盘已添加标记，完整集为准', () => {
  const seed = [
    { id: 'a', displayName: 'A', workspaceId: '0', accountId: 'acc' },
    { id: 'slow', displayName: '慢盘', workspaceId: '8', accountId: 'acc' },
  ]
  const partial = [{ id: 'a', displayName: 'A2', workspaceId: '0', accountId: 'acc' }]
  const merged = mergeExistingDrimeMounts(seed, partial, false)
  assert.deepEqual(merged.map((m) => m.id), ['a', 'slow'])
  assert.equal(merged[0].displayName, 'A2')
  assert.deepEqual(mergeExistingDrimeMounts(seed, partial, true).map((m) => m.id), ['a'])
})
