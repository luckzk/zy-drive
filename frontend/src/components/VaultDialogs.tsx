// SPDX-License-Identifier: MIT
// VaultDialogs — 端到端加密保险库的全部弹窗（v0.70.0，设计
// 见 docs/e2e-vault-design.md §4/§8）：创建向导三步、解锁、
// 添加已有、改口令、重新生成恢复码、移除登记确认。
//
// 所有弹窗都 createPortal 到 document.body——侧栏 / 文件列表
// 的 overflow 会裁掉行内弹窗，这是刚修过的坑，不再犯。
// 表单错误一律行内 error-box，成功走右上角 Toast（调用方
// 或 onToast）；口令 / 恢复码只进 api 调用，不落盘。
import { useState, type ReactNode } from 'react'
import { createPortal } from 'react-dom'
import type { Mount } from '../rpc'
import { api, friendlyError } from '../api/client'
import { providerLabel } from '../lib/format'
import {
  groupRecoveryCode,
  normalizeVaultPath,
  vaultFolderNameOf,
  type CreateVaultResult,
  type VaultInfo,
} from '../lib/vault'
import SearchableSelect from './SearchableSelect'
import Segmented from './Segmented'
import { useClosing } from './motion'
import { IconLock, IconUnlock } from './icons'
import Dialog from './Dialog'

type ToastFn = (message: string, tone?: 'ok' | 'error') => void

// VaultShell — portal + .dialog-backdrop/.dialog 的统一外壳
// （与 GPGDecryptDialog 同款结构）。closing / 真关闭由调用方
// 用 useClosing 管；busy/dirty 透传给 Dialog 壳走草稿护，
// children 写成函数可拿到受控关闭（取消按钮与 Esc/背景同
// 一道护）。恢复码展示步把 busy 置真：没确认保存前 Esc/
// 背景/取消都关不掉，恢复码只显示一次。
function VaultShell({
  title,
  closing,
  busy,
  dirty,
  dirtyMessage,
  onClose,
  children,
}: {
  title: string
  closing: boolean
  busy?: boolean
  dirty?: boolean
  dirtyMessage?: string
  onClose: () => void
  children: ReactNode | ((guardedClose: () => void) => ReactNode)
}) {
  return createPortal(
    <Dialog closing={closing} busy={busy} dirty={dirty} dirtyMessage={dirtyMessage} onClose={onClose}>
      {(guardedClose) => (
        <div
          className={`dialog${closing ? ' closing' : ''}`}
          role="dialog"
          aria-label={title}
          onClick={(e) => e.stopPropagation()}
        >
          <h1>{title}</h1>
          {typeof children === 'function' ? children(guardedClose) : children}
        </div>
      )}
    </Dialog>,
    document.body,
  )
}

// mountOptions — 挂载下拉的选项：显示名 + 厂商（providerLabel
// 说 Google Drive，不说 Drive）。
function mountOptions(mounts: Mount[]) {
  return mounts.map((m) => ({
    value: m.id,
    label: `${m.displayName}（${providerLabel(m.provider)}）`,
    keywords: providerLabel(m.provider),
  }))
}

async function copyText(text: string): Promise<boolean> {
  try {
    await navigator.clipboard.writeText(text)
    return true
  } catch {
    return false
  }
}

// RecoveryCodeBlock — 恢复码展示 + 复制 + 「我已保存」勾选，
// 创建向导第③步与重新生成恢复码共用。勾选前完成按钮不可
// 点（调用方按 saved 控制），这是设计 §2 的强制保存确认。
function RecoveryCodeBlock({
  code,
  saved,
  onSavedChange,
  onToast,
}: {
  code: string
  saved: boolean
  onSavedChange: (v: boolean) => void
  onToast?: ToastFn
}) {
  const [copyError, setCopyError] = useState<string | null>(null)
  const shown = groupRecoveryCode(code)
  return (
    <>
      <div
        className="card"
        style={{
          padding: '14px 16px',
          margin: '0 0 12px',
          fontFamily: 'ui-monospace, SFMono-Regular, Menlo, monospace',
          fontSize: 17,
          letterSpacing: 1,
          wordBreak: 'break-all',
          userSelect: 'all',
        }}
      >
        {shown}
      </div>
      <div style={{ display: 'flex', gap: 8, marginBottom: 12 }}>
        <button
          className="btn"
          onClick={async () => {
            if (await copyText(shown)) {
              setCopyError(null)
              onToast?.('恢复码已复制到剪贴板。')
            } else {
              setCopyError('复制失败：系统不允许访问剪贴板，请手动选中上面的恢复码复制。')
            }
          }}
        >
          复制恢复码
        </button>
      </div>
      {copyError && <div className="error-box">{copyError}</div>}
      <label style={{ display: 'flex', alignItems: 'center', gap: 8, fontSize: 14, cursor: 'pointer' }}>
        <input type="checkbox" checked={saved} onChange={(e) => onSavedChange(e.target.checked)} />
        我已保存恢复码
      </label>
    </>
  )
}

// CreateVaultWizard — 创建向导三步（设计 §8）：
// ① 选挂载 + 父目录（任意层级，空 = 根目录）+ 文件夹名，
//    实时预览最终路径；只有这个文件夹是端到端的，只允许
//    空文件夹建库。
// ② 设口令（至少 8 位、两次一致）；口令不上传，忘了只能
//    用恢复码，都丢不可恢复。
// ③ 这一步才调 createVault，拿到恢复码展示，勾选已保存
//    后才能完成；完成进该保险库浏览。调用失败留在第②步
//    行内报错，用户输入不丢（可退回第①步改位置）。
export function CreateVaultWizard({
  mounts,
  onClose,
  onCreated,
  onToast,
}: {
  mounts: Mount[]
  onClose: () => void
  /** 完成（已勾选保存恢复码）后回调：App 刷新列表并进入浏览 */
  onCreated: (vault: VaultInfo) => void
  onToast?: ToastFn
}) {
  const [closing, requestClose] = useClosing(onClose)
  const [step, setStep] = useState<1 | 2 | 3>(1)
  const [mountId, setMountId] = useState(mounts[0]?.id ?? '')
  const [parentPath, setParentPath] = useState('')
  const [folderName, setFolderName] = useState('')
  const [passphrase, setPassphrase] = useState('')
  const [confirm, setConfirm] = useState('')
  const [error, setError] = useState<string | null>(null)
  const [busy, setBusy] = useState(false)
  const [result, setResult] = useState<CreateVaultResult | null>(null)
  const [saved, setSaved] = useState(false)

  const mount = mounts.find((m) => m.id === mountId) ?? null
  const parent = normalizeVaultPath(parentPath)
  const folder = folderName.trim()
  const preview = [mount?.displayName ?? '（先选挂载）', ...(parent ? parent.split('/') : []), folder || '（文件夹名）'].join(' / ')

  const goStep2 = () => {
    if (!mount) {
      setError('先选一个网盘：保险库文件夹要建在某个网盘上。')
      return
    }
    if (!folder) {
      setError('给保险库文件夹起个名字。')
      return
    }
    if (folder.includes('/') || folder.includes('\\')) {
      setError('文件夹名里不能有斜杠；想建在子目录里，把上层目录填到“父目录”里。')
      return
    }
    if (folder === '.' || folder === '..' || parent.split('/').includes('..')) {
      setError('路径里不能有“..”，请填从网盘根目录开始的完整路径。')
      return
    }
    setError(null)
    setStep(2)
  }

  const create = async () => {
    if (passphrase.length < 8) {
      setError('口令至少 8 位。')
      return
    }
    if (passphrase !== confirm) {
      setError('两次输入的口令不一致。')
      return
    }
    setBusy(true)
    setError(null)
    try {
      const r = await api.createVault({ mountId, parentPath: parent, folderName: folder, passphrase })
      setResult(r)
      setStep(3)
    } catch (e) {
      // 留在第②步行内报错：口令与位置输入都还在，可改口令
      // 重试，或退回第①步换位置（例如文件夹已存在且非空）。
      setError(friendlyError(e))
    } finally {
      setBusy(false)
    }
  }

  const finish = () => {
    if (!result || !saved) return
    onToast?.(`保险库“${result.vault.name}”已创建并解锁，里面的文件都是端到端加密的。`)
    onCreated(result.vault)
    requestClose()
  }

  return (
    <VaultShell
      title="新建保险库"
      closing={closing}
      // 第③步恢复码还没确认保存时关不掉（busy 语义）——关了
      // 就再也看不到这份恢复码；第①②步已填位置/口令走草稿护。
      busy={busy || step === 3}
      dirty={
        step !== 3 &&
        (mountId !== (mounts[0]?.id ?? '') ||
          parentPath !== '' ||
          folderName !== '' ||
          passphrase !== '' ||
          confirm !== '')
      }
      dirtyMessage="保险库还没创建，已填的位置/口令关掉就会丢掉，要重新填。"
      onClose={requestClose}
    >
      {(guardedClose) => (
      <>
      <p className="muted" style={{ margin: '0 0 12px', fontSize: 13 }}>
        第 {step} 步 / 共 3 步
        {step === 1 ? '：选位置' : step === 2 ? '：设口令' : '：保存恢复码'}
      </p>

      {step === 1 && (
        <>
          <p className="muted" style={{ margin: '0 0 12px' }}>
            保险库是某个网盘上的一个文件夹，只有这个文件夹里的文件是端到端加密的，普通文件夹不变。网盘上只存密文，没有口令谁也看不到内容。只允许空文件夹建库：填一个新文件夹名，或一个已存在的空文件夹。
          </p>
          {mounts.length === 0 ? (
            <div className="error-box">还没有网盘。先在侧栏添加一个网盘，再回来建保险库。</div>
          ) : (
            <>
              <div className="field">
                <label>建在哪个网盘</label>
                <SearchableSelect
                  value={mountId}
                  showLabel
                  ariaLabel="建在哪个网盘"
                  options={mountOptions(mounts)}
                  onChange={(v) => {
                    if (mounts.some((m) => m.id === v)) setMountId(v)
                    setError(null)
                  }}
                />
              </div>
              <div className="field">
                <label>父目录（可留空 = 网盘根目录）</label>
                <input
                  className="input"
                  placeholder="例如：备份/归档"
                  value={parentPath}
                  onChange={(e) => {
                    setParentPath(e.target.value)
                    setError(null)
                  }}
                />
                <div className="hint">任意层级都可以；父目录不存在时会一并建好。</div>
              </div>
              <div className="field">
                <label>保险库文件夹名</label>
                <input
                  className="input"
                  placeholder="例如：我的保险库"
                  value={folderName}
                  autoFocus
                  onChange={(e) => {
                    setFolderName(e.target.value)
                    setError(null)
                  }}
                  onKeyDown={(e) => {
                    if (e.key === 'Enter') goStep2()
                  }}
                />
              </div>
              <p className="muted" style={{ margin: '0 0 12px', fontSize: 13 }}>
                最终位置：{preview}
              </p>
            </>
          )}
          {error && <div className="error-box">{error}</div>}
          <div className="dialog-actions">
            <button className="btn" onClick={guardedClose}>
              取消
            </button>
            <button className="btn-primary" disabled={mounts.length === 0} onClick={goStep2}>
              下一步
            </button>
          </div>
        </>
      )}

      {step === 2 && (
        <>
          <p className="muted" style={{ margin: '0 0 12px' }}>
            口令只在这台电脑上用来解锁保险库，不会上传到任何地方。忘了口令只能用下一步的恢复码；口令和恢复码都丢了，里面的文件不可恢复——没有任何人能帮你找回。
          </p>
          <p className="muted" style={{ margin: '0 0 12px', fontSize: 13 }}>
            位置：{preview}
          </p>
          <div className="field">
            <label>口令（至少 8 位）</label>
            <input
              className="input"
              type="password"
              autoComplete="new-password"
              placeholder="口令"
              value={passphrase}
              autoFocus
              onChange={(e) => {
                setPassphrase(e.target.value)
                setError(null)
              }}
            />
          </div>
          <div className="field">
            <label>再输一遍</label>
            <input
              className="input"
              type="password"
              autoComplete="new-password"
              placeholder="再输一遍口令"
              value={confirm}
              onChange={(e) => {
                setConfirm(e.target.value)
                setError(null)
              }}
              onKeyDown={(e) => {
                if (e.key === 'Enter' && !busy) void create()
              }}
            />
            {confirm.length > 0 && passphrase !== confirm && (
              <div className="hint" style={{ color: 'var(--danger)' }}>
                两次输入的口令不一致。
              </div>
            )}
            {passphrase.length > 0 && passphrase.length < 8 && (
              <div className="hint" style={{ color: 'var(--danger)' }}>
                口令至少 8 位（还差 {8 - passphrase.length} 位）。
              </div>
            )}
          </div>
          {error && <div className="error-box">{error}</div>}
          <div className="dialog-actions">
            <button className="btn" disabled={busy} onClick={() => setStep(1)}>
              上一步
            </button>
            <button className="btn" disabled={busy} onClick={guardedClose}>
              取消
            </button>
            <button className="btn-primary" disabled={busy} onClick={() => void create()}>
              {busy ? '创建中…' : '创建保险库'}
            </button>
          </div>
        </>
      )}

      {step === 3 && result && (
        <>
          <p className="muted" style={{ margin: '0 0 12px' }}>
            保险库“{result.vault.name}”已创建。下面是恢复码：忘了口令时用它解锁。把它存到密码管理器或抄下来放好——它只显示这一次，丢了不能找回。
          </p>
          <RecoveryCodeBlock code={result.recoveryCode} saved={saved} onSavedChange={setSaved} onToast={onToast} />
          <div className="dialog-actions">
            <button className="btn-primary" disabled={!saved} onClick={finish}>
              完成，进入保险库
            </button>
          </div>
        </>
      )}
      </>
      )}
    </VaultShell>
  )
}

// UnlockVaultDialog — 解锁：口令 / 恢复码页签，错了原地
// 显示后端的人话错误、留在对话框重试，不关闭。
export function UnlockVaultDialog({
  vault,
  onClose,
  onUnlocked,
}: {
  vault: VaultInfo
  onClose: () => void
  onUnlocked: (vault: VaultInfo) => void
}) {
  const [closing, requestClose] = useClosing(onClose)
  const [tab, setTab] = useState<'passphrase' | 'recovery'>('passphrase')
  const [passphrase, setPassphrase] = useState('')
  const [recoveryCode, setRecoveryCode] = useState('')
  const [error, setError] = useState<string | null>(null)
  const [busy, setBusy] = useState(false)

  const secret = tab === 'passphrase' ? passphrase : recoveryCode.trim()

  const submit = async () => {
    if (!secret) {
      setError(tab === 'passphrase' ? '请输入口令。' : '请输入恢复码。')
      return
    }
    setBusy(true)
    setError(null)
    try {
      await api.unlockVault(vault.id, secret, tab === 'recovery')
      onUnlocked({ ...vault, unlocked: true })
      requestClose()
    } catch (e) {
      setError(friendlyError(e))
    } finally {
      setBusy(false)
    }
  }

  return (
    <VaultShell
      title={`解锁保险库“${vault.name}”`}
      closing={closing}
      busy={busy}
      dirty={passphrase !== '' || recoveryCode !== ''}
      dirtyMessage="还没解锁，已输入的口令/恢复码关掉就会清掉，要重新输入。"
      onClose={requestClose}
    >
      {(guardedClose) => (
      <>
      <p className="muted" style={{ margin: '0 0 12px' }}>
        <IconLock size={14} /> {vault.mountName} / {vault.path}
      </p>
      <div style={{ marginBottom: 12 }}>
        <Segmented
          ariaLabel="解锁方式"
          value={tab}
          onChange={(v) => {
            setTab(v)
            setError(null)
          }}
          options={[
            { value: 'passphrase', label: '口令' },
            { value: 'recovery', label: '恢复码' },
          ]}
        />
      </div>
      {tab === 'passphrase' ? (
        <div className="field">
          <label>口令</label>
          <input
            className="input"
            type="password"
            autoComplete="current-password"
            placeholder="口令"
            value={passphrase}
            autoFocus
            onChange={(e) => {
              setPassphrase(e.target.value)
              setError(null)
            }}
            onKeyDown={(e) => {
              if (e.key === 'Enter' && !busy) void submit()
            }}
          />
          <div className="hint">忘了口令？切到“恢复码”页签，用创建时保存的恢复码解锁。</div>
        </div>
      ) : (
        <div className="field">
          <label>恢复码</label>
          <input
            className="input"
            autoComplete="off"
            placeholder="例如：ZYV1-XXXX-XXXX-…"
            style={{ fontFamily: 'ui-monospace, SFMono-Regular, Menlo, monospace' }}
            value={recoveryCode}
            autoFocus
            onChange={(e) => {
              setRecoveryCode(e.target.value)
              setError(null)
            }}
            onKeyDown={(e) => {
              if (e.key === 'Enter' && !busy) void submit()
            }}
          />
        </div>
      )}
      {error && <div className="error-box">{error}</div>}
      <div className="dialog-actions">
        <button className="btn" disabled={busy} onClick={guardedClose}>
          取消
        </button>
        <button className="btn-primary" disabled={busy || !secret} onClick={() => void submit()}>
          {busy ? '解锁中…' : '解锁'}
        </button>
      </div>
      </>
      )}
    </VaultShell>
  )
}

// AddExistingVaultDialog — 添加已有保险库（换设备 / 重装后
// 把已有的保险库文件夹登记回来）：选挂载 + 路径 + 名称
// （可空，默认取文件夹名）。添加后是锁定态，点它输口令。
export function AddExistingVaultDialog({
  mounts,
  onClose,
  onAdded,
}: {
  mounts: Mount[]
  onClose: () => void
  onAdded: (vault: VaultInfo) => void
}) {
  const [closing, requestClose] = useClosing(onClose)
  const [mountId, setMountId] = useState(mounts[0]?.id ?? '')
  const [path, setPath] = useState('')
  const [name, setName] = useState('')
  const [error, setError] = useState<string | null>(null)
  const [busy, setBusy] = useState(false)

  const normalized = normalizeVaultPath(path)
  const defaultName = vaultFolderNameOf(path)

  const submit = async () => {
    if (!mountId) {
      setError('先选一个网盘。')
      return
    }
    if (!normalized) {
      setError('填保险库文件夹的路径，例如“备份/我的保险库”。')
      return
    }
    if (normalized.split('/').includes('..')) {
      setError('路径里不能有“..”，请填从网盘根目录开始的完整路径。')
      return
    }
    setBusy(true)
    setError(null)
    try {
      const vault = await api.addExistingVault({ mountId, path: normalized, name: name.trim() })
      onAdded(vault)
      requestClose()
    } catch (e) {
      setError(friendlyError(e))
    } finally {
      setBusy(false)
    }
  }

  return (
    <VaultShell
      title="添加已有保险库"
      closing={closing}
      busy={busy}
      dirty={mountId !== (mounts[0]?.id ?? '') || path !== '' || name !== ''}
      dirtyMessage="还没添加，已填的路径/名称关掉就会丢掉，要重新填。"
      onClose={requestClose}
    >
      {(guardedClose) => (
      <>
      <p className="muted" style={{ margin: '0 0 12px' }}>
        选到网盘上已有的保险库文件夹（就是当初创建的那个，里面有 zy-vault.json）。添加后它会出现在侧栏，是锁定状态，点它输口令就能用，不用重新创建。
      </p>
      {mounts.length === 0 ? (
        <div className="error-box">还没有网盘。先在侧栏添加保险库所在的网盘，再回来添加。</div>
      ) : (
        <>
          <div className="field">
            <label>在哪个网盘</label>
            <SearchableSelect
              value={mountId}
              showLabel
              ariaLabel="在哪个网盘"
              options={mountOptions(mounts)}
              onChange={(v) => {
                if (mounts.some((m) => m.id === v)) setMountId(v)
                setError(null)
              }}
            />
          </div>
          <div className="field">
            <label>保险库文件夹路径</label>
            <input
              className="input"
              placeholder="例如：备份/我的保险库"
              value={path}
              autoFocus
              onChange={(e) => {
                setPath(e.target.value)
                setError(null)
              }}
            />
          </div>
          <div className="field">
            <label>名称（可留空）</label>
            <input
              className="input"
              placeholder={defaultName ? `默认：${defaultName}` : '默认取文件夹名'}
              value={name}
              onChange={(e) => {
                setName(e.target.value)
                setError(null)
              }}
              onKeyDown={(e) => {
                if (e.key === 'Enter' && !busy) void submit()
              }}
            />
          </div>
        </>
      )}
      {error && <div className="error-box">{error}</div>}
      <div className="dialog-actions">
        <button className="btn" disabled={busy} onClick={guardedClose}>
          取消
        </button>
        <button className="btn-primary" disabled={busy || mounts.length === 0} onClick={() => void submit()}>
          {busy ? '添加中…' : '添加'}
        </button>
      </div>
      </>
      )}
    </VaultShell>
  )
}

// ChangeVaultPassphraseDialog — 改口令：只重包主密钥，不动
// 任何文件密文，恢复码也不变。
export function ChangeVaultPassphraseDialog({
  vault,
  onClose,
  onToast,
}: {
  vault: VaultInfo
  onClose: () => void
  onToast?: ToastFn
}) {
  const [closing, requestClose] = useClosing(onClose)
  const [oldPass, setOldPass] = useState('')
  const [newPass, setNewPass] = useState('')
  const [confirm, setConfirm] = useState('')
  const [error, setError] = useState<string | null>(null)
  const [busy, setBusy] = useState(false)

  const submit = async () => {
    if (!oldPass) {
      setError('请输入现在的口令。')
      return
    }
    if (newPass.length < 8) {
      setError('新口令至少 8 位。')
      return
    }
    if (newPass !== confirm) {
      setError('两次输入的新口令不一致。')
      return
    }
    setBusy(true)
    setError(null)
    try {
      await api.changeVaultPassphrase(vault.id, oldPass, newPass)
      onToast?.(`保险库“${vault.name}”的口令已修改，恢复码不变。`)
      requestClose()
    } catch (e) {
      setError(friendlyError(e))
    } finally {
      setBusy(false)
    }
  }

  return (
    <VaultShell
      title={`修改口令：${vault.name}`}
      closing={closing}
      busy={busy}
      dirty={oldPass !== '' || newPass !== '' || confirm !== ''}
      dirtyMessage="口令还没修改，已输入的内容关掉就会清掉，要重新输入。原来的口令不受影响。"
      onClose={requestClose}
    >
      {(guardedClose) => (
      <>
      <p className="muted" style={{ margin: '0 0 12px' }}>
        只换口令，里面的文件不用重新加密，恢复码也不变。
      </p>
      <div className="field">
        <label>现在的口令</label>
        <input
          className="input"
          type="password"
          autoComplete="current-password"
          placeholder="现在的口令"
          value={oldPass}
          autoFocus
          onChange={(e) => {
            setOldPass(e.target.value)
            setError(null)
          }}
        />
      </div>
      <div className="field">
        <label>新口令（至少 8 位）</label>
        <input
          className="input"
          type="password"
          autoComplete="new-password"
          placeholder="新口令"
          value={newPass}
          onChange={(e) => {
            setNewPass(e.target.value)
            setError(null)
          }}
        />
      </div>
      <div className="field">
        <label>再输一遍新口令</label>
        <input
          className="input"
          type="password"
          autoComplete="new-password"
          placeholder="再输一遍新口令"
          value={confirm}
          onChange={(e) => {
            setConfirm(e.target.value)
            setError(null)
          }}
          onKeyDown={(e) => {
            if (e.key === 'Enter' && !busy) void submit()
          }}
        />
        {confirm.length > 0 && newPass !== confirm && (
          <div className="hint" style={{ color: 'var(--danger)' }}>
            两次输入的新口令不一致。
          </div>
        )}
      </div>
      {error && <div className="error-box">{error}</div>}
      <div className="dialog-actions">
        <button className="btn" disabled={busy} onClick={guardedClose}>
          取消
        </button>
        <button className="btn-primary" disabled={busy} onClick={() => void submit()}>
          {busy ? '修改中…' : '修改口令'}
        </button>
      </div>
      </>
      )}
    </VaultShell>
  )
}

// RegenerateRecoveryCodeDialog — 重新生成恢复码：先输口令
// 确认身份，生成后旧恢复码立即失效；新码展示 + 勾选已
// 保存后才能完成（与创建向导第③步同款强制确认）。
export function RegenerateRecoveryCodeDialog({
  vault,
  onClose,
  onToast,
}: {
  vault: VaultInfo
  onClose: () => void
  onToast?: ToastFn
}) {
  const [closing, requestClose] = useClosing(onClose)
  const [passphrase, setPassphrase] = useState('')
  const [code, setCode] = useState<string | null>(null)
  const [saved, setSaved] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [busy, setBusy] = useState(false)

  const submit = async () => {
    if (!passphrase) {
      setError('请输入口令。')
      return
    }
    setBusy(true)
    setError(null)
    try {
      setCode(await api.regenerateVaultRecoveryCode(vault.id, passphrase))
    } catch (e) {
      setError(friendlyError(e))
    } finally {
      setBusy(false)
    }
  }

  return (
    <VaultShell
      title={`重新生成恢复码：${vault.name}`}
      closing={closing}
      // 新恢复码还没确认保存时关不掉（busy 语义）；生成前已
      // 输口令走草稿护。
      busy={busy || code !== null}
      dirty={code === null && passphrase !== ''}
      dirtyMessage="新恢复码还没生成，已输入的口令关掉就会清掉，要重新输入。旧恢复码不受影响。"
      onClose={requestClose}
    >
      {(guardedClose) => (
      <>
      {code === null ? (
        <>
          <p className="muted" style={{ margin: '0 0 12px' }}>
            生成新的恢复码后，旧的恢复码立即失效。输口令确认是你本人操作。
          </p>
          <div className="field">
            <label>口令</label>
            <input
              className="input"
              type="password"
              autoComplete="current-password"
              placeholder="口令"
              value={passphrase}
              autoFocus
              onChange={(e) => {
                setPassphrase(e.target.value)
                setError(null)
              }}
              onKeyDown={(e) => {
                if (e.key === 'Enter' && !busy) void submit()
              }}
            />
          </div>
          {error && <div className="error-box">{error}</div>}
          <div className="dialog-actions">
            <button className="btn" disabled={busy} onClick={guardedClose}>
              取消
            </button>
            <button className="btn-primary" disabled={busy || !passphrase} onClick={() => void submit()}>
              {busy ? '生成中…' : '生成新恢复码'}
            </button>
          </div>
        </>
      ) : (
        <>
          <p className="muted" style={{ margin: '0 0 12px' }}>
            <IconUnlock size={14} /> 新恢复码已生成，旧的已失效。把它存到密码管理器或抄下来放好——它只显示这一次。
          </p>
          <RecoveryCodeBlock code={code} saved={saved} onSavedChange={setSaved} onToast={onToast} />
          <div className="dialog-actions">
            <button
              className="btn-primary"
              disabled={!saved}
              onClick={() => {
                onToast?.(`保险库“${vault.name}”的新恢复码已生效，旧恢复码已失效。`)
                requestClose()
              }}
            >
              完成
            </button>
          </div>
        </>
      )}
      </>
      )}
    </VaultShell>
  )
}

// RemoveVaultDialog — 移除登记二次确认：只删本地登记，网
// 盘上的保险库文件夹与密文不动，之后可用「添加已有保险
// 库」重新登记回来（需要口令或恢复码）。
export function RemoveVaultDialog({
  vault,
  onClose,
  onRemoved,
  onToast,
}: {
  vault: VaultInfo
  onClose: () => void
  onRemoved: (vault: VaultInfo) => void
  onToast?: ToastFn
}) {
  const [closing, requestClose] = useClosing(onClose)
  const [error, setError] = useState<string | null>(null)
  const [busy, setBusy] = useState(false)

  const submit = async () => {
    setBusy(true)
    setError(null)
    try {
      await api.removeVault(vault.id)
      onToast?.(`已移除保险库“${vault.name}”的登记，网盘上的文件没有动。`)
      onRemoved(vault)
      requestClose()
    } catch (e) {
      setError(friendlyError(e))
    } finally {
      setBusy(false)
    }
  }

  return (
    <VaultShell
      title={`移除保险库“${vault.name}”？`}
      closing={closing}
      busy={busy}
      onClose={requestClose}
    >
      {(guardedClose) => (
      <>
      <p className="muted" style={{ margin: '0 0 12px' }}>
        只删这台电脑上的登记，网盘上的保险库文件夹（{vault.mountName} / {vault.path}）和里面的密文都不动。之后想再用，点侧栏「添加已有保险库」选到那个文件夹，输口令即可。
      </p>
      {error && <div className="error-box">{error}</div>}
      <div className="dialog-actions">
        <button className="btn" disabled={busy} onClick={guardedClose}>
          取消
        </button>
        <button className="btn-danger" disabled={busy} onClick={() => void submit()}>
          {busy ? '移除中…' : '确认移除'}
        </button>
      </div>
      </>
      )}
    </VaultShell>
  )
}
