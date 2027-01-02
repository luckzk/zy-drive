// SPDX-License-Identifier: MIT
// PreviewOverlay — the fullscreen preview overlay (v0.14.0, P1).
//
// The third preview form (after the Inspector glance and the
// system-app tier): a dark overlay covering the whole window,
// per-type viewers, file switching, adaptive toolbar, toggleable
// info panel. Visual language follows the research report
// (§四): dark mask #111111 at 92% + white text + brand green
// #56E16C accents only; overlay fade 150ms, image zoom 200ms,
// base curve cubic-bezier(0.22,1,0.36,1), transform/opacity only.
//
// Shell owns: navigation, keyboard, focus trap, toolbar state,
// download / open-with-app. Viewers (PreviewViewers) own only
// rendering. No share button here: sharing lives in the
// Inspector details (v0.22.0 wired shareLink/revokeShare there);
// the overlay stays a viewer. No comments, no Markup,
// no self-built Office renderer, no sync/transfer panels inside
// the overlay (the transfer capsule stays as-is).
import { useEffect, useRef, useState } from 'react'
import type { Mount, Node } from '../rpc'
import { api, friendlyError, isMpvMissingError } from '../api/client'
import { Skeleton, useClosing } from './motion'
import {
  IconChevronLeft,
  IconChevronRight,
  IconCopyLine,
  IconDownloadLine,
  IconExpand,
  IconInfoLine,
  IconOpenExternal,
  IconPlay,
  IconRotate,
  IconXLine,
  IconZoomIn,
  IconZoomOut,
} from './icons'
import { InspectorBasicInfo, InspectorDetails } from './InspectorInfo'
import { tierOf, usePreviewSource } from './previewShared'
import { DesignCoverBig, stripExt, useAudioCover } from './musicShared'
import type { ToastFn } from './Toasts'
import { openInExternalPlayer, startReveal } from '../lib/openActions'
import OpenWithButton from './OpenWithButton'
import { decideVideoOpen } from '../lib/playerDefaults'
import { isVaultMountId } from '../lib/vault'
import { PlayerStartingPill, usePlayerStarting } from './PlayerStarting'
import { ImageViewer, MediaViewer, PdfViewer, SystemViewer, TextViewer, type PdfApi } from './PreviewViewers'
import ZySelect from './ZySelect'

// Failure panel: reason + Download + open-with-app (+ retry when
// the failure was a fetch, not a broken file). Never a blank area.
function PreviewFail({
  reason,
  onDownload,
  openWith,
  onRetry,
  busy,
}: {
  reason: string
  onDownload: () => void
  /** 用其他应用打开 button (absent for video / vault). */
  openWith?: React.ReactNode
  onRetry?: () => void
  busy: boolean
}) {
  return (
    <div className="preview-fail" onClick={(e) => e.stopPropagation()}>
      <p style={{ margin: 0, fontSize: 15 }}>{reason}</p>
      <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap', justifyContent: 'center' }}>
        {/* v0.53.0：失败面板里主按钮是重试（最可能的操作），
            下载改普通按钮。 */}
        {onRetry && (
          <button className="btn-primary" disabled={busy} onClick={onRetry}>
            重试
          </button>
        )}
        <button className="btn" disabled={busy} onClick={onDownload}>
          下载
        </button>
        {openWith}
      </div>
    </div>
  )
}

const SPEEDS = [0.5, 0.75, 1, 1.25, 1.5, 2]

export default function PreviewOverlay({
  mount,
  fileMounts,
  files,
  index,
  dirRef,
  onNavigate,
  onClose,
  onToast,
  onOpenMpvGuide,
  onPlayerStarted,
  topbarExtra,
  galleryExternalVideo,
  canLoadMore,
  loadingMore,
  onLoadMore,
  navHint,
}: {
  mount: Mount
  /** Gallery cross-drive stream: per-file mount, parallel to
      files. Absent = every file is on `mount` (file list). */
  fileMounts?: (Mount | undefined)[]
  files: Node[]
  index: number
  /** v0.60.0: the directory the file is browsed from (for the
      player's playlist context); "" when unknown. */
  dirRef?: string
  onNavigate: (i: number) => void
  onClose: () => void
  onToast?: ToastFn
  // v0.61.0 (Phase 3): 同 FileBrowser——mpv 未安装的 Toast 带
  // “查看安装指引”，跳到设置页播放器一节。
  onOpenMpvGuide?: () => void
  /** v0.60.0: called after a successful player start so App
      pulls PlayerState at once (Now Playing strip). */
  onPlayerStarted?: () => void
  /** Gallery: source pill + thumbnail-mode pill beside the
      title (design mockup top bar). Absent elsewhere. */
  topbarExtra?: React.ReactNode
  /** Gallery: videos play in the external player, exactly
      like clicking the card — never embedded in the overlay
      (the two paths disagreed: card = external, arrowing
      onto a video in the overlay = embedded <video>).
      Navigating onto a video shows a play panel instead. */
  galleryExternalVideo?: boolean
  /** Gallery: more items exist beyond the loaded page.
      Pressing next at the boundary loads the next page
      instead of silently stopping at the loaded count. */
  canLoadMore?: boolean
  /** Gallery: a boundary page load is in flight — the next
      arrow shows a spinner and ignores repeat presses
      instead of looking dead. */
  loadingMore?: boolean
  onLoadMore?: () => void
  /** Gallery: "已加载 300 / 共 1200" style position hint. */
  navHint?: string
}) {
  const node = files[index]
  // The current file's own mount (gallery streams mix drives;
  // left/right switching must follow the file, not the page).
  const curMount = fileMounts?.[index] ?? mount
  const tier = tierOf(node)
  const [retry, setRetry] = useState(0)
  // v0.62.0 (M1): the audio tier no longer fetches a preview
  // URL for a webview <audio> element — it plays in the music
  // session instead (handlePlayAudio below). 'system' here only
  // means "no fetch": the idle branch below is guarded so the
  // system viewer never renders for audio.
  const galleryVideo = !!galleryExternalVideo && (tier === 'video' || tier === 'video-unplayable')
  const source = usePreviewSource(
    curMount.id, node.ref,
    tier === 'audio' || galleryVideo ? 'system' : tier, retry,
  )
  const coverUrl = useAudioCover(tier === 'audio' ? curMount.id : '', tier === 'audio' ? node.ref : '')

  // v0.32.0 最近文件：全屏预览里看到的每个文件记一条
  // preview（切到下一个文件也记，打开即记、不等看完）。
  // 失败静默，不打扰预览。
  useEffect(() => {
    if (node.isDir) return
    void api.recordRecent(curMount.id, node.ref, node.name, 'preview', node.size, node.isDir).catch(() => {})
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [curMount.id, node.ref])
  const [closing, requestClose] = useClosing(onClose, 150)
  const rootRef = useRef<HTMLDivElement>(null)
  const contentRef = useRef<HTMLDivElement>(null)

  // Per-file viewer state (reset on every navigation — zoom,
  // rotation, font size and speed never leak across files).
  const [viewerFailed, setViewerFailed] = useState(false)
  const [infoOpen, setInfoOpen] = useState(false)
  const [imgScale, setImgScale] = useState<number | 'fit'>('fit')
  const [imgRotate, setImgRotate] = useState(0)
  const [textFontSize, setTextFontSize] = useState(14)
  const [mediaSpeed, setMediaSpeed] = useState(1)
  const mediaRef = useRef<HTMLVideoElement | null>(null)
  // The image viewer's current fitted scale (reported by the
  // viewer as container / natural size change), used to anchor
  // +/− zoom when starting from "fit". Ref only: the shell never
  // renders from it.
  const fitScaleRef = useRef(1)
  const [pdfState, setPdfState] = useState<{ page: number; total: number; scale: number } | null>(null)
  const pdfApiRef = useRef<PdfApi | null>(null)
  const [busy, setBusy] = useState(false)
  const { starting: playerStarting, run: runPlayerStart } = usePlayerStarting(() =>
    onToast?.('播放器启动超时，请再试一次；如果一直这样，检查 mpv 是否能正常打开。', 'error'),
  )
  // Bottom toolbar: visible on mouse activity, fades out after
  // 2s of stillness (report §四). The top bar stays visible.
  const [chromeHidden, setChromeHidden] = useState(false)
  const idleTimer = useRef<ReturnType<typeof setTimeout> | null>(null)

  useEffect(() => {
    setViewerFailed(false)
    setImgScale('fit')
    setImgRotate(0)
    setTextFontSize(14)
    setMediaSpeed(1)
    setPdfState(null)
  }, [index])

  // Focus + scroll memory: focus the overlay on open (for the
  // focus trap + keyboard), restore focus and scroll on close.
  // The overlay is fixed, so the list underneath never moves —
  // this just makes the round-trip explicit.
  useEffect(() => {
    const prevFocus = document.activeElement as HTMLElement | null
    const prevScroll = window.scrollY
    rootRef.current?.focus()
    return () => {
      window.scrollTo(0, prevScroll)
      prevFocus?.focus?.()
    }
  }, [])

  const pokeChrome = () => {
    setChromeHidden(false)
    if (idleTimer.current) clearTimeout(idleTimer.current)
    idleTimer.current = setTimeout(() => setChromeHidden(true), 2000)
  }
  useEffect(() => {
    pokeChrome()
    return () => {
      if (idleTimer.current) clearTimeout(idleTimer.current)
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  const hasPrev = index > 0
  const hasNext = index < files.length - 1
  const goPrev = () => {
    if (hasPrev) onNavigate(index - 1)
  }
  const goNext = () => {
    if (hasNext) onNavigate(index + 1)
    else if (canLoadMore && !loadingMore) onLoadMore?.()
  }

  const handleReveal = async () => {
    // Loading Toast at once; the download finishes in the
    // background and the same Toast reports the result.
    await startReveal(onToast, curMount.id, node.ref, node.name)
  }

  const handleDownload = async () => {
    if (busy) return
    setBusy(true)
    try {
      const settings = await api.getSettings()
      const dir = settings.downloadDir?.trim()
      if (!dir) {
        onToast?.('还没有设置默认下载文件夹：先去设置 → 通用里填一个，批量下载会下到那里。')
        return
      }
      const res = await api.batchDownload(curMount.id, [node.ref], dir)
      if (!res) throw new Error('批量下载没有返回结果。')
      onToast?.(`已把 ${node.name} 加入下载队列，进度见右下角传输胶囊。`)
    } catch (e) {
      onToast?.(`「${curMount.displayName}」的「${node.name}」下载没能开始：${friendlyError(e)}`, 'error')
    } finally {
      setBusy(false)
    }
  }

  // v0.60.0: 内置播放器 — play this file in the mpv window
  // (from the start; the resume prompt lives on the right-click
  // path, not here). On success the overlay closes — the video
  // is in the mpv window now, not here. mpv missing gets the
  // install guidance, never the raw engine error.
  const handlePlayInPlayer = async () => {
    if (busy || playerStarting) return
    await runPlayerStart(async () => {
    try {
      await api.playerPlay(curMount.id, node.ref, dirRef ?? '', false) // 播放失败 Toast 带盘名+文件名（见下）
      onPlayerStarted?.()
      requestClose()
    } catch (e) {
      if (isMpvMissingError(e)) {
        onToast?.('没有找到 mpv，请先安装：brew install mpv（mpv.io）', 'error', {
          label: '查看安装指引',
          onClick: () => onOpenMpvGuide?.(),
        })
      } else {
        onToast?.(`「${curMount.displayName}」的「${node.name}」播放失败：${friendlyError(e)}`, 'error')
      }
    }
    })
  }

  // v0.73.24: normal-drive video plays in an external player
  // (default, else first detected); builtin mpv is only the
  // vault / no-external-player fallback.
  const handlePlayVideo = async () => {
    if (busy || playerStarting) return
    if (isVaultMountId(curMount.id)) {
      await handlePlayInPlayer()
      return
    }
    const [players, def] = await Promise.all([
      api.listExternalPlayers().catch(() => []),
      api.getSettings().then((st) => st.defaultPlayer ?? '').catch(() => ''),
    ])
    const decision = decideVideoOpen({ defaultPlayer: def, players, isVault: false, fileName: node.name })
    if (decision.kind === 'external') {
      if (decision.note) onToast?.(decision.note)
      const player = players.find((pl) => pl.id === decision.player.id)
      if (player) {
        const ok = await openInExternalPlayer(onToast, curMount.id, node.ref, dirRef ?? '', node.name, player)
        if (ok) requestClose()
        return
      }
    }
    onToast?.(
      decision.kind === 'builtin' && decision.reason === 'quicktime-format'
        ? 'QuickTime Player 打不开这个格式，已用内置播放器播放。'
        : '没有检测到外部播放器，已用内置播放器播放。装好 Movist Pro / Infuse / IINA / VLC 后会自动改用它。',
    )
    await handlePlayInPlayer()
  }

  // v0.62.0 (M1): 内置音乐播放器 — play this audio file in
  // the music session (from the start; the resume prompt lives
  // on the right-click path, not here — same rule as video).
  // On success the overlay closes — the music is in the mini
  // bar / Now Playing page now, not here. mpv missing gets the
  // install guidance, never the raw engine error.
  const handlePlayAudio = async () => {
    if (busy || playerStarting) return
    await runPlayerStart(async () => {
    try {
      await api.playerPlayAudio(curMount.id, node.ref, dirRef ?? '', false)
      onPlayerStarted?.()
      requestClose()
    } catch (e) {
      if (isMpvMissingError(e)) {
        onToast?.('没有找到 mpv，请先安装：brew install mpv（mpv.io）', 'error', {
          label: '查看安装指引',
          onClick: () => onOpenMpvGuide?.(),
        })
      } else {
        onToast?.(`「${curMount.displayName}」的「${node.name}」播放失败：${friendlyError(e)}`, 'error')
      }
    }
    })
  }

  const handleCopyText = async () => {
    const t = source.status === 'ready' ? source.text ?? '' : ''
    try {
      await navigator.clipboard.writeText(t)
      onToast?.('已复制全文。')
    } catch {
      onToast?.('复制失败：浏览器不允许访问剪贴板。', 'error')
    }
  }

  // + / − zoom, dispatched by tier (image scale, PDF scale,
  // text font size). From fit, image zoom starts at the fitted
  // scale the viewer reported — not at 100%, which would jump.
  const zoomIn = () => {
    if (tier === 'image') setImgScale((s) => (s === 'fit' ? Math.min(8, fitScaleRef.current * 1.25) : Math.min(8, s * 1.25)))
    else if (tier === 'pdf') pdfApiRef.current?.zoomIn()
    else if (tier === 'text' || tier === 'markdown') setTextFontSize((f) => Math.min(24, f + 2))
  }
  const zoomOut = () => {
    if (tier === 'image') setImgScale((s) => (s === 'fit' ? Math.max(0.1, fitScaleRef.current / 1.25) : Math.max(0.1, s / 1.25)))
    else if (tier === 'pdf') pdfApiRef.current?.zoomOut()
    else if (tier === 'text' || tier === 'markdown') setTextFontSize((f) => Math.max(10, f - 2))
  }

  const onKeyDown = (e: React.KeyboardEvent) => {
    // Focus trap: Tab cycles inside the overlay, never out.
    if (e.key === 'Tab') {
      const root = rootRef.current
      if (!root) return
      const items = [...root.querySelectorAll<HTMLElement>('button, input, select, textarea, [tabindex]:not([tabindex="-1"])')].filter(
        (el) => !el.hasAttribute('disabled') && el.offsetParent !== null,
      )
      if (items.length === 0) return
      const first = items[0]
      const last = items[items.length - 1]
      if (e.shiftKey && document.activeElement === first) {
        e.preventDefault()
        last.focus()
      } else if (!e.shiftKey && document.activeElement === last) {
        e.preventDefault()
        first.focus()
      }
      return
    }
    // Typing in the PDF page input (or any input) must not
    // trigger overlay shortcuts — except Esc, which always closes.
    const target = e.target as HTMLElement | null
    const inField = !!target && (target.tagName === 'INPUT' || target.tagName === 'TEXTAREA' || target.tagName === 'SELECT')
    if (e.key === 'Escape') {
      e.preventDefault()
      requestClose()
      return
    }
    if (inField) return
    if (e.key === 'ArrowLeft') {
      e.preventDefault()
      goPrev()
    } else if (e.key === 'ArrowRight') {
      e.preventDefault()
      goNext()
    } else if (e.key === '+' || e.key === '=') {
      e.preventDefault()
      zoomIn()
    } else if (e.key === '-' || e.key === '_') {
      e.preventDefault()
      zoomOut()
    } else if (e.key === 'i' || e.key === 'I') {
      e.preventDefault()
      setInfoOpen((v) => !v)
    } else if (e.key === 'd' || e.key === 'D') {
      e.preventDefault()
      void handleDownload()
    }
  }

  const url = source.status === 'ready' ? source.url ?? null : null
  const text = source.status === 'ready' ? source.text ?? null : null
  const truncated = source.status === 'ready' ? source.truncated ?? false : false

  const failReason =
    tier === 'video-unplayable'
      ? `浏览器打不开 .${node.name.split('.').pop() ?? ''} 这种格式，点播放用外部播放器打开。`
      : tier === 'system'
        ? '应用内预览不了这种格式：点「用其他应用打开」选个应用，先下载到本地预览缓存再打开。'
        : tier === 'image'
          ? '这张图片在应用内打不开（文件可能已损坏）。'
          : tier === 'video'
            ? '这个媒体在浏览器里播不出来（可能是编码不支持）。'
            : '预览加载失败。'

  return (
    <div
      ref={rootRef}
      className={`preview-overlay${closing ? ' closing' : ''}`}
      role="dialog"
      aria-modal="true"
      aria-label={`预览 ${node.name}`}
      tabIndex={-1}
      onKeyDown={onKeyDown}
      onMouseMove={pokeChrome}
    >
      {playerStarting && <PlayerStartingPill />}
      {/* Top bar: info toggle left, filename centered (ellipsis),
          download / open-with-app / close right. No share button —
          there is no Share wiring behind it (provider-todo §0.2). */}
      <div className="preview-topbar">
        <button
          type="button"
          className={`preview-icon-btn${infoOpen ? ' active' : ''}`}
          aria-label="文件信息"
          aria-pressed={infoOpen}
          title="文件信息 (i)"
          onClick={() => setInfoOpen((v) => !v)}
        >
          <IconInfoLine size={18} />
        </button>
        <span className="preview-title" title={node.name}>
          {node.name}
        </span>
        {topbarExtra}
        <button type="button" className="preview-icon-btn" aria-label="下载" title="下载 (d)" disabled={busy} onClick={() => void handleDownload()}>
          <IconDownloadLine size={18} />
        </button>
        {/* v0.60.0: 内置播放器 — video + video-unplayable tiers
            both (mkv et al. are exactly why the player exists).
            Success closes the overlay; the video is in the mpv
            window now. */}
        {(tier === 'video' || tier === 'video-unplayable') && (
          <button
            type="button"
            className="preview-icon-btn"
            aria-label="播放"
            title="播放"
            disabled={busy || playerStarting}
            onClick={() => void handlePlayVideo()}
          >
            {playerStarting ? <span className="player-starting-spinner" aria-hidden="true" /> : <IconPlay size={18} />}
          </button>
        )}
        {!isVaultMountId(curMount.id) && tier !== 'video' && tier !== 'video-unplayable' && (
          <OpenWithButton
            mountID={curMount.id}
            nodeRef={node.ref}
            name={node.name}
            size={node.size}
            onToast={onToast}
            variant="icon"
            disabled={busy}
          >
            <IconOpenExternal size={18} />
          </OpenWithButton>
        )}
        <button type="button" className="preview-icon-btn" aria-label="关闭预览" title="关闭 (Esc)" onClick={requestClose}>
          <IconXLine size={18} />
        </button>
      </div>

      <div className="preview-main">
        <div
          ref={contentRef}
          className="preview-content"
          onClick={(e) => {
            // Clicking the bare mask area (not a viewer child)
            // closes; viewers stop their own clicks from reaching
            // here, except the image/pdf/media roots, which close
            // only when the click lands on the root itself.
            if (e.target === e.currentTarget) requestClose()
          }}
        >
          {source.status === 'loading' && (
            <div className="preview-skeleton">
              <Skeleton width="72%" height={20} />
              <div style={{ marginTop: 16 }}>
                <Skeleton width="100%" height={220} />
              </div>
              <div style={{ marginTop: 12 }}>
                <Skeleton width="60%" height={14} />
              </div>
            </div>
          )}
          {source.status === 'error' && (
            <PreviewFail
              reason={source.error}
              onDownload={() => void handleDownload()}
              openWith={
                !isVaultMountId(curMount.id) && tier !== 'video' && tier !== 'video-unplayable' ? (
                  <OpenWithButton mountID={curMount.id} nodeRef={node.ref} name={node.name} size={node.size} onToast={onToast} disabled={busy} />
                ) : undefined
              }
              onRetry={() => setRetry((r) => r + 1)}
              busy={busy}
            />
          )}
          {viewerFailed && source.status !== 'error' && (
            <PreviewFail
              reason={failReason}
              onDownload={() => void handleDownload()}
              openWith={
                !isVaultMountId(curMount.id) && tier !== 'video' && tier !== 'video-unplayable' ? (
                  <OpenWithButton mountID={curMount.id} nodeRef={node.ref} name={node.name} size={node.size} onToast={onToast} disabled={busy} />
                ) : undefined
              }
              busy={busy}
            />
          )}
          {!viewerFailed && source.status === 'ready' && (
            <>
              {tier === 'image' && url && (
                <ImageViewer
                  key={node.ref}
                  url={url}
                  thumbUrl={node.thumbUrl}
                  scale={imgScale}
                  rotate={imgRotate}
                  onScaleChange={setImgScale}
                  onToggleFit={() => setImgScale((s) => (s === 'fit' ? 1 : 'fit'))}
                  onError={() => setViewerFailed(true)}
                  onFitScale={(s) => {
                    fitScaleRef.current = s
                  }}
                  onMaskClick={requestClose}
                />
              )}
              {(tier === 'video') && url && (
                <MediaViewer
                  key={node.ref}
                  url={url}
                  name={node.name}
                  kind={tier}
                  speed={mediaSpeed}
                  mediaRef={mediaRef}
                  onError={() => setViewerFailed(true)}
                  onMaskClick={requestClose}
                />
              )}
              {tier === 'pdf' && url && (
                <PdfViewer
                  key={node.ref}
                  url={url}
                  apiRef={pdfApiRef}
                  onState={setPdfState}
                  onError={() => setViewerFailed(true)}
                  onMaskClick={requestClose}
                />
              )}
              {(tier === 'text' || tier === 'markdown') && text !== null && (
                <TextViewer
                  key={node.ref}
                  text={text}
                  truncated={truncated}
                  isMarkdown={tier === 'markdown'}
                  ext={node.name.split('.').pop()?.toLowerCase() ?? ''}
                  fontSize={textFontSize}
                />
              )}
            </>
          )}
          {galleryVideo && (
            <div className="preview-audio-panel" onClick={(e) => e.stopPropagation()}>
              <p style={{ margin: 0, fontSize: 15, color: '#fff', textAlign: 'center' }}>
                {node.name}
              </p>
              <p style={{ margin: 0, fontSize: 13, color: 'rgba(255,255,255,.65)', textAlign: 'center' }}>
                视频用外部播放器播放，和点卡片打开一致。
              </p>
              <button
                type="button"
                className="btn-primary"
                disabled={busy || playerStarting}
                onClick={() => void handlePlayVideo()}
              >
                {playerStarting ? '正在启动播放器…' : '用外部播放器播放'}
              </button>
            </div>
          )}
          {navHint && (
            <div
              aria-live="polite"
              style={{
                position: 'absolute', left: '50%', transform: 'translateX(-50%)',
                bottom: 64, fontSize: 12, color: 'rgba(255,255,255,.75)',
                background: 'rgba(0,0,0,.45)', borderRadius: 999, padding: '3px 10px',
                pointerEvents: 'none', whiteSpace: 'nowrap',
              }}
            >
              {navHint}
            </div>
          )}
          {/* v0.62.0 (M1): the audio tier is a music-session
              panel, not a webview <audio> element — the cover is
              the designed one (no tags are known before playing,
              so the file name stands in for the title; no artist
              or album is invented). "播放" starts the session
              and closes the overlay. */}
          {tier === 'audio' && (
            <div className="preview-audio-panel" onClick={(e) => e.stopPropagation()}>
              <DesignCoverBig title={stripExt(node.name)} artist="" album="" accent="" coverUrl={coverUrl} />
              <button type="button" className="btn-primary" disabled={busy || playerStarting} onClick={() => void handlePlayAudio()}>
                {playerStarting ? '正在启动播放器…' : '播放'}
              </button>
            </div>
          )}
          {!viewerFailed && source.status === 'idle' && tier !== 'audio' && !galleryVideo && (
            <SystemViewer
              node={node}
              reason={failReason}
              onDownload={() => void handleDownload()}
              openWith={
                !isVaultMountId(curMount.id) && tier !== 'video' && tier !== 'video-unplayable' ? (
                  <OpenWithButton mountID={curMount.id} nodeRef={node.ref} name={node.name} size={node.size} onToast={onToast} disabled={busy} />
                ) : undefined
              }
              onReveal={() => void handleReveal()}
              busy={busy}
            />
          )}

          {/* Edge arrows: hover to reveal, greyed out at the ends
              (no wrap — wrapping would lose the user's place).
              They live inside .preview-content so they track the
              viewing area (not the info panel) when it is open. */}
          <button
          type="button"
          className="preview-nav prev"
          aria-label="上一个文件"
          disabled={!hasPrev}
          onClick={goPrev}
          >
          <IconChevronLeft size={28} />
          </button>
          <button
          type="button"
          className="preview-nav next"
          aria-label={hasNext ? '下一个文件' : loadingMore ? '正在加载更多' : '加载更多'}
          title={hasNext ? undefined : loadingMore ? '正在加载更多…' : canLoadMore ? '已到已加载的最后一张，点这里加载更多' : '已经是最后一张了'}
          disabled={(!hasNext && !canLoadMore) || (!hasNext && !!loadingMore)}
          onClick={goNext}
          >
          {!hasNext && loadingMore
            ? <span className="player-starting-spinner" style={{ display: 'inline-block' }} aria-hidden="true" />
            : <IconChevronRight size={28} />}
          </button>

          {/* Bottom adaptive toolbar: per-type controls, semi-
              transparent, fades out after 2s of mouse stillness. */}
          {tier !== 'system' && tier !== 'video-unplayable' && tier !== 'audio' && !galleryVideo && source.status !== 'error' && (
            <div className={`preview-toolbar${chromeHidden ? ' hidden' : ''}`} role="toolbar" aria-label="预览工具">
              {tier === 'image' && (
                <>
                  <button type="button" className="preview-icon-btn" aria-label="缩小" title="缩小 (-)" onClick={zoomOut}>
                    <IconZoomOut size={18} />
                  </button>
                  <button
                    type="button"
                    className="preview-tb-label"
                    aria-label={imgScale === 'fit' ? '实际大小' : '适应窗口'}
                    title={imgScale === 'fit' ? '实际大小 (100%)' : '适应窗口'}
                    onClick={() => setImgScale((s) => (s === 'fit' ? 1 : 'fit'))}
                  >
                    {imgScale === 'fit' ? '适应' : `${Math.round(imgScale * 100)}%`}
                  </button>
                  <button type="button" className="preview-icon-btn" aria-label="放大" title="放大 (+)" onClick={zoomIn}>
                    <IconZoomIn size={18} />
                  </button>
                  {/* v0.53.0：“适应窗口”只留文字切换按钮（上面
                      的 适应/实际大小），图标版删掉——两个按钮
                      做同一件事。 */}
                  <button
                    type="button"
                    className="preview-icon-btn"
                    aria-label="旋转"
                    title="旋转 90°"
                    onClick={() => setImgRotate((r) => (r + 90) % 360)}
                  >
                    <IconRotate size={18} />
                  </button>
                </>
              )}
              {tier === 'pdf' && (
                <>
                  <button
                    type="button"
                    className="preview-icon-btn"
                    aria-label="上一页"
                    disabled={!pdfState || pdfState.page <= 1}
                    onClick={() => pdfApiRef.current?.prevPage()}
                  >
                    <IconChevronLeft size={18} />
                  </button>
                  <input
                    className="preview-page-input"
                    type="number"
                    min={1}
                    max={pdfState?.total ?? 1}
                    value={pdfState?.page ?? 1}
                    aria-label="页码"
                    onChange={(e) => {
                      const n = parseInt(e.target.value, 10)
                      if (!Number.isNaN(n)) pdfApiRef.current?.setPage(n)
                    }}
                  />
                  <span className="preview-tb-label">/ {pdfState?.total ?? '—'}</span>
                  <button
                    type="button"
                    className="preview-icon-btn"
                    aria-label="下一页"
                    disabled={!pdfState || pdfState.page >= pdfState.total}
                    onClick={() => pdfApiRef.current?.nextPage()}
                  >
                    <IconChevronRight size={18} />
                  </button>
                  <button type="button" className="preview-icon-btn" aria-label="缩小" title="缩小 (-)" onClick={zoomOut}>
                    <IconZoomOut size={18} />
                  </button>
                  <span className="preview-tb-label">{pdfState ? `${Math.round(pdfState.scale * 100)}%` : '—'}</span>
                  <button type="button" className="preview-icon-btn" aria-label="放大" title="放大 (+)" onClick={zoomIn}>
                    <IconZoomIn size={18} />
                  </button>
                  <button type="button" className="preview-icon-btn" aria-label="适应宽度" title="适应宽度" onClick={() => pdfApiRef.current?.fitWidth()}>
                    <IconExpand size={18} />
                  </button>
                </>
              )}
              {tier === 'video' && (
                <>
                  <label className="preview-tb-label" htmlFor="preview-speed">
                    倍速
                  </label>
                  <ZySelect
                    fit
                    tone="dark"
                    id="preview-speed"
                    ariaLabel="播放速度"
                    menuMinWidth={120}
                    value={String(mediaSpeed)}
                    onChange={(v) => setMediaSpeed(parseFloat(v))}
                    options={SPEEDS.map((s) => ({ value: String(s), label: `${s}x` }))}
                  />
                  {tier === 'video' && (
                    <button
                      type="button"
                      className="preview-icon-btn"
                      aria-label="全屏播放"
                      title="全屏播放"
                      onClick={() => {
                        const el = mediaRef.current
                        if (el && 'requestFullscreen' in el) void (el as HTMLVideoElement).requestFullscreen()
                      }}
                    >
                      <IconExpand size={18} />
                    </button>
                  )}
                </>
              )}
              {(tier === 'text' || tier === 'markdown') && (
                <>
                  <button type="button" className="preview-icon-btn" aria-label="减小字号" title="减小字号 (-)" onClick={zoomOut}>
                    <span aria-hidden style={{ fontSize: 13 }}>
                      A−
                    </span>
                  </button>
                  <span className="preview-tb-label">{textFontSize}px</span>
                  <button type="button" className="preview-icon-btn" aria-label="增大字号" title="增大字号 (+)" onClick={zoomIn}>
                    <span aria-hidden style={{ fontSize: 16 }}>
                      A＋
                    </span>
                  </button>
                  <button type="button" className="preview-icon-btn" aria-label="复制全文" title="复制全文" onClick={() => void handleCopyText()}>
                    <IconCopyLine size={18} />
                  </button>
                </>
              )}
            </div>
          )}
        </div>

        {/* Right info panel (default closed): the same Inspector
            content — basic info, hash, details (capabilities,
            versions, share, presigned URL) — no capacity, ever.
            The content area narrows while it is open. */}
        {infoOpen && (
          <aside className="preview-info" aria-label="文件信息">
            <InspectorBasicInfo node={node} mount={curMount} />
            <InspectorDetails node={node} mount={curMount} onChanged={() => setRetry((r) => r + 1)} onToast={onToast} />
          </aside>
        )}

      </div>
    </div>
  )
}
