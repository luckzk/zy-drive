// SPDX-License-Identifier: MIT
import type { Dispatch, SetStateAction } from 'react'
import type { Mount, Node } from '../../rpc'
import { nameRuleHint } from '../../lib/nameRules'
import type { ToastAction } from '../Toasts'
import UploadTargetDialog from '../UploadTargetDialog'
import type { Crumb } from './utils'
import Dialog from '../Dialog'

export function TargetDialogs({
  copyMount,
  mounts,
  mount,
  copyRefs,
  setCopyMount,
  handleBatchCopyConfirm,
  setCopyRefs,
  transferMount,
  transferRefs,
  setTransferMount,
  handleTransferConfirm,
  setTransferRefs,
  moveMount,
  moveRefs,
  setMoveMount,
  currentRef,
  handleMoveConfirm,
  setMoveRefs,
}: {
  copyMount: Mount | null
  mounts: Mount[]
  mount: Mount
  copyRefs: string[]
  setCopyMount: Dispatch<SetStateAction<Mount | null>>
  handleBatchCopyConfirm: (targetRef: string) => Promise<void>
  setCopyRefs: Dispatch<SetStateAction<string[]>>
  transferMount: Mount | null
  transferRefs: string[]
  setTransferMount: Dispatch<SetStateAction<Mount | null>>
  handleTransferConfirm: (targetRef: string) => Promise<void>
  setTransferRefs: Dispatch<SetStateAction<string[]>>
  moveMount: Mount | null
  moveRefs: string[]
  setMoveMount: Dispatch<SetStateAction<Mount | null>>
  currentRef: string
  handleMoveConfirm: (targetRef: string) => Promise<void>
  setMoveRefs: Dispatch<SetStateAction<string[]>>
}) {
  return (
    <>
    {copyMount && (
      <UploadTargetDialog
        mount={copyMount}
        mounts={mounts.filter((m) => m.id !== mount.id)}
        onMountChange={setCopyMount}
        initialRef={copyMount.rootRef}
        fileCount={copyRefs.length}
        title="复制到哪里？"
        confirmLabel="复制到这里"
        onConfirm={(targetRef) => void handleBatchCopyConfirm(targetRef)}
        onCancel={() => {
          setCopyMount(null)
          setCopyRefs([])
        }}
      />
    )}
    {/* v0.67.0 (Phase 7): 家庭云→个人云转存——目标框固定在
        对应的个人云挂载上（mounts 只传它一个，不能换盘），
        在个人云里选目标文件夹；同名文件保留双方、不覆盖。 */}
    {transferMount && (
      <UploadTargetDialog
        mount={transferMount}
        mounts={[transferMount]}
        onMountChange={setTransferMount}
        initialRef={transferMount.rootRef}
        fileCount={transferRefs.length}
        title="转存到个人云哪里？"
        confirmLabel="转存到这里"
        verb="转存"
        onConfirm={(targetRef) => void handleTransferConfirm(targetRef)}
        onCancel={() => {
          setTransferMount(null)
          setTransferRefs([])
        }}
      />
    )}
    {moveMount && (
      <UploadTargetDialog
        mount={moveMount}
        mounts={mounts}
        onMountChange={setMoveMount}
        initialRef={moveMount.id === mount.id ? currentRef : moveMount.rootRef}
        fileCount={moveRefs.length}
        title="移动到哪里？"
        confirmLabel="移动到这里"
        verb="移动"
        onConfirm={(targetRef) => void handleMoveConfirm(targetRef)}
        onCancel={() => {
          setMoveMount(null)
          setMoveRefs([])
        }}
      />
    )}
    </>
  )
}

export function RenameDialog({
  renameClosing,
  requestRenameClose,
  renameValue,
  setRenameValue,
  setRenameError,
  handleRenameConfirm,
  mount,
  renameError,
  batchBusy,
}: {
  renameClosing: boolean
  requestRenameClose: () => void
  renameValue: string
  setRenameValue: Dispatch<SetStateAction<string>>
  setRenameError: Dispatch<SetStateAction<string | null>>
  handleRenameConfirm: () => Promise<void>
  mount: Mount
  renameError: string | null
  batchBusy: boolean
}) {
  return (
    <Dialog closing={renameClosing} busy={batchBusy} onClose={requestRenameClose}>
      <div className={`dialog${renameClosing ? ' closing' : ''}`} onClick={(e) => e.stopPropagation()}>
        <h1>重命名</h1>
        <input
          autoFocus
          className="input"
          value={renameValue}
          onChange={(e) => {
            setRenameValue(e.target.value)
            setRenameError(null)
          }}
          onKeyDown={(e) => {
            if (e.key === 'Enter') void handleRenameConfirm()
          }}
          placeholder="新名字（只填文件名，不能含 /）"
          aria-label="新名字"
        />
        {nameRuleHint(mount.caps) && <p className="muted" style={{ margin: '8px 0 0', fontSize: 13 }}>{nameRuleHint(mount.caps)}</p>}
        {renameError && <div className="error-box" style={{ marginTop: 8 }}>{renameError}</div>}
        <div className="dialog-actions">
          <button className="btn" onClick={requestRenameClose}>取消</button>
          <button className="btn-primary" disabled={batchBusy || renameValue.trim().length === 0} onClick={() => void handleRenameConfirm()}>
            {batchBusy ? '重命名中…' : '确定'}
          </button>
        </div>
      </div>
    </Dialog>
  )
}

export function NewFolderDialog({
  newFolderClosing,
  requestNewFolderClose,
  crumbs,
  mount,
  newFolderName,
  setNewFolderName,
  setNewFolderError,
  handleNewFolderConfirm,
  newFolderError,
  newFolderBusy,
}: {
  newFolderClosing: boolean
  requestNewFolderClose: () => void
  crumbs: Crumb[]
  mount: Mount
  newFolderName: string
  setNewFolderName: Dispatch<SetStateAction<string>>
  setNewFolderError: Dispatch<SetStateAction<string | null>>
  handleNewFolderConfirm: () => Promise<void>
  newFolderError: string | null
  newFolderBusy: boolean
}) {
  return (
    <Dialog closing={newFolderClosing} busy={newFolderBusy} onClose={requestNewFolderClose}>
      <div className={`dialog${newFolderClosing ? ' closing' : ''}`} onClick={(e) => e.stopPropagation()}>
        <h1>新建文件夹</h1>
        <p className="muted" style={{ margin: '0 0 12px' }}>
          在{crumbs.length > 0 ? `“${crumbs[crumbs.length - 1].name}”` : `“${mount.displayName}”根目录`}里新建。
        </p>
        <input
          autoFocus
          className="input"
          value={newFolderName}
          onChange={(e) => {
            setNewFolderName(e.target.value)
            setNewFolderError(null)
          }}
          onKeyDown={(e) => {
            if (e.key === 'Enter') void handleNewFolderConfirm()
          }}
          placeholder="文件夹名（不能含 /）"
          aria-label="文件夹名"
        />
        {nameRuleHint(mount.caps) && <p className="muted" style={{ margin: '8px 0 0', fontSize: 13 }}>{nameRuleHint(mount.caps)}</p>}
        {newFolderError && <div className="error-box" style={{ marginTop: 8 }}>{newFolderError}</div>}
        <div className="dialog-actions">
          <button className="btn" onClick={requestNewFolderClose}>取消</button>
          <button className="btn-primary" disabled={newFolderBusy || newFolderName.trim().length === 0} onClick={() => void handleNewFolderConfirm()}>
            {newFolderBusy ? '新建中…' : '确定'}
          </button>
        </div>
      </div>
    </Dialog>
  )
}

export function DeleteDialog({
  deleteClosing,
  requestDeleteClose,
  deleteTargets,
  mount,
  batchBusy,
  handleDeleteConfirm,
}: {
  deleteClosing: boolean
  requestDeleteClose: () => void
  deleteTargets: Node[]
  mount: Mount
  batchBusy: boolean
  handleDeleteConfirm: () => Promise<void>
}) {
  return (
    <Dialog closing={deleteClosing} busy={batchBusy} onClose={requestDeleteClose}>
      <div className={`dialog${deleteClosing ? ' closing' : ''}`} onClick={(e) => e.stopPropagation()}>
        <h1>{deleteTargets.length === 1 ? `删除“${deleteTargets[0].name}”？` : `删除 ${deleteTargets.length} 个文件？`}</h1>
        <p className="muted" style={{ margin: '0 0 8px', wordBreak: 'break-all' }}>
          {deleteTargets.slice(0, 5).map((n) => n.name).join('、')}
          {deleteTargets.length > 5 ? ` 等 ${deleteTargets.length} 个` : ''}
        </p>
        <p style={{ margin: '0 0 12px' }}>
          {mount.caps.deleteToTrash
            ? '将移入回收站，可在网盘回收站恢复。'
            : '将永久删除，无法恢复。'}
        </p>
        <div className="dialog-actions">
          <button className="btn" onClick={requestDeleteClose}>取消</button>
          <button className="btn-danger" disabled={batchBusy} onClick={() => void handleDeleteConfirm()}>
            {batchBusy ? '删除中…' : '删除'}
          </button>
        </div>
      </div>
    </Dialog>
  )
}

export function ImageHostDialog({
  imageHostTarget,
  setImageHostTarget,
  imageHostBusy,
  imageHostError,
  imageHostURL,
  onToast,
}: {
  imageHostTarget: Node
  setImageHostTarget: Dispatch<SetStateAction<Node | null>>
  imageHostBusy: boolean
  imageHostError: string | null
  imageHostURL: string | null
  onToast?: (message: string, tone?: 'ok' | 'error', action?: ToastAction) => void
}) {
  return (
    <Dialog busy={imageHostBusy} onClose={() => setImageHostTarget(null)}>
      <div className="dialog" onClick={(e) => e.stopPropagation()}>
        <h1>图床直链</h1>
        <p className="muted" style={{ margin: '0 0 10px', fontSize: 13 }}>
          {imageHostTarget.name} 已设为任何人可查看，拿到链接的人都能打开这张图；不用时可在详情里撤销分享。
        </p>
        {imageHostBusy && <p className="muted">生成中…</p>}
        {imageHostError && <div className="error-box">{imageHostError}</div>}
        {imageHostURL &&
          [
            { label: '直链', value: imageHostURL },
            { label: 'Markdown', value: `![${imageHostTarget.name}](${imageHostURL})` },
            { label: 'HTML', value: `<img src="${imageHostURL}" alt="${imageHostTarget.name}">` },
          ].map((row) => (
            <div key={row.label} style={{ display: 'flex', gap: 8, alignItems: 'center', marginBottom: 8 }}>
              <span style={{ width: 72, flex: 'none', fontSize: 13 }}>{row.label}</span>
              <input className="input" readOnly value={row.value} onFocus={(e) => e.target.select()} style={{ flex: 1 }} />
              <button
                className="btn btn-sm"
                onClick={() => {
                  void navigator.clipboard.writeText(row.value).then(
                    () => onToast?.(`已复制${row.label}。`),
                    () => onToast?.(`复制${row.label}失败，请手动选中复制。`, 'error'),
                  )
                }}
              >
                复制
              </button>
            </div>
          ))}
        <div className="dialog-actions">
          <button className="btn" onClick={() => setImageHostTarget(null)}>关闭</button>
        </div>
      </div>
    </Dialog>
  )
}
