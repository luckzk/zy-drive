// SPDX-License-Identifier: MIT
// NowPlayingBar — the slim Now Playing strip at the bottom of
// the ZyDrive browse page (v0.60.0, mpv-player-design §10,
// prototype v3 ②号窗口底部). It is a status strip only: a green
// progress line, the playing title + position/duration, a
// "回到视频窗口" button and a "停止" button. It has NO playback
// controls — those live in the mpv window (zy-osc script).
// The parent (App) only renders it while state.active is true
// and owns the api calls behind onBringToFront / onStop.
import type { PlayerState } from '../mygo'
import { formatClockSecs } from '../lib/format'

export default function NowPlayingBar({
  state,
  onBringToFront,
  onStop,
}: {
  state: PlayerState
  onBringToFront: () => void
  onStop: () => void
}) {
  const pct = state.duration > 0 ? Math.min(100, Math.max(0, (state.position / state.duration) * 100)) : 0
  return (
    <div className="now-playing-bar" role="status" aria-label={`正在播放 ${state.name}`}>
      <div className="now-playing-progress" aria-hidden>
        <i style={{ width: `${pct}%` }} />
      </div>
      <div className="now-playing-row">
        <span className="now-playing-dot" aria-hidden />
        <span className="now-playing-text">
          <b>{state.name}</b>
          {' · '}
          {formatClockSecs(state.position)} / {formatClockSecs(state.duration)}
        </span>
        <button type="button" className="btn" onClick={onBringToFront}>
          回到视频窗口
        </button>
        <button type="button" className="btn" onClick={onStop}>
          停止
        </button>
      </div>
    </div>
  )
}
