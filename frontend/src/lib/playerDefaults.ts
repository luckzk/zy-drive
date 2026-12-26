// SPDX-License-Identifier: MIT
// playerDefaults — pure decision for "open this video" once the
// default-player setting AND the installed-player detection are
// both known. Callers must await readiness before deciding:
// deciding on half-loaded state (setting arrived, detection
// still in flight) misreported the default as not detected, and
// deciding before either arrived silently opened the preview /
// whole-file download the user opted out of (v0.73.23 audit).
import { quickTimeCanPlay } from './videoExt.ts'

export interface PlayerChoice {
  id: string
  name: string
}

export type VideoOpenDecision =
  | { kind: 'preview' }
  | { kind: 'external'; player: PlayerChoice }
  | { kind: 'builtin'; reason: 'vault' | 'not-detected' | 'quicktime-format'; playerName?: string }

const KNOWN_NAMES: Record<string, string> = {
  'movist-pro': 'Movist Pro', infuse: 'Infuse', iina: 'IINA', vlc: 'VLC', quicktime: 'QuickTime Player',
}

export function decideVideoOpen(opts: {
  /** '' = builtin mpv (no external default set). */
  defaultPlayer: string
  /** Detected installed players (detection finished). */
  players: PlayerChoice[]
  isVault: boolean
  fileName: string
}): VideoOpenDecision {
  const { defaultPlayer, players, isVault, fileName } = opts
  if (!defaultPlayer) return { kind: 'preview' }
  if (isVault) return { kind: 'builtin', reason: 'vault' }
  const player = players.find((pl) => pl.id === defaultPlayer)
  if (!player) {
    return { kind: 'builtin', reason: 'not-detected', playerName: KNOWN_NAMES[defaultPlayer] ?? defaultPlayer }
  }
  if (player.id === 'quicktime' && !quickTimeCanPlay(fileName)) {
    return { kind: 'builtin', reason: 'quicktime-format' }
  }
  return { kind: 'external', player }
}
