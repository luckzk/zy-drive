// Tests for src/lib/parallel.ts: bounded fan-out —
// concurrency cap, input order, partial failure as data.
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { mapLimit } from '../src/lib/parallel.ts'

const sleep = (ms) => new Promise((r) => setTimeout(r, ms))

test('并发上限内并行，结果保序', async () => {
  let cur = 0
  let peak = 0
  const items = Array.from({ length: 12 }, (_, i) => i)
  const out = await mapLimit(items, 3, async (i) => {
    cur++
    peak = Math.max(peak, cur)
    await sleep(12 - i) // later items finish first
    cur--
    return i * 2
  })
  assert.ok(peak <= 3, `peak ${peak} > 3`)
  assert.ok(peak >= 2, `peak ${peak}: not parallel`)
  assert.deepEqual(
    out.map((r) => r.value),
    items.map((i) => i * 2),
  )
})

test('部分失败不拖整批，失败留在原位', async () => {
  const out = await mapLimit([1, 2, 3, 4], 2, async (i) => {
    if (i === 2 || i === 4) throw new Error(`boom ${i}`)
    return i
  })
  assert.deepEqual(
    out.map((r) => r.status),
    ['fulfilled', 'rejected', 'fulfilled', 'rejected'],
  )
  assert.equal(out[1].reason.message, 'boom 2')
})

test('空数组与 limit 大于长度', async () => {
  assert.deepEqual(await mapLimit([], 3, async (i) => i), [])
  const out = await mapLimit([1], 99, async (i) => i + 1)
  assert.equal(out[0].value, 2)
})
