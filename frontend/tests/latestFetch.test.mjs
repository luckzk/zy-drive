// Regression tests for src/lib/latestFetch.ts (v0.30.0: sidebar
// mounts shown incomplete after startup — a stale listMounts
// snapshot resolved after a fresher one and overwrote it).
// Run: node --test frontend/tests/latestFetch.test.mjs
// (No vitest/jest in this repo; Node 24 runs the .ts helper via
// type stripping. This file lives outside src/ so tsc -b and the
// vite build ignore it.)
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { createLatestFetcher } from '../src/lib/latestFetch.ts'

const deferred = () => {
  let resolve
  let reject
  const promise = new Promise((res, rej) => {
    resolve = res
    reject = rej
  })
  return { promise, resolve, reject }
}

test('only the latest overlapping fetch applies its value', async () => {
  const first = deferred()
  const second = deferred()
  const pending = [first.promise, second.promise]
  let i = 0
  const applied = []
  const fetch = createLatestFetcher(
    () => pending[i++],
    (v) => {
      applied.push(v)
    },
  )
  const p1 = fetch()
  const p2 = fetch()
  second.resolve('second')
  assert.equal(await p2, true)
  first.resolve('first')
  assert.equal(await p1, false)
  assert.deepEqual(applied, ['second'])
})

test('the older fetch loses even when it resolves first', async () => {
  const first = deferred()
  const second = deferred()
  const pending = [first.promise, second.promise]
  let i = 0
  const applied = []
  const fetch = createLatestFetcher(
    () => pending[i++],
    (v) => {
      applied.push(v)
    },
  )
  const p1 = fetch()
  const p2 = fetch()
  first.resolve('first')
  assert.equal(await p1, false)
  second.resolve('second')
  assert.equal(await p2, true)
  assert.deepEqual(applied, ['second'])
})

test('a stale error is swallowed, the latest error is reported', async () => {
  const first = deferred()
  const second = deferred()
  const pending = [first.promise, second.promise]
  let i = 0
  const applied = []
  const errors = []
  const fetch = createLatestFetcher(
    () => pending[i++],
    (v) => {
      applied.push(v)
    },
    (e) => {
      errors.push(e)
    },
  )
  const p1 = fetch()
  const p2 = fetch()
  second.reject(new Error('boom'))
  assert.equal(await p2, false)
  first.reject(new Error('stale-boom'))
  assert.equal(await p1, false)
  assert.deepEqual(applied, [])
  assert.deepEqual(
    errors.map((e) => e.message),
    ['boom'],
  )
})

test('sequential fetches each apply', async () => {
  const applied = []
  let n = 0
  const fetch = createLatestFetcher(
    async () => ++n,
    (v) => {
      applied.push(v)
    },
  )
  assert.equal(await fetch(), true)
  assert.equal(await fetch(), true)
  assert.deepEqual(applied, [1, 2])
})
