// SPDX-License-Identifier: MIT
// VisualizerView — the full-screen visualizer inside the Now
// Playing page (v0.62.0 M2, music-player-design §9.4, mockup
// v4 ②). The picture fills the page; four live previews sit
// at the bottom (each one really drawing, tap to switch); the
// control bar (track / prev / play / next / progress / close)
// hides 4 seconds after the last mouse move and comes back on
// a tap. The track name, progress, transport and close share
// the Now Playing page's session state — this view draws, it
// does not own playback.
//
// No data is ever invented here: when the sidecar is down or
// the samples go stale, the canvas holds a dark frame and the
// hint line says so — never fake bars. The sidecar lifecycle
// (start/stop + 100ms poll) lives in NowPlayingPage; this
// view only receives the latest VizData.
import { useEffect, useRef, useState } from 'react'
import type { PlayerState, VisualizerState } from '../mygo'
import { formatClockSecs } from '../lib/format'
import { IconNextFill, IconPauseFill, IconPlayFill, IconPrevFill } from './musicShared'
import {
  SpectrumSmoother,
  VuNeedles,
  drawAurora,
  drawRing,
  drawSpectrum,
  drawVU,
  fitCanvas,
  vuValue,
  type VuSkin,
} from './visualizerDraw'

export type VizStyle = 'spectrum' | 'ring' | 'aurora' | 'vu'

export const VIZ_STYLES: Array<{ id: VizStyle; name: string; sub: string }> = [
  { id: 'spectrum', name: '频谱柱', sub: '64 段 · 峰值回落' },
  { id: 'ring', name: '封面环', sub: '光柱绕封面' },
  { id: 'aurora', name: '极光', sub: '随主题色走' },
  { id: 'vu', name: 'VU 表', sub: '双声道指针' },
]

/** DATA_STALE_MS is how old a sample may be before the picture freezes: the 100ms poll plus jitter, with room for a slow frame. */
const DATA_STALE_MS = 800

export default function VisualizerView({
  state,
  accent,
  title,
  artistLine,
  vizData,
  vizError,
  onRetry,
  vuSkin,
  onClose,
  onTogglePlay,
  onPrev,
  onNext,
  onSeek,
}: {
  state: PlayerState
  accent: string
  title: string
  artistLine: string
  /** Latest polled visualizer data (null = no poll yet). */
  vizData: VisualizerState | null
  /** Start-time failure (no ffmpeg, …): shown in place of a frozen picture. */
  vizError: string | null
  onRetry: () => void
  vuSkin: VuSkin
  onClose: () => void
  onTogglePlay: () => void
  onPrev: () => void
  onNext: () => void
  onSeek: (sec: number) => void
}) {
  const [style, setStyle] = useState<VizStyle>('spectrum')
  const [controlsHidden, setControlsHidden] = useState(false)
  const mainRef = useRef<HTMLCanvasElement | null>(null)
  const previewRefs = useRef<Array<HTMLCanvasElement | null>>([])
  const dataRef = useRef<VisualizerState | null>(vizData)
  const stateRef = useRef(state)
  dataRef.current = vizData
  stateRef.current = state
  const smootherRef = useRef(new SpectrumSmoother())
  const needlesRef = useRef(new VuNeedles())
  const idleTimer = useRef<number | null>(null)

  const resetIdle = () => {
    setControlsHidden(false)
    if (idleTimer.current !== null) window.clearTimeout(idleTimer.current)
    idleTimer.current = window.setTimeout(() => setControlsHidden(true), 4000)
  }
  useEffect(() => {
    resetIdle()
    return () => {
      if (idleTimer.current !== null) window.clearTimeout(idleTimer.current)
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  // The draw loop: one rAF drives the main canvas and the
  // four previews from the same latest data. Freshness is
  // checked per frame — stale data draws a dark frame, never
  // a replay of old bars.
  useEffect(() => {
    let raf = 0
    const frame = (now: number) => {
      raf = requestAnimationFrame(frame)
      const data = dataRef.current
      const st = stateRef.current
      const fresh = !!data && data.running && Date.now() - data.updatedAt < DATA_STALE_MS
      const target = fresh ? data.spectrum : new Array<number>(64).fill(0)
      smootherRef.current.update(target, fresh && st.playing)
      const sm = smootherRef.current
      const drawOne = (
        c: HTMLCanvasElement | null,
        id: VizStyle,
      ) => {
        if (!c) return
        const fit = fitCanvas(c)
        if (!fit) return
        const { ctx, w, h } = fit
        ctx.clearRect(0, 0, w, h)
        ctx.fillStyle = '#050508'
        ctx.fillRect(0, 0, w, h)
        if (!fresh) return
        if (id === 'spectrum') drawSpectrum(ctx, w, h, sm.bins, sm.peaks, accent)
        else if (id === 'ring') drawRing(ctx, w, h, sm.bins, accent, title.charAt(0))
        else if (id === 'aurora') drawAurora(ctx, w, h, now, accent, sm.avg())
        else if (id === 'vu') {
          const lv = vuValue(data.levels.leftRms, data.referenceDb)
          const rv = vuValue(data.levels.rightRms, data.referenceDb)
          const n = needlesRef.current.update(lv, rv)
          drawVU(ctx, w, h, vuSkin, n.level, n.peakHold)
        }
      }
      drawOne(mainRef.current, style)
      VIZ_STYLES.forEach((vs, i) => drawOne(previewRefs.current[i] ?? null, vs.id))
    }
    raf = requestAnimationFrame(frame)
    return () => cancelAnimationFrame(raf)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [style, accent, title, vuSkin])

  const pos = state.position
  const pct = state.duration > 0 ? Math.min(100, Math.max(0, (pos / state.duration) * 100)) : 0
  const dead = vizError !== null || (vizData !== null && !vizData.running)
  const deadReason = vizError ?? vizData?.error ?? '可视化已停止'

  return (
    <div className="music-viz" role="dialog" aria-label={`可视化 · ${title}`} onMouseMove={resetIdle} onClick={resetIdle}>
      <canvas className="music-viz-main" ref={mainRef} aria-hidden />
      <div className="music-viz-hint" aria-live="polite">
        {dead ? deadReason : '控制 4 秒后自动隐藏 · 点画面呼出'}
      </div>
      {dead && (
        <div className="music-viz-dead">
          <p>{deadReason}</p>
          <p className="muted">音乐继续播放。{vizError ? '装好 ffmpeg 后点重试。' : ''}</p>
          {vizError && (
            <button type="button" className="btn" onClick={onRetry}>
              重试
            </button>
          )}
        </div>
      )}
      <div className={`music-viz-ctl${controlsHidden ? ' faded' : ''}`}>
        <div className="music-viz-top">
          <span className="music-viz-track">
            <b>{title}</b>
            {artistLine && <span>{artistLine}</span>}
          </span>
          <button type="button" className="music-viz-btn" aria-label="上一首" onClick={onPrev}>
            <IconPrevFill size={18} />
          </button>
          <button
            type="button"
            className="music-viz-btn play"
            aria-label={state.playing ? '暂停' : '播放'}
            style={{ background: accent }}
            onClick={onTogglePlay}
          >
            {state.playing ? <IconPauseFill size={20} /> : <IconPlayFill size={20} />}
          </button>
          <button type="button" className="music-viz-btn" aria-label="下一首" onClick={onNext}>
            <IconNextFill size={18} />
          </button>
          <button type="button" className="music-viz-btn" aria-label="退出可视化" onClick={onClose}>
            ✕
          </button>
        </div>
        <div
          className="music-viz-prog"
          role="slider"
          aria-label="播放进度"
          aria-valuemin={0}
          aria-valuemax={Math.round(state.duration)}
          aria-valuenow={Math.round(pos)}
          onClick={(e) => {
            const r = e.currentTarget.getBoundingClientRect()
            if (state.duration > 0) onSeek((state.duration * (e.clientX - r.left)) / r.width)
          }}
        >
          <i style={{ width: `${pct}%`, background: accent }} />
        </div>
        <div className="music-viz-times">
          <span>{formatClockSecs(pos)}</span>
          <span>{formatClockSecs(state.duration)}</span>
        </div>
      </div>
      <div className="music-viz-strip" role="tablist" aria-label="可视化样式">
        {VIZ_STYLES.map((vs, i) => (
          <button
            key={vs.id}
            type="button"
            role="tab"
            aria-selected={style === vs.id}
            className={`music-viz-preview${style === vs.id ? ' on' : ''}`}
            onClick={() => setStyle(vs.id)}
          >
            <canvas
              ref={(el) => {
                previewRefs.current[i] = el
              }}
              width={106}
              height={52}
              aria-hidden
            />
            <span>{vs.name}</span>
            <small>{vs.sub}</small>
          </button>
        ))}
      </div>
    </div>
  )
}
