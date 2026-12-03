// SPDX-License-Identifier: MIT
// visualizerDraw — the canvas drawing for the music
// visualizer and the VU player style (v0.62.0 M2,
// music-player-design §7.2/§9.4, mockup v4 ⑥⑦). Pure
// functions over the polled VisualizerState: no data is ever
// invented here — when the state is stale or the sidecar is
// down, the caller draws nothing (an empty dark frame), never
// fake bars.
//
// The four pictures share one smoothing layer: the backend
// hands over raw normalized bands (0–1) at ~30 fps, and the
// bars ease toward them (fast attack, slow release) with
// peak caps that fall slowly, exactly like the mockup's
// tickAudio/drawSpectrum. The VU needles are smoothed the
// same way (mockup drawVU: attack 0.5, release 0.08, peak
// hold decay 0.004/frame).

export type VuSkin = 'amber' | 'blue' | 'silver'

export interface VizLevels {
  leftRms: number
  rightRms: number
  peak: number
}

/** VU_SKINS is the mockup's three skins (drawVU): warm amber, deep-blue night window, reel-to-reel silver. */
export const VU_SKINS: Record<VuSkin, { bg: string; arc: string; needle: string; lamp: string }> = {
  amber: { bg: '#2a1e0e', arc: '#ffcf7a', needle: '#ffd98a', lamp: '#ff5a3c' },
  blue: { bg: '#101d30', arc: '#8cc0ff', needle: '#bcd8ff', lamp: '#5ac8ff' },
  silver: { bg: '#262628', arc: '#e8e8e8', needle: '#ffffff', lamp: '#ff5a3c' },
}

/** vuValue maps an RMS level in dB to 0–1 on the VU arc: 0 VU sits at the reference, −20 dB at the left end, +3 dB at the right end (mockup scale marks −20/−10/−7/−5/−3/0/+3). The reference is the backend's auto value — the loudest RMS of this track — so 0 VU follows the song's own loudness. */
export function vuValue(rmsDb: number, refDb: number): number {
  const ref = Number.isFinite(refDb) ? refDb : -20
  const v = (rmsDb - (ref - 20)) / 23
  return Math.max(0, Math.min(1, v))
}

/** shadeHex mixes a #rrggbb colour toward black (f < 0) or white (f > 0); the aurora's second colour is derived from the one real accent, never invented. */
export function shadeHex(hex: string, f: number): string {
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

/** fitCanvas sizes a canvas to its CSS box at device pixel ratio and returns the 2d context plus pixel size (mockup setupCanvas). */
export function fitCanvas(c: HTMLCanvasElement): { ctx: CanvasRenderingContext2D; w: number; h: number } | null {
  const r = c.getBoundingClientRect()
  const dpr = window.devicePixelRatio || 1
  const w = Math.max(50, Math.round(r.width * dpr))
  const h = Math.max(50, Math.round(r.height * dpr))
  if (c.width !== w || c.height !== h) {
    c.width = w
    c.height = h
  }
  const ctx = c.getContext('2d')
  return ctx ? { ctx, w, h } : null
}

function rr(ctx: CanvasRenderingContext2D, x: number, y: number, w: number, h: number, r: number) {
  ctx.beginPath()
  if (typeof ctx.roundRect === 'function') ctx.roundRect(x, y, w, h, r)
  else ctx.rect(x, y, w, h)
}

/** SpectrumSmoother eases the 64 raw bands toward their targets (attack 0.3/frame) and lets the peak caps fall slowly (0.006/frame) — the mockup's tickAudio behaviour. When paused, the bars decay to a floor instead of freezing mid-air. */
export class SpectrumSmoother {
  bins = new Float32Array(64)
  peaks = new Float32Array(64)

  update(target: readonly number[], playing: boolean) {
    for (let i = 0; i < 64; i++) {
      const t = playing ? Math.max(0, Math.min(1, target[i] ?? 0)) : 0.04
      this.bins[i] += (t - this.bins[i]) * 0.3
      this.peaks[i] = Math.max(this.bins[i], this.peaks[i] - 0.006)
    }
  }

  /** avg is the mean bar height: the aurora's amplitude and the ring's pulse. */
  avg(): number {
    let s = 0
    for (let i = 0; i < 64; i++) s += this.bins[i]
    return s / 64
  }
}

/** VuNeedles smooths the two VU needles (fast attack, slow release) and holds the red peak tick (mockup drawVU). */
export class VuNeedles {
  level: [number, number] = [0, 0]
  peakHold: [number, number] = [0, 0]

  update(l: number, r: number): { level: [number, number]; peakHold: [number, number] } {
    const targets: [number, number] = [l, r]
    for (let m = 0; m < 2; m++) {
      const t = targets[m]
      this.level[m] += (t - this.level[m]) * (t > this.level[m] ? 0.5 : 0.08)
      this.peakHold[m] = Math.max(this.level[m], this.peakHold[m] - 0.004)
    }
    return { level: this.level, peakHold: this.peakHold }
  }
}

/** drawSpectrum paints 64 rounded gradient bars plus the slowly falling white peak caps (mockup v4 ⑦: roundRect + gradient, colour = the track accent). */
export function drawSpectrum(
  ctx: CanvasRenderingContext2D,
  w: number,
  h: number,
  bins: Float32Array,
  peaks: Float32Array,
  color: string,
) {
  const n = 64
  const gap = w / n
  const bw = Math.max(2, gap * 0.62)
  const g = ctx.createLinearGradient(0, h, 0, 0)
  g.addColorStop(0, color)
  g.addColorStop(1, '#ffffff')
  for (let i = 0; i < n; i++) {
    const b = bins[i]
    const x = i * gap + (gap - bw) / 2
    const bh = Math.max(2, b * h * 0.92)
    ctx.fillStyle = g
    ctx.globalAlpha = 0.92
    rr(ctx, x, h - bh, bw, bh, Math.min(3, bw / 2))
    ctx.fill()
    ctx.globalAlpha = 1
    ctx.fillStyle = '#fff'
    ctx.fillRect(x, h - Math.max(2, peaks[i] * h * 0.92) - 4, bw, 3)
  }
}

/** drawRing paints the cover as a glowing disc (accent radial gradient + first letter) with 48 light bars around it that jump with the music (mockup drawRing). */
export function drawRing(
  ctx: CanvasRenderingContext2D,
  w: number,
  h: number,
  bins: Float32Array,
  color: string,
  titleChar: string,
) {
  const cx = w / 2
  const cy = h / 2
  const R = Math.min(w, h) * 0.21
  ctx.save()
  ctx.shadowColor = color
  ctx.shadowBlur = 26
  const g = ctx.createRadialGradient(cx, cy, R * 0.2, cx, cy, R)
  g.addColorStop(0, '#fff')
  g.addColorStop(1, color)
  ctx.beginPath()
  ctx.arc(cx, cy, R, 0, Math.PI * 2)
  ctx.fillStyle = g
  ctx.fill()
  ctx.restore()
  ctx.beginPath()
  ctx.arc(cx, cy, R * 0.55, 0, Math.PI * 2)
  ctx.fillStyle = 'rgba(0,0,0,.35)'
  ctx.fill()
  ctx.beginPath()
  ctx.arc(cx, cy, R + 2, 0, Math.PI * 2)
  ctx.strokeStyle = 'rgba(255,255,255,.25)'
  ctx.lineWidth = 1
  ctx.stroke()
  ctx.fillStyle = '#fff'
  ctx.font = `bold ${Math.round(R * 0.5)}px sans-serif`
  ctx.textAlign = 'center'
  ctx.textBaseline = 'middle'
  ctx.fillText(titleChar || '♪', cx, cy + R * 0.04)
  for (let i = 0; i < 48; i++) {
    const a = (i / 48) * Math.PI * 2
    const b = bins[Math.floor((i / 48) * 64)]
    const len = R * 0.18 + b * R * 0.9
    const x1 = cx + Math.cos(a) * (R + 6)
    const y1 = cy + Math.sin(a) * (R + 6)
    ctx.strokeStyle = color
    ctx.globalAlpha = 0.85
    ctx.lineWidth = 4
    ctx.lineCap = 'round'
    ctx.beginPath()
    ctx.moveTo(x1, y1)
    ctx.lineTo(cx + Math.cos(a) * (R + 6 + len), cy + Math.sin(a) * (R + 6 + len))
    ctx.stroke()
  }
  ctx.globalAlpha = 1
}

/** drawAurora paints the three drifting colour waves (mockup drawAurora): the first two follow the track accent, the third is a fixed teal, all breathing with the average level. */
export function drawAurora(
  ctx: CanvasRenderingContext2D,
  w: number,
  h: number,
  now: number,
  accent: string,
  level: number,
) {
  const t = now / 1000
  const lvl = level
  ctx.fillStyle = '#050510'
  ctx.fillRect(0, 0, w, h)
  for (let s = 0; s < 40; s++) {
    const sx = (s * 97.3) % w
    const sy = (s * 57.7) % (h * 0.5)
    ctx.globalAlpha = 0.25 + 0.35 * Math.abs(Math.sin(t * 0.8 + s))
    ctx.fillStyle = '#fff'
    ctx.fillRect(sx, sy, 1.6, 1.6)
  }
  ctx.globalAlpha = 1
  const c2 = shadeHex(accent, 0.35)
  const layers: Array<[string, number, number, number]> = [
    [accent, 0.42, 1.0, 0.0],
    [c2, 0.32, 1.7, 1.3],
    ['#34d399', 0.26, 2.4, 2.6],
  ]
  for (const [col, alpha, k, ph] of layers) {
    ctx.beginPath()
    ctx.moveTo(0, h)
    for (let x = 0; x <= w; x += 8) {
      const y = h * 0.42 + Math.sin((x / w) * Math.PI * 2 * k + t * 0.7 + ph) * h * 0.1 * (0.5 + lvl) + Math.sin((x / w) * Math.PI * 6 + t * 1.3) * h * 0.03
      ctx.lineTo(x, y)
    }
    ctx.lineTo(w, h)
    ctx.closePath()
    ctx.fillStyle = col
    ctx.globalAlpha = alpha
    ctx.fill()
  }
  ctx.globalAlpha = 1
  ctx.beginPath()
  ctx.moveTo(0, h * 0.86)
  for (let x2 = 0; x2 <= w; x2 += 8) ctx.lineTo(x2, h * 0.86 + Math.sin((x2 / w) * Math.PI * 4 + t) * 4)
  ctx.lineTo(w, h)
  ctx.lineTo(0, h)
  ctx.closePath()
  ctx.fillStyle = '#0a0a18'
  ctx.fill()
}

/**
 * drawVU paints the dual-channel needle meter (mockup drawVU ⑥):
 * arc + tick marks + scale numbers (−20…+3) + red zone + needle
 * + red peak-hold tick + PEAK lamp + L/R + VU labels. Font sizes
 * scale with the meter radius so the panel stays legible at any
 * canvas size. level/peakHold are 0–1 needle positions (already
 * smoothed by VuNeedles); peakLamp lights when the needle is
 * past 0.85 — near the track's own reference.
 */
export function drawVU(
  ctx: CanvasRenderingContext2D,
  w: number,
  h: number,
  skin: VuSkin,
  level: [number, number],
  peakHold: [number, number],
) {
  const s = VU_SKINS[skin] ?? VU_SKINS.amber
  ctx.fillStyle = s.bg
  ctx.fillRect(0, 0, w, h)
  const mw = w / 2
  const marks: Array<[number, string]> = [
    [0, '-20'],
    [0.25, '-10'],
    [0.45, '-7'],
    [0.6, '-5'],
    [0.72, '-3'],
    [0.85, '0'],
    [1, '+3'],
  ]
  for (let m = 0; m < 2; m++) {
    const cx = mw * m + mw / 2
    const cy = h * 0.88
    const R = Math.min(mw * 0.76, h * 0.72)
    const lvl = Math.max(0.05, Math.min(1, level[m]))
    const a0 = Math.PI * 1.15
    const span = Math.PI * 0.7
    ctx.beginPath()
    ctx.arc(cx, cy, R, a0, a0 + span)
    ctx.strokeStyle = s.arc
    ctx.lineWidth = 2
    ctx.stroke()
    ctx.beginPath()
    ctx.arc(cx, cy, R * 0.82, a0, a0 + span)
    ctx.strokeStyle = 'rgba(255,255,255,.22)'
    ctx.lineWidth = 1
    ctx.stroke()
    for (let i = 0; i <= 10; i++) {
      const a = a0 + (i / 10) * span
      ctx.beginPath()
      ctx.moveTo(cx + Math.cos(a) * R * 0.86, cy + Math.sin(a) * R * 0.86)
      ctx.lineTo(cx + Math.cos(a) * R * 0.98, cy + Math.sin(a) * R * 0.98)
      ctx.strokeStyle = i >= 8 ? '#ff5a3c' : s.arc
      ctx.lineWidth = i % 5 === 0 ? 2 : 1
      ctx.stroke()
    }
    ctx.fillStyle = 'rgba(255,255,255,.7)'
    ctx.font = `${Math.max(8, R * 0.11)}px sans-serif`
    ctx.textAlign = 'center'
    ctx.textBaseline = 'middle'
    for (const [pos, label] of marks) {
      const ma = a0 + pos * span
      ctx.fillText(label, cx + Math.cos(ma) * R * 0.68, cy + Math.sin(ma) * R * 0.68)
    }
    const na = a0 + lvl * span
    ctx.beginPath()
    ctx.moveTo(cx, cy)
    ctx.lineTo(cx + Math.cos(na) * R * 0.95, cy + Math.sin(na) * R * 0.95)
    ctx.strokeStyle = s.needle
    ctx.lineWidth = 2.5
    ctx.stroke()
    const pa = a0 + Math.max(0.05, Math.min(1, peakHold[m])) * span
    ctx.beginPath()
    ctx.moveTo(cx + Math.cos(pa) * R * 0.9, cy + Math.sin(pa) * R * 0.9)
    ctx.lineTo(cx + Math.cos(pa) * R * 0.98, cy + Math.sin(pa) * R * 0.98)
    ctx.strokeStyle = '#ff5a3c'
    ctx.lineWidth = 2
    ctx.stroke()
    ctx.beginPath()
    ctx.arc(cx, cy, 5, 0, Math.PI * 2)
    ctx.fillStyle = '#111'
    ctx.fill()
    ctx.beginPath()
    ctx.arc(cx + mw * 0.34, cy - R * 0.62, 4, 0, Math.PI * 2)
    ctx.fillStyle = lvl > 0.85 ? s.lamp : 'rgba(255,255,255,.18)'
    ctx.fill()
    ctx.fillStyle = 'rgba(255,255,255,.55)'
    ctx.font = `${Math.max(7, R * 0.09)}px sans-serif`
    ctx.fillText('PEAK', cx + mw * 0.34, cy - R * 0.62 + 12)
    ctx.fillStyle = 'rgba(255,255,255,.75)'
    ctx.font = `bold ${Math.max(9, R * 0.13)}px sans-serif`
    ctx.fillText(m === 0 ? 'L' : 'R', cx, cy - R * 0.42)
    ctx.fillStyle = 'rgba(255,255,255,.45)'
    ctx.font = `${Math.max(7, R * 0.09)}px sans-serif`
    ctx.fillText('VU', cx, cy - R * 0.28)
  }
}
