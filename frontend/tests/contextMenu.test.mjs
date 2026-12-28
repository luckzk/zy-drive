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
  playInPlayer: noop,
  playAudio: noop,
  download: noop,
  copyTo: noop,
  moveTo: noop,
  rename: noop,
  toggleFavorite: noop,
  remove: noop,
  reveal: noop,
  openWithApp: noop,
  details: noop,
  versions: noop,
}

const labels = (items) => items.filter((it) => it !== 'sep').map((it) => it.label)

const base = {
  favorite: false,
  canRename: true,
  canDelete: true,
  supportsVersions: true,
  canPlayInPlayer: false,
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

test('single video file: builtin player item sits directly after preview', () => {
  const items = buildFileContextMenuItems({
    ...base,
    canPlayInPlayer: true,
    targets: [{ ref: '/a.mkv', name: 'a.mkv', isDir: false }],
  })
  const got = labels(items)
  assert.ok(got.includes('用内置播放器播放'), `menu lacks 用内置播放器播放: ${got.join(' / ')}`)
  assert.equal(got.indexOf('用内置播放器播放'), got.indexOf('预览') + 1)
  assert.equal(got.indexOf('下载'), got.indexOf('用内置播放器播放') + 1)
})

test('builtin player item invokes playInPlayer, not another action', () => {
  let called = ''
  const items = buildFileContextMenuItems({
    ...base,
    canPlayInPlayer: true,
    targets: [{ ref: '/a.mkv', name: 'a.mkv', isDir: false }],
    actions: { ...actions, playInPlayer: () => { called = 'play' }, preview: () => { called = 'preview' } },
  })
  const play = items.find((it) => it !== 'sep' && it.label === '用内置播放器播放')
  assert.ok(play && play !== 'sep')
  play.onClick()
  assert.equal(called, 'play')
})

test('no builtin player item for non-video files, folders or multi-select', () => {
  const cases = [
    { canPlayInPlayer: false, targets: [{ ref: '/a.mkv', name: 'a.mkv', isDir: false }] },
    { canPlayInPlayer: true, targets: [{ ref: '/dir', name: 'dir', isDir: true }] },
    {
      canPlayInPlayer: true,
      targets: [
        { ref: '/a.mkv', name: 'a.mkv', isDir: false },
        { ref: '/b.mkv', name: 'b.mkv', isDir: false },
      ],
    },
  ]
  for (const c of cases) {
    const got = labels(buildFileContextMenuItems({ ...base, ...c }))
    assert.ok(!got.includes('用内置播放器播放'), `menu has 用内置播放器播放 for ${JSON.stringify(c.targets)}: ${got.join(' / ')}`)
  }
})

// v0.62.0 (M1): audio files get the plain "播放" entry in the
// same slot as the video entry (directly after 预览), wired to
// playAudio, never to the video action.
test('single audio file: 播放 item sits directly after preview', () => {
  const items = buildFileContextMenuItems({
    ...base,
    canPlayAudio: true,
    targets: [{ ref: '/a.flac', name: 'a.flac', isDir: false }],
  })
  const got = labels(items)
  assert.ok(got.includes('播放'), `menu lacks 播放: ${got.join(' / ')}`)
  assert.equal(got.indexOf('播放'), got.indexOf('预览') + 1)
  assert.equal(got.indexOf('下载'), got.indexOf('播放') + 1)
  assert.ok(!got.includes('用内置播放器播放'), `audio menu has the video entry: ${got.join(' / ')}`)
})

test('audio 播放 item invokes playAudio, not playInPlayer', () => {
  let called = ''
  const items = buildFileContextMenuItems({
    ...base,
    canPlayAudio: true,
    targets: [{ ref: '/a.flac', name: 'a.flac', isDir: false }],
    actions: { ...actions, playAudio: () => { called = 'audio' }, playInPlayer: () => { called = 'video' } },
  })
  const play = items.find((it) => it !== 'sep' && it.label === '播放')
  assert.ok(play && play !== 'sep')
  play.onClick()
  assert.equal(called, 'audio')
})

test('no 播放 item without canPlayAudio or without a playAudio action', () => {
  const cases = [
    { canPlayAudio: false, targets: [{ ref: '/a.flac', name: 'a.flac', isDir: false }] },
    { canPlayAudio: true, targets: [{ ref: '/dir', name: 'dir', isDir: true }] },
    { canPlayAudio: true, targets: [{ ref: '/a.flac', name: 'a.flac', isDir: false }], actions: { ...actions, playAudio: undefined } },
  ]
  for (const c of cases) {
    const got = labels(buildFileContextMenuItems({ ...base, ...c }))
    assert.ok(!got.includes('播放'), `menu has 播放 for ${JSON.stringify(c.targets)}: ${got.join(' / ')}`)
  }
})

// v0.67.0 (Phase 7): family→personal transfer — single target
// only, directly after "移动到…", only when the caller found a
// sibling personal mount (canTransferToPersonal + action).
test('single target with sibling personal mount: 转存到个人云… sits directly after 移动到…', () => {
  const items = buildFileContextMenuItems({
    ...base,
    targets: [{ ref: '/a.pdf', name: 'a.pdf', isDir: false }],
    canTransferToPersonal: true,
    actions: { ...actions, transferToPersonal: noop },
  })
  const got = labels(items)
  assert.ok(got.includes('转存到个人云…'), `menu lacks 转存到个人云…: ${got.join(' / ')}`)
  assert.equal(got.indexOf('转存到个人云…'), got.indexOf('移动到…') + 1)
})

test('no 转存到个人云… without the flag, without the action, or on multi-select', () => {
  const cases = [
    { canTransferToPersonal: false, targets: [{ ref: '/a.pdf', name: 'a.pdf', isDir: false }], actions: { ...actions, transferToPersonal: noop } },
    { canTransferToPersonal: true, targets: [{ ref: '/a.pdf', name: 'a.pdf', isDir: false }] },
    {
      canTransferToPersonal: true,
      targets: [
        { ref: '/a.pdf', name: 'a.pdf', isDir: false },
        { ref: '/b.pdf', name: 'b.pdf', isDir: false },
      ],
      actions: { ...actions, transferToPersonal: noop },
    },
  ]
  for (const c of cases) {
    const got = labels(buildFileContextMenuItems({ ...base, ...c }))
    assert.ok(!got.includes('转存到个人云…'), `menu has 转存到个人云… for ${JSON.stringify(c.targets)}: ${got.join(' / ')}`)
  }
})

test('转存到个人云… invokes transferToPersonal, not another action', () => {
  let called = 0
  const items = buildFileContextMenuItems({
    ...base,
    targets: [{ ref: '/a.pdf', name: 'a.pdf', isDir: false }],
    canTransferToPersonal: true,
    actions: { ...actions, transferToPersonal: () => { called++ } },
  })
  const item = items.filter((it) => it !== 'sep').find((it) => it.label === '转存到个人云…')
  assert.ok(item, 'menu lacks 转存到个人云…')
  item.onClick()
  assert.equal(called, 1)
})

test('GPG: all-encrypted selection gets enabled 解密下载 after 下载', () => {
  let called = ''
  const items = buildFileContextMenuItems({
    ...base,
    targets: [
      { ref: '/a.txt.gpg', name: 'a.txt.gpg', isDir: false },
      { ref: '/b.pgp', name: 'b.pgp', isDir: false },
    ],
    actions: { ...actions, decryptDownload: () => { called = 'decrypt' } },
  })
  const got = labels(items)
  assert.equal(got.indexOf('解密下载'), got.indexOf('下载') + 1)
  const item = items.find((it) => it !== 'sep' && it.label === '解密下载')
  assert.ok(item && item !== 'sep' && !item.disabled)
  item.onClick()
  assert.equal(called, 'decrypt')
})

test('GPG: mixed selection gets disabled 解密下载 with a reason', () => {
  const items = buildFileContextMenuItems({
    ...base,
    targets: [
      { ref: '/a.txt.gpg', name: 'a.txt.gpg', isDir: false },
      { ref: '/b.txt', name: 'b.txt', isDir: false },
    ],
    actions: { ...actions, decryptDownload: noop },
  })
  const item = items.find((it) => it !== 'sep' && it.label === '解密下载')
  assert.ok(item && item !== 'sep' && item.disabled && item.hint)
})

test('GPG: no encrypted file, no 解密下载 item', () => {
  const items = buildFileContextMenuItems({
    ...base,
    targets: [{ ref: '/a.txt', name: 'a.txt', isDir: false }],
    actions: { ...actions, decryptDownload: noop },
  })
  assert.ok(!labels(items).includes('解密下载'))
})

test('vault file: open-with items disabled with reason (v0.71.0)', () => {
  const items = buildFileContextMenuItems({
    ...base,
    canOpenWithApp: false,
    targets: [{ ref: 'a.txt', name: 'a.txt', isDir: false }],
  })
  const sys = items.find((it) => it !== 'sep' && it.label === '用其他应用打开')
  assert.ok(sys, 'menu lacks 用其他应用打开')
  assert.equal(sys.disabled, true)
  assert.match(sys.hint, /保险库/)
  const reveal = items.find((it) => it !== 'sep' && it.label === '在 Finder 中显示')
  assert.equal(reveal.disabled, true)
})

test('open-with: document gets app submenu, default marked, pick fires', () => {
  const picked = []
  const apps = [
    { name: 'Pages', path: '/Applications/Pages.app', isDefault: true },
    { name: 'Word', path: '/Applications/Word.app', isDefault: false },
  ]
  const items = buildFileContextMenuItems({
    ...base,
    targets: [{ ref: 'id1', name: 'a.docx', isDir: false }],
    openWithApps: apps,
    actions: { ...actions, openWithApp: (app) => picked.push(app.name) },
  })
  const sub = items.find((it) => it !== 'sep' && it.label === '用其他应用打开')
  assert.ok(sub, 'menu lacks 用其他应用打开')
  assert.deepEqual(sub.children.map((c) => c.label), ['Pages（默认）', 'Word'])
  sub.children[1].onClick()
  assert.deepEqual(picked, ['Word'])
  assert.ok(!labels(items).includes('用系统应用打开'))
})

test('open-with: video never gets the app submenu (player submenu instead)', () => {
  const items = buildFileContextMenuItems({
    ...base,
    targets: [{ ref: 'id1', name: 'movie.mkv', isDir: false }],
    canPlayExternal: true,
    isVideo: true,
    externalPlayers: [{ id: 'infuse', name: 'Infuse' }],
    openWithApps: [{ name: 'VLC', path: '/Applications/VLC.app', isDefault: true }],
    actions: { ...actions, openExternal: noop },
  })
  assert.ok(labels(items).includes('用其他播放器打开'))
  assert.ok(!labels(items).includes('用其他应用打开'))
})

test('open-with: loading and no-app states are disabled items, not missing', () => {
  const loading = buildFileContextMenuItems({
    ...base,
    targets: [{ ref: 'id1', name: 'a.docx', isDir: false }],
    openWithApps: null,
  })
  const l = loading.find((it) => it !== 'sep' && it.label === '用其他应用打开')
  assert.ok(l && l.disabled && /正在查找/.test(l.hint))
  const none = buildFileContextMenuItems({
    ...base,
    targets: [{ ref: 'id1', name: 'a.xyz', isDir: false }],
    openWithApps: [],
  })
  const n = none.find((it) => it !== 'sep' && it.label === '用其他应用打开')
  assert.ok(n && n.disabled && /没有找到/.test(n.hint))
})

test('v0.72.10: web open item appears only with label + action', () => {
  const items = buildFileContextMenuItems({
    ...base,
    targets: [{ ref: 'id1', name: 'a.docx', isDir: false }],
    webOpenLabel: '在 Google Drive 中打开',
    actions: { ...actions, webOpen: noop },
  })
  assert.ok(labels(items).includes('在 Google Drive 中打开'))
  const without = buildFileContextMenuItems({
    ...base,
    targets: [{ ref: 'id1', name: 'a.docx', isDir: false }],
  })
  assert.ok(!labels(without).some((l) => l.includes('中打开')))
})

test('v0.72.10: not-downloadable single file gets disabled download with hint', () => {
  const items = buildFileContextMenuItems({
    ...base,
    targets: [{ ref: '/a.pdf', name: 'a.pdf', isDir: false, notDownloadable: true }],
  })
  const dl = items.find((it) => it !== 'sep' && it.label === '下载')
  assert.equal(dl.disabled, true)
  assert.match(dl.hint, /不可下载/)
  const multi = buildFileContextMenuItems({
    ...base,
    targets: [
      { ref: '/a.pdf', name: 'a.pdf', isDir: false, notDownloadable: true },
      { ref: '/b.pdf', name: 'b.pdf', isDir: false },
    ],
  })
  const dlMulti = multi.find((it) => it !== 'sep' && it.label === '下载')
  assert.notEqual(dlMulti.disabled, true)
})

test('external players: submenu lists installed players, QuickTime gated by format', () => {
  const players = [
    { id: 'movist-pro', name: 'Movist Pro' },
    { id: 'infuse', name: 'Infuse' },
    { id: 'quicktime', name: 'QuickTime Player' },
  ]
  const picked = []
  const mkv = buildFileContextMenuItems({
    ...base,
    targets: [{ ref: 'id1', name: 'movie.mkv', isDir: false }],
    canPlayInPlayer: true,
    externalPlayers: players,
    actions: { ...actions, openExternal: (id) => picked.push(id) },
  })
  const sub = mkv.find((it) => it !== 'sep' && it.label === '用其他播放器打开')
  assert.ok(sub, 'menu lacks 用其他播放器打开')
  assert.deepEqual(sub.children.map((c) => c.label), ['Movist Pro', 'Infuse'])
  sub.children[1].onClick()
  assert.deepEqual(picked, ['infuse'])
  const mov = buildFileContextMenuItems({
    ...base,
    targets: [{ ref: 'id1', name: 'movie.mov', isDir: false }],
    canPlayInPlayer: true,
    externalPlayers: players,
    actions: { ...actions, openExternal: noop },
  })
  const subMov = mov.find((it) => it !== 'sep' && it.label === '用其他播放器打开')
  assert.deepEqual(subMov.children.map((c) => c.label), ['Movist Pro', 'Infuse', 'QuickTime Player'])
})

test('external players: no submenu for vault files or when none installed', () => {
  const players = [{ id: 'infuse', name: 'Infuse' }]
  const vault = buildFileContextMenuItems({
    ...base,
    targets: [{ ref: 'id1', name: 'movie.mkv', isDir: false }],
    canPlayInPlayer: true,
    canOpenWithApp: false,
    externalPlayers: players,
    actions: { ...actions, openExternal: noop },
  })
  assert.ok(!labels(vault).includes('用其他播放器打开'))
  const none = buildFileContextMenuItems({
    ...base,
    targets: [{ ref: 'id1', name: 'movie.mkv', isDir: false }],
    canPlayInPlayer: true,
    externalPlayers: [],
    actions: { ...actions, openExternal: noop },
  })
  assert.ok(!labels(none).includes('用其他播放器打开'))
})

test('external players: detection in flight shows disabled 检测中 entry, not missing', () => {
  const items = buildFileContextMenuItems({
    ...base,
    targets: [{ ref: 'id1', name: 'movie.m2ts', isDir: false }],
    canPlayInPlayer: true,
    externalPlayers: [],
    externalPlayersReady: false,
    actions: { ...actions, openExternal: noop },
  })
  const entry = items.find((it) => it !== 'sep' && it.label === '用其他播放器打开')
  assert.ok(entry, 'menu lacks 用其他播放器打开 while detecting')
  assert.equal(entry.disabled, true)
  assert.match(entry.hint, /检测/)
  assert.equal(entry.children, undefined)
})

test('external players: m2ts submenu without QuickTime', () => {
  const players = [
    { id: 'infuse', name: 'Infuse' },
    { id: 'quicktime', name: 'QuickTime Player' },
  ]
  for (const name of ['movie.m2ts', 'movie.mpg', 'movie.mpeg', 'movie.3gp', 'movie.vob']) {
    const items = buildFileContextMenuItems({
      ...base,
      targets: [{ ref: 'id1', name, isDir: false }],
      canPlayInPlayer: true,
      externalPlayers: players,
      externalPlayersReady: true,
      actions: { ...actions, openExternal: noop },
    })
    const sub = items.find((it) => it !== 'sep' && it.label === '用其他播放器打开')
    assert.ok(sub, `${name} lacks 用其他播放器打开`)
    assert.deepEqual(sub.children.map((c) => c.label), ['Infuse'], name)
  }
})

test('builtin entry hidden for normal video, kept for vault video', () => {
  const normal = buildFileContextMenuItems({
    ...base,
    targets: [{ ref: 'id1', name: 'movie.mkv', isDir: false }],
    canPlayInPlayer: false,
    canPlayExternal: true,
    externalPlayers: [{ id: 'infuse', name: 'Infuse' }],
    externalPlayersReady: true,
    actions: { ...actions, openExternal: noop },
  })
  assert.ok(!labels(normal).includes('用内置播放器播放'))
  assert.ok(labels(normal).includes('用其他播放器打开'))
  const vault = buildFileContextMenuItems({
    ...base,
    targets: [{ ref: 'id1', name: 'movie.mkv', isDir: false }],
    canPlayInPlayer: true,
    canPlayExternal: false,
    canOpenWithApp: false,
    externalPlayers: [{ id: 'infuse', name: 'Infuse' }],
    externalPlayersReady: true,
    actions: { ...actions, openExternal: noop },
  })
  assert.ok(labels(vault).includes('用内置播放器播放'))
  assert.ok(!labels(vault).includes('用其他播放器打开'))
})

test('openCoversPreview: 打开/预览去重，只剩打开（画廊口径）', () => {
  const items = buildFileContextMenuItems({
    ...base,
    targets: [{ ref: '/a.jpg', name: 'a.jpg', isDir: false }],
    openCoversPreview: true,
  })
  const got = labels(items)
  assert.ok(got.includes('打开'), `menu lacks 打开: ${got.join(' / ')}`)
  assert.ok(!got.includes('预览'), `menu still has duplicate 预览: ${got.join(' / ')}`)
})
