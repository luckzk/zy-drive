// Menu-bar action payload parsing: the shell/core contract
// { action, mountId?, jobId? } checked before App routes it.
// Run: node --test frontend/tests/menuAction.test.mjs
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { parseMenuAction } from '../src/lib/menuAction.ts'

test('bare action passes through', () => {
  assert.deepEqual(parseMenuAction({ action: 'gallery' }), { action: 'gallery' })
})

test('mountId / jobId ride along when present', () => {
  assert.deepEqual(parseMenuAction({ action: 'reauth', mountId: 'mnt-1' }), {
    action: 'reauth',
    mountId: 'mnt-1',
  })
  assert.deepEqual(parseMenuAction({ action: 'sync-job', jobId: 'job-1' }), {
    action: 'sync-job',
    jobId: 'job-1',
  })
})

test('JSON string payload is tolerated', () => {
  assert.deepEqual(parseMenuAction('{"action":"search"}'), { action: 'search' })
})

test('malformed payloads are dropped, never half-routed', () => {
  assert.equal(parseMenuAction(null), null)
  assert.equal(parseMenuAction(undefined), null)
  assert.equal(parseMenuAction(42), null)
  assert.equal(parseMenuAction('not json'), null)
  assert.equal(parseMenuAction({}), null)
  assert.equal(parseMenuAction({ action: '' }), null)
  assert.equal(parseMenuAction({ action: 7 }), null)
})

test('non-string or empty ids are stripped, action survives', () => {
  assert.deepEqual(parseMenuAction({ action: 'reauth', mountId: 9 }), { action: 'reauth' })
  assert.deepEqual(parseMenuAction({ action: 'sync-job', jobId: '' }), { action: 'sync-job' })
})

test('unknown actions still parse (App ignores them, forward compat)', () => {
  assert.deepEqual(parseMenuAction({ action: 'future-thing' }), { action: 'future-thing' })
})
