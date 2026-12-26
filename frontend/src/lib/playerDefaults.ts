// SPDX-License-Identifier: MIT
// playerDefaults — pure decision for "open this video" once the
// default-player setting AND installed-player detection are both
// known. Callers must await readiness before deciding (v0.73.23
// audit: half-loaded state misreported / silently previewed).
//
// v0.73.24: the builtin mpv player is hidden for normal drives.
// A set+detected default wins; unset (or set but not detected)
// uses the first detected external player that can open the
// format; builtin is only the fallback when no external player
// can (none installed, or only QuickTime facing mkv) and for
// vault files, whose plaintext must not leave the app.
import { quickTimeCanPlay } from './videoExt.ts'

export interface PlayerChoice {
  id: string
  name: string
}

export type VideoOpenDecision =
  | { kind: 'external'; player: PlayerChoice; note?: string }
  | { kind: 'builtin'; reason: 'vault' | 'no-external' | 'quicktime-format'; playerName?: string }

const KNOWN_NAMES: Record<string, string> = {
  'movist-pro': 'Movist Pro', infuse: 'Infuse', iina: 'IINA', vlc: 'VLC', quicktime: 'QuickTime Player',
}

export function decideVideoOpen(opts: {
  /** '' = unset (legacy builtin value, treated as unset). */
  defaultPlayer: string
  players: PlayerChoice[]
  isVault: boolean
  fileName: string
}): VideoOpenDecision {
  const { defaultPlayer, players, isVault, fileName } = opts
  if (isVault) return { kind: 'builtin', reason: 'vault' }
  const canPlay = (pl: PlayerChoice) => pl.id !== 'quicktime' || quickTimeCanPlay(fileName)
  const chosen = defaultPlayer ? players.find((pl) => pl.id === defaultPlayer) : undefined
  if (chosen && canPlay(chosen)) return { kind: 'external', player: chosen }
  const first = players.find(canPlay)
  if (first) {
    const note = chosen
      ? `QuickTime Player 打不开这个格式，已改用 ${first.name} 播放。`
      : defaultPlayer
        ? `默认播放器 ${KNOWN_NAMES[defaultPlayer] ?? defaultPlayer} 没有检测到，已改用 ${first.name} 播放。`
        : undefined
    return { kind: 'external', player: first, note }
  }
  if (players.length > 0) return { kind: 'builtin', reason: 'quicktime-format' }
  return { kind: 'builtin', reason: 'no-external' }
}
