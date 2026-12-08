// SPDX-License-Identifier: MIT
// musicShared — the shared bits of the M1 music player
// (v0.62.0, music-player-design §6/§7, mockup v4): the per-track
// theme colour, the designed cover (no embedded-cover reading
// in v1 — pure frontend drawing, mockup v4 §①), the animated
// equalizer bars, and the player glyphs. MusicBar, the Now
// Playing page and the queue rows all draw from here so the
// cover and the accent never drift apart.
//
// No fake data lives here: a missing accent falls back to the
// app's real brand green, a missing title to the file name
// (extension stripped), a missing artist/album to nothing —
// never an invented name.
import { useEffect, useState } from 'react'
import type { CSSProperties } from 'react'
import { api } from '../api/client'
import type { PlayerState, PlaylistItem } from '../mygo'

/** DEFAULT_ACCENT is the fallback when PlayerState.accent is empty: the app's real brand green, not an invented per-track colour. */
export const DEFAULT_ACCENT = '#56e16c'

/** accentOf returns the track's theme colour, or '' when the backend sent none. */
export function accentOf(state: PlayerState): string {
  return state.accent && /^#[0-9a-fA-F]{6}$/.test(state.accent) ? state.accent : ''
}

/** hexA turns #rrggbb into rgba() with the given alpha. Invalid input falls back to the brand green. */
export function hexA(hex: string, a: number): string {
  const m = /^#([0-9a-fA-F]{6})$/.exec(hex)
  if (!m) return `rgba(86, 225, 108, ${a})`
  const r = parseInt(m[1].slice(0, 2), 16)
  const g = parseInt(m[1].slice(2, 4), 16)
  const b = parseInt(m[1].slice(4, 6), 16)
  return `rgba(${r}, ${g}, ${b}, ${a})`
}

function shade(hex: string, f: number): string {
  // f < 0 mixes toward black, f > 0 toward white. The gradient
  // stops are derived from the one real accent, never a second
  // invented colour.
  const m = /^#([0-9a-fA-F]{6})$/.exec(hex)
  const base = m ? m[1] : '56e16c'
  const ch = (i: number) => {
    const v = parseInt(base.slice(i, i + 2), 16)
    const t = f < 0 ? 0 : 255
    return Math.round(v + (t - v) * Math.abs(f))
      .toString(16)
      .padStart(2, '0')
  }
  return `#${ch(0)}${ch(2)}${ch(4)}`
}

/** coverGradient builds the three-stop cover gradient from the one accent (dark → accent → light). */
export function coverGradient(accent: string): string {
  const acc = accent || DEFAULT_ACCENT
  return `linear-gradient(135deg, ${shade(acc, -0.55)}, ${acc} 55%, ${shade(acc, 0.35)})`
}

/** stripExt drops the file extension ("夜曲.flac" → "夜曲"). */
export function stripExt(name: string): string {
  const i = name.lastIndexOf('.')
  return i > 0 ? name.slice(0, i) : name
}

/** trackTitle is the tag title when present, else the file name without its extension. */
export function trackTitle(state: PlayerState): string {
  const t = state.metadata?.title?.trim()
  return t ? t : stripExt(state.name)
}

/** trackArtistLine is "歌手 · 专辑" with whatever parts exist, or '' when neither tag exists. */
export function trackArtistLine(state: PlayerState): string {
  const artist = state.metadata?.artist?.trim() ?? ''
  const album = state.metadata?.album?.trim() ?? ''
  if (artist && album) return `${artist} · ${album}`
  return artist || album
}

/**
 * playlistItemArtistLine is the same "歌手 · 专辑" line for one
 * queue row, from that item's own backfilled tags (PlaylistItem
 * artist/album, filled when the item has played). Unplayed items
 * keep "" — the row subtitle stays empty, never invented data.
 */
export function playlistItemArtistLine(item: PlaylistItem): string {
  const artist = item.artist?.trim() ?? ''
  const album = item.album?.trim() ?? ''
  if (artist && album) return `${artist} · ${album}`
  return artist || album
}

/** EqualizerBars — the three jumping bars (mockup v4 ④): on the mini cover while playing, on the playing file row, on the playing queue row. */
export function EqualizerBars({ color }: { color?: string }) {
  return (
    <span className="eq" aria-hidden style={color ? { color } : undefined}>
      <i />
      <i />
      <i />
    </span>
  )
}

// ---- Player glyphs (mockup v4 inline SVGs; icons.tsx has no prev/next/volume variants) ----

export function IconPlayFill({ size = 15 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 16 16" fill="currentColor" aria-hidden>
      <path d="M4 2.5v11l9-5.5z" />
    </svg>
  )
}

export function IconPauseFill({ size = 15 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 16 16" fill="currentColor" aria-hidden>
      <rect x="3.5" y="2.5" width="3.4" height="11" rx="1" />
      <rect x="9.1" y="2.5" width="3.4" height="11" rx="1" />
    </svg>
  )
}

export function IconPrevFill({ size = 20 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 16 16" fill="currentColor" aria-hidden>
      <path d="M3 2.5h2v11H3zM13 2.5v11L5.5 8z" />
    </svg>
  )
}

export function IconNextFill({ size = 20 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 16 16" fill="currentColor" aria-hidden>
      <path d="M11 2.5h2v11h-2zM3 2.5v11l7.5-5.5z" />
    </svg>
  )
}

export function IconVolume({ size = 16, level }: { size?: number; level: 'mute' | 'low' | 'high' }) {
  return (
    <svg width={size} height={size} viewBox="0 0 16 16" fill="currentColor" aria-hidden>
      <path d="M2 6v4h3l4 3.5v-11L5 6z" />
      {level === 'mute' ? (
        <path d="M11 6l4 4m0-4l-4 4" stroke="currentColor" strokeWidth="1.4" fill="none" strokeLinecap="round" />
      ) : level === 'low' ? (
        <path d="M11 5.5a3.5 3.5 0 0 1 0 5" stroke="currentColor" strokeWidth="1.4" fill="none" strokeLinecap="round" />
      ) : (
        <path
          d="M10.5 5a3.5 3.5 0 0 1 0 6M12.5 3.2a6 6 0 0 1 0 9.6"
          stroke="currentColor"
          strokeWidth="1.4"
          fill="none"
          strokeLinecap="round"
        />
      )}
    </svg>
  )
}

export function IconLyrics({ size = 16 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 16 16" fill="currentColor" aria-hidden>
      <path d="M2 3h12v1.6H2zM2 6.4h12v1.6H2zM2 9.8h12v1.6H2zM2 13.2h7v1.6H2z" />
    </svg>
  )
}

export function IconQueue({ size = 16 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 16 16" fill="currentColor" aria-hidden>
      <circle cx="3.4" cy="4" r="1.4" />
      <circle cx="3.4" cy="8" r="1.4" />
      <circle cx="3.4" cy="12" r="1.4" />
      <path d="M6.5 3.4h7v1.4h-7zM6.5 7.4h7v1.4h-7zM6.5 11.4h7v1.4h-7z" />
    </svg>
  )
}

// ---- Embedded cover (v0.72.9) ----
// One shared fetch per track: the preview pane, mini bar and
// Now Playing page all ask through this cache, and the backend
// caches too, so a track's head is read at most once. '' means
// no embedded picture (or not loaded yet) — placeholder shows.
const coverCache = new Map<string, Promise<string>>()

export function useAudioCover(mountID: string, ref: string): string {
  const [url, setUrl] = useState('')
  useEffect(() => {
    setUrl('')
    if (!mountID || !ref) return
    const key = `${mountID}\x00${ref}`
    let pending = coverCache.get(key)
    if (!pending) {
      pending = api.audioCover(mountID, ref).catch(() => '')
      coverCache.set(key, pending)
    }
    let cancelled = false
    void pending.then((u) => {
      if (!cancelled) setUrl(u)
    })
    return () => {
      cancelled = true
    }
  }, [mountID, ref])
  return url
}

// ---- Designed cover (mockup v4 §①) ----
// v1 draws the cover, it does not read one: accent gradient +
// big title + artist/album排版 + noise + gloss + vinyl rings.
// No grey note icon, no invented picture.

/** DesignCoverMini is the 40px cover for the mini bar and the queue rows. */
export function DesignCoverMini({
  title,
  accent,
  playing,
  onClick,
  label,
  coverUrl,
}: {
  title: string
  accent: string
  playing?: boolean
  onClick?: () => void
  label?: string
  coverUrl?: string
}) {
  const inner = (
    <>
      {coverUrl ? (
        <img src={coverUrl} alt="" aria-hidden style={{ width: '100%', height: '100%', objectFit: 'cover', display: 'block' }} />
      ) : (
        <span aria-hidden>{title.charAt(0) || '♪'}</span>
      )}
      {playing && (
        <span className="music-cover-eq" aria-hidden>
          <EqualizerBars color="#fff" />
        </span>
      )}
    </>
  )
  const style: CSSProperties = { background: coverGradient(accent) }
  if (onClick) {
    return (
      <button type="button" className="music-cover-mini" style={style} onClick={onClick} title={label ?? '打开播放页'} aria-label={label ?? '打开播放页'}>
        {inner}
      </button>
    )
  }
  return (
    <span className="music-cover-mini" style={style} aria-hidden>
      {inner}
    </span>
  )
}

/** DesignCoverBig is the large cover on the Now Playing page's left page. */
export function DesignCoverBig({ title, artist, album, accent, coverUrl }: { title: string; artist: string; album: string; accent: string; coverUrl?: string }) {
  const size = title.length > 20 ? 26 : title.length > 10 ? 32 : 42
  if (coverUrl) {
    return (
      <div className="music-cover-big">
        <img src={coverUrl} alt="" aria-hidden style={{ width: '100%', height: '100%', objectFit: 'cover', display: 'block' }} />
      </div>
    )
  }
  return (
    <div className="music-cover-big" style={{ background: coverGradient(accent) }}>
      <span className="music-cover-vin" aria-hidden />
      <span className="music-cover-title" style={{ fontSize: size }}>
        {title}
      </span>
      {artist && <span className="music-cover-artist">{artist}</span>}
      {album && <span className="music-cover-album">{album}</span>}
      <span className="music-cover-noise" aria-hidden />
      <span className="music-cover-gloss" aria-hidden />
    </div>
  )
}
