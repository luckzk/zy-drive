// Regression tests for src/lib/bottleneck.ts (v0.73.3 split
// rates): spool-reuse / tail-of-run uploads have downloadBps=0
// with a real backlog — that is the target end digesting the
// backlog, not a source bottleneck. Run:
// node --test frontend/tests/bottleneck.test.mjs
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { bottleneckLabel } from '../src/lib/bottleneck.ts'

const MiB = 1024 * 1024
const base = { running: true, paused: false, phase: 'transferring', hasSplit: true }

test('spool reuse upload: download 0, backlog present = target bottleneck', () => {
  const label = bottleneckLabel({ ...base, downBps: 0, upBps: 5 * MiB, backlog: 800 * MiB, uploadBytes: 100 * MiB })
  assert.match(label, /目标端瓶颈/)
})

test('tail of run: downloads done, uploading spool remainder = target', () => {
  const label = bottleneckLabel({ ...base, downBps: 0, upBps: 2 * MiB, backlog: 50 * MiB, uploadBytes: 900 * MiB })
  assert.match(label, /目标端瓶颈/)
})

test('download fast, upload slow, backlog growing = target', () => {
  const label = bottleneckLabel({ ...base, downBps: 50 * MiB, upBps: 5 * MiB, backlog: 100 * MiB, uploadBytes: 10 * MiB })
  assert.match(label, /目标端瓶颈/)
})

test('spool download phase before any upload: no verdict yet', () => {
  const label = bottleneckLabel({ ...base, downBps: 50 * MiB, upBps: 0, backlog: 100 * MiB, uploadBytes: 0 })
  assert.equal(label, '')
})

test('upload waiting on download, no backlog = source', () => {
  const label = bottleneckLabel({ ...base, downBps: 2 * MiB, upBps: 10 * MiB, backlog: 0, uploadBytes: 10 * MiB })
  assert.match(label, /源端瓶颈/)
})

test('both low with backlog = target digesting slowly, not both-slow', () => {
  const label = bottleneckLabel({ ...base, downBps: 0, upBps: 100 * 1024, backlog: 500 * MiB, uploadBytes: 10 * MiB })
  assert.match(label, /目标端瓶颈/)
})

test('both low, no backlog = both slow', () => {
  const label = bottleneckLabel({ ...base, downBps: 100 * 1024, upBps: 90 * 1024, backlog: 0, uploadBytes: 10 * MiB })
  assert.match(label, /两端都慢/)
})

test('paused / finished / old agent: no verdict', () => {
  assert.equal(bottleneckLabel({ ...base, paused: true, downBps: 0, upBps: 5 * MiB, backlog: 800 * MiB, uploadBytes: 1 }), '')
  assert.equal(bottleneckLabel({ ...base, running: false, downBps: 0, upBps: 5 * MiB, backlog: 800 * MiB, uploadBytes: 1 }), '')
  assert.equal(bottleneckLabel({ ...base, hasSplit: false, downBps: 0, upBps: 5 * MiB, backlog: 800 * MiB, uploadBytes: 0 }), '')
  assert.equal(bottleneckLabel({ ...base, phase: 'scanning', downBps: 0, upBps: 5 * MiB, backlog: 800 * MiB, uploadBytes: 1 }), '')
})
