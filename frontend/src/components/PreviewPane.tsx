// SPDX-License-Identifier: MIT
// PreviewPane — file preview inside the Inspector (v0.9.1, free).
// The "glance": first-screen content only, 240px tall (v0.15.0:
// 图片/视频/PDF/文本统一 240px，换个文件类型面板高度不再跳).
// fullscreen overlay (PreviewOverlay, v0.14.0) is the serious
// viewer; this pane stays small on purpose. Tier detection and
// fetching live in previewShared so glance and overlay never
// disagree about which viewer a file gets.
// Two tiers, per the 2026-11-25 decision:
//   - In-app direct preview: images, video (streamed from a
//     direct URL or the loopback preview proxy — never downloaded
//     whole to disk first), PDF, plain text/code/Markdown. Rendered
//     right here in the webview. Audio is NOT in this tier since
//     v0.62.0 (M1): it plays in the built-in music session, never
//     in a webview <audio> element.
//   - System-app open: everything else (Office, PSD, formats the
//     browser cannot render). Downloads to the preview cache first,
//     then opens with the OS default app (macOS prefers Quick
//     Look); plus a "在 Finder 中显示" entry.
// Tier is decided by extension, like the backend's previewMime
// table. A video format browsers cannot play (mkv, avi, …) is
// honestly tier 2 with the reason stated — never a broken player.
import { useEffect, useState } from 'react'
import type { Node } from '../mygo'
import { api, friendlyError, isMpvMissingError } from '../api/client'
import { formatSize } from '../lib/format'
import { extOf, renderMarkdownSafe, tierOf, usePreviewSource } from './previewShared'
import { DesignCoverBig, stripExt, useAudioCover } from './musicShared'
import { usePlayerStarting } from './PlayerStarting'
import { Skeleton } from './motion'
import { isVaultMountId } from '../lib/vault'

// revealLabel is the OS-appropriate wording for "show in the
// system file manager": the desktop runs on the user's machine,
// so the webview's user agent names the OS. Exported for the
// file context menu (FileBrowser), which offers the same entry.
export function revealLabel(): string {
  const ua = navigator.userAgent
  if (/Macintosh/.test(ua)) return '在 Finder 中显示'
  if (/Windows/.test(ua)) return '在资源管理器中显示'
  return '在文件管理器中显示'
}

export default function PreviewPane({ mountID, node, dirRef, onToast }: { mountID: string; node: Node; dirRef?: string; onToast?: (message: string) => void }) {
  const tier = tierOf(node)
  const [retry, setRetry] = useState(0)
  // v0.62.0 (M1): the audio tier no longer fetches a preview URL
  // for a webview <audio> element — it plays in the music
  // session, so the source is 'system' (nothing to fetch).
  const source = usePreviewSource(mountID, node.ref, tier === 'audio' ? 'system' : tier, retry)
  const [mediaFailed, setMediaFailed] = useState(false)
  const [opening, setOpening] = useState(false)
  const coverUrl = useAudioCover(tier === 'audio' ? mountID : '', tier === 'audio' ? node.ref : '')
  const { starting: playerStarting, run: runPlayerStart } = usePlayerStarting(() =>
    onToast?.('播放器启动超时，请再试一次；如果一直这样，检查 mpv 是否能正常打开。'),
  )
  // System-open / reveal failures surface here (the preview
  // source itself is fine — the file just wouldn't open).
  const [openError, setOpenError] = useState<string | null>(null)
  // Markdown is rendered by marked + DOMPurify (shared with the
  // overlay) — the hand-written renderer is retired. The HTML is
  // sanitized before it touches the DOM, so a .md file from a
  // shared folder cannot inject script into the webview.
  const [mdHtml, setMdHtml] = useState<string | null>(null)
  useEffect(() => {
    let cancelled = false
    setMdHtml(null)
    if (tier !== 'markdown' || source.status !== 'ready' || source.text == null) return
    void renderMarkdownSafe(source.text).then((html) => {
      if (!cancelled) setMdHtml(html)
    })
    return () => {
      cancelled = true
    }
  }, [tier, source])
  // A new file resets the media-failure flag: a broken video must
  // not poison the next file's player.
  useEffect(() => {
    setMediaFailed(false)
  }, [node.ref])

  const openSystem = async () => {
    setOpening(true)
    try {
      await api.openWithSystemApp(mountID, node.ref)
      // v0.52.0: 成功走右上角 Toast（与“在 Finder 中显示”、
      // 全屏浮层同一路），不再留行内灰字、也不写缓存副本路径。
      onToast?.(`已用系统应用打开 ${node.name}。`)
    } catch (e) {
      setOpenError(friendlyError(e))
    } finally {
      setOpening(false)
    }
  }

  const reveal = async () => {
    setOpening(true)
    try {
      await api.revealInFinder(mountID, node.ref)
      // v0.13.0: this confirmation is a top-right toast now, not
      // an inline message under the preview.
      onToast?.('已在文件管理器中打开所在位置。')
    } catch (e) {
      setOpenError(friendlyError(e))
    } finally {
      setOpening(false)
    }
  }

  // v0.62.0 (M1): the Inspector glance plays audio in the music
  // session, same as the fullscreen overlay — no webview <audio>
  // here, so a glance play can never double up with the session.
  const handlePlayAudio = async () => {
    if (playerStarting) return
    await runPlayerStart(async () => {
      try {
        await api.playerPlayAudio(mountID, node.ref, dirRef ?? '', false)
      } catch (e) {
        if (isMpvMissingError(e)) {
          setOpenError('没有找到 mpv，请先安装：brew install mpv（mpv.io）。')
        } else {
          setOpenError(friendlyError(e))
        }
      }
    })
  }

  const systemButtons = isVaultMountId(mountID) ? (
    <p className="muted" style={{ fontSize: 12, marginTop: 8 }}>保险库文件不能用系统应用打开，请用应用内预览，或先下载到本地再打开。</p>
  ) : (
    <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap', marginTop: 8 }}>
      <button className="btn btn-sm" disabled={opening} onClick={() => void openSystem()}>
        {opening ? '打开中…' : '用系统应用打开'}
      </button>
      <button className="btn btn-sm" disabled={opening} onClick={() => void reveal()}>
        {revealLabel()}
      </button>
    </div>
  )

  const url = source.status === 'ready' ? source.url ?? null : null
  const text = source.status === 'ready' ? source.text ?? null : null
  const truncated = source.status === 'ready' ? source.truncated ?? false : false

  return (
    <div style={{ marginTop: 16 }}>
      <p style={{ margin: '0 0 8px', fontSize: 13 }}>预览</p>
      {source.status === 'loading' && (
        <div aria-label="正在加载预览">
          <Skeleton height={240} />
        </div>
      )}
      {source.status === 'error' && (
        <>
          <div className="error-box">{source.error}</div>
          <div style={{ display: 'flex', gap: 8, marginTop: 8 }}>
            <button className="btn btn-sm" onClick={() => setRetry((r) => r + 1)}>
              重试
            </button>
          </div>
          {systemButtons}
        </>
      )}
      {openError && <div className="error-box" style={{ marginTop: 8 }}>{openError}</div>}
      {/* 'idle' is the system / video-unplayable tier: nothing to
          fetch, only the two buttons below. The ready block's
          url/text renderers stay hidden (url/text are null). */}
      {(source.status === 'ready' || source.status === 'idle') && (
        <>
          {tier === 'image' && url && !mediaFailed && (
            <img
              src={url}
              alt={node.name}
              style={{ maxWidth: '100%', maxHeight: 240, objectFit: 'contain', display: 'block', margin: '0 auto', borderRadius: 4 }}
              onError={() => setMediaFailed(true)}
            />
          )}
          {tier === 'image' && url && mediaFailed && (
            <>
              <p className="muted">这张图片在应用内打不开（文件可能已损坏）。</p>
              {systemButtons}
            </>
          )}
          {tier === 'video' && url && !mediaFailed && (
            <video
              src={url}
              controls
              preload="metadata"
              style={{ width: '100%', maxHeight: 240, borderRadius: 4, background: '#000' }}
              onError={() => setMediaFailed(true)}
            />
          )}
          {tier === 'video' && url && mediaFailed && (
            <>
              <p className="muted">这个视频在浏览器里播不出来（可能是编码不支持）。</p>
              {systemButtons}
            </>
          )}
          {/* v0.62.0 (M1): the audio tier is a music-session
              panel, not a webview <audio> element — same rule as
              the fullscreen overlay. The cover is the designed
              one (no tags are known before playing, so the file
              name stands in for the title; no artist or album
              is invented). */}
          {tier === 'audio' && (
            <div style={{ display: 'flex', flexDirection: 'column', alignItems: 'center', justifyContent: 'center', gap: 8, textAlign: 'center' }}>
              {/* v0.72.9: embedded album art when the file has
                  one (head-read only, shared cache); the
                  designed cover is the placeholder. No audio
                  stream is preloaded either way. */}
              <div style={{ width: 150 }}>
                <DesignCoverBig title={stripExt(node.name)} artist="" album="" accent="" coverUrl={coverUrl} />
              </div>
              <p style={{ margin: 0, fontSize: 13, fontWeight: 500, overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap', maxWidth: '100%' }}>{node.name}</p>
              <button type="button" className="btn-primary" disabled={playerStarting} onClick={() => void handlePlayAudio()}>
                {playerStarting ? '正在启动播放器…' : '播放'}
              </button>
            </div>
          )}
          {tier === 'pdf' && url && (
            <iframe title={node.name} src={url} style={{ width: '100%', height: 240, border: '1px solid var(--border)', borderRadius: 4 }} />
          )}
          {(tier === 'text' || tier === 'markdown') && text !== null && (
            <>
              {tier === 'markdown' ? (
                mdHtml === null ? (
                  <p className="muted">正在渲染…</p>
                ) : (
                  <div
                    className="preview-md"
                    style={{ maxHeight: 240, overflowY: 'auto', fontSize: 13, lineHeight: 1.5 }}
                    dangerouslySetInnerHTML={{ __html: mdHtml }}
                  />
                )
              ) : (
                <pre style={{ maxHeight: 240, overflow: 'auto', fontSize: 12, lineHeight: 1.5, whiteSpace: 'pre-wrap', wordBreak: 'break-all', margin: 0 }}>
                  {text}
                </pre>
              )}
              {truncated && <p className="muted">只显示了前 512 KB：文件太大，完整内容请下载后查看。</p>}
            </>
          )}
          {tier === 'video-unplayable' && (
            <>
              <p className="muted">
                浏览器打不开 .{extOf(node.name)} 这种格式（{formatSize(node.size)}），请用系统应用打开。
              </p>
              {systemButtons}
            </>
          )}
          {tier === 'system' && (
            <>
              <p className="muted">
                应用内预览不了这种格式（{formatSize(node.size)}）：先下载到本地预览缓存，再用系统默认应用打开。
              </p>
              {systemButtons}
            </>
          )}
        </>
      )}
    </div>
  )
}
