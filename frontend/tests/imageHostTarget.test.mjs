// 图床 target merge: patch (just picked) > core Settings >
// localStorage mirror. Covers first-load migration, stale-mirror
// conflicts, and the root-folder ("") pick.
// Run: node --test frontend/tests/imageHostTarget.test.mjs
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { imageHostTargetEquals, mergeImageHostTarget } from '../src/lib/imageHostTarget.ts'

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
