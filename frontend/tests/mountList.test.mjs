// Tests for src/lib/mountList.ts: 全站网盘列表 SWR 口径——
// 有旧列表不骨架/不整页报错，挂载页种子行第一帧列全。
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { mountListView, fpSeedRows, mergeFPRows } from '../src/lib/mountList.ts'

const mount = (id, extra = {}) => ({
  id,
  displayName: `盘 ${id}`,
  provider: 'onedrive',
  caps: { supportsFileProvider: true },
  fpEnabled: false,
  status: 'ok',
  ...extra,
})

test('mountListView: 有旧列表时加载/失败都不藏列表', () => {
  assert.deepEqual(mountListView(3, true, null), { kind: 'list', updating: true, staleError: false })
  assert.deepEqual(mountListView(3, false, '连不上核心'), { kind: 'list', updating: false, staleError: true })
  assert.deepEqual(mountListView(3, false, null), { kind: 'list', updating: false, staleError: false })
})

test('mountListView: 无数据才骨架/整页错误/真空态', () => {
  assert.equal(mountListView(0, true, null).kind, 'skeleton')
  assert.equal(mountListView(0, false, '连不上核心').kind, 'error')
  assert.equal(mountListView(0, false, null).kind, 'empty')
})

test('fpSeedRows: 只列可挂载盘，开关读缓存值，状态 loading', () => {
  const rows = fpSeedRows([
    mount('a', { fpEnabled: true }),
    mount('b', { provider: 's3', caps: { supportsFileProvider: false } }),
    mount('c'),
  ])
  assert.deepEqual(rows.map((r) => r.mountId), ['a', 'c'])
  assert.equal(rows[0].enabled, true)
  assert.equal(rows[1].enabled, false)
  assert.ok(rows.every((r) => r.state === 'loading' && r.supported))
})

test('mergeFPRows: 状态未读到用种子行列全，不假空态', () => {
  const rows = mergeFPRows([mount('a'), mount('b')], null)
  assert.deepEqual(rows.map((r) => r.mountId), ['a', 'b'])
})

test('mergeFPRows: 部分结果补齐缺失盘为 loading 行', () => {
  const fresh = [{ mountId: 'a', displayName: '盘 a', provider: 'onedrive', supported: true, enabled: true, state: 'on', stateText: '', proEntitled: true, cacheDirs: 1, cacheItems: 2, cacheBytes: 3, cachePendingDirs: 0, cacheComplete: true, localCopiesExist: false }]
  const rows = mergeFPRows([mount('a'), mount('b')], fresh)
  assert.deepEqual(rows.map((r) => [r.mountId, r.state]), [['a', 'on'], ['b', 'loading']])
})

test('mergeFPRows: 完整结果原样为准（删盘不补回）', () => {
  const fresh = [{ mountId: 'a', displayName: '盘 a', provider: 'onedrive', supported: true, enabled: false, state: 'off', stateText: '', proEntitled: false, cacheDirs: 0, cacheItems: 0, cacheBytes: 0, cachePendingDirs: 0, cacheComplete: false, localCopiesExist: false }]
  // 种子与结果一致时不追加；种子已纠正（删盘后 App 列表无 b）时结果为准。
  assert.equal(mergeFPRows([mount('a')], fresh).length, 1)
  assert.deepEqual(mergeFPRows([], fresh).map((r) => r.mountId), ['a'])
})

import {
  fpCacheKnown,
  fpPollDelayMs,
  fpShouldAutoPoll,
  FP_POLL_MAX_FAILURES,
  mountProxyNotice,
} from '../src/lib/mountList.ts'

test('mergeFPRows prune: 完整集时剔除已删盘行，启动部分集不剔除', () => {
  const row = (id) => ({ mountId: id, displayName: `盘 ${id}`, provider: 'onedrive', supported: true, enabled: false, state: 'off', stateText: '', proEntitled: false, cacheDirs: 0, cacheItems: 0, cacheBytes: 0, cachePendingDirs: 0, cacheComplete: false, localCopiesExist: false })
  // 删了 b、mounts 已纠正只剩 a：b 行必须消失。
  assert.deepEqual(mergeFPRows([mount('a')], [row('a'), row('b')], true).map((r) => r.mountId), ['a'])
  // 启动中途 mounts 是部分集（prune=false）：b 行保留，不误藏。
  assert.deepEqual(mergeFPRows([mount('a')], [row('a'), row('b')]).map((r) => r.mountId), ['a', 'b'])
})

test('fpCacheKnown: 种子/loading 行数字未知，不编 0', () => {
  const seed = fpSeedRows([mount('a', { fpEnabled: true })])[0]
  assert.equal(fpCacheKnown(seed), false)
  assert.equal(fpCacheKnown({ ...seed, state: 'on' }), true)
  assert.equal(fpCacheKnown({ ...seed, state: 'off' }), true)
})

test('FP 失败轮询退避封顶、到上限停自动重试', () => {
  assert.equal(fpPollDelayMs(0), 2000)
  assert.equal(fpPollDelayMs(1), 2000)
  assert.equal(fpPollDelayMs(2), 4000)
  assert.equal(fpPollDelayMs(3), 8000)
  assert.equal(fpPollDelayMs(4), 16000)
  assert.equal(fpPollDelayMs(5), 30000)
  assert.equal(fpPollDelayMs(99), 30000)
  assert.equal(fpShouldAutoPoll(FP_POLL_MAX_FAILURES - 1), true)
  assert.equal(fpShouldAutoPoll(FP_POLL_MAX_FAILURES), false)
})

test('mountProxyNotice: 新鲜前禁用、刷新失败保持禁用可重试、新鲜后可用', () => {
  const loading = mountProxyNotice(false, true, null)
  assert.equal(loading.disabled, true)
  assert.match(loading.text, /更新中/)
  const failedSeed = mountProxyNotice(false, false, '连不上核心')
  assert.equal(failedSeed.disabled, true)
  assert.equal(failedSeed.retry, true)
  assert.match(failedSeed.text, /还没确认/)
  const failedStale = mountProxyNotice(true, false, '连不上核心')
  assert.equal(failedStale.disabled, true)
  assert.equal(failedStale.retry, true)
  assert.match(failedStale.text, /上次读到的/)
  assert.deepEqual(mountProxyNotice(true, false, null), { disabled: false, text: null, retry: false })
})
