// SPDX-License-Identifier: MIT
// TransferDock — the transfer queue lives in a capsule at the
// bottom-right, not a permanent bottom bar. It shows the running
// count, pops open on click, and shows an unread dot when a transfer
// finished while it was closed. Inside: two tabs, 传输队列 / 已完成.
import { useEffect, useRef, useState } from 'react'
import type { Mount, Transfer, TransferStats } from '../rpc'
import { api, friendlyError, friendlyErrorOrNull } from '../api/client'
import { formatSize, formatSpeed, formatTime, transferStatusLabel } from '../lib/format'
import { staggerStyle, useClosing } from './motion'
import {
  isTransferFailure,
  transferCapsuleLabel,
  transferFeedbackIdle,
  type TransferFeedback,
} from '../lib/transferFeedback'
import { IconClose, IconRefresh } from './icons'
import { transferRouteLabel } from '../lib/flowBatch'

export default function TransferDock({ transfers, feedback, mounts, onRetry, onToast, onGoToSyncJobs, openNonce }: { transfers: Transfer[]; feedback?: TransferFeedback; mounts?: Mount[]; onRetry?: () => void; onToast?: (message: string, tone?: 'ok' | 'error') => void; onGoToSyncJobs?: () => void; openNonce?: number }) {
  const [open, setOpen] = useState(false)
  const [tab, setTab] = useState<'queue' | 'recent'>('queue')
  const [unread, setUnread] = useState(false)
  const seenDoneRef = useRef(0)
  // Panel close animates out (300ms) before unmounting.
  const [panelClosing, requestPanelClose, resetPanelClosing] = useClosing(() => setOpen(false))
  // v0.52.0: a transfer's raw engine error never reaches the
  // screen — the row shows friendlyErrorOrNull of it, the raw text
  // goes to the console once per transfer id (diagnosis), and an
  // untranslatable error shows no reason line at all (the status
  // already says 失败，and the retry button is right there).
  const loggedRawErrorsRef = useRef(new Set<string>())
  useEffect(() => {
    for (const t of transfers) {
      if (!t.error || t.status !== 'failed') continue
      if (friendlyErrorOrNull(t.error) !== null) continue
      if (loggedRawErrorsRef.current.has(t.id)) continue
      loggedRawErrorsRef.current.add(t.id)
      console.error('[transfer] failed (raw error, untranslated)', t.id, t.error)
    }
  }, [transfers])
  const transferErrorText = (t: Transfer): string | null => (t.error ? friendlyErrorOrNull(t.error) : null)
  // v0.72.10: 跨云移动是 kind=copy + deleteSource，行首标
  // 「移动」徽标与复制区分（源文件传完会被删，要看得出来）。
  const kindLabel = (t: Transfer) =>
    t.kind === 'copy' ? '复制' : t.kind === 'upload' ? '上传' : '下载'
  // v0.73.62 方向彩色 pill：上传绿 / 下载蓝 / 复制紫（彩色分类扩大）。
  const kindPill = (t: Transfer) => (
    <span className={`dir-pill ${t.kind === 'copy' ? 'dir-copy' : t.kind === 'upload' ? 'dir-upload' : 'dir-download'}`}>
      {kindLabel(t)}
    </span>
  )

  // 批4 传输行源→目标：盘名/路径缩写，悬停看全文；盘名查不
  // 到写「未知网盘」，不露内部 mount id。
  const mountNameOf = (id: string) =>
    !id || id === 'local' ? null : (mounts?.find((m) => m.id === id)?.displayName ?? '未知网盘')
  const routeOf = (t: Transfer) =>
    transferRouteLabel({
      kind: t.kind,
      srcMountName: mountNameOf(t.srcMount),
      dstMountName: mountNameOf(t.dstMount),
      srcRef: t.srcRef,
      dstRef: t.dstRef,
    })
  const routeTitleOf = (t: Transfer) =>
    `${mountNameOf(t.srcMount) ?? '本机'}${t.srcRef ? ` / ${t.srcRef}` : ''} → ${mountNameOf(t.dstMount) ?? '本机'}${t.dstRef ? ` / ${t.dstRef}` : ''}`
  const routeLine = (t: Transfer) => (
    <div className="muted transfer-route" title={routeTitleOf(t)}>
      {routeOf(t)}
    </div>
  )

  // v0.31.0：重试成功走右上角 Toast；失败留行内 error-box。
  const [retryError, setRetryError] = useState<string | null>(null)
  // 批4 失败计数可清：清除已完成记录只藏本机列表里的终态行
  // （含失败计数/红点），不删后端记录、不影响重试队列之外的
  // 任何东西；清除的 id 记 localStorage，重启不复活。
  const [clearedIds, setClearedIds] = useState<Set<string>>(() => {
    try {
      const raw = window.localStorage.getItem('zydrive.transferCleared')
      return new Set(raw ? (JSON.parse(raw) as string[]) : [])
    } catch {
      return new Set()
    }
  })
  const clearFinished = (ids: string[]) => {
    setClearedIds((prev) => {
      const next = new Set(prev)
      ids.forEach((id) => next.add(id))
      try {
        window.localStorage.setItem('zydrive.transferCleared', JSON.stringify([...next].slice(-500)))
      } catch {
        // storage blocked: 本次会话内仍生效
      }
      return next
    })
  }
  const [retryBusy, setRetryBusy] = useState(false)

  // Whether a retry of this transfer restarts an unfinished file
  // from zero: byte-level resume is only true for uploads to a
  // mount whose driver persists resumable sessions
  // (caps.supportsResumableUpload): MEGA and pCloud keep no
  // session, so an interrupted large file restarts from zero
  // there. Downloads and copies are per-file either way —
  // finished files are never re-queued, only failed ones.
  // The Toast stays one short line; the difference is spelled
  // out under the failed row, where it is still visible after
  // the Toast is gone.
  const noByteResumeFor = (t: Transfer) => {
    const dst = mounts?.find((m) => m.id === t.dstMount)
    return t.kind === 'upload' && dst !== undefined && !dst.caps.supportsResumableUpload
  }

  const retryOne = async (t: Transfer) => {
    setRetryBusy(true)
    setRetryError(null)
    try {
      await api.retryTransfer(t.id)
      onToast?.('已重新排队')
      onRetry?.()
    } catch (e) {
      onToast?.(`「${t.displayName || '这个文件'}」重试失败（${routeOf(t)}）：${friendlyError(e)}`, 'error')
      setRetryError(friendlyError(e))
    } finally {
      setRetryBusy(false)
    }
  }

  // v0.53.0：行内取消（item 7）。后端 CancelTransfer 已接
  // 好；这里只调接口、刷新列表（onRetry），失败留行内
  // error-box（与重试同一套）。
  const [cancellingId, setCancellingId] = useState<string | null>(null)
  const cancelOne = async (t: Transfer) => {
    setCancellingId(t.id)
    try {
      await api.cancelTransfer(t.id)
      onToast?.('已取消传输')
      onRetry?.()
    } catch (e) {
      // 批4 取消失败有反馈：Toast 明说没取消成（行内 error-box
      // 在已完成 tab，队列 tab 里看不见）。
      onToast?.(`「${t.displayName || '这个文件'}」取消传输失败（${routeOf(t)}）：${friendlyError(e)}`, 'error')
      setRetryError(friendlyError(e))
    } finally {
      setCancellingId(null)
    }
  }

  const retryAll = async () => {
    setRetryBusy(true)
    setRetryError(null)
    try {
      const n = await api.retryFailedTransfers()
      onToast?.(n === 0 ? '没有失败的传输可重试。' : `已重新排队 ${n} 个失败的传输。`)
      onRetry?.()
    } catch (e) {
      setRetryError(friendlyError(e))
    } finally {
      setRetryBusy(false)
    }
  }
  const togglePanel = () => {
    if (open) requestPanelClose()
    else {
      resetPanelClosing()
      setOpen(true)
    }
  }

  // Menu-bar "传输队列" (menu-bar full batch): App bumps
  // openNonce per request; each new value expands the panel on
  // the queue tab. The initial value is not a request (the dock
  // mounts closed), so only changes after mount count.
  const seenOpenNonceRef = useRef(openNonce ?? 0)
  useEffect(() => {
    if (openNonce === undefined || openNonce === seenOpenNonceRef.current) return
    seenOpenNonceRef.current = openNonce
    setTab('queue')
    resetPanelClosing()
    setOpen(true)
    // resetPanelClosing is a fresh closure per render; the nonce
    // is the trigger, re-running on its identity would reopen a
    // panel the user just closed.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [openNonce])

  // 本日 / 本周传输总量（P2-7）：只在面板打开时拉取，与传输列表
  // 同频（5 秒）刷新；关着不拉。口径见 docs/transfer-stats.md：
  // 只计已完成的传输（按全文件大小），本日 = 本机时间 00:00 起，
  // 本周 = 本周一 00:00 起；复制只在有量时才显示。拉取失败不弹
  // 错（与传输列表轮询同一待遇：留旧数，不挡面板）。
  const [stats, setStats] = useState<TransferStats | null>(null)
  useEffect(() => {
    if (!open) return
    let cancelled = false
    const load = async () => {
      try {
        const s = await api.transferStats()
        if (!cancelled) setStats(s)
      } catch {
        // Best-effort: keep the old numbers.
      }
    }
    void load()
    const timer = window.setInterval(() => void load(), 5000)
    return () => {
      cancelled = true
      window.clearInterval(timer)
    }
  }, [open ])

  const statsTitle = stats
    ? `本日：自 ${stats.dayStart.slice(0, 10)} 00:00 起（本机时间）；本周：自 ${stats.weekStart.slice(0, 10)} 周一 00:00 起；只计已完成的传输，失败 / 中断的不计`
    : ''
  const statsLine = (label: string, up: number, down: number, copy: number) => (
    <div>
      {label} 上传 {formatSize(up)} · 下载 {formatSize(down)}
      {copy > 0 && <> · 复制 {formatSize(copy)}</>}
    </div>
  )

  const running = transfers.filter((t) => t.status === 'running' || t.status === 'queued')
  const activeCount = transfers.filter((t) => t.status === 'running').length
  const queuedCount = transfers.filter((t) => t.status === 'queued').length
  const finishedAll = transfers.filter((t) => t.status === 'completed' || t.status === 'failed' || t.status === 'cancelled' || t.status === 'interrupted')
  const finished = finishedAll.filter((t) => !clearedIds.has(t.id))
  // 批4 失败计数口径：取消不算失败（与胶囊/红点同一口径）。
  const failed = finished.filter((t) => isTransferFailure(t.status))
  // v0.53.0：胶囊与轻提示只认真正的失败——用户自己取消的
  // 不算失败，不亮红点、不弹 dock-peek。interrupted（被
  // 打断、没传完）是真失败，要亮红点并计入失败数。
  const failedOnly = finished.filter((t) => isTransferFailure(t.status))
  const doneCount = finished.length

  // 总进度（v0.53.0）：胶囊上显示全部进行中任务的合计进度。
  const totalDone = running.reduce((s, t) => s + t.done, 0)
  const totalSize = running.reduce((s, t) => s + t.size, 0)
  const totalPct = totalSize > 0 ? Math.min(100, Math.round((totalDone / totalSize) * 100)) : 0

  // dock-peek 轻提示（v0.53.0，Demo v8 同款）：失败数刚增加
  // 且面板没开时弹一次，6 秒后自动消失；点它打开面板的
  // 已完成 tab。
  const [peek, setPeek] = useState(false)
  const failedCountRef = useRef(failedOnly.length)
  useEffect(() => {
    if (failedOnly.length > failedCountRef.current) {
      failedCountRef.current = failedOnly.length
      if (!open) {
        setPeek(true)
        const timer = window.setTimeout(() => setPeek(false), 6000)
        return () => window.clearTimeout(timer)
      }
    } else {
      failedCountRef.current = failedOnly.length
    }
  }, [failedOnly.length, open])

  useEffect(() => {
    if (doneCount > seenDoneRef.current && !open) setUnread(true)
    if (open) {
      seenDoneRef.current = doneCount
      setUnread(false)
      setPeek(false)
    }
  }, [doneCount, open])

  const pct = (t: Transfer) => (t.size > 0 ? Math.min(100, Math.round((t.done / t.size) * 100)) : 0)

  return (
    <>
      {open && (
        <div className={`dock-panel${panelClosing ? ' closing' : ''}`} role="dialog" aria-label="传输队列">
          <header>
            <button
              className={tab === 'queue' ? 'tab active' : 'tab'}
              onClick={() => setTab('queue')}
              title={queuedCount > 0 ? `进行中 ${activeCount} · 排队 ${queuedCount}` : undefined}
            >
              传输队列 · {running.length}
            </button>
            <button className={tab === 'recent' ? 'tab active' : 'tab'} onClick={() => setTab('recent')}>
              已完成 · {finished.length}
            </button>
            <span style={{ flex: 1 }} />
            <button className="icon-btn" onClick={requestPanelClose} aria-label="收起">
              <IconClose />
            </button>
          </header>
          {stats && stats.dayStart !== '' && (
            <div className="dock-stats" title={statsTitle}>
              {statsLine('本日', stats.todayUpload, stats.todayDownload, stats.todayCopy)}
              {statsLine('本周', stats.weekUpload, stats.weekDownload, stats.weekCopy)}
            </div>
          )}
          <div className="dock-body">
            {tab === 'queue' ? (
              running.length === 0 && transfers.length === 0 ? (
                <p className="muted">暂无任务。新建同步任务并开始后，传输会出现在这里。</p>
              ) : (
                <>
                  {running.map((t, i) => (
                    <div key={t.id} className="transfer-row stagger-item" style={staggerStyle(i)}>
                      <div style={{ display: 'flex', justifyContent: 'space-between', gap: 8 }}>
                        {/* v0.53.0：行标题是文件名（displayName，
                            后端 v57 迁移补的字段），老记录没有
                            时回退到 srcRef。目标路径移到下面的
                            细行里。 */}
                        <span style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
                          {kindPill(t)}{t.displayName || t.srcRef}{t.deleteSource && <span className="badge badge-orange" style={{ marginLeft: 6 }}>移动</span>}
                        </span>
                        <span style={{ display: 'flex', alignItems: 'center', gap: 4, whiteSpace: 'nowrap' }}>
                          <span className="muted">
                            {transferStatusLabel(t.status)} {formatSpeed(t.speedBps)}
                          </span>
                          <button
                            className="icon-btn"
                            title="取消传输"
                            aria-label={`取消传输 ${t.displayName || t.srcRef || ''}`}
                            disabled={cancellingId === t.id}
                            onClick={() => void cancelOne(t)}
                          >
                            <IconClose size={14} />
                          </button>
                        </span>
                      </div>
                      <div className="progress">
                        <div style={{ width: `${pct(t)}%` }} />
                      </div>
                      <div className="muted" style={{ fontSize: 12, marginTop: 4 }}>
                        {formatSize(t.done)} / {formatSize(t.size)}（{pct(t)}%）
                        {typeof t.doneParts === 'number' && typeof t.totalParts === 'number' && t.totalParts > 0 && (
                          <> · {t.doneParts}/{t.totalParts} 片</>
                        )}
                        {t.resumed && typeof t.resumedBytes === 'number' && t.resumedBytes > 0 && (
                          <> · 已续传 · 从 {formatSize(t.resumedBytes)} 继续</>
                        )}
                        {t.retries > 0 && <> · 第 {t.retries} 次重试</>}
                      </div>
                      {routeLine(t)}
                      {transferErrorText(t) && <div style={{ color: 'var(--danger)', fontSize: 12 }}>{transferErrorText(t)}</div>}
                    </div>
                  ))}
                  {running.length === 0 && <p className="muted">没有进行中的传输。</p>}
                </>
              )
            ) : finished.length === 0 ? (
              <p className="muted">还没有完成的同步记录。</p>
            ) : (
              <>
                <div style={{ display: 'flex', gap: 8, alignItems: 'center', marginBottom: 8, flexWrap: 'wrap' }}>
                  {failed.length > 0 && <span style={{ fontSize: 13 }}>{failed.length} 个失败</span>}
                  {failed.length > 0 && (
                    <button className="btn btn-sm" disabled={retryBusy} onClick={() => void retryAll()}>
                      {retryBusy ? '重试中…' : '重试全部失败'}
                    </button>
                  )}
                  <span style={{ flex: 1 }} />
                  <button
                    className="btn btn-sm"
                    title="只清这个列表和失败计数，不删网盘文件"
                    onClick={() => clearFinished(finished.map((t) => t.id))}
                  >
                    清除已完成记录
                  </button>
                </div>
                {retryError && <div className="error-box" style={{ fontSize: 13 }}>{retryError}</div>}
                {finished.slice(-20).reverse().map((t, i) => (
                  <div key={t.id} className="transfer-row stagger-item" style={staggerStyle(i)}>
                    <div style={{ display: 'flex', justifyContent: 'space-between', gap: 8 }}>
                      <span style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
                        {kindPill(t)}{t.displayName || t.srcRef}{t.deleteSource && <span className="badge badge-orange" style={{ marginLeft: 6 }}>移动</span>}{t.instant && <span className="badge badge-lime" style={{ marginLeft: 6 }}>秒传</span>}
                      </span>
                      <span className="muted" style={{ whiteSpace: 'nowrap' }}>
                        {transferStatusLabel(t.status)} · {formatTime(t.updatedAt)}
                      </span>
                    </div>
                    <div className="muted" style={{ fontSize: 12 }}>
                      {formatSize(t.size)}
                      {t.instant && <> · 目标已有相同文件，未重复传输</>}
                      {(t.status === 'failed' || t.status === 'cancelled' || t.status === 'interrupted') && t.retries > 0 && (
                        <> · 第 {t.retries} 次重试</>
                      )}
                    </div>
                    {routeLine(t)}
                    {(t.status === 'failed' || t.status === 'cancelled' || t.status === 'interrupted') && noByteResumeFor(t) && (
                      <div className="muted" style={{ fontSize: 12 }}>
                        这个网盘不支持断点续传，没传完的文件要从头开始传。
                      </div>
                    )}
                    {transferErrorText(t) && <div style={{ color: 'var(--danger)', fontSize: 12 }}>{transferErrorText(t)}</div>}
                    {(t.status === 'failed' || t.status === 'cancelled' || t.status === 'interrupted') && (
                      <div style={{ marginTop: 6 }}>
                        <button className="btn btn-sm" disabled={retryBusy} onClick={() => void retryOne(t)}>
                          重试这个
                        </button>
                      </div>
                    )}
                  </div>
                ))}
                <button
                  type="button"
                  onClick={() => onGoToSyncJobs?.()}
                  style={{ display: 'block', marginTop: 8, padding: 0, background: 'none', border: 'none', cursor: 'pointer', fontSize: 12, color: 'var(--accent)', textDecoration: 'underline', textUnderlineOffset: 2 }}
                >
                  完整运行历史见同步任务页
                </button>
              </>
            )}
          </div>
        </div>
      )}
      {peek && !open && (
        <button
          type="button"
          className="dock-peek"
          onClick={() => {
            setPeek(false)
            setTab('recent')
            resetPanelClosing()
            setOpen(true)
          }}
        >
          <span className="peek-dot" aria-hidden />
          {failedOnly.length} 个传输失败，点击查看
        </button>
      )}
      <button className="dock-capsule" onClick={togglePanel} aria-label="传输队列">
        {/* v0.53.0：有失败时未读点改红。 */}
        {unread && <span className={`unread-dot${failedOnly.length > 0 ? ' danger' : ''}`} />}
        <span aria-hidden style={{ display: 'inline-flex' }}>
          <IconRefresh />
        </span>
        <span>
          {transferCapsuleLabel(
            feedback ?? transferFeedbackIdle,
            running.length,
            totalPct,
            failedOnly.length,
            Date.now(),
          )}
        </span>
      </button>
    </>
  )
}
