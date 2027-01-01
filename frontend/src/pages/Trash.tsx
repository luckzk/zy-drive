// SPDX-License-Identifier: MIT
// Trash page (v0.32.0): one mount at a time, picked in the
// Sidebar — the same shape as Shares (v0.26.0 scheme B): the
// global Sidebar filters to trash-capable mounts while this
// page is open; clicks there only switch the selection below,
// never the browse mount (see App.handleSelectMount). Google
// Drive, OneDrive, Box, pCloud and MEGA implement TrashLister
// (Caps.supportsTrashList); Dropbox has no list-trash call and
// S3 / local / 189 have no recycle bin at all, so they never
// appear here. DeletedAt semantics differ per provider — Box
// reports the real deletion time (trashed_at); Google Drive,
// OneDrive and pCloud approximate it with the last modification
// time; MEGA reports none (empty, shown as "—") — so the column
// is called "删除时间".
// OneDrive recycle bin goes through the drive-scoped endpoints
// (/drives/{driveId}/recycleBin, v0.33.0): the /me/drive/recycleBin
// path does not exist on some drives — seen on a work/school
// account (25 TB quota) answering 400 "Resource not found for
// the segment 'recycleBin'" — so it is not "school accounts
// always fail". If the drive still answers 400, the backend
// reports the human error "这个 OneDrive 账号不支持查看回收站",
// shown in the inline error box.
import { useEffect, useMemo, useRef, useState } from 'react'
import type { Mount, TrashItem } from '../rpc'
import { api, friendlyError } from '../api/client'
import { formatSize, formatTime } from '../lib/format'
import { mountStillBuilding, seedMountFetchError } from '../lib/mountList'
import { Skeleton, useClosing } from '../components/motion'
import { FileTypeIcon, IconRotate, IconTrash } from '../components/icons'
import Dialog from '../components/Dialog'

export default function TrashPage({
  mounts,
  mountsLoading,
  pendingMountIds = [],
  selectedMountId,
  onToast,
  onAddMount,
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
  onToast: (message: string) => void
  // v0.53.0：空态里的下一步——添加网盘（设置页同款入口）。
  onAddMount: () => void
}) {
  // Only mounts whose driver implements storage.TrashLister
  // (Caps.supportsTrashList — Google Drive, OneDrive, Box, pCloud, MEGA)
  // appear here. The frontend never judges by provider name.
  const supported = useMemo(() => mounts.filter((m) => m.caps.supportsTrashList), [mounts])
  const selected = useMemo(
    () => supported.find((m) => m.id === selectedMountId) ?? supported[0] ?? null,
    [supported, selectedMountId],
  )

  // Per-mount load state: switching mounts resets all three, so
  // one mount's error or empty list never leaks into another's.
  const [items, setItems] = useState<TrashItem[] | null>(null)
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [actionError, setActionError] = useState<string | null>(null)
  const [reloadNonce, setReloadNonce] = useState(0)
  // 批4 并发操作：busy 按行记集合，多行可同时恢复/删除，
  // 不再一行忙、其余点击被静默吞掉。
  const [busyRefs, setBusyRefs] = useState<Set<string>>(new Set())
  const setBusy = (ref: string, on: boolean) =>
    setBusyRefs((prev) => {
      const next = new Set(prev)
      if (on) next.add(ref)
      else next.delete(ref)
      return next
    })
  // Permanent delete is a two-step confirm in a modal (Demo v8's
  // delete-group confirm shape: .dialog-backdrop + .dialog +
  // .dialog-actions, danger confirm on the right).
  const [confirmTarget, setConfirmTarget] = useState<TrashItem | null>(null)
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
  const retryWhenLoadedRef = useRef(false)
  useEffect(() => {
    if (!mountsLoading && retryWhenLoadedRef.current) {
      retryWhenLoadedRef.current = false
      setReloadNonce((n) => n + 1)
    }
  }, [mountsLoading])
  useEffect(() => {
    if (!selectedId) {
      setItems(null)
      setLoading(false)
      setError(null)
      return
    }
    if (building) {
      setItems(null)
      setLoading(true)
      setError(null)
      return
    }
    let cancelled = false
    setLoading(true)
    setItems(null)
    setError(null)
    setActionError(null)
    api
      .listTrash(selectedId)
      .then((rows) => {
        if (cancelled) return
        setItems(rows)
        setLoading(false)
      })
      .catch((e) => {
        if (cancelled) return
        // 人话上屏，原始错误进 console（v0.25.0 收口规则）。
        console.error('[trash] list failed', selectedId, e)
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
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [selectedId, reloadNonce, building])

  const handleRestore = async (item: TrashItem) => {
    if (!selected || busyRefs.has(item.ref) || emptying) return
    setBusy(item.ref, true)
    setActionError(null)
    try {
      const res = await api.restoreTrash(selected.id, item.ref)
      setItems((prev) => (prev ?? []).filter((x) => x.ref !== item.ref))
      onToast(res.restoredToRoot ? `「${selected.displayName}」原文件夹已经不在了，已恢复到根目录` : `已在「${selected.displayName}」恢复到原位置`)
    } catch (e) {
      // 恢复冲突（原位置已有同名）等人话报错留行内 error-box，
      // 行留着：恢复没成功，列表不动。
      console.error('[trash] restore failed', selected.id, item.ref, e)
      setActionError(`「${selected.displayName}」恢复失败：${friendlyError(e)}`)
    } finally {
      setBusy(item.ref, false)
    }
  }

  const handleDeleteForever = async () => {
    if (!selected || !confirmTarget || busyRefs.has(confirmTarget.ref)) return
    const target = confirmTarget
    setBusy(target.ref, true)
    try {
      await api.deleteTrashForever(selected.id, target.ref)
      setItems((prev) => (prev ?? []).filter((x) => x.ref !== target.ref))
      setConfirmTarget(null)
      onToast(`已在「${selected.displayName}」永久删除`)
    } catch (e) {
      // 行留着：删除没成功，列表不动，只报人话。
      console.error('[trash] delete forever failed', selected.id, target.ref, e)
      setConfirmTarget(null)
      setActionError(`「${selected.displayName}」永久删除失败：${friendlyError(e)}`)
    } finally {
      setBusy(target.ref, false)
    }
  }

  const openConfirm = (item: TrashItem) => {
    resetClosing()
    setConfirmTarget(item)
  }

  // 清空回收站（v0.53.0）：后端 EmptyTrash 逐条删，返回实际
  // 删掉的条数；中途失败也返回已删条数 + 人话错误，列表
  // 重新拉一次以对齐实际状态。
  const [confirmEmpty, setConfirmEmpty] = useState(false)
  const [emptying, setEmptying] = useState(false)
  const [emptyClosing, requestEmptyClose, resetEmptyClosing] = useClosing(() => setConfirmEmpty(false))
  const handleEmptyTrash = async () => {
    if (!selected || emptying || busyRefs.size > 0) return
    setEmptying(true)
    try {
      const n = await api.emptyTrash(selected.id)
      setItems([])
      setConfirmEmpty(false)
      onToast(n === 0 ? '回收站已经是空的。' : `已清空回收站，共删除 ${n} 条。`)
    } catch (e) {
      console.error('[trash] empty failed', selected.id, e)
      setConfirmEmpty(false)
      setActionError(friendlyError(e))
      setReloadNonce((n) => n + 1)
    } finally {
      setEmptying(false)
    }
  }

  return (
    <div>
      <div style={{ display: 'flex', alignItems: 'center', gap: 12, marginBottom: 4 }}>
        <span style={{ flex: 1 }} />
        {/* v0.53.0：页眉统一成“盘名 · 共 N 条”。加载中还没数
            字，只显示盘名。 */}
        {selected && (
          <span className="muted" style={{ fontSize: 13 }}>
            {selected.displayName}
            {items !== null ? ` · 共 ${items.length} 条` : ''}
          </span>
        )}
        {selected && items !== null && items.length > 0 && (
          <button
            className="btn btn-sm btn-danger"
            disabled={emptying || busyRefs.size > 0}
            title={busyRefs.size > 0 ? '有恢复/删除正在进行，等它完成再清空' : undefined}
            onClick={() => {
              resetEmptyClosing()
              setConfirmEmpty(true)
            }}
          >
            清空回收站
          </button>
        )}
      </div>
      {selected && (
        <p className="muted" style={{ fontSize: 13, margin: '0 0 12px' }}>
          {selected.provider === 'drive'
            ? '回收站里的文件 30 天后自动彻底删除。'
            : selected.provider === 'onedrive'
              ? '回收站里的文件 30 天后自动彻底删除（工作 / 学校账号为 93 天）。'
              : (selected.provider as string) === 'sharepoint'
                ? '回收站里的文件 93 天后自动彻底删除。'
                : ''}
          时间列是删除时间：Box 是真实删除时间；Google Drive、OneDrive、SharePoint、pCloud 用最后修改时间近似；MEGA 不提供，显示 —。
        </p>
      )}

      {/* v0.53.0：mounts 还在加载时先渲染骨架——App 启动时
          mounts 初始是 []，旧顺序会先闪一下“还没有支持回收
          站的网盘”的错误空态。 */}
      {mountsLoading && supported.length === 0 ? (
        <div style={{ display: 'grid', gap: 8 }}>
          {[0, 1, 2, 3].map((i) => (
            <Skeleton key={i} height={36} />
          ))}
        </div>
      ) : supported.length === 0 ? (
        <div className="empty">
          <h2>还没有支持回收站的网盘</h2>
          <p>目前 Google Drive、OneDrive、Box、pCloud、MEGA 支持在这里查看回收站。</p>
          <button className="btn-primary" onClick={onAddMount}>
            添加网盘
          </button>
        </div>
      ) : loading ? (
        <div style={{ display: 'grid', gap: 8 }} aria-label={building ? `「${selectedName}」还在加载中，加载好后会自动显示` : '正在加载回收站'}>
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
          <h2>回收站是空的</h2>
          <p>删掉的文件会先到这里，可以恢复，也可以永久删除。</p>
        </div>
      ) : (
        items && (
          <div>
            {actionError && <div className="error-box">{actionError}</div>}
            <table className="file-table secondary-table">
              <colgroup><col /><col className="col-path" /><col className="col-when" /><col className="col-size" /><col className="col-actions-sm" /></colgroup>
              <thead>
                <tr>
                  <th>名称</th>
                  <th>原位置</th>
                  <th>删除时间</th>
                  <th className="num">大小</th>
                  <th>操作</th>
                </tr>
              </thead>
              <tbody>
                {items.map((item) => (
                  <tr key={item.ref} style={{ cursor: 'default' }}>
                    <td>
                      <span className="row-name">
                        <FileTypeIcon name={item.name} isDir={item.isDir} />
                        <span style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }} title={item.name}>
                          {item.name}
                        </span>
                      </span>
                    </td>
                    <td style={{ maxWidth: 0 }}>
                      <span
                        className="muted"
                        style={{ display: 'block', overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}
                        title={item.originalPath ?? ''}
                      >
                        {item.originalPath || '—'}
                      </span>
                    </td>
                    <td style={{ whiteSpace: 'nowrap' }}>{formatTime(item.deletedAt)}</td>
                    <td className="num">{item.isDir ? '—' : formatSize(item.size)}</td>
                    <td style={{ whiteSpace: 'nowrap' }}>
                      {busyRefs.has(item.ref) ? (
                        <span className="muted" role="status" style={{ fontSize: 12 }}>处理中…</span>
                      ) : (
                        <>
                      <button
                        className="icon-btn"
                        title={emptying ? '正在清空回收站，等它完成' : '恢复'}
                        aria-label="恢复"
                        disabled={emptying}
                        onClick={() => void handleRestore(item)}
                      >
                        <IconRotate size={18} />
                      </button>{' '}
                      <button
                        className="icon-btn"
                        title={emptying ? '正在清空回收站，等它完成' : '永久删除'}
                        aria-label="永久删除"
                        style={{ color: 'var(--danger)' }}
                        disabled={emptying}
                        onClick={() => openConfirm(item)}
                      >
                        <IconTrash size={18} />
                      </button>
                        </>
                      )}
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        )
      )}

      {confirmTarget && (
        <Dialog closing={closing} busy={confirmTarget ? busyRefs.has(confirmTarget.ref) : false} onClose={requestClose}>
          <div className={`dialog${closing ? ' closing' : ''}`} onClick={(e) => e.stopPropagation()}>
            <h1>永久删除？</h1>
            <p className="muted" style={{ margin: '0 0 8px', wordBreak: 'break-all' }}>“{confirmTarget.name}”</p>
            <p style={{ margin: '0 0 12px' }}>删了就找不回来了。</p>
            <div className="dialog-actions">
              <button className="btn" disabled={busyRefs.has(confirmTarget.ref)} onClick={requestClose}>
                取消
              </button>
              <button className="btn-danger" disabled={busyRefs.has(confirmTarget.ref)} onClick={() => void handleDeleteForever()}>
                {busyRefs.has(confirmTarget.ref) ? '删除中…' : '永久删除'}
              </button>
            </div>
          </div>
        </Dialog>
      )}

      {confirmEmpty && selected && items !== null && (
        <Dialog closing={emptyClosing} busy={emptying} onClose={requestEmptyClose}>
          <div className={`dialog${emptyClosing ? ' closing' : ''}`} onClick={(e) => e.stopPropagation()}>
            <h1>清空回收站？</h1>
            <p style={{ margin: '0 0 12px' }}>
              这会永久删除 {selected.displayName} 回收站里的全部 {items.length} 个项目，删了就找不回来了。
            </p>
            <div className="dialog-actions">
              <button className="btn" disabled={emptying} onClick={requestEmptyClose}>
                取消
              </button>
              <button className="btn-danger" disabled={emptying || busyRefs.size > 0} onClick={() => void handleEmptyTrash()}>
                {emptying ? '清空中…' : busyRefs.size > 0 ? '等当前操作完成…' : '清空全部'}
              </button>
            </div>
          </div>
        </Dialog>
      )}
    </div>
  )
}
