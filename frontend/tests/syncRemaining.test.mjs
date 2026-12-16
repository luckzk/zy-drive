// Regression tests for src/lib/syncRemaining.ts (v0.72.64:
// panel 待上传 showed the plan total 10362 while 2283 files
// had already succeeded; 待* cards must read as remaining).
// Run: node --test frontend/tests/syncRemaining.test.mjs
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { cumulativePercent, remainingCounts } from '../src/lib/syncRemaining.ts'

test('screenshot case: remaining is total minus succeeded', () => {
  assert.deepEqual(
    remainingCounts({ toUpload: 10362, total: 10362, succeeded: 2283, uploadSucceeded: 2283 }),
    { upload: 8079, update: 0, delete: 0 },
  )
})

test('mixed actions subtract per action; failures stay remaining', () => {
  // 10 upload (7 ok), 4 update (1 ok, rest failed/pending),
  // 3 delete (3 ok) → remaining 3/3/0.
  assert.deepEqual(
    remainingCounts({
      toUpload: 10, toUpdate: 4, toDelete: 3, total: 17, succeeded: 11,
      uploadSucceeded: 7, updateSucceeded: 1, deleteSucceeded: 3,
    }),
    { upload: 3, update: 3, delete: 0 },
  )
})

test('resumed segment: plan already excludes prior done', () => {
  // Original round 100 uploads, prior segments finished 30,
  // resumed plan total is 70 and this segment finished 10:
  // remaining 60, cumulative success 40, sum back to 100.
  assert.deepEqual(
    remainingCounts({ toUpload: 70, total: 70, succeeded: 10, uploadSucceeded: 10 }),
    { upload: 60, update: 0, delete: 0 },
  )
})

test('old Agent single-category plan derives remaining exactly', () => {
  assert.deepEqual(
    remainingCounts({ toUpload: 10362, total: 10362, succeeded: 2283 }),
    { upload: 8079, update: 0, delete: 0 },
  )
  assert.deepEqual(
    remainingCounts({ toDelete: 25, total: 25, succeeded: 5 }),
    { upload: 0, update: 0, delete: 20 },
  )
})

test('old Agent ambiguous plan keeps totals instead of guessing', () => {
  // Mixed categories: successes cannot be attributed.
  assert.deepEqual(
    remainingCounts({ toUpload: 10, toUpdate: 4, total: 14, succeeded: 5 }),
    { upload: 10, update: 4, delete: 0 },
  )
  // Conflict items present (totals sum below plan total):
  // successes may be conflicts, not uploads.
  assert.deepEqual(
    remainingCounts({ toUpload: 10, total: 12, succeeded: 2 }),
    { upload: 10, update: 0, delete: 0 },
  )
})

test('nothing succeeded yet and clamping at zero', () => {
  assert.deepEqual(
    remainingCounts({ toUpload: 3, toUpdate: 2, total: 5, succeeded: 0 }),
    { upload: 3, update: 2, delete: 0 },
  )
  assert.deepEqual(
    remainingCounts({ toUpload: 3, total: 3, succeeded: 3, uploadSucceeded: 3 }),
    { upload: 0, update: 0, delete: 0 },
  )
})

test('task-list percent is cumulative across resumed segments', () => {
  // Fresh run: plain ratio.
  assert.equal(cumulativePercent({ done: 25, total: 100 }), 25)
  // Resumed: prior segments finished 8000 of 10362, this
  // segment plan is 2362 with 100 done. Bare ratio would show
  // 4%; cumulative is 8100/10362 = 78%.
  assert.equal(
    cumulativePercent({ done: 100, total: 2362, priorSucceeded: 8000 }),
    78,
  )
  // No plan yet: no bar.
  assert.equal(cumulativePercent({ done: 0, total: 0 }), null)
  // Finished segment clamps at 100.
  assert.equal(cumulativePercent({ done: 10, total: 10, priorSucceeded: 5 }), 100)
})
