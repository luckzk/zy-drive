// SPDX-License-Identifier: MIT
// ContinueWatching — the "继续观看" / "继续听" sections above
// the file list (v0.60.0 video, v0.62.0 M1 audio split,
// mpv-player-design §7.4, prototype v4 ①). One row per
// in-progress file: extension badge, name, "看到 12:34 / 共
// 2:35:10" (video) or "听到 1:23 / 共 3:47" (audio), green
// progress bar. Clicking a row resumes from the saved position
// (the parent owns the api call behind onPlay — PlayerPlayAt
// for both kinds). The split is by extension only: the backend
// does not tag rows with a kind, and WatchList returns video
// and audio mixed (design §7.4). An empty list renders nothing
// at all — no empty-state copy, the sections simply are not
// there. Either section renders only when it has rows.
import type { PlayerWatchItem } from '../mygo'
import { formatClockSecs } from '../lib/format'
import { extOf, isAudioFile } from './previewShared'

function WatchRows({
  items,
  verb,
  onPlay,
}: {
  items: PlayerWatchItem[]
  verb: '看到' | '听到'
  onPlay: (item: PlayerWatchItem) => void
}) {
  return (
    <div className="continue-watching-list">
      {items.map((item) => {
        const pct = item.duration > 0 ? Math.min(100, Math.max(0, (item.position / item.duration) * 100)) : 0
        const ext = extOf(item.name)
        return (
          <div
            key={`${item.mountId}:${item.ref}`}
            className="continue-watching-item"
            role="button"
            tabIndex={0}
            onClick={() => onPlay(item)}
            onKeyDown={(e) => {
              if (e.key === 'Enter' || e.key === ' ') {
                e.preventDefault()
                onPlay(item)
              }
            }}
          >
            <span className="continue-watching-badge" aria-hidden>
              {ext ? ext.toUpperCase() : verb === '听到' ? '音频' : '视频'}
            </span>
            <span className="continue-watching-name">
              <b>{item.name}</b>
              <span>
                {verb} {formatClockSecs(item.position)} / 共 {formatClockSecs(item.duration)}
              </span>
            </span>
            <span className="continue-watching-progress" aria-hidden>
              <i style={{ width: `${pct}%` }} />
            </span>
          </div>
        )
      })}
    </div>
  )
}

export default function ContinueWatching({
  items,
  onPlay,
}: {
  items: PlayerWatchItem[]
  onPlay: (item: PlayerWatchItem) => void
}) {
  if (items.length === 0) return null
  const audio = items.filter((it) => isAudioFile(it.name))
  const video = items.filter((it) => !isAudioFile(it.name))
  return (
    <>
      {video.length > 0 && (
        <section className="continue-watching" aria-label="继续观看">
          <h4 className="continue-watching-title">继续观看</h4>
          <WatchRows items={video} verb="看到" onPlay={onPlay} />
        </section>
      )}
      {audio.length > 0 && (
        <section className="continue-watching" aria-label="继续听">
          <h4 className="continue-watching-title">继续听</h4>
          <WatchRows items={audio} verb="听到" onPlay={onPlay} />
        </section>
      )}
    </>
  )
}
