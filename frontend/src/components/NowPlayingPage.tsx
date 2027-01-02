// SPDX-License-Identifier: MIT
// NowPlayingPage — the expanded Now Playing page (v0.62.0 M1,
// music-player-design §7.2, mockup v4 ②, minus the M2 parts).
// A view inside the main window (the shell has one window): the
// mini bar's cover/title/⤢ opens it, 收起 closes it back to the
// file list. Two pages: left = big designed cover + title /
// artist · album + like (♥, wired to the real favorites) +
// scrub (hover dot + thicker track, right time toggles
// remaining / total) + prev / play / next + shuffle / loop
// (active = a dot underneath) + volume (icon follows
// mute/quiet/loud) + output-device chip; right = lyrics /
// queue tabs (lyrics = LyricsView, queue = the playlist with
// drag-to-reorder, click to jump, hover × to remove) + the
// output-device button at the bottom.
//
// Deliberately NOT here (M2, not M1): the ✦ visualizer button,
// the ··· menu (VU player style, view album, share), the VU
// table. No button here opens a Toast-only dead end —
// everything drawn is wired to a real bind.
//
// M2 (v0.62.0) adds them: the ✦ button (page head + bottom
// chip) opens VisualizerView; the ··· menu switches the
// player style (standard big cover / VU dual-channel meters);
// "查看专辑 / 分享这首歌" are NOT drawn — neither has a real
// function to wire in v1, and a Toast-only menu item is not
// allowed (design §7.2/§12).
import { useCallback, useEffect, useRef, useState } from 'react'
import type { CSSProperties } from 'react'
import type { LyricLine, PlayerState, VisualizerState } from '../rpc'
import { api, friendlyError } from '../api/client'
import { formatClockSecs } from '../lib/format'
import { IconChevronDown } from './icons'
import { useMenuKeyboard } from './menuKeyboard'
import LyricsView from './LyricsView'
import type { PlayerPageTab } from './MusicBar'
import VisualizerView from './VisualizerView'
import { VuNeedles, drawVU, fitCanvas, vuValue, type VuSkin } from './visualizerDraw'
import {
  DEFAULT_ACCENT,
  DesignCoverBig,
  DesignCoverMini,
  EqualizerBars,
  IconNextFill,
  IconPauseFill,
  IconPlayFill,
  IconPrevFill,
  IconVolume,
  accentOf,
  hexA,
  playlistItemArtistLine,
  trackArtistLine,
  trackTitle,
  useAudioCover,
} from './musicShared'
import type { ToastTone } from './Toasts'

const LOOP_ORDER = ['off', 'all', 'one'] as const

export default function NowPlayingPage({
  state,
  initialTab,
  onClose,
  onToast,
}: {
  state: PlayerState
  initialTab: PlayerPageTab
  onClose: () => void
  onToast?: (message: string, tone?: ToastTone) => void
}) {
  const acc = accentOf(state) || DEFAULT_ACCENT
  const coverUrl = useAudioCover(state.mountId, state.ref)
  const title = trackTitle(state)
  const artistLine = trackArtistLine(state)
  const artist = state.metadata?.artist?.trim() ?? ''
  const album = state.metadata?.album?.trim() ?? ''
  // v0.72.10: 流派 / 曲目号 / 年份（后端标签早已返回，有才显示）。
  const metaLine = [
    state.metadata?.genre?.trim(),
    state.metadata?.track?.trim() ? `第 ${state.metadata.track.trim()} 首` : '',
    state.metadata?.date?.trim(),
  ]
    .filter(Boolean)
    .join(' · ')
  const playlist = state.playlist ?? []
  const posInList = Math.min(Math.max(state.playlistPos, 0), Math.max(playlist.length - 1, 0)) + 1
  const total = playlist.length
  const vol = Math.round(state.volume)
  const muted = state.muted || vol === 0

  const [tab, setTab] = useState<PlayerPageTab>(initialTab)
  const [showRemain, setShowRemain] = useState(true)
  const [scrub, setScrub] = useState<number | null>(null)
  const [liked, setLiked] = useState<boolean | null>(null)
  const [deviceMenu, setDeviceMenu] = useState<'left' | 'right' | null>(null)
  const [lyrics, setLyrics] = useState<LyricLine[] | null>(null)
  const [lyricsKey, setLyricsKey] = useState('')
  const [dragIdx, setDragIdx] = useState<number | null>(null)
  const [dropIdx, setDropIdx] = useState<number | null>(null)
  const justDraggedAt = useRef(0)

  // M2 visualizer + VU player style (design §7.2/§9.4):
  // vizOpen shows VisualizerView over the spread; playerStyle
  // swaps the left cover for the dual-channel VU meters. The
  // sidecar pair runs while either is active (vizNeeded) —
  // never otherwise, so the doubled download only happens
  // while a picture is actually showing.
  const [vizOpen, setVizOpen] = useState(false)
  const [playerStyle, setPlayerStyle] = useState<'standard' | 'vu'>('standard')
  const [vuSkin, setVuSkin] = useState<VuSkin>('amber')
  const [moreMenu, setMoreMenu] = useState(false)
  const deviceMenuKb = useMenuKeyboard(deviceMenu !== null, () => setDeviceMenu(null))
  const moreMenuKb = useMenuKeyboard(moreMenu, () => setMoreMenu(false))
  const [vizData, setVizData] = useState<VisualizerState | null>(null)
  const [vizError, setVizError] = useState<string | null>(null)
  const [vizRetry, setVizRetry] = useState(0)
  const vizDataRef = useRef<VisualizerState | null>(null)
  vizDataRef.current = vizData
  const vuCanvasRef = useRef<HTMLCanvasElement | null>(null)
  const vuNeedlesRef = useRef(new VuNeedles())
  const vizNeeded = vizOpen || playerStyle === 'vu'

  // Sidecar lifecycle + 100ms poll (design §10.1 option (a)):
  // the App's 1s PlayerState poll is far too coarse for a
  // picture, so this page polls PlayerVisualizerState on its
  // own — only while the visualizer or the VU style is open.
  // Start failing (no ffmpeg, …) leaves vizError for the view
  // to show in human words; the poll never starts then, so a
  // dead sidecar never draws fake bars.
  useEffect(() => {
    if (!vizNeeded) return
    let cancelled = false
    let timer: number | null = null
    setVizError(null)
    setVizData(null)
    void api
      .playerVisualizerStart()
      .then(() => {
        if (cancelled) {
          // Flipped off while Start was in flight: stop the
          // pair we just started instead of leaking it.
          void api.playerVisualizerStop().catch(() => undefined)
          return
        }
        timer = window.setInterval(() => {
          void api
            .playerVisualizerState()
            .then((d: VisualizerState) => {
              if (!cancelled) setVizData(d)
            })
            .catch(() => undefined)
        }, 100)
      })
      .catch((e) => {
        if (!cancelled) setVizError(friendlyError(e))
      })
    return () => {
      cancelled = true
      if (timer !== null) window.clearInterval(timer)
      setVizData(null)
      setVizError(null)
      void api.playerVisualizerStop().catch(() => undefined)
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [vizNeeded, vizRetry])

  // VU panel draw loop: one rAF while the VU style is showing
  // (and the visualizer is not covering it — that view draws
  // its own VU). Needles ease toward the live levels; stale
  // or missing data lets them fall to rest, never frozen
  // mid-air on invented values.
  useEffect(() => {
    if (playerStyle !== 'vu' || vizOpen) return
    let raf = 0
    const frame = () => {
      raf = requestAnimationFrame(frame)
      const c = vuCanvasRef.current
      if (!c) return
      const fit = fitCanvas(c)
      if (!fit) return
      const { ctx, w, h } = fit
      const data = vizDataRef.current
      const fresh = !!data && data.running && Date.now() - data.updatedAt < 800
      const lv = fresh ? vuValue(data.levels.leftRms, data.referenceDb) : 0.05
      const rv = fresh ? vuValue(data.levels.rightRms, data.referenceDb) : 0.05
      const n = vuNeedlesRef.current.update(lv, rv)
      drawVU(ctx, w, h, vuSkin, n.level, n.peakHold)
    }
    raf = requestAnimationFrame(frame)
    return () => cancelAnimationFrame(raf)
  }, [playerStyle, vizOpen, vuSkin])

  const fail = useCallback(
    (e: unknown) => {
      onToast?.(`「${title}」播放控制失败：${friendlyError(e)}`, 'error')
    },
    [onToast, title],
  )

  // Esc closes the page (the 收起 button is the visible way);
  // with the visualizer open it closes that first.
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        if (vizOpen) setVizOpen(false)
        else onClose()
      }
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [onClose, vizOpen])

  // Like state is the real favorite, per (mount, ref): read on
  // every track change, toggle through favorite/unfavorite.
  const trackKey = `${state.mountId}:${state.ref}`
  useEffect(() => {
    let cancelled = false
    setLiked(null)
    if (!state.mountId || !state.ref) return
    void api
      .isFavorite(state.mountId, state.ref)
      .then((v) => {
        if (!cancelled) setLiked(v)
      })
      .catch(() => {
        if (!cancelled) setLiked(false)
      })
    return () => {
      cancelled = true
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [trackKey])

  // Lyrics: fetched when the lyrics tab is open, refetched on
  // every track change. An empty array is a real answer ("no
  // .lrc"), shown as the empty state by LyricsView.
  useEffect(() => {
    if (tab !== 'lyrics') return
    const key = trackKey
    if (key === lyricsKey && lyrics !== null) return
    let cancelled = false
    setLyrics(null)
    void api
      .playerLyrics(state.mountId, state.ref)
      .then((ls) => {
        if (cancelled) return
        setLyricsKey(key)
        setLyrics(ls)
      })
      .catch((e) => {
        if (cancelled) return
        // No lyrics (or the lookup failed): the tab shows the
        // empty state, not an error box — a missing .lrc is not
        // a failure, and the backend's own error is toasted
        // once so it is not silently swallowed.
        setLyricsKey(key)
        setLyrics([])
        fail(e)
      })
    return () => {
      cancelled = true
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [tab, trackKey])

  const togglePlay = () => {
    void (state.playing ? api.playerPause() : api.playerResume()).catch(fail)
  }
  const cycleLoop = () => {
    const next = LOOP_ORDER[(LOOP_ORDER.indexOf(state.loop as (typeof LOOP_ORDER)[number]) + 1) % LOOP_ORDER.length] ?? 'off'
    void api.playerSetLoop(next).catch(fail)
  }
  const toggleShuffle = () => {
    void api.playerShuffle(!state.shuffle).catch(fail)
  }
  const setVolume = (v: number) => {
    void api
      .playerSetVolume(v)
      .then(() => {
        if (v > 0 && state.muted) return api.playerSetMuted(false)
      })
      .catch(fail)
  }
  const seekTo = (sec: number) => {
    void api.playerSeek(Math.max(0, Math.min(state.duration, sec))).catch(fail)
  }
  const toggleLike = () => {
    if (!state.mountId || !state.ref || liked === null) return
    const next = !liked
    setLiked(next)
    void (next ? api.favorite(state.mountId, state.ref) : api.unfavorite(state.mountId, state.ref)).catch((e) => {
      setLiked(!next)
      fail(e)
    })
  }
  const currentDeviceLabel = (): string => {
    const d = state.audioDevices?.find((x) => x.id === state.audioDeviceId)
    if (d) return d.label
    if (!state.audioDeviceId || state.audioDeviceId === 'auto') return '系统默认'
    return state.audioDeviceId
  }
  const pickDevice = (id: string) => {
    setDeviceMenu(null)
    void api.playerSetAudioDevice(id).catch(fail)
  }

  const pos = scrub ?? state.position
  const scrubPct = state.duration > 0 ? Math.min(100, Math.max(0, (pos / state.duration) * 100)) : 0
  const scrubBg = `linear-gradient(90deg, ${acc} ${scrubPct}%, rgba(255,255,255,.28) ${scrubPct}%)`

  const deviceMenuEl =
    deviceMenu !== null && (state.audioDevices?.length ?? 0) > 0 ? (
      <div className="music-device-menu" role="menu" aria-label="音频输出" ref={deviceMenuKb.ref} onKeyDown={deviceMenuKb.onKeyDown}>
        <div className="music-device-menu-head">音频输出</div>
        {state.audioDevices.map((d) => (
          <button
            key={d.id}
            type="button"
            role="menuitem"
            className="music-device-menu-item"
            onClick={() => pickDevice(d.id)}
          >
            <span className="music-device-check">{d.id === state.audioDeviceId ? '✓' : ''}</span>
            {d.label}
          </button>
        ))}
      </div>
    ) : null

  const moreMenuEl = moreMenu ? (
    <div className="music-device-menu music-more-menu" role="menu" aria-label="播放器样式" ref={moreMenuKb.ref} onKeyDown={moreMenuKb.onKeyDown}>
      <div className="music-device-menu-head">播放器样式</div>
      <button
        type="button"
        role="menuitem"
        className="music-device-menu-item"
        onClick={() => {
          setPlayerStyle('standard')
          setMoreMenu(false)
        }}
      >
        <span className="music-device-check">{playerStyle === 'standard' ? '✓' : ''}</span>
        标准（大封面）
      </button>
      <button
        type="button"
        role="menuitem"
        className="music-device-menu-item"
        onClick={() => {
          setPlayerStyle('vu')
          setMoreMenu(false)
        }}
      >
        <span className="music-device-check">{playerStyle === 'vu' ? '✓' : ''}</span>
        VU 表（双声道指针表）
      </button>
    </div>
  ) : null

  // VU panel (M2, mockup v4 ⑥): the dual-channel needle
  // meters replace the big cover when the VU player style is
  // on. Three skins; the reference is automatic (the
  // backend's per-track loudest RMS) — there is no manual
  // reference to set, so the caption says so instead of a
  // dead settings item.
  const vuPanelEl = (
    <div className={`music-vu-panel skin-${vuSkin}`}>
      <i className="music-vu-screw tl" aria-hidden />
      <i className="music-vu-screw tr" aria-hidden />
      <i className="music-vu-screw bl" aria-hidden />
      <i className="music-vu-screw br" aria-hidden />
      <div className="music-vu-title">VU 表 · 双声道</div>
      <div className="music-vu-meters">
        <canvas ref={vuCanvasRef} className="music-vu-canvas" aria-label="双声道 VU 表" />
      </div>
      <div className="music-vu-skins" role="group" aria-label="VU 表皮肤">
        {(
          [
            ['amber', '暖光琥珀'],
            ['blue', '深蓝夜窗'],
            ['silver', '开盘银'],
          ] as Array<[VuSkin, string]>
        ).map(([s, label]) => (
          <button key={s} type="button" className={vuSkin === s ? 'on' : ''} onClick={() => setVuSkin(s)}>
            {label}
          </button>
        ))}
      </div>
      <div className="music-vu-ref">参考电平：自动</div>
      <span className="music-vu-gloss" aria-hidden />
    </div>
  )

  if (vizOpen) {
    return (
      <div className="music-page" style={{ '--acc': acc } as CSSProperties} role="dialog" aria-label={`正在播放 ${title}`}>
        <div className="music-page-tint" style={{ background: `radial-gradient(70% 55% at 50% 0%, ${hexA(acc, 0.2)}, transparent 70%)` }} aria-hidden />
        <VisualizerView
          state={state}
          accent={acc}
          title={title}
          artistLine={artistLine}
          vizData={vizData}
          vizError={vizError}
          onRetry={() => setVizRetry((n) => n + 1)}
          vuSkin={vuSkin}
          onClose={() => setVizOpen(false)}
          onTogglePlay={togglePlay}
          onPrev={() => void api.playerPrev().catch(fail)}
          onNext={() => void api.playerNext().catch(fail)}
          onSeek={seekTo}
        />
      </div>
    )
  }

  return (
    <div className="music-page" style={{ '--acc': acc } as CSSProperties} role="dialog" aria-label={`正在播放 ${title}`}>
      <div className="music-page-tint" style={{ background: `radial-gradient(70% 55% at 50% 0%, ${hexA(acc, 0.2)}, transparent 70%)` }} aria-hidden />
      <div className="music-page-body">
        <div className="music-page-left">
          <div className="music-page-head">
            <button type="button" className="music-page-close" onClick={onClose} aria-label="收起播放页">
              <IconChevronDown size={18} />
              收起
            </button>
            <span className="music-page-head-title">
              正在播放{playerStyle === 'vu' ? ' · VU 表' : ''}
              {total > 0 ? ` · 第 ${posInList} 首 / 共 ${total} 首` : ''}
            </span>
            <button type="button" className="music-page-head-btn" onClick={() => setVizOpen(true)} aria-label="音乐可视化" title="音乐可视化">
              ✦
            </button>
            <span style={{ position: 'relative' }}>
              <button
                type="button"
                className="music-page-head-btn"
                onClick={() => setMoreMenu((v) => !v)}
                aria-label="更多"
                aria-haspopup="menu"
                aria-expanded={moreMenu}
                title="更多"
              >
                ···
              </button>
              {moreMenuEl}
            </span>
          </div>
          {playerStyle === 'vu' ? vuPanelEl : <DesignCoverBig title={title} artist={artist} album={album} accent={acc} coverUrl={coverUrl} />}
          <div className="music-page-title">
            <span className="music-page-title-text">
              <b>{title}</b>
              {artistLine && <span>{artistLine}</span>}
              {metaLine && <span>{metaLine}</span>}
            </span>
            <button
              type="button"
              className={`music-like${liked ? ' on' : ''}`}
              aria-label={liked ? '取消喜欢' : '喜欢'}
              aria-pressed={liked ?? false}
              title={liked ? '取消喜欢' : '喜欢'}
              disabled={liked === null}
              onClick={toggleLike}
            >
              {liked ? '♥' : '♡'}
            </button>
          </div>
          <div className="music-scrub">
            <input
              type="range"
              min={0}
              max={Math.max(1, Math.round(state.duration))}
              step={1}
              value={Math.round(pos)}
              aria-label="播放进度"
              style={{ background: scrubBg }}
              onInput={(e) => setScrub(Number((e.target as HTMLInputElement).value))}
              onChange={(e) => {
                const v = Number((e.target as HTMLInputElement).value)
                setScrub(null)
                seekTo(v)
              }}
            />
          </div>
          <div className="music-times">
            <span>{formatClockSecs(pos)}</span>
            <span onClick={() => setShowRemain((v) => !v)} title="点一下切换剩余 / 总时长">
              {showRemain ? `-${formatClockSecs(Math.max(0, state.duration - pos))}` : formatClockSecs(state.duration)}
            </span>
          </div>
          <div className="music-controls">
            <button
              type="button"
              className={`music-ctl-btn small${state.shuffle ? ' on' : ''}`}
              aria-label="随机播放"
              aria-pressed={state.shuffle}
              title="随机播放"
              onClick={toggleShuffle}
            >
              ⇄
            </button>
            <button type="button" className="music-ctl-btn" aria-label="上一首" onClick={() => void api.playerPrev().catch(fail)}>
              <IconPrevFill size={20} />
            </button>
            <button
              type="button"
              className="music-ctl-btn play"
              aria-label={state.playing ? '暂停' : '播放'}
              style={{ background: acc, boxShadow: `0 8px 22px ${hexA(acc, 0.5)}` }}
              onClick={togglePlay}
            >
              {state.playing ? <IconPauseFill size={28} /> : <IconPlayFill size={28} />}
            </button>
            <button type="button" className="music-ctl-btn" aria-label="下一首" onClick={() => void api.playerNext().catch(fail)}>
              <IconNextFill size={20} />
            </button>
            <button
              type="button"
              className={`music-ctl-btn small${state.loop !== 'off' ? ' on' : ''}`}
              aria-label="循环模式"
              title="循环模式"
              onClick={cycleLoop}
            >
              {state.loop === 'one' ? '↻¹' : '↻'}
            </button>
          </div>
          <div className="music-vol-row">
            <span className="music-vol-icon">
              <IconVolume level={muted ? 'mute' : vol < 50 ? 'low' : 'high'} />
            </span>
            <input
              type="range"
              min={0}
              max={100}
              value={muted ? 0 : vol}
              aria-label="音量"
              onChange={(e) => setVolume(Number(e.target.value))}
            />
            <span className="music-vol-txt">{muted ? 0 : vol}%</span>
          </div>
          <div className="music-under-row">
            {(state.audioDevices?.length ?? 0) > 0 && (
              <div style={{ position: 'relative', flex: 1, minWidth: 0 }}>
                <button
                  type="button"
                  className="music-chip-btn"
                  onClick={() => setDeviceMenu(deviceMenu === 'left' ? null : 'left')}
                  aria-haspopup="menu"
                  aria-expanded={deviceMenu === 'left'}
                >
                  输出：{currentDeviceLabel()}
                </button>
                {deviceMenu === 'left' && deviceMenuEl}
              </div>
            )}
            <button type="button" className="music-chip-btn music-viz-chip" onClick={() => setVizOpen(true)}>
              ✦ 可视化
            </button>
          </div>
        </div>

        <div className="music-page-right">
          <div className="music-tabs" role="tablist" aria-label="歌词与待播">
            <button type="button" role="tab" aria-selected={tab === 'lyrics'} className={tab === 'lyrics' ? 'on' : ''} onClick={() => setTab('lyrics')}>
              歌词
            </button>
            <button type="button" role="tab" aria-selected={tab === 'queue'} className={tab === 'queue' ? 'on' : ''} onClick={() => setTab('queue')}>
              待播 ({total})
            </button>
            {tab === 'queue' && (
              <button
                type="button"
                className="music-queue-clear"
                disabled={total <= 1}
                title="清空待播（保留正在播的）"
                onClick={() => void api.playerClearPlaylist().catch(fail)}
              >
                清空
              </button>
            )}
          </div>
          {tab === 'lyrics' ? (
            <LyricsView lines={lyrics} position={state.position} onSeek={seekTo} />
          ) : (
            <div className="music-queue" aria-label="待播清单">
              {playlist.length === 0 && <p className="muted">队列是空的。</p>}
              {playlist.map((item, i) => {
                const isCurrent = i === state.playlistPos
                return (
                  <div
                    key={`${item.ref}-${i}`}
                    className={`music-queue-item${isCurrent ? ' on' : ''}${dragIdx === i ? ' dragging' : ''}${dropIdx === i && dragIdx !== null && dragIdx !== i ? ' drop-before' : ''}`}
                    draggable
                    onClick={() => {
                      if (Date.now() - justDraggedAt.current < 150) return
                      if (isCurrent) return
                      void api.playerPlayIndex(i).catch(fail)
                    }}
                    onDragStart={(e) => {
                      setDragIdx(i)
                      e.dataTransfer.effectAllowed = 'move'
                    }}
                    onDragEnd={() => {
                      justDraggedAt.current = Date.now()
                      setDragIdx(null)
                      setDropIdx(null)
                    }}
                    onDragOver={(e) => {
                      e.preventDefault()
                      if (dragIdx !== null && dragIdx !== i) setDropIdx(i)
                    }}
                    onDragLeave={() => setDropIdx((v) => (v === i ? null : v))}
                    onDrop={(e) => {
                      e.preventDefault()
                      const from = dragIdx
                      setDragIdx(null)
                      setDropIdx(null)
                      if (from === null || from === i) return
                      justDraggedAt.current = Date.now()
                      // Order is owned by mpv: the backend
                      // re-reads the playlist after the move,
                      // the 1s poll brings the new order back.
                      void api.playerMoveInPlaylist(from, i).catch(fail)
                    }}
                  >
                    <span className="music-queue-grip" aria-hidden>
                      ⋮⋮
                    </span>
                    {isCurrent && state.playing ? (
                      <EqualizerBars color={acc} />
                    ) : (
                      <span className="music-queue-idx">{i + 1}</span>
                    )}
                    <DesignCoverMini title={item.name} accent={acc} />
                    <span className="music-queue-name">
                      <b>{item.name}</b>
                      <span>{playlistItemArtistLine(item)}</span>
                    </span>
                    <span className="music-queue-dur">{item.duration > 0 ? formatClockSecs(item.duration) : '—'}</span>
                    {!isCurrent && (
                      <button
                        type="button"
                        className="music-queue-rm"
                        aria-label={`从队列移除 ${item.name}`}
                        title="从队列移除"
                        onClick={(e) => {
                          e.stopPropagation()
                          void api.playerRemoveFromPlaylist(i).catch(fail)
                        }}
                      >
                        ✕
                      </button>
                    )}
                  </div>
                )
              })}
            </div>
          )}
          {(state.audioDevices?.length ?? 0) > 0 && (
            <div className="music-dev-row">
              <div style={{ position: 'relative', width: 'fit-content', maxWidth: '100%' }}>
                <button
                  type="button"
                  className="music-dev-btn"
                  onClick={() => setDeviceMenu(deviceMenu === 'right' ? null : 'right')}
                  aria-haspopup="menu"
                  aria-expanded={deviceMenu === 'right'}
                >
                  <small>音频输出</small>
                  <span>{currentDeviceLabel()} ▾</span>
                </button>
                {deviceMenu === 'right' && deviceMenuEl}
              </div>
            </div>
          )}
        </div>
      </div>
      {/* Clicking anywhere outside an open menu closes it — the device and ··· menus are the floating layers on this page. */}
      {(deviceMenu !== null || moreMenu) && (
        <div
          className="music-menu-scrim"
          aria-hidden
          onClick={() => {
            setDeviceMenu(null)
            setMoreMenu(false)
          }}
        />
      )}
    </div>
  )
}
