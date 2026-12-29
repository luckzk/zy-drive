// Tests for src/lib/firstScreenCache.ts (首屏缓存 SWR):
// cache hit rendering data, refresh correction, failure
// retention, version invalidation, secret stripping.
// Run: node --test frontend/tests/firstScreenCache.test.mjs
import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  FIRST_SCREEN_CACHE_VERSION,
  MAX_CACHED_NODES,
  loadFirstScreenCache,
  makeCachedListing,
  isQuotaAuthExpiredError,
  mergeMounts,
  mergeQuotas,
  pruneCacheMounts,
  parseFirstScreenCache,
  sanitizeMount,
  saveFirstScreenCache,
  staleLabel,
} from '../src/lib/firstScreenCache.ts'

const mount = (id, extra = {}) => ({
  id,
  displayName: `盘 ${id}`,
  provider: 'dropbox',
  accountId: `mount:${id}`,
  rootRef: '',
  group: '',
  sortOrder: 0,
  caps: {},
  status: 'ok',
  proxyRef: 'proxy-1',
  fpEnabled: false,
  searchLive: true,
  verified: true,
  createdAt: '2026-01-01T00:00:00Z',
  updatedAt: '2026-01-01T00:00:00Z',
  ...extra,
})

function fakeStorage() {
  const map = new Map()
  return {
    getItem: (k) => map.get(k) ?? null,
    setItem: (k, v) => map.set(k, v),
    removeItem: (k) => map.delete(k),
    dump: () => [...map.values()].join('\n'),
  }
}

test('缓存命中：保存后读回全部网盘/配额/上次盘/列表', () => {
  const s = fakeStorage()
  saveFirstScreenCache(
    {
      savedAt: 1000,
      mounts: [mount('a'), mount('b')],
      quotas: { a: { mountId: 'a', used: 5, total: 10, unlimited: false, isLocalDisk: false } },
      activeMountId: 'b',
      listing: makeCachedListing('b', '/照片', [{ name: '照片', ref: '/照片' }], [
        { ref: '/照片/x.jpg', path: '/照片/x.jpg', name: 'x.jpg', isDir: false, size: 3, modTime: '' },
      ], 1000),
    },
    s,
  )
  const got = loadFirstScreenCache(s)
  assert.equal(got.mounts.length, 2)
  assert.equal(got.quotas.a.used, 5)
  assert.equal(got.activeMountId, 'b')
  assert.equal(got.listing.nodes[0].name, 'x.jpg')
  assert.equal(got.savedAt, 1000)
})

test('不存敏感信息：accountId/代理引用/签名链接/令牌字段被剥掉', () => {
  const s = fakeStorage()
  const m = sanitizeMount(mount('a', { cloudflareAccountId: 'cf-secret-acct', publicDomain: 'x.example.com' }))
  assert.equal(m.accountId, '')
  assert.equal(m.proxyRef, '')
  assert.equal('cloudflareAccountId' in m, false)
  assert.equal('publicDomain' in m, false)
  const listing = makeCachedListing('a', '', [], [
    {
      ref: '/f', path: '/f', name: 'f', isDir: false, size: 1, modTime: '',
      thumbUrl: 'https://signed.example/thumb?token=abc',
      webUrl: 'https://drive.example/f',
      version: 'etag-token',
      extra: { k: 'v' },
    },
  ], 1)
  assert.equal('thumbUrl' in listing.nodes[0], false)
  assert.equal('webUrl' in listing.nodes[0], false)
  assert.equal('version' in listing.nodes[0], false)
  assert.equal('extra' in listing.nodes[0], false)
  saveFirstScreenCache({ mounts: [m], listing }, s)
  assert.doesNotMatch(s.dump(), /signed\.example|etag-token|cf-secret-acct/)
})

test('版本失效：旧版本/损坏 JSON/形状不对一律作废', () => {
  assert.equal(parseFirstScreenCache(null), null)
  assert.equal(parseFirstScreenCache('not json'), null)
  assert.equal(
    parseFirstScreenCache(JSON.stringify({ version: FIRST_SCREEN_CACHE_VERSION + 1, savedAt: 1, mounts: [] })),
    null,
  )
  assert.equal(
    parseFirstScreenCache(JSON.stringify({ version: FIRST_SCREEN_CACHE_VERSION, savedAt: 1, mounts: [{ id: 3 }] })),
    null,
  )
  const ok = parseFirstScreenCache(
    JSON.stringify({ version: FIRST_SCREEN_CACHE_VERSION, savedAt: 1, mounts: [] }),
  )
  assert.deepEqual(ok.mounts, [])
})

test('刷新纠正（部分列表）：已到的原地换新、没到的保留标 pending、新盘追加', () => {
  const current = [mount('a'), mount('b', { displayName: '旧名字' }), mount('c')]
  const fresh = [mount('b', { displayName: '新名字' }), mount('d')]
  const { mounts, pendingIds } = mergeMounts(current, fresh, false)
  assert.deepEqual(mounts.map((m) => m.id), ['a', 'b', 'c', 'd'])
  assert.equal(mounts[1].displayName, '新名字')
  assert.deepEqual(pendingIds, ['a', 'c'])
})

test('刷新纠正（完整列表）：被删的盘消失、授权过期状态落定', () => {
  const current = [mount('a'), mount('gone'), mount('b')]
  const fresh = [mount('a'), mount('b', { status: 'auth_expired', loadError: '授权已过期' })]
  const { mounts, pendingIds } = mergeMounts(current, fresh, true)
  assert.deepEqual(mounts.map((m) => m.id), ['a', 'b'])
  assert.equal(mounts[1].status, 'auth_expired')
  assert.deepEqual(pendingIds, [])
})

test('配额刷新失败保留旧数字，没旧数字才显示错误', () => {
  const current = { a: { mountId: 'a', used: 5, total: 10, unlimited: false, isLocalDisk: false } }
  const next = mergeQuotas(current, [
    { mountId: 'a', used: 0, total: 0, unlimited: false, isLocalDisk: false, error: '网络问题' },
    { mountId: 'b', used: 0, total: 0, unlimited: false, isLocalDisk: false, error: '网络问题' },
    { mountId: 'c', used: 7, total: 10, unlimited: false, isLocalDisk: false },
  ])
  assert.equal(next.a.used, 5)
  assert.equal(next.a.error, undefined)
  assert.equal(next.b.error, '网络问题')
  assert.equal(next.c.used, 7)
})

test('列表封顶截断并标记', () => {
  const nodes = Array.from({ length: MAX_CACHED_NODES + 5 }, (_, i) => ({
    ref: `/f${i}`, path: `/f${i}`, name: `f${i}`, isDir: false, size: 1, modTime: '',
  }))
  const listing = makeCachedListing('a', '', [], nodes, 1)
  assert.equal(listing.nodes.length, MAX_CACHED_NODES)
  assert.equal(listing.truncated, true)
})

test('过期标注说人话：今天只给时刻，跨天带日期', () => {
  const now = new Date(2026, 11, 28, 11, 30).getTime()
  assert.equal(staleLabel(new Date(2026, 11, 28, 9, 41).getTime(), now), '上次更新 09:41')
  assert.equal(staleLabel(new Date(2026, 11, 27, 9, 41).getTime(), now), '上次更新 12月27日 09:41')
  assert.equal(staleLabel(0, now), '')
})

test('分部写入互不覆盖：App 写网盘、FileBrowser 写列表', () => {
  const s = fakeStorage()
  saveFirstScreenCache({ savedAt: 5, mounts: [mount('a')] }, s)
  saveFirstScreenCache({ listing: makeCachedListing('a', '', [], [], 6) }, s)
  const got = loadFirstScreenCache(s)
  assert.equal(got.mounts.length, 1)
  assert.equal(got.listing.mountId, 'a')
  assert.equal(got.savedAt, 5)
})

test('配额探活授权过期：错误盖掉旧数字，不假装正常', () => {
  const current = { a: { mountId: 'a', used: 5, total: 10, unlimited: false, isLocalDisk: false } }
  const next = mergeQuotas(current, [
    { mountId: 'a', used: 0, total: 0, unlimited: false, isLocalDisk: false, error: '授权已过期或被撤销：请重新授权这个网盘' },
  ])
  assert.match(next.a.error, /授权已过期/)
  assert.equal(isQuotaAuthExpiredError(next.a.error), true)
  assert.equal(isQuotaAuthExpiredError('网络问题，容量暂时查不到'), false)
  assert.equal(isQuotaAuthExpiredError(undefined), false)
})

test('删盘清缓存残留：配额/列表/active 一并清，别的盘不动', () => {
  const s = fakeStorage()
  saveFirstScreenCache(
    {
      savedAt: 1000,
      mounts: [mount('a'), mount('gone')],
      quotas: {
        a: { mountId: 'a', used: 5, total: 10, unlimited: false, isLocalDisk: false },
        gone: { mountId: 'gone', used: 1, total: 10, unlimited: false, isLocalDisk: false },
      },
      activeMountId: 'gone',
      listing: makeCachedListing('gone', '', [], [
        { ref: '/x', path: '/x', name: 'x', isDir: false, size: 1, modTime: '' },
      ], 1000),
    },
    s,
  )
  const pruned = pruneCacheMounts(loadFirstScreenCache(s), ['a'])
  assert.deepEqual(pruned.mounts.map((m) => m.id), ['a'])
  assert.deepEqual(Object.keys(pruned.quotas), ['a'])
  assert.equal(pruned.activeMountId, null)
  assert.equal(pruned.listing, null)
  // 保留盘的 listing/active 不动。
  const kept = pruneCacheMounts({ ...pruned, activeMountId: 'a', listing: makeCachedListing('a', '', [], [], 1) }, ['a'])
  assert.equal(kept.activeMountId, 'a')
  assert.equal(kept.listing.mountId, 'a')
})

test('不限量盘配额进缓存：读回仍是不限量，不和未知混淆', () => {
  const s = fakeStorage()
  saveFirstScreenCache(
    {
      savedAt: 1000,
      mounts: [mount('s3')],
      quotas: { s3: { mountId: 's3', used: 0, total: 0, unlimited: true, isLocalDisk: false } },
    },
    s,
  )
  const got = loadFirstScreenCache(s)
  assert.equal(got.quotas.s3.unlimited, true)
})

test('空配额 patch 不抹已有缓存容量（启动早期空结果）', () => {
  const s = fakeStorage()
  saveFirstScreenCache(
    { savedAt: 1, mounts: [mount('a')], quotas: { a: { mountId: 'a', used: 5, total: 10, unlimited: false, isLocalDisk: false } } },
    s,
  )
  saveFirstScreenCache({ quotas: {} }, s)
  assert.equal(loadFirstScreenCache(s).quotas.a.used, 5)
  // 删盘清理同时带 mounts：空配额照常替换。
  saveFirstScreenCache({ mounts: [], quotas: {} }, s)
  assert.deepEqual(loadFirstScreenCache(s).quotas, {})
})

test('刷新拿到没数字的结果不盖缓存容量，不限量结论照常覆盖', () => {
  const current = { a: { mountId: 'a', used: 5, total: 10, unlimited: false, isLocalDisk: false } }
  const unknown = mergeQuotas(current, [
    { mountId: 'a', used: 0, total: 0, unlimited: false, isLocalDisk: false },
  ])
  assert.equal(unknown.a.used, 5)
  const unlimited = mergeQuotas(current, [
    { mountId: 'a', used: 0, total: 0, unlimited: true, isLocalDisk: false },
  ])
  assert.equal(unlimited.a.unlimited, true)
})

test('缓存写满时丢列表重试，网盘与配额保住', () => {
  const map = new Map()
  const s = {
    getItem: (k) => map.get(k) ?? null,
    setItem: (k, v) => {
      if (v.includes('"listing":{')) throw new Error('QuotaExceededError')
      map.set(k, v)
    },
    removeItem: (k) => map.delete(k),
  }
  saveFirstScreenCache(
    {
      savedAt: 1,
      mounts: [mount('a')],
      quotas: { a: { mountId: 'a', used: 5, total: 10, unlimited: false, isLocalDisk: false } },
      listing: makeCachedListing('a', '', [], [{ ref: '/x', path: '/x', name: 'x', isDir: false, size: 1, modTime: '' }], 1),
    },
    s,
  )
  const got = loadFirstScreenCache(s)
  assert.equal(got.mounts.length, 1)
  assert.equal(got.quotas.a.used, 5)
  assert.equal(got.listing, null)
})

test('Drime 账号标识进缓存：已添加种子标记能对上账号，凭证引用仍剥掉', () => {
  const m = sanitizeMount(
    mount('d', { provider: 'drime', workspaceId: '0', drimeAccountId: 'drime-user-1' }),
  )
  assert.equal(m.drimeAccountId, 'drime-user-1')
  assert.equal(m.workspaceId, '0')
  assert.equal(m.accountId, '')
  assert.equal(m.proxyRef, '')
})
