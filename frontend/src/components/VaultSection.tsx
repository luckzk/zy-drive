// SPDX-License-Identifier: MIT
// VaultSection — 侧栏「保险库」分组（v0.70.0，设计见
// docs/e2e-vault-design.md §8），排在挂载分组之后。每条：
// 锁图标 + 名称 + 锁定/已解锁状态 + 所在挂载名与路径小字。
// 新建 / 添加已有保险库全应用只有一个入口：分组标题右侧的
// + 按钮（与网盘分组添加按钮同一套样式与菜单），点开选
// 「新建保险库」/「添加已有保险库」。点击已解锁 → 进入文件浏览
// （App 用合成 Mount 复用 FileBrowser）；点击已锁定 → 解锁
// 对话框，成功后进入浏览。右键菜单：锁定（已解锁时）、
// 改口令、重新生成恢复码、移除登记；已解锁条目悬停还有
// 一个锁定按钮。卡片不用 data-mount-id——侧栏长按拖拽的
// 几何测量只认挂载卡片，保险库不参与排序。
import { useEffect, useRef, useState } from 'react'
import type { Mount } from '../rpc'
import { api, friendlyError } from '../api/client'
import type { VaultInfo } from '../lib/vault'
import { IconLock, IconUnlock } from './icons'
import { useMenuKeyboard } from './menuKeyboard'
import { stepIndex } from '../lib/keyboard'
import {
  AddExistingVaultDialog,
  ChangeVaultPassphraseDialog,
  CreateVaultWizard,
  RegenerateRecoveryCodeDialog,
  RemoveVaultDialog,
  UnlockVaultDialog,
} from './VaultDialogs'

type ToastFn = (message: string, tone?: 'ok' | 'error') => void

export default function VaultSection({
  vaults,
  mounts,
  activeVaultId,
  onOpenVault,
  onVaultsChanged,
  onVaultGone,
  onToast,
}: {
  vaults: VaultInfo[]
  mounts: Mount[]
  activeVaultId: string | null
  /** 进入该保险库浏览（已解锁，或刚解锁 / 刚创建） */
  onOpenVault: (vault: VaultInfo) => void
  /** 列表需要重拉（创建 / 添加 / 解锁 / 锁定 / 移除后） */
  onVaultsChanged: () => void
  /** 保险库被锁定或移除登记：App 若正在浏览它就退回普通挂载 */
  onVaultGone: (vaultId: string) => void
  onToast?: ToastFn
}) {
  const [creating, setCreating] = useState(false)
  const [addingExisting, setAddingExisting] = useState(false)
  const [unlocking, setUnlocking] = useState<VaultInfo | null>(null)
  const [changingPass, setChangingPass] = useState<VaultInfo | null>(null)
  const [regenerating, setRegenerating] = useState<VaultInfo | null>(null)
  const [removing, setRemoving] = useState<VaultInfo | null>(null)
  const [lockingId, setLockingId] = useState<string | null>(null)
  // 标题右侧 + 菜单：新建保险库 / 添加已有保险库（与网盘标题
  // 旁 + 菜单同一套做法：点其他地方、按 Esc、选完一项收起）。
  const [addMenuOpen, setAddMenuOpen] = useState(false)
  const addMenuKb = useMenuKeyboard(addMenuOpen, () => setAddMenuOpen(false))
  const headRef = useRef<HTMLDivElement | null>(null)
  useEffect(() => {
    if (!addMenuOpen) return
    const onPointer = (e: MouseEvent) => {
      if (headRef.current && !headRef.current.contains(e.target as Node)) setAddMenuOpen(false)
    }
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setAddMenuOpen(false)
    }
    document.addEventListener('mousedown', onPointer)
    document.addEventListener('keydown', onKey)
    return () => {
      document.removeEventListener('mousedown', onPointer)
      document.removeEventListener('keydown', onKey)
    }
  }, [addMenuOpen])
  // 条目右键菜单：fixed 定位在指针处，点别处 / Esc / 选完
  // 一项后收起（与侧栏网盘卡片菜单同一套做法）。
  const [menu, setMenu] = useState<{ vault: VaultInfo; x: number; y: number } | null>(null)
  const vaultMenuKb = useMenuKeyboard(menu !== null, () => setMenu(null))
  useEffect(() => {
    if (!menu) return
    const onPointer = (e: MouseEvent) => {
      if ((e.target as HTMLElement).closest?.('.sidebar-menu')) return
      setMenu(null)
    }
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setMenu(null)
    }
    document.addEventListener('mousedown', onPointer)
    document.addEventListener('keydown', onKey)
    return () => {
      document.removeEventListener('mousedown', onPointer)
      document.removeEventListener('keydown', onKey)
    }
  }, [menu])

  const lock = async (vault: VaultInfo) => {
    if (lockingId) return
    setLockingId(vault.id)
    try {
      await api.lockVault(vault.id)
      onVaultGone(vault.id)
      onVaultsChanged()
      onToast?.(`保险库“${vault.name}”已锁定。`)
    } catch (e) {
      onToast?.(`保险库“${vault.name}”锁定失败：${friendlyError(e)}`, 'error')
    } finally {
      setLockingId(null)
    }
  }

  return (
    <div>
      <div className="drives-head" ref={headRef}>
        <span className="nav-section" style={{ margin: 0, flex: 1 }}>
          保险库
        </span>
        <span className="group-count">{vaults.length}</span>
        <button
          className="icon-btn"
          title="新建或添加已有保险库"
          aria-label="新建或添加已有保险库"
          aria-expanded={addMenuOpen}
          onClick={() => setAddMenuOpen((v) => !v)}
        >
          +
        </button>
        {addMenuOpen && (
          <div className="sidebar-menu" role="menu" ref={addMenuKb.ref} onKeyDown={addMenuKb.onKeyDown}>
            <button
              role="menuitem"
              onClick={() => {
                setAddMenuOpen(false)
                setCreating(true)
              }}
            >
              新建保险库
            </button>
            <button
              role="menuitem"
              onClick={() => {
                setAddMenuOpen(false)
                setAddingExisting(true)
              }}
            >
              添加已有保险库
            </button>
          </div>
        )}
      </div>
      {vaults.length === 0 && (
        <p className="muted" style={{ fontSize: 13, margin: '0 4px 8px' }}>
          还没有保险库。点上面保险库旁边的 + 建一个，里面的文件在网盘上只存密文。
        </p>
      )}
      {vaults.map((v) => (
        <div
          key={v.id}
          data-vault-id={v.id}
          role="button"
          aria-current={v.id === activeVaultId ? 'true' : undefined}
          aria-label={`保险库 ${v.name}，${v.unlocked ? '已解锁' : '已锁定'}`}
          tabIndex={v.id === (vaults.find((x) => x.id === activeVaultId)?.id ?? vaults[0]?.id) ? 0 : -1}
          className={`mount-card${v.id === activeVaultId ? ' active' : ''}`}
          title={`保险库「${v.name}」：${v.unlocked ? '点击进入浏览，右键有更多操作' : '点击解锁，右键有更多操作'}`}
          onClick={() => {
            if (v.unlocked) onOpenVault(v)
            else setUnlocking(v)
          }}
          onKeyDown={(e) => {
            if (e.target !== e.currentTarget) return
            if (e.key === 'Enter' || e.key === ' ') {
              e.preventDefault()
              if (v.unlocked) onOpenVault(v)
              else setUnlocking(v)
            } else if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
              e.preventDefault()
              const rows = [...document.querySelectorAll<HTMLElement>('[data-vault-id]')]
              const idx = rows.indexOf(e.currentTarget)
              rows[stepIndex(idx, e.key === 'ArrowDown' ? 1 : -1, rows.length, false)]?.focus()
            } else if (e.key === 'ContextMenu' || (e.shiftKey && e.key === 'F10')) {
              e.preventDefault()
              const r = e.currentTarget.getBoundingClientRect()
              setMenu({ vault: v, x: r.left + 24, y: r.bottom })
            }
          }}
          onContextMenu={(e) => {
            e.preventDefault()
            setMenu({ vault: v, x: e.clientX, y: e.clientY })
          }}
        >
          <span
            aria-hidden
            style={{
              display: 'flex',
              alignItems: 'center',
              justifyContent: 'center',
              width: 18,
              height: 18,
              flexShrink: 0,
              color: v.unlocked ? 'var(--brand)' : 'var(--ink-secondary)',
            }}
          >
            {v.unlocked ? <IconUnlock size={18} /> : <IconLock size={18} />}
          </span>
          <span className="mount-rail-badge" aria-hidden>
            <span className="mount-rail-initial">{[...v.name.trim()][0] ?? '?'}</span>
            {v.unlocked && <span className="mount-rail-dot is-on" />}
          </span>
          <div className="mount-card-text" style={{ flex: 1, minWidth: 0, paddingRight: v.unlocked ? 28 : 0 }}>
            <div className="mount-name" title={v.name}>
              {v.name}
              <span className={`badge ${v.unlocked ? 'badge-green' : ''}`} style={{ marginLeft: 6 }}>
                {v.unlocked ? '已解锁' : '已锁定'}
              </span>
            </div>
            <div
              className="mount-meta"
              style={{ overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}
              title={`${v.mountName} / ${v.path}`}
            >
              {v.mountName} / {v.path}
            </div>
          </div>
          {v.unlocked && (
            <div className="mount-side-actions" onPointerDown={(e) => e.stopPropagation()}>
              <button
                className="icon-btn mount-side-hover"
                tabIndex={-1}
                title="锁定"
                aria-label={`锁定保险库“${v.name}”`}
                disabled={lockingId === v.id}
                onClick={(e) => {
                  e.stopPropagation()
                  void lock(v)
                }}
              >
                <IconLock size={16} />
              </button>
            </div>
          )}
        </div>
      ))}
      {menu && (
        <div
          className="sidebar-menu"
          role="menu"
          ref={vaultMenuKb.ref}
          onKeyDown={vaultMenuKb.onKeyDown}
          style={{
            position: 'fixed',
            left: Math.min(menu.x, window.innerWidth - 190),
            top: Math.min(menu.y, window.innerHeight - 220),
            right: 'auto',
            zIndex: 60,
          }}
        >
          {menu.vault.unlocked && (
            <button
              role="menuitem"
              onClick={() => {
                const v = menu.vault
                setMenu(null)
                void lock(v)
              }}
            >
              锁定
            </button>
          )}
          <button
            role="menuitem"
            onClick={() => {
              setChangingPass(menu.vault)
              setMenu(null)
            }}
          >
            修改口令…
          </button>
          <button
            role="menuitem"
            onClick={() => {
              setRegenerating(menu.vault)
              setMenu(null)
            }}
          >
            重新生成恢复码…
          </button>
          <button
            role="menuitem"
            onClick={() => {
              setRemoving(menu.vault)
              setMenu(null)
            }}
          >
            移除登记…
          </button>
        </div>
      )}

      {creating && (
        <CreateVaultWizard
          mounts={mounts}
          onClose={() => setCreating(false)}
          onToast={onToast}
          onCreated={(vault) => {
            onVaultsChanged()
            onOpenVault({ ...vault, unlocked: true })
          }}
        />
      )}
      {addingExisting && (
        <AddExistingVaultDialog
          mounts={mounts}
          onClose={() => setAddingExisting(false)}
          onAdded={(vault) => {
            onVaultsChanged()
            onToast?.(`已添加保险库“${vault.name}”，点它输口令解锁。`)
          }}
        />
      )}
      {unlocking && (
        <UnlockVaultDialog
          vault={unlocking}
          onClose={() => setUnlocking(null)}
          onUnlocked={(vault) => {
            onVaultsChanged()
            onOpenVault(vault)
          }}
        />
      )}
      {changingPass && (
        <ChangeVaultPassphraseDialog vault={changingPass} onClose={() => setChangingPass(null)} onToast={onToast} />
      )}
      {regenerating && (
        <RegenerateRecoveryCodeDialog vault={regenerating} onClose={() => setRegenerating(null)} onToast={onToast} />
      )}
      {removing && (
        <RemoveVaultDialog
          vault={removing}
          onClose={() => setRemoving(null)}
          onToast={onToast}
          onRemoved={(vault) => {
            onVaultGone(vault.id)
            onVaultsChanged()
          }}
        />
      )}
    </div>
  )
}
