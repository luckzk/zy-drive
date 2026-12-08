// Regression tests for src/lib/mountRestore.ts (v0.72.7:
// startup restore race — the mounts poll selected the first
// loaded mount before getLastActiveMount returned, and the
// restored mount arriving later never replaced it).
// Run: node --test frontend/tests/mountRestore.test.mjs
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { decideMountSelection } from '../src/lib/mountRestore.ts'

const base = {
  restoreKnown: true,
  restoredId: 'last',
  mountIds: ['first'],
  mountsLoadComplete: false,
  activeId: null,
}

test('restore query not back yet: wait, do not pick first loaded', () => {
  assert.deepEqual(decideMountSelection({ ...base, restoreKnown: false, restoredId: null }), {
    action: 'wait',
    reason: 'restore-unknown',
  })
})

test('last mount arrives late: waits, then selects it', () => {
  assert.deepEqual(decideMountSelection(base), { action: 'wait', reason: 'restored-not-loaded' })
  assert.deepEqual(decideMountSelection({ ...base, mountIds: ['first', 'last'] }), {
    action: 'select',
    id: 'last',
    reason: 'restored',
  })
})

test('load complete and last mount missing: fall back to first', () => {
  assert.deepEqual(decideMountSelection({ ...base, mountsLoadComplete: true }), {
    action: 'select',
    id: 'first',
    reason: 'fallback-first',
  })
})

test('no record: wait for complete load, then first', () => {
  assert.deepEqual(decideMountSelection({ ...base, restoredId: null }), {
    action: 'wait',
    reason: 'mounts-loading',
  })
  assert.deepEqual(decideMountSelection({ ...base, restoredId: null, mountsLoadComplete: true }), {
    action: 'select',
    id: 'first',
    reason: 'no-record-first',
  })
})

test('manual selection is never overridden', () => {
  assert.deepEqual(decideMountSelection({ ...base, activeId: 'first', mountIds: ['first', 'last'] }), {
    action: 'none',
    reason: 'already-selected',
  })
})

test('selected mount deleted after load: fall back to first', () => {
  assert.deepEqual(
    decideMountSelection({ ...base, activeId: 'gone', mountsLoadComplete: true }),
    { action: 'select', id: 'first', reason: 'fallback-first' },
  )
  assert.deepEqual(decideMountSelection({ ...base, activeId: 'gone' }), {
    action: 'wait',
    reason: 'mounts-loading',
  })
})

test('no mounts at all: nothing to select', () => {
  assert.deepEqual(decideMountSelection({ ...base, mountIds: [], mountsLoadComplete: true }), {
    action: 'none',
    reason: 'no-mounts',
  })
})
