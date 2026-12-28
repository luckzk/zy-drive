// Gallery page pure helpers: source labels, month grouping,
// filter chips, empty states, layout math.
// Run: node --test frontend/tests/gallery.test.mjs
import { test } from 'node:test'
import assert from 'node:assert/strict'
import {
  applyGalleryPage,
  batchSucceeded,
  cardAspect,
  clampColumns,
  filterChips,
  findScrollAncestor,
  galleryEmptyState,
  galleryLoadMorePlan,
  groupByMonth,
  monthLabel,
  nextOverlayKey,
  parentRefOf,
  placeholderLabel,
  shouldAdvanceOverlay,
  sourceColor,
  sourceLabel,
  streamCount,
  gridThumbNeedsFetch,
  thumbCacheCleared,
  thumbFingerprint,
  thumbModeLabel,
  thumbNeedsUpgrade,
  thumbRequestWidth,
  thumbTier,
  createThumbQueue,
} from '../src/lib/gallery.ts'

const src = (over) => ({
  id: 's1', mountName: 'OneDrive', path: '/', enabled: true,
  itemCount: 10, thumbMode: 'native', ...over,
})

test('source labels and thumbnail mode wording', () => {
  assert.equal(sourceLabel(src({})), 'OneDrive · 整个网盘')
  assert.equal(sourceLabel(src({ path: '/照片/2026/' })), 'OneDrive · 照片/2026')
  assert.equal(thumbModeLabel('native'), '原生缩略图')
  assert.equal(thumbModeLabel('generated'), '本机生成缩略图')
})

test('month grouping preserves order and buckets invalid times', () => {
  const items = [
    { sourceId: 's1', kind: 'image', modTime: '2026-12-20T00:00:00Z' },
    { sourceId: 's1', kind: 'video', modTime: '2026-12-01T00:00:00Z' },
    { sourceId: 's1', kind: 'image', modTime: '2026-11-15T00:00:00Z' },
    { sourceId: 's1', kind: 'image', modTime: 'garbage' },
  ]
  const groups = groupByMonth(items)
  assert.deepEqual(groups.map((g) => [g.label, g.items.length]), [
    ['2026 年 12 月', 2],
    ['2026 年 11 月', 1],
    ['未知时间', 1],
  ])
  assert.equal(monthLabel('2026-01-05T00:00:00'), '2026 年 1 月')
})

test('filter chips: 全部 sums enabled only, disabled sources hidden', () => {
  const chips = filterChips([
    src({ id: 'a', itemCount: 10 }),
    src({ id: 'b', mountName: 'R2', path: '/photos', itemCount: 5, thumbMode: 'generated' }),
    src({ id: 'c', mountName: 'MEGA', itemCount: 99, enabled: false }),
  ])
  assert.deepEqual(chips, [
    { id: '', label: '全部', count: 15 },
    { id: 'a', label: 'OneDrive · 整个网盘', count: 10 },
    { id: 'b', label: 'R2 · photos', count: 5 },
  ])
})

test('empty states distinguish no sources / all off / empty filter', () => {
  assert.equal(galleryEmptyState([], 0, ''), 'no-sources')
  assert.equal(galleryEmptyState([src({ enabled: false })], 0, ''), 'all-off')
  assert.equal(galleryEmptyState([src({})], 0, ''), 'no-items')
  assert.equal(galleryEmptyState([src({})], 0, 's1'), 'filter-empty')
  assert.equal(galleryEmptyState([src({})], 3, ''), null)
})

test('layout math clamps density and aspect', () => {
  assert.equal(clampColumns(2), 3)
  assert.equal(clampColumns(9), 6)
  assert.equal(clampColumns(4.4), 4)
  assert.equal(clampColumns(Number.NaN), 4)
  assert.equal(cardAspect(0, 0), 4 / 3)
  assert.equal(cardAspect(400, 300), 4 / 3)
  assert.equal(cardAspect(4000, 500), 2.2)
  assert.equal(cardAspect(500, 4000), 0.45)
})

test('placeholder wording names the reason', () => {
  assert.equal(placeholderLabel('clip.mp4', 'video'), '暂无封面')
  assert.equal(placeholderLabel('IMG.HEIC', 'image'), 'HEIC 暂不支持预览')
  assert.equal(placeholderLabel('a.cr3', 'image'), 'RAW 暂不支持预览')
  assert.equal(placeholderLabel('a.jpg', 'image'), '暂无缩略图')
})

test('parent ref for subtitle lookup', () => {
  assert.equal(parentRefOf('照片/2026/a.jpg'), '照片/2026')
  assert.equal(parentRefOf('a.jpg'), '')
  assert.equal(parentRefOf('/a.jpg'), '')
})

test('thumb queue caps concurrency and cancels queued tasks', async () => {
  const q = createThumbQueue(2)
  let active = 0
  let peak = 0
  const gates = []
  const mk = (name) => () => new Promise((resolve) => {
    active++; peak = Math.max(peak, active)
    gates.push(() => { active--; resolve(name) })
  })
  const a = q.enqueue(mk('a'))
  const b = q.enqueue(mk('b'))
  const c = q.enqueue(mk('c'))
  const d = q.enqueue(mk('d'))
  assert.equal(peak, 2)
  assert.equal(c.cancel(), true)
  await assert.rejects(c.promise, /thumb-queue-cancelled/)
  assert.equal(a.cancel(), false) // already started
  gates.shift()() // finish a -> d starts
  gates.shift()() // finish b
  assert.equal(await a.promise, 'a')
  assert.equal(await b.promise, 'b')
  gates.shift()() // finish d
  assert.equal(await d.promise, 'd')
  assert.equal(peak, 2)
})

test('video switch counts: stream/chips drop videos, source colour stable', () => {
  const a = src({ id: 'a', itemCount: 10, imageCount: 7, videoCount: 3 })
  const b = src({ id: 'b', mountName: 'R2', itemCount: 5, imageCount: 5, videoCount: 0 })
  assert.equal(streamCount(a, true), 10)
  assert.equal(streamCount(a, false), 7)
  assert.deepEqual(filterChips([a, b], false).map((c) => c.count), [12, 7, 5])
  assert.equal(sourceColor('gal-abc'), sourceColor('gal-abc'))
  assert.match(sourceColor('gal-abc'), /^#[0-9a-f]{6}$/)
})

test('thumbnail request width: display width x DPR capped at 2', () => {
  // Retina card 300px wide -> 600 (backend 640 tier, not 320).
  assert.equal(thumbRequestWidth(300, 2), 600)
  // Large card / 3 columns on Retina -> past 800 (960 tier).
  assert.equal(thumbRequestWidth(480, 2), 960)
  // Non-Retina asks for exactly what it shows.
  assert.equal(thumbRequestWidth(300, 1), 300)
  // DPR above 2 is capped; fractional widths ceil.
  assert.equal(thumbRequestWidth(300, 3), 600)
  assert.equal(thumbRequestWidth(201.2, 2), 403)
  // Unmeasured / bogus inputs fall back sanely.
  assert.equal(thumbRequestWidth(0, 2), 320)
  assert.equal(thumbRequestWidth(Number.NaN, 2), 320)
  assert.equal(thumbRequestWidth(300, 0), 300)
  assert.equal(thumbRequestWidth(300, Number.NaN), 300)
})

test('thumb tier upgrade: grown cards re-fetch, shrunk cards keep', () => {
  assert.equal(thumbTier(320), 320)
  assert.equal(thumbTier(400), 320)
  assert.equal(thumbTier(401), 640)
  assert.equal(thumbTier(800), 640)
  assert.equal(thumbTier(801), 960)
  // Loaded at 320 (160px card @2x), columns drop so the card
  // is now 300px @2x = 600 -> 640 tier: upgrade.
  assert.equal(thumbNeedsUpgrade(320, 300, 2), true)
  // 480px @2x = 960 tier from 640: upgrade.
  assert.equal(thumbNeedsUpgrade(640, 480, 2), true)
  // Same tier, or card shrank: keep the loaded image.
  assert.equal(thumbNeedsUpgrade(640, 300, 2), false)
  assert.equal(thumbNeedsUpgrade(960, 160, 2), false)
  assert.equal(thumbNeedsUpgrade(320, 160, 2), false)
  // Nothing loaded yet: the initial fetch handles it.
  assert.equal(thumbNeedsUpgrade(0, 480, 2), false)
})

test('pagination drift: raw offset advance + rebuild plan never re-asks the same window', () => {
  const keyOf = (x) => x
  // Loaded newest 300 of 600. A scan then inserts 300 newer
  // photos at the front (total 900) before loadMore fetches:
  // window [300,600) of the new ordering is exactly the 300
  // already shown — all duplicates.
  const loaded = Array.from({ length: 300 }, (_, i) => `old-${i}`)
  const dupPage = [...loaded]
  const r1 = applyGalleryPage(loaded, dupPage, keyOf, 300)
  assert.equal(r1.freshCount, 0)
  assert.equal(r1.items.length, 300)
  // Offset advanced by the raw page, not items.length: the
  // next fetch asks [600,900), which is fresh — not卡死.
  assert.equal(r1.nextOffset, 600)
  assert.equal(galleryLoadMorePlan(300, 900, r1.nextOffset), 'fetch')
  const freshPage = Array.from({ length: 300 }, (_, i) => `old-${300 + i}`)
  const r2 = applyGalleryPage(r1.items, freshPage, keyOf, r1.nextOffset)
  assert.equal(r2.freshCount, 300)
  assert.equal(r2.nextOffset, 900)
  // Window walked past the end but the front inserts were
  // never seen (600 loaded of 900): rebuild from the top.
  assert.equal(galleryLoadMorePlan(600, 900, 900), 'rebuild')
  // Fully loaded is done; ordinary paging fetches.
  assert.equal(galleryLoadMorePlan(900, 900, 900), 'done')
  assert.equal(galleryLoadMorePlan(300, 600, 300), 'fetch')
  // Small insert (10): window overlaps by 10, fresh 290,
  // offset still lands on the true continuation.
  const r3 = applyGalleryPage(
    loaded,
    [...loaded.slice(290), ...Array.from({ length: 290 }, (_, i) => `old-${300 + i}`)],
    keyOf, 300,
  )
  assert.equal(r3.freshCount, 290)
  assert.equal(r3.nextOffset, 600)
})

test('scroll ancestor: first overflow-y auto/scroll ancestor wins', () => {
  const mk = (overflow, parent = null) => ({ overflow, parentElement: parent })
  const scroller = mk('auto', mk('visible'))
  const mid = mk('visible', scroller)
  const page = mk('visible', mid)
  assert.equal(findScrollAncestor(page, (n) => n.overflow), scroller)
  assert.equal(findScrollAncestor(mk('visible', mk('hidden')), (n) => n.overflow), null)
  assert.equal(findScrollAncestor(null, (n) => n.overflow), null)
  const scrollEl = mk('scroll')
  assert.equal(findScrollAncestor(mk('visible', scrollEl), (n) => n.overflow), scrollEl)
})

test('overlay boundary advance only for the same open item and generation', () => {
  const captured = { key: 's\n/a.jpg', generation: 3 }
  assert.equal(shouldAdvanceOverlay(captured, { key: 's\n/a.jpg', generation: 3 }), true)
  // Closed while loading: no reopen.
  assert.equal(shouldAdvanceOverlay(captured, { key: null, generation: 4 }), false)
  // Arrowing away (and even back) bumps the generation.
  assert.equal(shouldAdvanceOverlay(captured, { key: 's\n/b.jpg', generation: 4 }), false)
  assert.equal(shouldAdvanceOverlay(captured, { key: 's\n/a.jpg', generation: 5 }), false)
  // Advance by key survives a drift rebuild reordering.
  assert.equal(nextOverlayKey(['x', 'a', 'b'], 'a'), 'b')
  assert.equal(nextOverlayKey(['x', 'a'], 'a'), null)
  assert.equal(nextOverlayKey(['x', 'a'], 'gone'), null)
})

test('batch succeeded: only reported refs uncheck, skipped/failed stay', () => {
  const group = [{ ref: 'a' }, { ref: 'b' }, { ref: 'c' }]
  // One queued, one skipped, one in a failed group (absent).
  assert.deepEqual(batchSucceeded(group, ['a']), [{ ref: 'a' }])
  // Move: done + transfer srcRefs, null rows match nothing.
  assert.deepEqual(
    batchSucceeded(group, ['b', null, undefined, '']),
    [{ ref: 'b' }],
  )
  assert.deepEqual(batchSucceeded(group, []), [])
})

test('thumb cache cleared: collapse trips, eviction trim does not', () => {
  const prev = { sizeBytes: 100_000_000, fileCount: 2000 }
  assert.equal(thumbCacheCleared(prev, { sizeBytes: 0, fileCount: 0 }), true)
  // Cleared then a few thumbs regenerated before the poll.
  assert.equal(thumbCacheCleared(prev, { sizeBytes: 2_000_000, fileCount: 40 }), true)
  // Routine eviction to ~90% of the limit: no retry storm.
  assert.equal(thumbCacheCleared(prev, { sizeBytes: 90_000_000, fileCount: 1800 }), false)
  // Growth / first poll / empty cache: never.
  assert.equal(thumbCacheCleared(prev, { sizeBytes: 120_000_000, fileCount: 2400 }), false)
  assert.equal(thumbCacheCleared(null, { sizeBytes: 0, fileCount: 0 }), false)
  assert.equal(thumbCacheCleared({ sizeBytes: 0, fileCount: 0 }, { sizeBytes: 0, fileCount: 0 }), false)
})

test('grid thumb invalidation: changed version re-asks, refresh retries failures only', () => {
  const fp = thumbFingerprint('m1', '/照片/a.jpg', 'image', 1000, '2026-12-28T10:00:00Z')
  // Fingerprint is the file version: any of mount/ref/kind/
  // size/modTime moving changes it, identical inputs do not.
  assert.equal(thumbFingerprint('m1', '/照片/a.jpg', 'image', 1000, '2026-12-28T10:00:00Z'), fp)
  assert.notEqual(thumbFingerprint('m1', '/照片/a.jpg', 'image', 2000, '2026-12-28T10:00:00Z'), fp)
  assert.notEqual(thumbFingerprint('m1', '/照片/a.jpg', 'image', 1000, '2026-12-28T11:00:00Z'), fp)
  assert.notEqual(thumbFingerprint('m2', '/照片/a.jpg', 'image', 1000, '2026-12-28T10:00:00Z'), fp)
  assert.notEqual(thumbFingerprint('m1', '/照片/b.jpg', 'image', 1000, '2026-12-28T10:00:00Z'), fp)
  assert.notEqual(thumbFingerprint('m1', '/照片/a.jpg', 'video', 1000, '2026-12-28T10:00:00Z'), fp)

  // Never asked: fetch.
  assert.equal(gridThumbNeedsFetch(null, fp, 0), true)

  const loaded = { fingerprint: fp, status: 'loaded', epoch: 3 }
  // Same version loaded: refresh/scroll/re-render never refetch.
  assert.equal(gridThumbNeedsFetch(loaded, fp, 3), false)
  assert.equal(gridThumbNeedsFetch(loaded, fp, 4), false)
  assert.equal(gridThumbNeedsFetch(loaded, fp, 99), false)
  // Same path replaced (size or modTime moved): new cover.
  const replaced = thumbFingerprint('m1', '/照片/a.jpg', 'image', 2000, '2026-12-28T10:00:00Z')
  assert.equal(gridThumbNeedsFetch(loaded, replaced, 3), true)
  const retimed = thumbFingerprint('m1', '/照片/a.jpg', 'image', 1000, '2026-12-28T11:00:00Z')
  assert.equal(gridThumbNeedsFetch(loaded, retimed, 3), true)

  const failed = { fingerprint: fp, status: 'failed', epoch: 3 }
  // Failed within the same listing: scrolling past does not
  // re-hammer the drive.
  assert.equal(gridThumbNeedsFetch(failed, fp, 3), false)
  // Listing refreshed since the failure: retry (network back /
  // re-authorized), and each further refresh retries again
  // until it loads.
  assert.equal(gridThumbNeedsFetch(failed, fp, 4), true)
  assert.equal(gridThumbNeedsFetch({ ...failed, epoch: 4 }, fp, 4), false)
  assert.equal(gridThumbNeedsFetch({ ...failed, epoch: 4 }, fp, 5), true)
  // Failed placeholder for a since-replaced file: fetch the
  // new version even without a refresh epoch bump.
  assert.equal(gridThumbNeedsFetch(failed, replaced, 3), true)
})
