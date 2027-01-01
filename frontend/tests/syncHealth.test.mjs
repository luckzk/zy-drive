// 同步健康徽标派生（v0.73.69 批1）：失败/未跑/不可达不显绿，
// 最近失败不被上次成功藏。
// Run: node --test frontend/tests/syncHealth.test.mjs
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { jobHealthBadge, lastRunSummary, mergedLastRun } from '../src/lib/syncHealth.ts'

const base = { enabled: true, running: false, agentJob: false }

test('badge four states plus running/disabled', () => {
  assert.equal(jobHealthBadge({ ...base, running: true }).text, '运行中')
  assert.deepEqual(
    jobHealthBadge({ ...base, lastRunAt: '2027-01-01T10:00:00Z', lastRunOk: true }),
    { state: 'ok', text: '运行正常', tone: 'green' },
  )
  const failed = jobHealthBadge({ ...base, lastRunAt: '2027-01-01T10:00:00Z', lastRunOk: false })
  assert.equal(failed.text, '上次失败')
  assert.notEqual(failed.tone, 'green')
  const never = jobHealthBadge({ ...base })
  assert.equal(never.text, '还没跑过')
  assert.notEqual(never.tone, 'green')
  const unreachable = jobHealthBadge({
    ...base, agentJob: true, unavailable: true,
    lastRunAt: '2027-01-01T10:00:00Z', lastRunOk: true,
  })
  assert.equal(unreachable.text, 'Agent 不可达')
  assert.notEqual(unreachable.tone, 'green')
  assert.equal(jobHealthBadge({ ...base, enabled: false }).text, '已停用')
  // 本机任务 unavailable 标记不冒充 Agent 不可达
  assert.equal(
    jobHealthBadge({ ...base, unavailable: true, lastRunAt: '2027-01-01T10:00:00Z', lastRunOk: true }).text,
    '运行正常',
  )
})

test('recent failure is not hidden behind earlier success', () => {
  const job = {
    lastRunAt: '2027-01-01T12:00:00Z', lastRunOk: false,
    lastSuccessAt: '2027-01-01T08:00:00Z',
  }
  assert.deepEqual(lastRunSummary(job), { kind: 'failed', at: '2027-01-01T12:00:00Z' })
  // 执行端更新的失败同样压过桌面行的旧成功
  assert.equal(
    lastRunSummary(
      { lastRunAt: '2027-01-01T08:00:00Z', lastRunOk: true },
      { lastRunAt: '2027-01-01T12:00:00Z', lastRunOk: false },
    ).kind,
    'failed',
  )
  assert.deepEqual(lastRunSummary({}), { kind: 'never' })
  assert.equal(mergedLastRun({}, null), null)
})
