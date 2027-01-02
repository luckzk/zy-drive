// SPDX-License-Identifier: MIT
// Recents page (v0.32.0, local only): the last 50 files the user
// touched by hand in ZyDrive — open, preview, upload, download,
// rename — newest first, by the local touch time (never a cloud
// mtime, so cross-mount ordering is consistent). Sync jobs never
// write here, and merely browsing a directory does not count.
// valid=false means the live Stat proved the file gone ("原文件
// 已不在") — the row is greyed and the header offers one-click
// cleanup. Clicking a valid row opens the file itself
// (previewable files in the fullscreen overlay, the rest in the
// system app); "所在位置" jumps to its directory instead.
import { useEffect, useMemo, useState } from 'react'
import type { Mount, RecentItem } from '../rpc'
import { api, friendlyError } from '../api/client'
import { formatRelativeTime, formatSize, formatTime } from '../lib/format'
import { type LocateTarget } from '../lib/locate'
import { Skeleton } from '../components/motion'
import { FileTypeIcon, IconFolder, IconOpenExternal, IconTrash } from '../components/icons'
import TypePill from '../components/TypePill'

export default function RecentsPage({
  mounts,
  onToast,
  onLocate,
}: {
  mounts: Mount[]
  onToast: (message: string, tone?: 'ok' | 'error') => void
  onLocate: (item: LocateTarget, openFile: boolean) => void
}) {
  const [items, setItems] = useState<RecentItem[] | null>(null)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<string | null>(null)
  const [reloadNonce, setReloadNonce] = useState(0)
  const [busy, setBusy] = useState(false)
  // 单条移除（v0.53.0）：后端 RemoveRecent，后端没有这条时
  // 也是成功（no-op），所以失败只可能是网络/服务问题。
  const [busyRef, setBusyRef] = useState<string | null>(null)
  const mountName = (item: RecentItem) => item.locked ? `保险库「${item.vaultName ?? ''}」` : mounts.find((m) => m.id === item.mountId)?.displayName ?? '未知网盘'
  const removeOne = async (item: RecentItem) => {
    if (busyRef) return
    setBusyRef(item.ref)
    try {
      await api.removeRecent(item.mountId, item.ref)
      setItems((prev) => (prev ?? []).filter((x) => !(x.mountId === item.mountId && x.ref === item.ref)))
      onToast('已从最近文件移除')
    } catch (e) {
      console.error('[recents] remove failed', item.mountId, item.ref, e)
      onToast(`${mountName(item)}：把「${item.name}」从最近文件移除失败：${friendlyError(e)}`, 'error')
    } finally {
      setBusyRef(null)
    }
  }

  useEffect(() => {
    let cancelled = false
    setLoading(true)
    setError(null)
    api
      .listRecents()
      .then((rows) => {
        if (cancelled) return
        setItems(rows)
        setLoading(false)
      })
      .catch((e) => {
        if (cancelled) return
        console.error('[recents] list failed', e)
        setError(friendlyError(e))
        setLoading(false)
      })
    return () => {
      cancelled = true
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [reloadNonce])

  const hasInvalid = useMemo(() => (items ?? []).some((x) => !x.valid), [items])

  const cleanupInvalid = async () => {
    if (busy) return
    setBusy(true)
    try {
      const n = await api.cleanupInvalidRecents()
      setReloadNonce((v) => v + 1)
      onToast(`已清理 ${n} 条失效记录`)
    } catch (e) {
      console.error('[recents] cleanup failed', e)
      onToast(`清理失效的最近文件记录失败：${friendlyError(e)}`, 'error')
    } finally {
      setBusy(false)
    }
  }

  return (
    <div>
      <div style={{ display: 'flex', alignItems: 'center', gap: 12, marginBottom: 4 }}>
        {/* v0.53.0：四页页眉统一成“共 N 条”（实际条数，不是
            写死的“最近 50 条”）。 */}
        {items && <span className="muted" style={{ fontSize: 13 }}>共 {items.length} 条</span>}
        <span style={{ flex: 1 }} />
        {hasInvalid && (
          <button className="btn btn-sm" disabled={busy} onClick={() => void cleanupInvalid()}>
            清理失效记录
          </button>
        )}
      </div>
      <p className="muted" style={{ fontSize: 13, margin: '0 0 12px' }}>只记你打开过的，同步任务跑出来的不算</p>

      {loading ? (
        <div style={{ display: 'grid', gap: 8 }}>
          {[0, 1, 2, 3].map((i) => (
            <Skeleton key={i} height={36} />
          ))}
        </div>
      ) : error ? (
        <div>
          <div className="error-box">{error}</div>
          <button className="btn" onClick={() => setReloadNonce((n) => n + 1)}>
            重试
          </button>
        </div>
      ) : items !== null && items.length === 0 ? (
        <div className="empty">
          <h2>还没有最近文件</h2>
          <p>在这里打开过的文件会出现在这里。</p>
        </div>
      ) : (
        items && (
          <table className="file-table secondary-table">
            <colgroup><col /><col className="col-mount" /><col className="col-when" /><col className="col-size" /><col className="col-actions" /></colgroup>
            <thead>
              <tr>
                <th>名称</th>
                <th>所在网盘</th>
                <th>最后打开</th>
                <th className="num">大小</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              {items.map((item) => {
                const key = `${item.mountId}\n${item.ref}`
                const target: LocateTarget = { mountId: item.mountId, ref: item.ref, path: item.path ?? '', isDir: item.isDir }
                return (
                  <tr
                    key={key}
                    className={item.valid ? undefined : 'gone'}
                    style={{ cursor: item.valid ? 'pointer' : 'default' }}
                    onClick={() => {
                      if (item.locked) {
                        onToast(`保险库「${item.vaultName ?? ''}」已锁定，请先在左侧保险库分组解锁。`)
                        return
                      }
                      if (item.valid) onLocate(target, true)
                    }}
                  >
                    <td>
                      <span className="row-name">
                        <FileTypeIcon name={item.name} isDir={item.isDir} />
                        <span style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }} title={item.name}>
                          {item.name}
                        </span>
                        {!item.locked && <TypePill name={item.name} isDir={item.isDir} />}
                        {item.locked && <span className="muted" style={{ fontSize: 12, whiteSpace: 'nowrap' }}>已锁定，解锁后显示</span>}
                        {!item.valid && <span className="muted" style={{ fontSize: 12, whiteSpace: 'nowrap' }}>原文件已不在</span>}
                      </span>
                    </td>
                    <td style={{ whiteSpace: 'nowrap' }}>
                      <span className="badge badge-indigo">{mountName(item)}</span>
                    </td>
                    <td style={{ whiteSpace: 'nowrap' }} title={formatTime(item.lastOpenedAt)}>
                      {formatRelativeTime(item.lastOpenedAt)}
                    </td>
                    <td className="num">{item.isDir ? '—' : formatSize(item.size)}</td>
                    <td style={{ whiteSpace: 'nowrap' }} onClick={(e) => e.stopPropagation()}>
                      {item.valid && !item.locked && (
                        <>
                          <button className="icon-btn" title="打开" aria-label="打开" onClick={() => onLocate(target, true)}>
                            <IconOpenExternal size={18} />
                          </button>{' '}
                          <button className="icon-btn" title="所在位置" aria-label="所在位置" onClick={() => onLocate(target, false)}>
                            <IconFolder size={18} />
                          </button>{' '}
                        </>
                      )}
                      {/* v0.53.0：单条移除（失效的行也可以单独
                          删，不用等一键清理）。 */}
                      <button
                        className="icon-btn"
                        title="移除"
                        aria-label="移除"
                        disabled={busyRef !== null}
                        onClick={() => void removeOne(item)}
                      >
                        <IconTrash size={18} />
                      </button>
                    </td>
                  </tr>
                )
              })}
            </tbody>
          </table>
        )
      )}
    </div>
  )
}
