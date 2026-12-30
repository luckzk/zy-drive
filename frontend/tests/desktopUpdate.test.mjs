// Tests for src/lib/desktopUpdate.ts: 从 GitHub 更新的状态文案、
// 进度/发布时间/更新说明格式化、重启前在途工作判断。
// Run: node --test frontend/tests/desktopUpdate.test.mjs
import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  clampPercent,
  formatEta,
  formatPublishedAt,
  hasRunningWork,
  installOverlayText,
  nextInstallStage,
  pollDesktopUpdateResult,
  isUpdateActive,
  truncateNotes,
  updatePhaseLabel,
  updateProgressText,
  shouldShowUpdateSuccess,
  updateResultKey,
  updateResultText,
  updateSuccessAckKey,
  updateSuccessTitle,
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

test('进度文案带速度与剩余时间，估不出来不显示', () => {
  const mb = 1024 * 1024
  assert.equal(
    updateProgressText(
      st({
        percent: 50,
        downloadedBytes: 10 * mb,
        totalBytes: 20 * mb,
        speedBytesPerSec: 1.5 * mb,
        etaSeconds: 7,
      }),
    ),
    '50% · 10.0 MB / 20.0 MB · 1.5 MB/s · 还剩约 7 秒',
  )
  // 无速度（刚开始/旧后端）不编数。
  assert.equal(
    updateProgressText(st({ percent: 50, downloadedBytes: 10 * mb, totalBytes: 20 * mb })),
    '50% · 10.0 MB / 20.0 MB',
  )
  // 有速度没剩余（总大小未知）只报速度。
  assert.equal(
    updateProgressText(
      st({ percent: 10, downloadedBytes: 2 * mb, speedBytesPerSec: 512 * 1024 }),
    ),
    '10% · 已下载 2.0 MB · 512 KB/s',
  )
})

test('formatEta 人话剩余时间', () => {
  assert.equal(formatEta(30), '还剩约 30 秒')
  assert.equal(formatEta(59.2), '还剩约 60 秒')
  assert.equal(formatEta(90), '还剩约 2 分钟')
  assert.equal(formatEta(3600), '还剩约 1.0 小时')
  for (const bad of [0, -5, undefined, null, NaN]) assert.equal(formatEta(bad), '')
})

test('上次安装结论文案：脚本 message 优先，缺失兜底', () => {
  assert.equal(
    updateResultText({ ok: true, version: '0.74.0', message: '已更新到 0.74.0。' }),
    '已更新到 0.74.0。',
  )
  assert.equal(updateResultText({ ok: true, version: '0.74.0' }), '已更新到 0.74.0。')
  assert.equal(
    updateResultText({ ok: false, message: '更新没装上：已自动恢复到旧版。' }),
    '更新没装上：已自动恢复到旧版。',
  )
  assert.match(updateResultText({ ok: false }), /已恢复旧版/)
  assert.equal(updateResultText(null), '')
  assert.equal(updateResultText(undefined), '')
})

test('安装全屏状态文案说清自动退出与自动重开', () => {
  assert.deepEqual(installOverlayText('v0.74.0'), {
    title: '正在退出并更新到 v0.74.0',
    detail: 'ZyDrive 会自动退出、替换为新版，然后自动重新打开。',
  })
  assert.equal(installOverlayText('').title, '正在退出并更新')
})

test('安装状态机：确认后进 exiting 防连点，失败才回 idle', () => {
  assert.equal(nextInstallStage('idle', 'click'), 'checking')
  assert.equal(nextInstallStage('checking', 'click'), 'checking')
  assert.equal(nextInstallStage('checking', 'confirm'), 'exiting')
  assert.equal(nextInstallStage('exiting', 'click'), 'exiting')
  assert.equal(nextInstallStage('exiting', 'cancel'), 'exiting')
  assert.equal(nextInstallStage('exiting', 'fail'), 'idle')
  assert.equal(nextInstallStage('checking', 'cancel'), 'idle')
})

test('updateResultKey：同一结论同键，新结论（同版本同文案）异键', () => {
  const r = { ok: false, version: '0.73.49', message: '没装上', time: '2026-12-29T10:00:00+0800' }
  assert.equal(updateResultKey(r), updateResultKey({ ...r }))
  assert.notEqual(updateResultKey(r), updateResultKey({ ...r, time: '2026-12-29T11:00:00+0800' }))
  assert.notEqual(updateResultKey(r), updateResultKey({ ...r, ok: true }))
  assert.equal(updateResultKey(null), '')
  assert.equal(updateResultKey(undefined), '')
})

test('更新成功弹窗：首开弹、关掉同版本不弹、新版本再弹、失败不弹', () => {
  const ok54 = { ok: true, version: '0.73.54', time: '2026-12-30T10:00:00+0800' }
  // 首开（无已读）弹；标题带 v 前缀版本号。
  assert.equal(shouldShowUpdateSuccess(ok54, null), true)
  assert.equal(updateSuccessTitle(ok54), '已更新到 v0.73.54')
  // 关闭后按版本记已读：同一版本（哪怕结论时间不同）不弹。
  const acked = updateSuccessAckKey(ok54)
  assert.equal(acked, 'v0.73.54')
  assert.equal(shouldShowUpdateSuccess(ok54, acked), false)
  assert.equal(shouldShowUpdateSuccess({ ...ok54, time: '2026-12-31T10:00:00+0800' }, acked), false)
  // 再更新到新版本：键不同，再弹。
  const ok55 = { ok: true, version: '0.73.55', time: '2026-12-31T10:00:00+0800' }
  assert.equal(shouldShowUpdateSuccess(ok55, acked), true)
  // 失败不弹窗（走 Toast/横幅），无结果不弹。
  assert.equal(shouldShowUpdateSuccess({ ok: false, version: '0.73.55' }, null), false)
  assert.equal(shouldShowUpdateSuccess(null, null), false)
  assert.equal(updateSuccessAckKey({ ok: false }), '')
  // 版本带 v 前缀/缺失都不编：标题与已读键兜底。
  assert.equal(updateSuccessTitle({ ok: true, version: 'v0.73.54' }), '已更新到 v0.73.54')
  assert.equal(updateSuccessTitle({ ok: true }), '已更新到最新版')
  assert.notEqual(updateSuccessAckKey({ ok: true, time: 't1' }), '')
})

test('结果文件延迟出现：轮询等到成功结论，弹窗仍弹', async () => {
  // 安装脚本先拉起新版、等 3 秒才写结果：前几次查不到，
  // 之后出现。只查一次的旧逻辑在这里永远拿不到结论。
  const ok = { ok: true, version: '0.73.58', time: '2026-12-30T22:00:00+0800' }
  let calls = 0
  const sleeps = []
  const r = await pollDesktopUpdateResult(
    async () => {
      calls += 1
      return calls < 4 ? { lastResult: null } : { lastResult: ok }
    },
    { attempts: 30, intervalMs: 1000, sleep: async (ms) => { sleeps.push(ms) } },
  )
  assert.deepEqual(r, ok)
  assert.equal(calls, 4)
  assert.deepEqual(sleeps, [1000, 1000, 1000])
  assert.equal(shouldShowUpdateSuccess(r, null), true)
  // 关掉后同版本不重弹（只弹一次语义不变）。
  assert.equal(shouldShowUpdateSuccess(r, updateSuccessAckKey(r)), false)
})

test('普通启动无结论：查满有限次数即停，不常驻轮询', async () => {
  let calls = 0
  const r = await pollDesktopUpdateResult(
    async () => { calls += 1; return { lastResult: null } },
    { attempts: 5, sleep: async () => {} },
  )
  assert.equal(r, null)
  assert.equal(calls, 5)
  // 接口抛错（旧后端）也查满为止，不抛给调用方。
  let errCalls = 0
  const r2 = await pollDesktopUpdateResult(
    async () => { errCalls += 1; throw new Error('no such method') },
    { attempts: 3, sleep: async () => {} },
  )
  assert.equal(r2, null)
  assert.equal(errCalls, 3)
  // 组件卸载（shouldContinue 转假）立刻停。
  let aliveCalls = 0
  const r3 = await pollDesktopUpdateResult(
    async () => { aliveCalls += 1; return { lastResult: null } },
    { attempts: 30, sleep: async () => {}, shouldContinue: () => aliveCalls < 2 },
  )
  assert.equal(r3, null)
  assert.equal(aliveCalls, 2)
})
