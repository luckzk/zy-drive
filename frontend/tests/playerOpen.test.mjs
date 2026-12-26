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
  assert.equal(toastAutoDismisses('error'), false)
  assert.equal(toastHoverPauses('error'), false)
  assert.equal(toastAutoDismisses('ok'), true)
  assert.equal(toastHoverPauses('ok'), true)
  assert.equal(toastAutoDismisses(undefined), true)
})

const players = [
  { id: 'infuse', name: 'Infuse' },
  { id: 'quicktime', name: 'QuickTime Player' },
]

test('decideVideoOpen: no default -> preview', () => {
  assert.deepEqual(
    decideVideoOpen({ defaultPlayer: '', players, isVault: false, fileName: 'a.mkv' }),
    { kind: 'preview' },
  )
})

test('decideVideoOpen: detected default -> external (incl. new formats)', () => {
  for (const name of ['a.mkv', 'a.m2ts', 'a.mpg', 'a.mpeg', 'a.3gp', 'a.vob']) {
    const d = decideVideoOpen({ defaultPlayer: 'infuse', players, isVault: false, fileName: name })
    assert.equal(d.kind, 'external', name)
    assert.equal(d.player.id, 'infuse', name)
  }
})

test('decideVideoOpen: default not in detected list -> builtin + named reason', () => {
  const d = decideVideoOpen({ defaultPlayer: 'movist-pro', players, isVault: false, fileName: 'a.mkv' })
  assert.deepEqual(d, { kind: 'builtin', reason: 'not-detected', playerName: 'Movist Pro' })
})

test('decideVideoOpen: QuickTime default + mkv/m2ts -> builtin; + mov -> external', () => {
  for (const name of ['a.mkv', 'a.m2ts', 'a.vob']) {
    assert.deepEqual(
      decideVideoOpen({ defaultPlayer: 'quicktime', players, isVault: false, fileName: name }),
      { kind: 'builtin', reason: 'quicktime-format' },
      name,
    )
  }
  assert.equal(
    decideVideoOpen({ defaultPlayer: 'quicktime', players, isVault: false, fileName: 'a.mov' }).kind,
    'external',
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
