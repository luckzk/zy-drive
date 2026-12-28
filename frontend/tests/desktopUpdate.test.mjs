// Tests for src/lib/desktopUpdate.ts: 从 GitHub 更新的状态文案、
// 进度/发布时间/更新说明格式化、重启前在途工作判断。
// Run: node --test frontend/tests/desktopUpdate.test.mjs
import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  clampPercent,
  formatPublishedAt,
  hasRunningWork,
  isUpdateActive,
  truncateNotes,
  updatePhaseLabel,
  updateProgressText,
} from '../src/lib/desktopUpdate.ts'

const st = (over) => ({
  phase: 'downloading',
  downloadedBytes: 0,
  totalBytes: 0,
  percent: 0,
  ...over,
})

test('只有 downloading/verifying 需要轮询', () => {
  assert.equal(isUpdateActive('downloading'), true)
  assert.equal(isUpdateActive('verifying'), true)
  for (const p of ['idle', 'staged', 'error']) assert.equal(isUpdateActive(p), false)
})

test('clampPercent 夹脏数据、缺失时按字节算', () => {
  assert.equal(clampPercent(st({ percent: 45.6 })), 46)
  assert.equal(clampPercent(st({ percent: 150 })), 100)
  assert.equal(clampPercent(st({ percent: -3 })), 0)
  assert.equal(clampPercent(st({ percent: NaN })), 0)
  assert.equal(
    clampPercent(st({ percent: 0, downloadedBytes: 25, totalBytes: 100 })),
    25,
  )
})

test('阶段文案带版本号、idle 为空', () => {
  assert.equal(updatePhaseLabel(st({ version: 'v0.74.0' })), '正在下载新版 v0.74.0…')
  assert.equal(updatePhaseLabel(st({ phase: 'verifying' })), '正在校验下载包…')
  assert.equal(
    updatePhaseLabel(st({ phase: 'staged', version: 'v0.74.0' })),
    '新版 v0.74.0已准备好，重启即可更新',
  )
  assert.equal(updatePhaseLabel(st({ phase: 'error' })), '更新没成功')
  assert.equal(updatePhaseLabel(st({ phase: 'idle' })), '')
})

test('进度文案：百分比 + 已下/总大小，总大小未知不编', () => {
  const mb = 1024 * 1024
  assert.equal(
    updateProgressText(st({ percent: 50, downloadedBytes: 10 * mb, totalBytes: 20 * mb })),
    '50% · 10.0 MB / 20.0 MB',
  )
  assert.equal(
    updateProgressText(st({ percent: 10, downloadedBytes: 2 * mb })),
    '10% · 已下载 2.0 MB',
  )
  assert.equal(updateProgressText(st({ percent: 0 })), '0%')
  // 校验/已准备好阶段不报字节进度。
  assert.equal(updateProgressText(st({ phase: 'verifying', percent: 100 })), '')
  assert.equal(updateProgressText(st({ phase: 'staged', percent: 100 })), '')
})

test('发布时间：有效 ISO 格式化，无效给空串', () => {
  assert.notEqual(formatPublishedAt('2026-12-28T07:00:00Z'), '')
  for (const bad of ['', undefined, null, 'not-a-date', '0001-01-01T00:00:00Z']) {
    assert.equal(formatPublishedAt(bad), '')
  }
})

test('更新说明截断与展开标记', () => {
  assert.deepEqual(truncateNotes('  短说明  '), { text: '短说明', truncated: false })
  assert.deepEqual(truncateNotes(''), { text: '', truncated: false })
  assert.deepEqual(truncateNotes(undefined), { text: '', truncated: false })
  const long = 'x'.repeat(500)
  const r = truncateNotes(long, 280)
  assert.equal(r.truncated, true)
  assert.equal(r.text.length, 281) // 280 字 + 省略号
  assert.equal(r.text.endsWith('…'), true)
})

test('hasRunningWork 任一在途 >0 即警告', () => {
  const zero = {
    runningSyncJobs: 0,
    activeTransfers: 0,
    externalPlaybacks: 0,
    systemOpenDownloads: 0,
    imageHostUploads: 0,
  }
  assert.equal(hasRunningWork(zero), false)
  assert.equal(hasRunningWork(null), false)
  assert.equal(hasRunningWork(undefined), false)
  for (const k of Object.keys(zero)) {
    assert.equal(hasRunningWork({ ...zero, [k]: 1 }), true, k)
  }
  // 旧后端缺新字段时不误报。
  assert.equal(hasRunningWork({ runningSyncJobs: 0, activeTransfers: 0 }), false)
})
