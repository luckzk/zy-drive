// SPDX-License-Identifier: MIT
// MusicBar — the mini player strip at the bottom of the ZyDrive
// browse page (v0.62.0 M1, music-player-design §7.1, mockup v4
// ①). Only while a kind=audio session is alive, mutually
// exclusive with NowPlayingBar (video): App renders exactly one
// of the two. Apple Music arrangement in one row: prev / play /
// next ｜ mini design cover (equalizer bars while playing) /
// title · artist ｜ time ｜ lyrics / queue ｜ expand (⤢) ｜
// volume slider + percent + mute. A thin progress line on top
// (click to seek). Cover / title / ⤢ open the Now Playing page;
// lyrics / queue open it on the matching tab. All controls call
// the player binds directly; a failed call toasts the backend's
// own reason, never a fake state.
import { useCallback } from 'react'
import type { PlayerState } from '../rpc'
import { api, friendlyError } from '../api/client'
import { formatClockSecs } from '../lib/format'
import {
  DEFAULT_ACCENT,
  DesignCoverMini,
  IconLyrics,
  IconNextFill,
  IconPauseFill,
  IconPlayFill,
  IconPrevFill,
  IconQueue,
  IconVolume,
  accentOf,
  hexA,
  trackArtistLine,
  trackTitle,
  useAudioCover,
} from './musicShared'
import type { ToastTone } from './Toasts'

export type PlayerPageTab = 'lyrics' | 'queue'

export default function MusicBar({
  state,
  onExpand,
  onToast,
}: {
  state: PlayerState
  onExpand: (tab: PlayerPageTab) => void
  onToast?: (message: string, tone?: ToastTone) => void
}) {
  const acc = accentOf(state) || DEFAULT_ACCENT
  const coverUrl = useAudioCover(state.mountId, state.ref)
  const title = trackTitle(state)
  const artistLine = trackArtistLine(state)
  const pct = state.duration > 0 ? Math.min(100, Math.max(0, (state.position / state.duration) * 100)) : 0
  const vol = Math.round(state.volume)
  const muted = state.muted || vol === 0

  const fail = useCallback(
    (e: unknown) => {
      onToast?.(`「${title}」播放控制失败：${friendlyError(e)}`, 'error')
    },
    [onToast, title],
  )
  const togglePlay = () => {
    void (state.playing ? api.playerPause() : api.playerResume()).catch(fail)
  }
  const seekTo = (frac: number) => {
    if (state.duration <= 0) return
    void api.playerSeek(Math.max(0, Math.min(state.duration, frac * state.duration))).catch(fail)
  }
  const setVolume = (v: number) => {
    void api
      .playerSetVolume(v)
      .then(() => {
        if (v > 0 && state.muted) return api.playerSetMuted(false)
      })
      .catch(fail)
  }

  return (
    <div className="music-bar" role="status" aria-label={`正在播放 ${title}`}>
      <div
        className="music-bar-prog"
        role="slider"
        aria-label="播放进度"
        aria-valuemin={0}
        aria-valuemax={Math.round(state.duration)}
        aria-valuenow={Math.round(state.position)}
        onClick={(e) => {
          const r = e.currentTarget.getBoundingClientRect()
          if (r.width > 0) seekTo((e.clientX - r.left) / r.width)
        }}
      >
        <i style={{ width: `${pct}%`, background: acc }} />
      </div>
      <div className="music-bar-row">
        <button type="button" className="music-bar-btn" aria-label="上一首" onClick={() => void api.playerPrev().catch(fail)}>
          <IconPrevFill />
        </button>
        <button
          type="button"
          className="music-bar-play"
          aria-label={state.playing ? '暂停' : '播放'}
          style={{ background: acc, boxShadow: `0 4px 14px ${hexA(acc, 0.45)}` }}
          onClick={togglePlay}
        >
          {state.playing ? <IconPauseFill /> : <IconPlayFill />}
        </button>
        <button type="button" className="music-bar-btn" aria-label="下一首" onClick={() => void api.playerNext().catch(fail)}>
          <IconNextFill />
        </button>
        <DesignCoverMini title={title} accent={acc} coverUrl={coverUrl} playing={state.playing} onClick={() => onExpand('lyrics')} label="打开播放页" />
        <span className="music-bar-info" onClick={() => onExpand('lyrics')}>
          <b>{title}</b>
          {artistLine && <span>{artistLine}</span>}
        </span>
        <span className="music-bar-time">
          {formatClockSecs(state.position)} / {formatClockSecs(state.duration)}
        </span>
        <button type="button" className="music-bar-btn" aria-label="歌词" title="歌词" onClick={() => onExpand('lyrics')}>
          <IconLyrics />
        </button>
        <button type="button" className="music-bar-btn" aria-label="待播清单" title="待播清单" onClick={() => onExpand('queue')}>
          <IconQueue />
        </button>
        <button type="button" className="music-bar-btn" aria-label="打开播放页" title="打开播放页" onClick={() => onExpand('lyrics')}>
          ⤢
        </button>
        <span className="music-bar-vol">
          <button
            type="button"
            className="music-bar-btn"
            style={{ width: 28, height: 28 }}
            aria-label={muted ? '取消静音' : '静音'}
            onClick={() => void api.playerSetMuted(!state.muted).catch(fail)}
          >
            <IconVolume level={muted ? 'mute' : vol < 50 ? 'low' : 'high'} />
          </button>
          <input
            type="range"
            min={0}
            max={100}
            value={muted ? 0 : vol}
            aria-label="音量"
            onChange={(e) => setVolume(Number(e.target.value))}
          />
          <span className="music-bar-vol-txt">{muted ? 0 : vol}%</span>
        </span>
      </div>
    </div>
  )
}
