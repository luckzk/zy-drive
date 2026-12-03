// SPDX-License-Identifier: MIT
// LyricsView — the lyrics tab of the Now Playing page's right
// page (v0.62.0 M1, music-player-design §7.3, mockup v4 ⑤).
// Lines come from PlayerLyrics, already parsed ([{timeSec,
// text}]); the view only syncs and scrolls. Current line is
// enlarged + bold, the list fades top and bottom (mask), and
// the current line auto-scrolls to the middle as playback
// advances. Clicking a line seeks to it. No lyrics file means
// the empty state ("没有找到歌词文件") — never an invented line.
// lines === null while the fetch is still in flight.
import { useEffect, useRef } from 'react'
import type { LyricLine } from '../mygo'

export default function LyricsView({
  lines,
  position,
  onSeek,
}: {
  lines: LyricLine[] | null
  position: number
  onSeek: (seconds: number) => void
}) {
  const current = lines === null ? -1 : (() => {
    let cur = -1
    for (let i = 0; i < lines.length; i++) {
      if (lines[i].timeSec <= position + 0.5) cur = i
    }
    return cur
  })()
  const currentRef = useRef(-1)
  const listRef = useRef<HTMLDivElement>(null)

  // Follow the song: when the current line changes, bring it to
  // the middle. Position only moves while playing, so a paused
  // manual scroll is never yanked back.
  useEffect(() => {
    if (current !== currentRef.current) {
      currentRef.current = current
      if (current >= 0) {
        listRef.current?.querySelector(`[data-ln="${current}"]`)?.scrollIntoView({ block: 'center', behavior: 'smooth' })
      }
    }
  }, [current])

  if (lines === null) {
    return <div className="music-lyrics" aria-label="歌词" />
  }
  if (lines.length === 0) {
    return (
      <div className="music-lyrics-empty">
        <p>没有找到歌词文件</p>
        <p className="muted">把同名 .lrc 文件放在同一目录即可。</p>
      </div>
    )
  }
  return (
    <div className="music-lyrics" ref={listRef} aria-label="歌词">
      {lines.map((ln, i) => (
        <div
          key={`${ln.timeSec}-${i}`}
          data-ln={i}
          className={`music-lyric-line${i === current ? ' on' : ''}`}
          onClick={() => onSeek(ln.timeSec)}
          title="跳到这一行"
        >
          {ln.text}
        </div>
      ))}
    </div>
  )
}
