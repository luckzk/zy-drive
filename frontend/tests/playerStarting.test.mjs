// Regression tests for src/lib/playerStarting.ts (v0.72.3:
// music playback was falsely reported as a start timeout —
// the start call returns only after the whole directory queue
// is minted/appended, long after playback began; the started
// check must look at PlayerState, audio sessions included).
// Run: node --test frontend/tests/playerStarting.test.mjs
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { isPlayerStarted } from '../src/lib/playerStarting.ts'

test('audio session active counts as started', () => {
  assert.equal(isPlayerStarted({ active: true, kind: 'audio' }), true)
})

test('video session active counts as started', () => {
  assert.equal(isPlayerStarted({ active: true, kind: 'video' }), true)
})

test('inactive / missing state is not started', () => {
  assert.equal(isPlayerStarted({ active: false, kind: 'audio' }), false)
  assert.equal(isPlayerStarted({}), false)
  assert.equal(isPlayerStarted(null), false)
  assert.equal(isPlayerStarted(undefined), false)
})
