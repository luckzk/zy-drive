// SPDX-License-Identifier: MIT
// Shares page (v0.26.0, scheme B — user decision 2026-11-30):
// one mount at a time, picked in the page-local sidebar (the
// global Sidebar filters to share-list mounts while this page is
// open; clicks there only switch the selection below, never the
// browse mount — see App.handleSelectMount). The list itself is
// one table per mount: name | link | status | expiry | actions.
//
// Status is derived from ExpiresAt, never invented: an expiry in
// the past is "已过期", anything else is "有效". No expiry
// reported means the cell shows "—" — the UI never asserts
// "长期有效" (same rule as the Inspector's expiryText).
// Errors are human words on screen (friendlyError) with the raw
// error kept in the console log — the v0.25.0收口 rule.
import { useEffect, useMemo, useRef, useState } from 'react'
import type { Mount, SharedFile } from '../rpc'
import { api, friendlyError } from '../api/client'
import { formatTime } from '../lib/format'
import { mountStillBuilding, seedMountFetchError } from '../lib/mountList'
import { Skeleton, useClosing } from '../components/motion'
import { FileTypeIcon, IconCopy, IconXLine } from '../components/icons'
import Dialog from '../components/Dialog'

// SharedFile.isDir is a plain boolean in rpc.ts (no pointer),
// so the icon call is direct.
function isExpired(s: SharedFile): boolean {
  if (!s.expiresAt) return false
  const ms = new Date(s.expiresAt).getTime()
  return !Number.isNaN(ms) && ms < Date.now()
}

export default function SharesPage({
  mounts,
  mountsLoading,
  pendingMountIds = [],
  selectedMountId,
  onToast,
  onAddMount,
  onGoBrowse,
}: {
  mounts: Mount[]
  // v0.53.0：App 启动时 mounts 初始是 []，先渲染骨架而不是
  // 错误的空态（见下面的渲染顺序）。
  mountsLoading: boolean
  // 还没被本次刷新确认的种子盘：选中它先不拉（后端还没建
  // 完会报 unknown mount），确认建好后自动拉。
  pendingMountIds?: string[]
  // Page-local selection, owned by App (the Sidebar lives
  // outside this page, so the state has to sit one level up;
  // it never touches the browse activeMountId). Null = take
  // the first supported mount. The Sidebar drives it through
  // App.handleSelectMount — this page only reads it.
  selectedMountId: string | null
  onToast: (message: string, tone?: 'ok' | 'error') => void
  // v0.53.0：空态里的下一步——添加网盘（设置页同款入口）、
  // 去文件浏览（跳到当前盘生成分享）。
  onAddMount: () => void
  onGoBrowse: (mountId: string) => void
}) {
  // Only mounts whose driver implements storage.ShareLister
  // (Caps.supportsShareList — Dropbox and pCloud only) appear
  // here. The frontend never judges by provider name.
  const supported = useMemo(() => mounts.filter((m) => m.caps.supportsShareList), [mounts])
  const selected = useMemo(
    () => supported.find((m) => m.id === selectedMountId) ?? supported[0] ?? null,
    [supported, selectedMountId],
  )

  // Per-mount load state: switching mounts resets all three, so
  // one mount's error or empty list never leaks into another's.
  const [shares, setShares] = useState<SharedFile[] | null>(null)
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [reloadNonce, setReloadNonce] = useState(0)
  const [revoking, setRevoking] = useState(false)
  // Revoke is a two-step confirm in a modal (Demo v8's
  // delete-group confirm shape: .dialog-backdrop + .dialog +
  // .dialog-actions, danger confirm on the right).
  const [confirmTarget, setConfirmTarget] = useState<SharedFile | null>(null)
  const [closing, requestClose, resetClosing] = useClosing(() => setConfirmTarget(null))

  // Load whenever the selected mount changes (or a retry asks
  // for it again). The effect reads selected?.id only — the
  // Mount object identity changes every App render.
  const selectedId = selected?.id ?? null
  const selectedName = selected?.displayName ?? '这个网盘'
  // 种子盘还在建：先不拉，显示加载中；确认建好（pending 清
  // 掉）或启动加载结束时 building 翻转，effect 自动重跑拉取
  // ——旧代码早拉失败落「可能已被移除」，id 不变永不自愈。
  const building = mountStillBuilding(selectedId, pendingMountIds, mountsLoading)
  // 拉取竞态撞 unknown mount（pending 已清、后端还没接上）：
  // 先按加载中显示，启动加载结束后自动重试一次。
  const retryWhenLoadedRef = useRef(false)
  useEffect(() => {
    if (!mountsLoading && retryWhenLoadedRef.current) {
      retryWhenLoadedRef.current = false
      setReloadNonce((n) => n + 1)
    }
  }, [mountsLoading])
  useEffect(() => {
    if (!selectedId) {
      setShares(null)
      setLoading(false)
      setError(null)
      return
    }
    if (building) {
      setShares(null)
      setLoading(true)
      setError(null)
      return
    }
    let cancelled = false
    setLoading(true)
    setShares(null)
    setError(null)
    api
      .listShares(selectedId)
      .then((rows) => {
        if (cancelled) return
        setShares(rows)
        setLoading(false)
      })
      .catch((e) => {
        if (cancelled) return
        // 人话上屏，原始错误进 console（v0.25.0 收口规则）。
        console.error('[shares] list failed', selectedId, e)
        const verdict = seedMountFetchError(e, selectedName, mountsLoading, friendlyError(e))
        if (verdict.waiting) {
          retryWhenLoadedRef.current = true
          setError(null)
          setLoading(true)
          return
        }
        setError(verdict.text)
        setLoading(false)
      })
    return () => {
      cancelled = true
    }
    // mountsLoading 只读拉取开始那一刻的值判竞态，不进依赖
    // （翻转靠 retryWhenLoadedRef 上面的 effect 重试）。
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [selectedId, reloadNonce, building])

  const handleCopy = async (s: SharedFile) => {
    try {
      await navigator.clipboard.writeText(s.url)
      onToast('链接已复制')
    } catch {
      onToast(`「${selectedName}」的分享链接复制失败：浏览器不允许访问剪贴板。`, 'error')
    }
  }

  const handleRevoke = async () => {
    if (!selected || !confirmTarget || revoking) return
    setRevoking(true)
    try {
      await api.revokeShare(selected.id, confirmTarget.ref)
      setShares((prev) => (prev ?? []).filter((x) => x.ref !== confirmTarget.ref))
      setConfirmTarget(null)
      onToast('分享链接已撤销。')
    } catch (e) {
      // 行留着：撤销没成功，列表不动，只报人话。
      console.error('[shares] revoke failed', selected.id, confirmTarget.ref, e)
      setConfirmTarget(null)
      onToast(`「${selected.displayName}」撤销分享链接失败：${friendlyError(e)}`, 'error')
    } finally {
      setRevoking(false)
    }
  }

  const openConfirm = (s: SharedFile) => {
    resetClosing()
    setConfirmTarget(s)
  }

  return (
    <div>
      <div style={{ display: 'flex', alignItems: 'center', gap: 12, marginBottom: 12 }}>
        <span style={{ flex: 1 }} />
        {/* v0.53.0：页眉统一成“盘名 · 共 N 条”。加载中还没数
            字，只显示盘名。 */}
        {selected && (
          <span className="muted" style={{ fontSize: 13 }}>
            {selected.displayName}
            {shares !== null ? ` · 共 ${shares.length} 条` : ''}
          </span>
        )}
        {selected && (
          <button type="button" className="btn-primary btn-sm" style={{ width: 'fit-content' }} onClick={() => onGoBrowse(selected.id)}>
            创建分享链接
          </button>
        )}
      </div>

      {/* v0.53.0：mounts 还在加载时先渲染骨架——App 启动时
          mounts 初始是 []，旧顺序会先闪一下“还没有支持列出
          分享的网盘”的错误空态。 */}
      {mountsLoading && supported.length === 0 ? (
        <div style={{ display: 'grid', gap: 8 }}>
          {[0, 1, 2, 3].map((i) => (
            <Skeleton key={i} height={36} />
          ))}
        </div>
      ) : supported.length === 0 ? (
        <div className="empty">
          <h2>还没有支持列出分享的网盘</h2>
          <p>目前只有 Dropbox 和 pCloud 支持在这里列出全部分享链接。支持分享的网盘可以在文件详情里查看和撤销。</p>
          <button className="btn-primary" onClick={onAddMount}>
            添加网盘
          </button>
        </div>
      ) : loading ? (
        <div style={{ display: 'grid', gap: 8 }} aria-label={building ? `「${selectedName}」还在加载中，加载好后会自动显示` : '正在加载分享'}>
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
      ) : shares !== null && shares.length === 0 ? (
        <div className="empty">
          <h2>这个网盘还没有分享</h2>
          <p>在文件浏览里选中文件、点详情中的“生成分享链接”，分享就会出现在这里。</p>
          {/* v0.53.0：空态的下一步——直接跳到当前盘。 */}
          {selected && (
            <button className="btn-primary" onClick={() => onGoBrowse(selected.id)}>
              去文件浏览
            </button>
          )}
        </div>
      ) : (
        shares && (
          <table className="file-table secondary-table">
            <colgroup><col /><col className="col-link" /><col className="col-status" /><col className="col-when" /><col className="col-actions-sm" /></colgroup>
            <thead>
              <tr>
                <th>文件名</th>
                <th>链接</th>
                <th>状态</th>
                <th>有效期</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              {shares.map((s) => {
                const expired = isExpired(s)
                return (
                  <tr key={s.ref} style={{ cursor: 'default' }}>
                    <td>
                      <span className="row-name">
                        <FileTypeIcon name={s.name} isDir={s.isDir} />
                        <span style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }} title={s.name}>
                          {s.name}
                        </span>
                      </span>
                    </td>
                    <td style={{ maxWidth: 0 }}>
                      <a
                        href={s.url}
                        target="_blank"
                        rel="noreferrer"
                        title={s.url}
                        style={{ display: 'block', overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}
                      >
                        {s.url}
                      </a>
                    </td>
                    <td>
                      {/* v0.53.0：带密码标记——后端 hasPassword
                          字段（Dropbox 的 link_permissions；
                          没上报的盘不显示，绝不凭空断言“无密
                          码”）。 */}
                      <span className={`badge ${expired ? 'badge-red' : 'badge-green'}`}>{expired ? '已过期' : '有效'}</span>
                      {s.hasPassword && (
                        <span className="badge badge-purple" style={{ marginLeft: 4 }}>
                          带密码
                        </span>
                      )}
                    </td>
                    <td style={{ whiteSpace: 'nowrap' }}>{s.expiresAt ? formatTime(s.expiresAt) : '—'}</td>
                    <td style={{ whiteSpace: 'nowrap' }}>
                      <button className="icon-btn" title="复制链接" aria-label="复制链接" onClick={() => void handleCopy(s)}>
                        <IconCopy size={18} />
                      </button>{' '}
                      {selected?.caps.supportsRevokeShare && (
                        <button className="icon-btn" title="撤销" aria-label="撤销" onClick={() => openConfirm(s)}>
                          <IconXLine size={18} />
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

      {confirmTarget && (
        <Dialog closing={closing} busy={revoking} onClose={requestClose}>
          <div className={`dialog${closing ? ' closing' : ''}`} onClick={(e) => e.stopPropagation()}>
            <h1>撤销分享？</h1>
            <p style={{ margin: '0 0 8px' }}>
              撤销后，「{selected?.displayName ?? '这个网盘'}」里“{confirmTarget.name}”的这个分享链接就打不开了，别人手里的链接也会失效。
            </p>
            <p className="muted" style={{ margin: '0 0 12px' }}>文件本身不受影响，只删链接。</p>
            <div className="dialog-actions">
              <button className="btn" disabled={revoking} onClick={requestClose}>
                取消
              </button>
              <button className="btn-danger" disabled={revoking} onClick={() => void handleRevoke()}>
                {revoking ? '撤销中…' : '确认撤销'}
              </button>
            </div>
          </div>
        </Dialog>
      )}
    </div>
  )
}
