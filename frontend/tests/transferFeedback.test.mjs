// Tests for src/lib/transferFeedback.ts: 上传乐观反馈——确认
// 瞬间胶囊显示进行中，完成成功态停留，连传合并计数，真实
// 进度优先不叠加（2026-12-29 小文件上传胶囊没反应）。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  isTransferFailure,
  isTransferTerminal,
  successHoldMs,
  transferCapsuleLabel,
  transferFeedbackIdle,
  transferFeedbackReduce,
} from '../src/lib/transferFeedback.ts'

const run = (events) => events.reduce(transferFeedbackReduce, transferFeedbackIdle)

test('确认瞬间乐观进行中，不等后端首报', () => {
  const s = run([{ type: 'start', count: 1 }])
  assert.equal(transferCapsuleLabel(s, 0, 0, 0, 1000), '正在上传 1 个文件…')
})

test('完成转成功态停留，过期收起', () => {
  const s = run([
    { type: 'start', count: 2 },
    { type: 'settled', count: 2, ok: 2, now: 1000 },
  ])
  assert.equal(s.pending, 0)
  assert.equal(transferCapsuleLabel(s, 0, 0, 0, 1000), '已上传 2 个 ✓')
  assert.equal(
    transferCapsuleLabel(s, 0, 0, 0, 1000 + successHoldMs - 1),
    '已上传 2 个 ✓',
  )
  const expired = transferFeedbackReduce(s, { type: 'tick', now: 1000 + successHoldMs })
  assert.equal(transferCapsuleLabel(expired, 0, 0, 0, 1000 + successHoldMs), '传输')
})

test('连传合并计数不闪烁', () => {
  const s = run([
    { type: 'start', count: 1 },
    { type: 'start', count: 3 },
    { type: 'settled', count: 1, ok: 1, now: 1000 },
  ])
  assert.equal(s.pending, 3)
  // 还有在传的，先显示进行中而不是成功态
  assert.equal(transferCapsuleLabel(s, 0, 0, 0, 1000), '正在上传 3 个文件…')
  const done = transferFeedbackReduce(s, { type: 'settled', count: 3, ok: 3, now: 2000 })
  assert.equal(transferCapsuleLabel(done, 0, 0, 0, 2000), '已上传 4 个 ✓')
})

test('成功停留期间新一批开始，成功态让位', () => {
  const s = run([
    { type: 'start', count: 1 },
    { type: 'settled', count: 1, ok: 1, now: 1000 },
    { type: 'start', count: 1 },
  ])
  assert.equal(transferCapsuleLabel(s, 0, 0, 0, 1500), '正在上传 1 个文件…')
})

test('失败不进成功态，胶囊回落失败计数', () => {
  const s = run([
    { type: 'start', count: 1 },
    { type: 'settled', count: 1, ok: 0, now: 1000 },
  ])
  assert.equal(s.pending, 0)
  assert.equal(transferCapsuleLabel(s, 0, 0, 1, 1000), '传输 · 1 个失败')
})

test('真实进行中优先，乐观数不叠加', () => {
  const s = run([{ type: 'start', count: 5 }])
  assert.equal(transferCapsuleLabel(s, 5, 40, 0, 1000), '传输中 5 · 40%')
})

test('入队失败/全跳过 settled 清乐观计数', () => {
  const s = run([
    { type: 'start', count: 2 },
    { type: 'settled', count: 2, ok: 0, now: 1000 },
  ])
  assert.deepEqual(s, transferFeedbackIdle)
})

test('秒传与真上传分开计数', () => {
  const s = run([
    { type: 'start', count: 5 },
    { type: 'settled', count: 5, ok: 5, instant: 2, now: 1000 },
  ])
  assert.equal(transferCapsuleLabel(s, 0, 0, 0, 1000), '已上传 3 个 · 秒传 2 个 ✓')
})

test('全秒传只报秒传，不假报已上传', () => {
  const s = run([
    { type: 'start', count: 3 },
    { type: 'settled', count: 3, ok: 3, instant: 3, now: 1000 },
  ])
  assert.equal(transferCapsuleLabel(s, 0, 0, 0, 1000), '秒传 3 个 ✓')
})

test('完成汇总带失败数，单失败不拖整批计数', () => {
  const s = run([
    { type: 'start', count: 6 },
    { type: 'settled', count: 6, ok: 5, instant: 1, failed: 1, now: 1000 },
  ])
  assert.equal(s.pending, 0)
  assert.equal(
    transferCapsuleLabel(s, 0, 0, 1, 1000),
    '已上传 4 个 · 秒传 1 个 · 1 个失败 ✓',
  )
})

test('文件夹展开 adjust 按文件数对账', () => {
  const s = run([
    { type: 'start', count: 1 },
    { type: 'adjust', from: 1, to: 20 },
  ])
  assert.equal(transferCapsuleLabel(s, 0, 0, 0, 1000), '正在上传 20 个文件…')
  const done = transferFeedbackReduce(s, {
    type: 'settled', count: 20, ok: 20, instant: 20, now: 2000,
  })
  assert.equal(done.pending, 0)
  assert.equal(transferCapsuleLabel(done, 0, 0, 0, 2000), '秒传 20 个 ✓')
})

test('跳过/排除 adjust 变少不卡 pending', () => {
  const s = run([
    { type: 'start', count: 5 },
    { type: 'adjust', from: 5, to: 2 },
    { type: 'settled', count: 2, ok: 2, now: 1000 },
  ])
  assert.equal(s.pending, 0)
  assert.equal(transferCapsuleLabel(s, 0, 0, 0, 1000), '已上传 2 个 ✓')
})

test('interrupted 认终态并计失败，cancelled 是终态但不算失败', () => {
  for (const st of ['completed', 'failed', 'cancelled', 'interrupted']) {
    assert.equal(isTransferTerminal(st), true, st)
  }
  for (const st of ['queued', 'running', 'paused']) {
    assert.equal(isTransferTerminal(st), false, st)
  }
  assert.equal(isTransferFailure('failed'), true)
  assert.equal(isTransferFailure('interrupted'), true)
  assert.equal(isTransferFailure('cancelled'), false)
  assert.equal(isTransferFailure('completed'), false)
})
