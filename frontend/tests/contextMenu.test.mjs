// Regression tests for src/lib/contextMenu.ts (v0.32.0: the
// "收藏/取消收藏" right-click item — the demo-phase probe never
// managed to click it, so the menu construction is a pure
// function and its labels + order are asserted here).
// Run: node --test frontend/tests/contextMenu.test.mjs
// (No vitest/jest in this repo; Node 24 runs the .ts helper via
// type stripping. This file lives outside src/ so tsc -b and the
// vite build ignore it.)
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { buildFileContextMenuItems } from '../src/lib/contextMenu.ts'

const noop = () => {}
const actions = {
  open: noop,
  preview: noop,
  download: noop,
  copyTo: noop,
  moveTo: noop,
  rename: noop,
  toggleFavorite: noop,
  remove: noop,
  reveal: noop,
  systemOpen: noop,
  details: noop,
  versions: noop,
}

const labels = (items) => items.filter((it) => it !== 'sep').map((it) => it.label)

const base = {
  favorite: false,
  canRename: true,
  canDelete: true,
  supportsVersions: true,
  revealLabel: '在 Finder 中显示',
  actions,
}

test('single file: favorite item sits between rename and delete', () => {
  const items = buildFileContextMenuItems({
    ...base,
    targets: [{ ref: '/a.pdf', name: 'a.pdf', isDir: false }],
  })
  const got = labels(items)
  assert.ok(got.includes('收藏'), `menu lacks 收藏: ${got.join(' / ')}`)
  assert.equal(got.indexOf('收藏'), got.indexOf('重命名') + 1)
  assert.equal(got.indexOf('删除'), got.indexOf('收藏') + 1)
})

test('single file already favorited: label flips to 取消收藏, same position', () => {
  const items = buildFileContextMenuItems({
    ...base,
    favorite: true,
    targets: [{ ref: '/a.pdf', name: 'a.pdf', isDir: false }],
  })
  const got = labels(items)
  assert.ok(!got.includes('收藏'), `menu still says 收藏: ${got.join(' / ')}`)
  assert.ok(got.includes('取消收藏'), `menu lacks 取消收藏: ${got.join(' / ')}`)
  assert.equal(got.indexOf('取消收藏'), got.indexOf('重命名') + 1)
  assert.equal(got.indexOf('删除'), got.indexOf('取消收藏') + 1)
})

test('multi-select: no favorite item at all', () => {
  const items = buildFileContextMenuItems({
    ...base,
    targets: [
      { ref: '/a.pdf', name: 'a.pdf', isDir: false },
      { ref: '/b.pdf', name: 'b.pdf', isDir: false },
    ],
  })
  const got = labels(items)
  assert.ok(!got.includes('收藏') && !got.includes('取消收藏'), `multi-select menu has a favorite item: ${got.join(' / ')}`)
  assert.ok(got.includes('删除'))
})

test('favorite item invokes toggleFavorite, not another action', () => {
  let called = ''
  const items = buildFileContextMenuItems({
    ...base,
    targets: [{ ref: '/a.pdf', name: 'a.pdf', isDir: false }],
    actions: { ...actions, toggleFavorite: () => { called = 'favorite' }, remove: () => { called = 'delete' } },
  })
  const fav = items.find((it) => it !== 'sep' && it.label === '收藏')
  assert.ok(fav && fav !== 'sep')
  fav.onClick()
  assert.equal(called, 'favorite')
})
