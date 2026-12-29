// 图床 target merge: patch (just picked) > core Settings >
// localStorage mirror. Covers first-load migration, stale-mirror
// conflicts, and the root-folder ("") pick.
// Run: node --test frontend/tests/imageHostTarget.test.mjs
import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  imageHostTargetEquals,
  mergeImageHostTarget,
  resolveImageHostFolder,
  resolveImageHostMount,
} from '../src/lib/imageHostTarget.ts'

const empty = { mountId: '', folders: {} }

test('migration: empty core adopts the remembered local target', () => {
  const local = { mountId: 'mnt-a', folders: { 'mnt-a': '图床', 'mnt-b': 'pics' } }
  assert.deepEqual(mergeImageHostTarget(empty, local), local)
})

test('core wins over a stale local mirror', () => {
  const core = { mountId: 'mnt-b', folders: { 'mnt-b': 'new' } }
  const local = { mountId: 'mnt-a', folders: { 'mnt-b': 'old' } }
  assert.deepEqual(mergeImageHostTarget(core, local), core)
})

test('local-only folders survive alongside core folders', () => {
  const core = { mountId: 'mnt-a', folders: { 'mnt-a': '图床' } }
  const local = { mountId: 'mnt-a', folders: { 'mnt-a': '图床', 'mnt-c': 'keep-me' } }
  assert.deepEqual(mergeImageHostTarget(core, local), {
    mountId: 'mnt-a',
    folders: { 'mnt-a': '图床', 'mnt-c': 'keep-me' },
  })
})

test('core mount empty but folders set: local mount fills in', () => {
  const core = { mountId: '', folders: { 'mnt-a': '图床' } }
  const local = { mountId: 'mnt-a', folders: {} }
  assert.deepEqual(mergeImageHostTarget(core, local), {
    mountId: 'mnt-a',
    folders: { 'mnt-a': '图床' },
  })
})

test('a fresh pick beats both core and local', () => {
  const core = { mountId: 'mnt-a', folders: { 'mnt-a': '图床' } }
  const local = { mountId: 'mnt-a', folders: { 'mnt-a': '图床' } }
  assert.deepEqual(mergeImageHostTarget(core, local, { mountId: 'mnt-b' }), {
    mountId: 'mnt-b',
    folders: { 'mnt-a': '图床' },
  })
  assert.deepEqual(mergeImageHostTarget(core, local, { folders: { 'mnt-a': '新文件夹' } }), {
    mountId: 'mnt-a',
    folders: { 'mnt-a': '新文件夹' },
  })
})

test('root folder ("") is a real pick, not unset', () => {
  const core = { mountId: 'mnt-a', folders: { 'mnt-a': '' } }
  const local = { mountId: 'mnt-a', folders: { 'mnt-a': '图床' } }
  assert.deepEqual(mergeImageHostTarget(core, local).folders, { 'mnt-a': '' })
  assert.deepEqual(
    mergeImageHostTarget(local, local, { folders: { 'mnt-a': '' } }).folders,
    { 'mnt-a': '' },
  )
})

test('nothing anywhere stays empty', () => {
  assert.deepEqual(mergeImageHostTarget(empty, empty), empty)
})

test('equals: same target, folder order aside', () => {
  const a = { mountId: 'mnt-a', folders: { x: '1', y: '2' } }
  const b = { mountId: 'mnt-a', folders: { y: '2', x: '1' } }
  assert.equal(imageHostTargetEquals(a, b), true)
  assert.equal(imageHostTargetEquals(a, { ...b, mountId: 'mnt-b' }), false)
  assert.equal(imageHostTargetEquals(a, { mountId: 'mnt-a', folders: { x: '1' } }), false)
  assert.equal(
    imageHostTargetEquals(a, { mountId: 'mnt-a', folders: { x: '1', y: '3' } }),
    false,
  )
})

// --- resolveImageHostMount: never-set vs remembered-but-gone ---

const resolve = (over) =>
  resolveImageHostMount({
    rememberedMountId: '',
    supportedMountIds: ['mnt-a', 'mnt-b'],
    rememberedKnown: true,
    mountsLoading: false,
    ...over,
  })

test('remembered supported mount is the target', () => {
  assert.deepEqual(resolve({ rememberedMountId: 'mnt-b' }), {
    status: 'ready',
    mountId: 'mnt-b',
  })
})

test('never set defaults to the first supported mount', () => {
  assert.deepEqual(resolve({ rememberedMountId: '' }), { status: 'default', mountId: 'mnt-a', persistable: true })
  assert.deepEqual(resolve({ rememberedMountId: null }), { status: 'default', mountId: 'mnt-a', persistable: true })
})

test('remembered mount deleted: missing, never silently switched', () => {
  assert.deepEqual(resolve({ rememberedMountId: 'mnt-gone' }), {
    status: 'missing',
    mountId: null,
    rememberedMountId: 'mnt-gone',
  })
})

test('remembered mount no longer supported: also missing', () => {
  assert.equal(
    resolve({ rememberedMountId: 'mnt-a', supportedMountIds: ['mnt-b'] }).status,
    'missing',
  )
})

test('absence is not proven while core unread or mounts loading', () => {
  assert.deepEqual(resolve({ rememberedMountId: 'mnt-gone', rememberedKnown: false }), {
    status: 'pending',
    mountId: null,
  })
  assert.deepEqual(resolve({ rememberedMountId: 'mnt-gone', mountsLoading: true }), {
    status: 'pending',
    mountId: null,
  })
  assert.equal(resolve({ rememberedKnown: false }).status, 'pending')
})

test('no supported mounts at all', () => {
  assert.deepEqual(resolve({ supportedMountIds: [] }), { status: 'none', mountId: null })
  assert.deepEqual(resolve({ supportedMountIds: [], mountsLoading: true }), {
    status: 'pending',
    mountId: null,
  })
})

// --- root folder ("") through merge / mirror resolution ---

test('local root pick migrates when core has no folder entry', () => {
  const local = { mountId: 'mnt-a', folders: { 'mnt-a': '' } }
  assert.deepEqual(mergeImageHostTarget(empty, local).folders, { 'mnt-a': '' })
})

test('equals: root pick differs from no entry (migration save not skipped)', () => {
  assert.equal(
    imageHostTargetEquals(
      { mountId: 'mnt-a', folders: { 'mnt-a': '' } },
      { mountId: 'mnt-a', folders: {} },
    ),
    false,
  )
})

test('resolve folder: remembered root beats mirror and default', () => {
  assert.equal(resolveImageHostFolder({ 'mnt-a': '' }, 'mnt-a', 'pics', 'ZyDrive图床'), '')
  assert.equal(resolveImageHostFolder({}, 'mnt-a', '', 'ZyDrive图床'), '')
})

test('resolve folder: core folder beats mirror, absent everywhere defaults', () => {
  assert.equal(resolveImageHostFolder({ 'mnt-a': 'core' }, 'mnt-a', 'local', 'def'), 'core')
  assert.equal(resolveImageHostFolder({}, 'mnt-a', 'local', 'def'), 'local')
  assert.equal(resolveImageHostFolder({}, 'mnt-a', null, 'def'), 'def')
  assert.equal(resolveImageHostFolder({ 'mnt-b': 'x' }, 'mnt-a', undefined, 'def'), 'def')
})

test('never set defaults to the first healthy mount, skipping expired', () => {
  assert.deepEqual(
    resolve({ healthySupportedMountIds: ['mnt-b'] }),
    { status: 'default', mountId: 'mnt-b', persistable: true },
  )
  // All expired: still the first supported (page names the
  // re-auth prompt), never 'none' — but NOT persistable: the
  // expired drive must not be pinned as the remembered target.
  assert.deepEqual(
    resolve({ healthySupportedMountIds: [] }),
    { status: 'default', mountId: 'mnt-a', persistable: false },
  )
  // A remembered expired mount is not swapped for a healthy one.
  assert.deepEqual(
    resolve({ rememberedMountId: 'mnt-a', healthySupportedMountIds: ['mnt-b'] }),
    { status: 'ready', mountId: 'mnt-a' },
  )
})

import { imageHostDomainState } from '../src/lib/imageHostTarget.ts'

test('S3 公开域名三态：种子盘未知不假报没填，确认后没填才是 missing', () => {
  // 种子行 publicDomain 恒空 + pending：还不知道。
  assert.equal(imageHostDomainState({ provider: 's3' }, true), 'pending')
  assert.equal(imageHostDomainState({ provider: 's3', publicDomain: '' }, true), 'pending')
  // 已确认且没填：真没填。
  assert.equal(imageHostDomainState({ provider: 's3' }, false), 'missing')
  // 填了就是 ready，pending 也不影响。
  assert.equal(imageHostDomainState({ provider: 's3', publicDomain: 'img.example.com' }, true), 'ready')
  assert.equal(imageHostDomainState({ provider: 'onedrive' }, true), 'not-s3')
  assert.equal(imageHostDomainState(null, true), 'not-s3')
})
