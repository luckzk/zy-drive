// SPDX-License-Identifier: MIT
// ContinueWatching — the "继续观看" section above the file list
// (v0.60.0, mpv-player-design §9, prototype v3 ②号窗口文件列表
// 上方). One row per in-progress file: extension badge, name,
// "看到 12:34 / 共 2:35:10", green progress bar. Clicking a row
// resumes from the saved position (the parent owns the api call
// behind onPlay). An empty list renders nothing at all — no
// empty-state copy, the section simply is not there.
import type { PlayerWatchItem } from '../mygo'
import { formatClockSecs } from '../lib/format'
import { extOf } from './previewShared'

export default function ContinueWatching({
  items,
  onPlay,
}: {
  items: PlayerWatchItem[]
  onPlay: (item: PlayerWatchItem) => void
}) {
  if (items.length === 0) return null
  return (
    <section className="continue-watching" aria-label="继续观看">
      <h4 className="continue-watching-title">继续观看</h4>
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
                {ext ? ext.toUpperCase() : '视频'}
              </span>
              <span className="continue-watching-name">
                <b>{item.name}</b>
                <span>
                  看到 {formatClockSecs(item.position)} / 共 {formatClockSecs(item.duration)}
                </span>
              </span>
              <span className="continue-watching-progress" aria-hidden>
                <i style={{ width: `${pct}%` }} />
              </span>
            </div>
          )
        })}
      </div>
    </section>
  )
}
