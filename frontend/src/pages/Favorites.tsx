// SPDX-License-Identifier: MIT
// Favorites page (v0.32.0, local only): stars live on this
// machine, never synced to any cloud. Rows come from
// ListFavorites; valid=false means the live Stat proved the
// file gone ("原文件已不在") — the row is greyed, offers only
// "移除", and the header offers one-click cleanup when any
// invalid row exists. Clicking a valid row opens the file
// itself (previewable files in the fullscreen overlay, the
// rest in the system app) — the same as Recents (v0.53.0);
// "所在位置" in the actions column jumps to its directory
// instead. The "打开" button does the same as clicking the row.
import { useEffect, useMemo, useState } from 'react'
import type { FavoriteItem, Mount } from '../rpc'
import { api, friendlyError } from '../api/client'
import { formatTime } from '../lib/format'
import { parentDirOf, type LocateTarget } from '../lib/locate'
import { Skeleton } from '../components/motion'
import { FileTypeIcon, IconFolder, IconOpenExternal, IconTrash } from '../components/icons'
import TypePill from '../components/TypePill'
import StarButton from '../components/StarButton'

export default function FavoritesPage({
  mounts,
  onToast,
  onLocate,
}: {
  mounts: Mount[]
  onToast: (message: string, tone?: 'ok' | 'error') => void
  onLocate: (item: LocateTarget, openFile: boolean) => void
}) {
  const [items, setItems] = useState<FavoriteItem[] | null>(null)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<string | null>(null)
  const [reloadNonce, setReloadNonce] = useState(0)
  const [busyRef, setBusyRef] = useState<string | null>(null)

  useEffect(() => {
    let cancelled = false
    setLoading(true)
    setError(null)
    api
      .listFavorites()
      .then((rows) => {
        if (cancelled) return
        setItems(rows)
        setLoading(false)
      })
      .catch((e) => {
        if (cancelled) return
        console.error('[favorites] list failed', e)
        setError(friendlyError(e))
        setLoading(false)
      })
    return () => {
      cancelled = true
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [reloadNonce])

  const mountName = (item: FavoriteItem) => item.locked ? `保险库「${item.vaultName ?? ''}」` : mounts.find((m) => m.id === item.mountId)?.displayName ?? '未知网盘'
  const hasInvalid = useMemo(() => (items ?? []).some((x) => !x.valid), [items])

  const removeOne = async (item: FavoriteItem) => {
    if (busyRef) return
    setBusyRef(item.ref)
    try {
      await api.unfavorite(item.mountId, item.ref)
      setItems((prev) => (prev ?? []).filter((x) => !(x.mountId === item.mountId && x.ref === item.ref)))
      onToast(item.valid ? '已取消收藏' : '已移除这条失效收藏')
    } catch (e) {
      console.error('[favorites] unfavorite failed', item.mountId, item.ref, e)
      onToast(`${mountName(item)}：取消收藏「${item.name}」失败：${friendlyError(e)}`, 'error')
    } finally {
      setBusyRef(null)
    }
  }

  const cleanupInvalid = async () => {
    if (busyRef) return
    setBusyRef('__cleanup__')
    try {
      const n = await api.cleanupInvalidFavorites()
      setReloadNonce((v) => v + 1)
      onToast(`已清理 ${n} 个失效收藏`)
    } catch (e) {
      console.error('[favorites] cleanup failed', e)
      onToast(`清理失效收藏失败：${friendlyError(e)}`, 'error')
    } finally {
      setBusyRef(null)
    }
  }

  return (
    <div>
      <div style={{ display: 'flex', alignItems: 'center', gap: 12, marginBottom: 4 }}>
        {/* v0.53.0：四页页眉统一成“共 N 条”。 */}
        {items && <span className="muted" style={{ fontSize: 13 }}>共 {items.length} 条</span>}
        <span style={{ flex: 1 }} />
        {hasInvalid && (
          <button className="btn btn-sm" disabled={busyRef !== null} onClick={() => void cleanupInvalid()}>
            清理失效收藏
          </button>
        )}
      </div>
      <p className="muted" style={{ fontSize: 13, margin: '0 0 12px' }}>
        只保存在这台电脑上，不同步到网盘；失效的可一键清理。
      </p>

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
          <h2>还没有收藏</h2>
          <p>在文件列表里点文件右边的星星，收藏的文件会出现在这里。</p>
        </div>
      ) : (
        items && (
          <table className="file-table secondary-table">
            <colgroup><col /><col className="col-mount" /><col className="col-path" /><col className="col-when" /><col className="col-actions" /></colgroup>
            <thead>
              <tr>
                <th>名称</th>
                <th>所在网盘</th>
                <th>所在位置</th>
                <th>收藏时间</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              {items.map((item) => {
                const key = `${item.mountId}\n${item.ref}`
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
                      // v0.53.0：点行打开文件（与最近页一致），
                      // 不再跳到所在目录。
                      if (item.valid) onLocate({ mountId: item.mountId, ref: item.ref, path: item.path, isDir: item.isDir }, true)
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
                    <td style={{ maxWidth: 0 }}>
                      <span
                        className="muted"
                        style={{ display: 'block', overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}
                        title={item.locked ? '—' : parentDirOf(item.path)}
                      >
                        {item.locked ? '—' : parentDirOf(item.path)}
                      </span>
                    </td>
                    <td style={{ whiteSpace: 'nowrap' }}>{formatTime(item.addedAt)}</td>
                    <td style={{ whiteSpace: 'nowrap' }} onClick={(e) => e.stopPropagation()}>
                      {item.locked ? (
                        <StarButton faved onToggle={() => void removeOne(item)} />
                      ) : item.valid ? (
                        <>
                          <StarButton faved onToggle={() => void removeOne(item)} />{' '}
                          <button
                            className="icon-btn"
                            title="打开"
                            aria-label="打开"
                            disabled={busyRef !== null}
                            onClick={() => onLocate({ mountId: item.mountId, ref: item.ref, path: item.path, isDir: item.isDir }, true)}
                          >
                            <IconOpenExternal size={18} />
                          </button>{' '}
                          {/* v0.53.0：“所在位置”按钮（最近页已
                              有，收藏页补上）——点行不再跳目录，
                              跳目录走这个按钮。 */}
                          <button
                            className="icon-btn"
                            title="所在位置"
                            aria-label="所在位置"
                            disabled={busyRef !== null}
                            onClick={() => onLocate({ mountId: item.mountId, ref: item.ref, path: item.path, isDir: item.isDir }, false)}
                          >
                            <IconFolder size={18} />
                          </button>
                        </>
                      ) : (
                        <button className="icon-btn" title="移除" aria-label="移除" disabled={busyRef !== null} onClick={() => void removeOne(item)}>
                          <IconTrash size={18} />
                        </button>
                      )}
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
