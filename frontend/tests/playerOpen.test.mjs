// Regression tests for the v0.73.22 adjacent-surface audit:
// loading-toast hover dismissal, default-player decision on
// ready state, and the m2ts/mpg/mpeg/3gp/vob video set.
// Run: node --test frontend/tests/playerOpen.test.mjs
import { test } from 'node:test'
import assert from 'node:assert/strict'
import { toastAutoDismisses, toastHoverPauses } from '../src/lib/toastTiming.ts'
import { decideVideoOpen } from '../src/lib/playerDefaults.ts'
import { isVideoFileName, quickTimeCanPlay } from '../src/lib/videoExt.ts'

test('loading toast never auto-dismisses and hover does not arm a timer', () => {
  assert.equal(toastAutoDismisses('loading'), false)
  assert.equal(toastHoverPauses('loading'), false)
  // 批4: error toasts auto-dismiss after 8s, hover pauses.
  assert.equal(toastAutoDismisses('error'), true)
  assert.equal(toastHoverPauses('error'), true)
  assert.equal(toastAutoDismisses('ok'), true)
  assert.equal(toastHoverPauses('ok'), true)
  assert.equal(toastAutoDismisses(undefined), true)
})

const players = [
  { id: 'infuse', name: 'Infuse' },
  { id: 'quicktime', name: 'QuickTime Player' },
]

test('decideVideoOpen: no default -> first detected external', () => {
  const d = decideVideoOpen({ defaultPlayer: '', players, isVault: false, fileName: 'a.mkv' })
  assert.equal(d.kind, 'external')
  assert.equal(d.player.id, 'infuse')
  assert.equal(d.note, undefined)
})

test('decideVideoOpen: detected default -> external (incl. new formats)', () => {
  for (const name of ['a.mkv', 'a.m2ts', 'a.mpg', 'a.mpeg', 'a.3gp', 'a.vob']) {
    const d = decideVideoOpen({ defaultPlayer: 'infuse', players, isVault: false, fileName: name })
    assert.equal(d.kind, 'external', name)
    assert.equal(d.player.id, 'infuse', name)
  }
})

test('decideVideoOpen: default not detected -> first external with note, not builtin', () => {
  const d = decideVideoOpen({ defaultPlayer: 'movist-pro', players, isVault: false, fileName: 'a.mkv' })
  assert.equal(d.kind, 'external')
  assert.equal(d.player.id, 'infuse')
  assert.match(d.note, /Movist Pro 没有检测到/)
})

test('decideVideoOpen: QuickTime default + mkv -> other external; only QuickTime -> builtin', () => {
  const d = decideVideoOpen({ defaultPlayer: 'quicktime', players, isVault: false, fileName: 'a.mkv' })
  assert.equal(d.kind, 'external')
  assert.equal(d.player.id, 'infuse')
  assert.deepEqual(
    decideVideoOpen({ defaultPlayer: 'quicktime', players: [players[1]], isVault: false, fileName: 'a.m2ts' }),
    { kind: 'builtin', reason: 'quicktime-format' },
  )
  assert.equal(
    decideVideoOpen({ defaultPlayer: 'quicktime', players, isVault: false, fileName: 'a.mov' }).player.id,
    'quicktime',
  )
})

test('decideVideoOpen: no external installed -> builtin fallback', () => {
  assert.deepEqual(
    decideVideoOpen({ defaultPlayer: '', players: [], isVault: false, fileName: 'a.mkv' }),
    { kind: 'builtin', reason: 'no-external' },
  )
})

test('decideVideoOpen: vault -> builtin regardless of default', () => {
  assert.deepEqual(
    decideVideoOpen({ defaultPlayer: 'infuse', players, isVault: true, fileName: 'a.mkv' }),
    { kind: 'builtin', reason: 'vault' },
  )
})

test('video extension set covers m2ts/mpg/mpeg/3gp/vob, QuickTime gate unchanged', () => {
  for (const name of ['a.m2ts', 'a.MPG', 'a.mpeg', 'a.3gp', 'a.vob', 'a.mkv', 'a.mp4']) {
    assert.equal(isVideoFileName(name), true, name)
  }
  for (const name of ['a.m2ts', 'a.mpg', 'a.mpeg', 'a.3gp', 'a.vob', 'a.mkv']) {
    assert.equal(quickTimeCanPlay(name), false, name)
  }
  assert.equal(isVideoFileName('a.zip'), false)
  assert.equal(quickTimeCanPlay('a.mov'), true)
})
