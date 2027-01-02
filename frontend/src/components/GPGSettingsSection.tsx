// SPDX-License-Identifier: MIT
// GPGSettingsSection — 设置 → GPG 私钥（v0.69.0）：钥匙列表、
// 导入（文件/粘贴）、改名、设默认、删除、锁定/解锁，以及
// 「解密本地文件」入口（复用 GPGDecryptDialog 的本地模式）。
// 私钥加密存在本机；导入后下载 .gpg 文件时会自动选对钥匙，
// 这里不用预先给每把钥匙做任何配置。
import { useCallback, useEffect, useState } from 'react'
import { createPortal } from 'react-dom'
import type { GPGKeyInfo } from '../rpc'
import { api, friendlyError } from '../api/client'
import { formatTime } from '../lib/format'
import {
  REMEMBER_OPTIONS,
  describeGPGImport,
  gpgKeyDisplay,
  gpgKeyTail,
  isGPGFileName,
} from '../lib/gpg'
import GPGDecryptDialog, { type GPGDecryptFile } from './GPGDecryptDialog'
import Segmented from './Segmented'
import { Skeleton, staggerStyle, useClosing } from './motion'
import { IconCheck, IconKey, IconLock, IconPencil, IconTrash, IconUnlock } from './icons'
import Dialog from './Dialog'

export default function GPGSettingsSection({
  downloadDir,
  onToast,
}: {
  downloadDir?: string
  onToast?: (message: string, tone?: 'ok' | 'error') => void
}) {
  const [keys, setKeys] = useState<GPGKeyInfo[]>([])
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<string | null>(null)
  const [busyId, setBusyId] = useState<string | null>(null)
  const [importBusy, setImportBusy] = useState(false)
  const [pasteOpen, setPasteOpen] = useState(false)
  const [pasteText, setPasteText] = useState('')
  const [pasteError, setPasteError] = useState<string | null>(null)
  const [renaming, setRenaming] = useState<GPGKeyInfo | null>(null)
  const [renameValue, setRenameValue] = useState('')
  const [renameError, setRenameError] = useState<string | null>(null)
  const [deleting, setDeleting] = useState<GPGKeyInfo | null>(null)
  const [deleteError, setDeleteError] = useState<string | null>(null)
  const [unlocking, setUnlocking] = useState<GPGKeyInfo | null>(null)
  const [unlockPass, setUnlockPass] = useState('')
  const [unlockRemember, setUnlockRemember] = useState('15')
  const [unlockError, setUnlockError] = useState<string | null>(null)
  const [localFiles, setLocalFiles] = useState<GPGDecryptFile[] | null>(null)
  const [pasteClosing, requestPasteClose, resetPasteClose] = useClosing(() => setPasteOpen(false))
  const [renameClosing, requestRenameClose, resetRenameClose] = useClosing(() => setRenaming(null))
  const [deleteClosing, requestDeleteClose, resetDeleteClose] = useClosing(() => setDeleting(null))
  const [unlockClosing, requestUnlockClose, resetUnlockClose] = useClosing(() => setUnlocking(null))

  const load = useCallback(async () => {
    try {
      setKeys(await api.listGPGKeys())
      setError(null)
    } catch (e) {
      setError(friendlyError(e))
    } finally {
      setLoading(false)
    }
  }, [])

  useEffect(() => {
    void load()
  }, [load])

  const reportImport = async (run: () => Promise<{ ok: string | null; skipped: string[] }>) => {
    setImportBusy(true)
    try {
      const { ok, skipped } = await run()
      if (ok) onToast?.(ok)
      skipped.forEach((reason) => onToast?.(`有一把钥匙没导入：${reason}`, 'error'))
      if (!ok && skipped.length === 0) {
        setPasteError('没有导入任何私钥：里面可能只有公钥，或者文本不完整。')
        return false
      }
      await load()
      return true
    } catch (e) {
      setPasteError(friendlyError(e))
      return false
    } finally {
      setImportBusy(false)
    }
  }

  const importFromFile = async () => {
    let paths: string[] = []
    try {
      paths = await api.pickFiles()
    } catch (e) {
      setError(friendlyError(e))
      return
    }
    if (paths.length === 0) return
    setPasteError(null)
    await reportImport(async () => {
      const results = []
      for (const path of paths) results.push(await api.importGPGKeyFile(path))
      return describeGPGImport(results)
    })
  }

  const importFromText = async () => {
    if (!pasteText.trim()) {
      setPasteError('先把私钥文本粘贴进来（-----BEGIN PGP PRIVATE KEY BLOCK----- 开头的那段）。')
      return
    }
    setPasteError(null)
    const ok = await reportImport(async () => describeGPGImport([await api.importGPGKeyText(pasteText)]))
    if (ok) {
      requestPasteClose()
      setPasteText('')
    }
  }

  const runKeyAction = async (id: string, action: () => Promise<unknown>) => {
    setBusyId(id)
    setError(null)
    try {
      await action()
      await load()
    } catch (e) {
      setError(friendlyError(e))
    } finally {
      setBusyId(null)
    }
  }

  const confirmRename = async () => {
    if (!renaming) return
    const label = renameValue.trim()
    if (!label) {
      setRenameError('名字不能为空。')
      return
    }
    setBusyId(renaming.id)
    setRenameError(null)
    try {
      await api.renameGPGKey(renaming.id, label)
      requestRenameClose()
      await load()
    } catch (e) {
      setRenameError(friendlyError(e))
    } finally {
      setBusyId(null)
    }
  }

  const confirmDelete = async () => {
    if (!deleting) return
    setBusyId(deleting.id)
    setDeleteError(null)
    try {
      await api.deleteGPGKey(deleting.id)
      onToast?.(`已删除私钥「${gpgKeyDisplay(deleting)}」。`)
      requestDeleteClose()
      await load()
    } catch (e) {
      setDeleteError(friendlyError(e))
    } finally {
      setBusyId(null)
    }
  }

  const confirmUnlock = async () => {
    if (!unlocking) return
    if (!unlockPass) {
      setUnlockError('请输入这把钥匙的私钥密码。')
      return
    }
    setBusyId(unlocking.id)
    setUnlockError(null)
    try {
      await api.unlockGPGKey(unlocking.id, unlockPass, parseInt(unlockRemember, 10))
      onToast?.(`「${gpgKeyDisplay(unlocking)}」已解锁。`)
      setUnlockPass('')
      requestUnlockClose()
      await load()
    } catch (e) {
      // 密码错留在对话框内重试。
      setUnlockError(friendlyError(e))
    } finally {
      setBusyId(null)
    }
  }

  const startLocalDecrypt = async () => {
    let paths: string[] = []
    try {
      paths = await api.pickFiles()
    } catch (e) {
      setError(friendlyError(e))
      return
    }
    if (paths.length === 0) return
    const nameOf = (p: string) => p.split('/').filter(Boolean).pop() ?? p
    const gpgPaths = paths.filter((p) => isGPGFileName(nameOf(p)))
    const others = paths.filter((p) => !isGPGFileName(nameOf(p)))
    others.forEach((p) => onToast?.(`「${nameOf(p)}」不是 .gpg/.pgp/.asc 文件，已跳过。`, 'error'))
    if (gpgPaths.length === 0) return
    setLocalFiles(gpgPaths.map((p) => ({ ref: p, name: nameOf(p) })))
  }

  return (
    <>
      <div style={{ display: 'flex', gap: 8, flexWrap: 'wrap', marginBottom: 12 }}>
        <button className="btn-primary" disabled={importBusy} onClick={() => void importFromFile()}>
          {importBusy ? '导入中…' : '导入私钥文件'}
        </button>
        <button
          className="btn"
          disabled={importBusy}
          onClick={() => {
            resetPasteClose()
            setPasteError(null)
            setPasteOpen(true)
          }}
        >
          粘贴导入
        </button>
        <button className="btn" onClick={() => void startLocalDecrypt()}>
          解密本地文件
        </button>
      </div>
      {error && <div className="error-box">{error}</div>}

      {loading ? (
        <div style={{ display: 'grid', gap: 8 }} aria-label="正在加载 GPG 私钥">
          {[0, 1].map((i) => (
            <div key={i} className="agent-row">
              <div className="agent-main">
                <Skeleton height={14} width={180} />
                <div style={{ marginTop: 6 }}>
                  <Skeleton height={12} width={280} />
                </div>
              </div>
              <Skeleton height={28} width={72} />
            </div>
          ))}
        </div>
      ) : keys.length === 0 ? (
        <div className="empty">
          <h2>还没有导入 GPG 私钥</h2>
          <p>
            把你的 GPG 私钥文件导入进来（或粘贴私钥文本），以后在网盘里右键 .gpg 文件选「解密下载」，
            ZyDrive 会自动认出该用哪把钥匙，下载下来就是解密好的文件。私钥加密存在这台电脑上，不会上传。
          </p>
        </div>
      ) : (
        keys.map((k, i) => (
          <div key={k.id} className="agent-row stagger-item" style={staggerStyle(i)}>
            <div className="agent-main">
              <div className="agent-name">
                <IconKey size={16} /> {gpgKeyDisplay(k)}
                {k.isDefault && (
                  <span className="badge badge-green" style={{ marginLeft: 8 }}>
                    默认
                  </span>
                )}
                {k.unlocked ? (
                  <span className="badge badge-green" style={{ marginLeft: 8 }}>
                    已解锁
                  </span>
                ) : k.hasPassphrase ? (
                  <span className="badge badge-amber" style={{ marginLeft: 8 }}>
                    已锁定
                  </span>
                ) : (
                  <span className="badge badge-cyan" style={{ marginLeft: 8 }}>
                    无密码
                  </span>
                )}
                {k.expired && (
                  <span className="badge badge-amber" style={{ marginLeft: 8 }}>
                    已过期
                  </span>
                )}
                {k.revoked && (
                  <span className="badge badge-red" style={{ marginLeft: 8 }}>
                    已吊销
                  </span>
                )}
              </div>
              <div className="agent-meta">
                {k.userId && k.label ? `${k.userId} · ` : ''}
                指纹尾号 {gpgKeyTail(k.fingerprint || k.id)}
                {k.createdAt ? ` · 创建于 ${formatTime(new Date(k.createdAt * 1000).toISOString())}` : ''}
                {k.expiresAt ? ` · ${k.expired ? '已于' : '将于'} ${formatTime(new Date(k.expiresAt * 1000).toISOString())} 过期` : ''}
                {k.lastUsedAt ? ` · 上次使用 ${formatTime(new Date(k.lastUsedAt * 1000).toISOString())}` : ''}
              </div>
            </div>
            {k.hasPassphrase &&
              (k.unlocked ? (
                <button
                  className="icon-btn"
                  title="锁定"
                  aria-label={`锁定「${gpgKeyDisplay(k)}」`}
                  disabled={busyId === k.id}
                  onClick={() => void runKeyAction(k.id, () => api.lockGPGKey(k.id))}
                >
                  <IconLock size={18} />
                </button>
              ) : (
                <button
                  className="icon-btn"
                  title="解锁"
                  aria-label={`解锁「${gpgKeyDisplay(k)}」`}
                  disabled={busyId === k.id}
                  onClick={() => {
                    resetUnlockClose()
                    setUnlocking(k)
                    setUnlockPass('')
                    setUnlockRemember('15')
                    setUnlockError(null)
                  }}
                >
                  <IconUnlock size={18} />
                </button>
              ))}
            {!k.isDefault && (
              <button
                className="icon-btn"
                title="设为默认"
                aria-label={`把「${gpgKeyDisplay(k)}」设为默认`}
                disabled={busyId === k.id}
                onClick={() => void runKeyAction(k.id, () => api.setDefaultGPGKey(k.id))}
              >
                <IconCheck size={18} />
              </button>
            )}
            <button
              className="icon-btn"
              title="改名"
              aria-label={`给「${gpgKeyDisplay(k)}」改名`}
              disabled={busyId === k.id}
              onClick={() => {
                resetRenameClose()
                setRenaming(k)
                setRenameValue(k.label || gpgKeyDisplay(k))
                setRenameError(null)
              }}
            >
              <IconPencil size={18} />
            </button>
            <button
              className="icon-btn"
              title="删除"
              aria-label={`删除「${gpgKeyDisplay(k)}」`}
              style={{ color: 'var(--danger)' }}
              disabled={busyId === k.id}
              onClick={() => {
                resetDeleteClose()
                setDeleting(k)
                setDeleteError(null)
              }}
            >
              <IconTrash size={18} />
            </button>
          </div>
        ))
      )}

      {pasteOpen &&
        createPortal(
        <Dialog
          closing={pasteClosing}
          busy={importBusy}
          dirty={pasteText !== ''}
          dirtyMessage="私钥还没导入，已粘贴的私钥文本关掉就会清掉，要重新粘贴。"
          onClose={requestPasteClose}
        >
          {(guardedClose) => (
          <div className={`dialog${pasteClosing ? ' closing' : ''}`} onClick={(e) => e.stopPropagation()}>
            <h1>粘贴导入私钥</h1>
            <p className="muted" style={{ margin: '0 0 12px' }}>
              把私钥文本整段粘贴进来。私钥加密存在这台电脑上，不会上传；粘贴的文本不会被保存到别处。
            </p>
            <div className="field">
              <label>私钥文本</label>
              <textarea
                className="textarea"
                rows={8}
                autoComplete="off"
                placeholder="-----BEGIN PGP PRIVATE KEY BLOCK-----"
                value={pasteText}
                onChange={(e) => {
                  setPasteText(e.target.value)
                  setPasteError(null)
                }}
              />
            </div>
            {pasteError && <div className="error-box">{pasteError}</div>}
            <div className="dialog-actions">
              <button className="btn" disabled={importBusy} onClick={guardedClose}>
                取消
              </button>
              <button className="btn-primary" disabled={importBusy} onClick={() => void importFromText()}>
                {importBusy ? '导入中…' : '导入'}
              </button>
            </div>
          </div>
          )}
        </Dialog>
        , document.body)}

      {renaming &&
        createPortal(
        <Dialog closing={renameClosing} busy={busyId !== null} onClose={requestRenameClose}>
          <div className={`dialog${renameClosing ? ' closing' : ''}`} onClick={(e) => e.stopPropagation()}>
            <h1>给钥匙改名</h1>
            <p className="muted" style={{ margin: '0 0 12px' }}>
              只改在 ZyDrive 里显示的名字，不动钥匙本身。指纹尾号 {gpgKeyTail(renaming.fingerprint || renaming.id)}。
            </p>
            <div className="field">
              <label>名字</label>
              <input
                className="input"
                value={renameValue}
                onChange={(e) => {
                  setRenameValue(e.target.value)
                  setRenameError(null)
                }}
                onKeyDown={(e) => {
                  if (e.key === 'Enter') void confirmRename()
                }}
                placeholder="例如：工作钥匙"
              />
            </div>
            {renameError && <div className="error-box">{renameError}</div>}
            <div className="dialog-actions">
              <button className="btn" disabled={busyId === renaming.id} onClick={requestRenameClose}>
                取消
              </button>
              <button className="btn-primary" disabled={busyId === renaming.id} onClick={() => void confirmRename()}>
                保存
              </button>
            </div>
          </div>
        </Dialog>
        , document.body)}

      {deleting &&
        createPortal(
        <Dialog closing={deleteClosing} busy={busyId !== null} onClose={requestDeleteClose}>
          <div className={`dialog${deleteClosing ? ' closing' : ''}`} onClick={(e) => e.stopPropagation()}>
            <h1>删除私钥「{gpgKeyDisplay(deleting)}」？</h1>
            <p className="muted" style={{ margin: '0 0 12px' }}>
              删掉后，ZyDrive 就不能再用这把钥匙解密了：加密给尾号{' '}
              {gpgKeyTail(deleting.fingerprint || deleting.id)} 的文件将无法在这里打开，
              除非以后重新导入这把私钥。网盘上的文件不会被动。
            </p>
            {deleteError && <div className="error-box">{deleteError}</div>}
            <div className="dialog-actions">
              <button className="btn" disabled={busyId === deleting.id} onClick={requestDeleteClose}>
                取消
              </button>
              <button className="btn-danger" disabled={busyId === deleting.id} onClick={() => void confirmDelete()}>
                {busyId === deleting.id ? '删除中…' : '确认删除'}
              </button>
            </div>
          </div>
        </Dialog>
        , document.body)}

      {unlocking &&
        createPortal(
        <Dialog closing={unlockClosing} busy={busyId !== null} onClose={requestUnlockClose}>
          <div className={`dialog${unlockClosing ? ' closing' : ''}`} onClick={(e) => e.stopPropagation()}>
            <h1>解锁「{gpgKeyDisplay(unlocking)}」</h1>
            <p className="muted" style={{ margin: '0 0 12px' }}>
              解锁后，解密下载时不用再输密码，到记住时长结束或手动锁定为止。
            </p>
            <div className="field">
              <label>私钥密码</label>
              <input
                className="input"
                type="password"
                autoComplete="off"
                placeholder="私钥密码"
                value={unlockPass}
                onChange={(e) => {
                  setUnlockPass(e.target.value)
                  setUnlockError(null)
                }}
                onKeyDown={(e) => {
                  if (e.key === 'Enter') void confirmUnlock()
                }}
              />
              <div style={{ display: 'flex', alignItems: 'center', gap: 8, marginTop: 8 }}>
                <span className="muted" style={{ fontSize: 13 }}>
                  解锁后记住
                </span>
                <Segmented
                  ariaLabel="解锁记住时长"
                  value={unlockRemember}
                  onChange={setUnlockRemember}
                  options={REMEMBER_OPTIONS}
                />
              </div>
            </div>
            {unlockError && <div className="error-box">{unlockError}</div>}
            <div className="dialog-actions">
              <button className="btn" disabled={busyId === unlocking.id} onClick={requestUnlockClose}>
                取消
              </button>
              <button className="btn-primary" disabled={busyId === unlocking.id} onClick={() => void confirmUnlock()}>
                {busyId === unlocking.id ? '解锁中…' : '解锁'}
              </button>
            </div>
          </div>
        </Dialog>
        , document.body)}

      {localFiles && (
        <GPGDecryptDialog
          mode="local"
          files={localFiles}
          defaultDestDir={downloadDir}
          onClose={() => {
            setLocalFiles(null)
            void load()
          }}
          onToast={onToast}
        />
      )}
    </>
  )
}
